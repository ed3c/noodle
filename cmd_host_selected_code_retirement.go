package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/poteto/noodle/config"
	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/reducer"
	"github.com/poteto/noodle/internal/state"
	"github.com/poteto/noodle/internal/statever"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
	"github.com/poteto/noodle/worktree/archive"
)

type selectedCodeTask struct {
	request, snapshot loopruntime.SessionReadbackFileRef
	selected          goalHostSelection
	pool              hostPool
	generation        hostGeneration
	owner             hostReceipt
	control           worktree.TaskControl
	stage             state.StageNode
	attempt           state.AttemptNode
	orderID, phase    string
	historical        bool
}

func selectedCodePhase(stage state.StageLifecycleStatus, attempt state.AttemptStatus, review bool) string {
	switch {
	case stage == state.StageDispatching && attempt == state.AttemptLaunching:
		return "pending"
	case stage == state.StageRunning && attempt == state.AttemptRunning:
		return "requires_stop"
	case stage == state.StageReview && review && attempt == state.AttemptCompleted:
		return "parked_review"
	case (stage == state.StageReview && review || stage == state.StageFailed || stage == state.StageCancelled) &&
		(attempt == state.AttemptFailed || attempt == state.AttemptCancelled):
		return "stopped_progress"
	default:
		return "unknown"
	}
}

// Resolve the original local task and sole resident owner without starting
// either version of the Host. The native admission bytes stay immutable.
func readSelectedCodeTask(library, goalPath, instance, requestPath string) (task selectedCodeTask, err error) {
	if !validPoolID(instance) || !filepath.IsAbs(requestPath) || filepath.Clean(requestPath) != requestPath {
		return task, errors.New("code-only retirement requires exact original Host and request identities")
	}
	goal, err := loopruntime.ReadSessionReadbackFile(goalPath, nil)
	if err != nil {
		return task, err
	}
	task.selected, task.historical, err = readRetirementGoalSelection(library, goal, instance)
	if err != nil || (task.selected.Phase != "ready" && task.selected.Phase != "retired") {
		return task, errors.Join(errors.New("original code-only Goal selection unavailable"), err)
	}
	task.pool, err = readHostPool(task.selected.Root)
	if err != nil {
		return task, err
	}
	task.generation = task.pool.Generations[instance]
	if task.generation.ID != instance || task.generation.SourceService != nil ||
		(task.pool.Active != instance && !(task.selected.Phase == "retired" && task.pool.Active == "" &&
			task.generation.State == "exited")) || len(task.pool.Owners) != 1 || len(task.pool.Queue) != 0 {
		return task, errors.New("code-only retirement requires one isolated original Host owner with no pending versions")
	}
	var native hostRequestBinding
	task.request, err = loopruntime.ReadSessionReadbackFile(requestPath, &native)
	if err != nil {
		return task, err
	}
	if native.HoldHostRetirement {
		return task, errors.New("original owner holds retirement pending commit verification")
	}
	if task.request.Path != requestPath || native.Status != "accepted" || native.RequiredHostInstanceID != instance ||
		!native.CleanupCompleted || native.PriorRequest != nil {
		return task, errors.New("original code-only request is not the exact accepted Host binding")
	}
	bound, err := readHostOwnerBinding(requestPath)
	if err != nil {
		return task, err
	}
	task.owner = bound.Current
	if bound.Request != task.request || bound.HostRoot != task.selected.Root || bound.GenerationDir != task.generation.Directory ||
		bound.Original.HoldHostRetirement || task.owner.HoldHostRetirement ||
		bound.Original.HostInstanceID != instance || task.owner.HostInstanceID != instance ||
		task.owner.HostPID != task.generation.Process.PID || !validPoolID(task.owner.ContextID) {
		return task, errors.New("original code-only active ownership changed")
	}
	if task.owner.ConfigPath == "" || task.owner.ProjectDir == "" ||
		filepath.Dir(filepath.Dir(task.owner.ProjectDir)) != filepath.Join(task.selected.Root, "controls") {
		return task, errors.New("code-only retirement requires an original Goal-owned control checkout")
	}
	controlRef, err := loopruntime.ReadSessionReadbackFile(filepath.Join(filepath.Dir(task.owner.ProjectDir), "control.json"), &task.control)
	if err != nil || task.control.Schema != 2 || task.control.Status != "prepared" || task.control.ControlRoot != task.owner.ProjectDir ||
		!filepath.IsAbs(task.control.Repository) || task.control.Preparation.ID != task.owner.ContextID {
		return task, errors.Join(errors.New("original code-only task control differs"), err)
	}
	var source map[string]json.RawMessage
	taskRef, err := loopruntime.ReadSessionReadbackFile(task.control.Task.Path, &source)
	if err != nil || taskRef != (loopruntime.SessionReadbackFileRef(task.control.Task)) {
		return task, errors.Join(errors.New("original code-only task source changed"), err)
	}
	if source["github_submission"] != nil || source["authorization"] != nil {
		return task, errors.New("code-only retirement requires an original local-only task")
	}

	cfgRef := loopruntime.SessionReadbackFileRef{Path: task.owner.ConfigPath, SHA256: task.owner.ConfigSHA256}
	configBytes, err := os.ReadFile(cfgRef.Path)
	if err != nil || hostDigest(configBytes) != cfgRef.SHA256 {
		return task, errors.Join(errors.New("original immutable local task configuration unavailable"), err)
	}
	cfg, err := config.Parse(configBytes)
	if err != nil {
		return task, err
	}
	if len(cfg.Runtime.AdmittedOrders) != 1 {
		return task, errors.New("code-only retirement requires a sole admitted local task")
	}
	task.orderID = cfg.Runtime.AdmittedOrders[0]
	var snapshot reducer.DurableSnapshot
	runtimeDir := filepath.Join(task.owner.ProjectDir, ".noodle")
	task.snapshot, err = loopruntime.ReadSessionReadbackFile(filepath.Join(runtimeDir, "state.snapshot.json"), &snapshot)
	if err != nil {
		return task, err
	}
	order := snapshot.State.Orders[task.orderID]
	if snapshot.State.SchemaVersion != statever.Current || snapshot.EffectLedger == nil || order.OrderID != task.orderID || len(order.Stages) != 1 || len(order.Stages[0].Attempts) == 0 ||
		order.Stages[0].StageIndex != 0 || order.Stages[0].Runtime != "openshell" || order.Stages[0].Merge != nil {
		return task, errors.New("original OpenShell order and attempt are unavailable")
	}
	task.stage = order.Stages[0]
	var originalPrompt struct{ Kind string }
	if task.stage.TaskKey != "local-task" || task.stage.Skill != "local-task" ||
		json.Unmarshal([]byte(task.stage.Prompt), &originalPrompt) != nil || originalPrompt.Kind != "local_task" {
		return task, errors.New("original task does not carry the local-only admission scope")
	}
	task.attempt = task.stage.Attempts[len(task.stage.Attempts)-1]
	if !validCodeOnlyName(task.attempt.SessionID) || task.attempt.AttemptID == "" || !validCodeOnlyName(task.attempt.WorktreeName) {
		return task, errors.New("original OpenShell attempt identity is incomplete")
	}
	for _, effect := range snapshot.EffectLedger {
		if effect.Status == reducer.EffectLedgerRunning || effect.Status == reducer.EffectLedgerFailed {
			return task, fmt.Errorf("original task effect %s is unresolved", effect.EffectID)
		}
	}
	review, hasReview := snapshot.State.PendingReviews[order.OrderID]
	if hasReview && (review.SessionID != task.attempt.SessionID || review.StageIndex != 0 ||
		review.WorktreeName != task.attempt.WorktreeName || review.OrderID != order.OrderID) {
		return task, errors.New("original pending review identity changed")
	}
	task.phase = selectedCodePhase(task.stage.Status, task.attempt.Status, hasReview)
	refs := bound.Sources
	refs["config"], refs["control"], refs["task"], refs["canonical_snapshot"] = cfgRef, controlRef, taskRef, task.snapshot
	return task, loopruntime.VerifySessionReadbackFiles(refs)
}

func retireSelectedCodeOnlyHost(ctx context.Context, library, goalPath, instance, executable, requestPath, expectedAttempt, expectedSession string,
	tool *archive.FileRef, apply bool) (map[string]any, error) {
	result := map[string]any{"schema": 1, "owner": "noodle.swap-manager", "status": "refused", "effects": []string{}}
	task, err := readSelectedCodeTask(library, goalPath, instance, requestPath)
	if err != nil {
		return result, err
	}
	result["host_root"], result["host_instance_id"] = task.selected.Root, instance
	result["request"], result["context_id"] = task.request, task.owner.ContextID
	result["task_state"], result["attempt_id"], result["session_id"] = task.stage.Status, task.attempt.AttemptID, task.attempt.SessionID

	if expectedAttempt != "" && (expectedAttempt != task.attempt.AttemptID || expectedSession != task.attempt.SessionID) {
		return result, errors.New("selected code-only attempt or session changed")
	}
	argv := []string{executable, "host", "retire-completed", "--goal-file", goalPath, "--expected-host-instance", instance, "--code-only", "--request-file", requestPath, "--expected-attempt", task.attempt.AttemptID, "--expected-session", task.attempt.SessionID}
	if tool != nil {
		argv = append(argv, "--worktrunk", tool.Path, "--worktrunk-sha256", tool.SHA256)
	}
	next := func(operation string, args []string) map[string]any {
		return map[string]any{"owner": "noodle.swap-manager", "operation": operation, "argv": args}
	}
	result["next"] = next("code_only_host_retirement_readback", argv)
	absent, err := task.generation.Process.GroupAbsent()
	if err != nil {
		result["status"] = "unknown"
		return result, err
	}
	result["process_group_absent"] = absent
	switch task.phase {
	case "requires_stop":
		if absent || task.owner.ContextState != "active" {
			result["status"] = "unknown"
			return result, errors.New("original running attempt no longer has its active Host owner")
		}
		if err := verifySelectedCodeActor(ctx, task.generation); err != nil {
			result["required"] = "original_selected_code_only_retirement"
			delete(result, "next")
			return result, err
		}
		result["status"] = "requires_stop"
		if apply {
			return result, errors.New("original owner must stop the exact Worker before code-only apply")
		}
		return result, nil
	case "pending":
		if !absent {
			if err := verifySelectedCodeActor(ctx, task.generation); err != nil {
				result["required"] = "original_selected_code_only_retirement"
				delete(result, "next")
				return result, err
			}
		}
		result["status"] = "pending"
		return result, nil
	case "unknown":
		result["status"] = "unknown"
		return result, errors.New("original task state does not permit code-only retirement")
	}
	if absent && task.phase == "stopped_progress" {
		binding := task.checkoutBinding()
		head, err := task.branchHead(ctx)
		if err != nil {
			return result, err
		}
		var dispatch codeOnlyDispatch
		_, readErr := loopruntime.ReadSessionReadbackFile(filepath.Join(task.owner.ProjectDir, ".noodle", "sessions", task.attempt.SessionID, "openshell-dispatch.json"), &dispatch)
		if readErr == nil && dispatch.unstarted(binding, head) {
			operation := "code_only_host_retirement"
			if task.owner.TerminalCause == loop.TerminalCodeOnlyRetired {
				var plan selectedCodeSettlement
				intent, intentErr := loopruntime.ReadSessionReadbackFile(filepath.Join(task.generation.Directory, "code-only-intent.json"), &plan)
				var done selectedCodeResult
				_, doneErr := loopruntime.ReadSessionReadbackFile(filepath.Join(task.generation.Directory, "code-only-finish.json"), &done)
				if intentErr != nil || doneErr != nil || done.Intent != intent || done.Status != "ready" ||
					plan.Offer.Request != task.request || plan.Offer.Goal != task.selected.Goal || plan.Instance != instance ||
					plan.Offer.Attempt != task.attempt.AttemptID || plan.Offer.Session != task.attempt.SessionID ||
					!plan.Uncreated || plan.Commit != head || plan.Outcome != task.attempt.Status || plan.Stage != task.stage.Status {
					result["status"] = "unknown"
					return result, errors.Join(errors.New("uncreated retirement's original actor receipt changed"), intentErr, doneErr)
				}
				operation = "code_only_host_finalize_retirement"
			}
			original, retireErr := retireCodeOnlyHost(ctx, library, goalPath, instance, executable, tool, apply)
			for key, value := range original {
				result[key] = value
			}
			if result["status"] == "eligible" {
				result["next"] = next(operation, append(argv[:len(argv):len(argv)], "--apply"))
			} else if result["status"] != "unknown" {
				delete(result, "next")
			} else {
				result["next"] = next("code_only_host_retirement_readback", argv)
			}
			result["branch"], result["commit"] = task.branch(), head
			return result, retireErr
		}
	}

	offer := selectedCodeOffer{task.selected.Goal, task.request, task.attempt.AttemptID, task.attempt.SessionID, tool}
	intentPath := filepath.Join(task.generation.Directory, "code-only-intent.json")
	var saved selectedCodeSettlement
	intent, intentErr := loopruntime.ReadSessionReadbackFile(intentPath, &saved)
	if intentErr == nil {
		if saved.Schema != 1 || saved.Host != task.selected.Root || saved.Instance != instance ||
			saved.Offer.Request != task.request || saved.Offer.Goal != task.selected.Goal ||
			saved.Offer.Attempt != task.attempt.AttemptID || saved.Offer.Session != task.attempt.SessionID ||
			saved.Outcome != task.attempt.Status || saved.Stage != task.stage.Status {
			result["status"] = "unknown"
			return result, errors.New("original code-only retirement custody changed")
		}
		result["branch"], result["commit"] = saved.Branch, saved.Commit
		if saved.Offer.Tool != nil && tool != nil && *saved.Offer.Tool != *tool {
			result["status"] = "unknown"
			return result, errors.New("original code-only retirement Worktrunk changed")
		}
		var finish selectedCodeResult
		_, finishErr := loopruntime.ReadSessionReadbackFile(filepath.Join(task.generation.Directory, "code-only-finish.json"), &finish)
		if finishErr == nil && finish.Intent != intent {
			result["status"] = "unknown"
			return result, errors.New("original code-only retirement finish receipt changed")
		}
		if finishErr == nil && finish.Status == "unknown" {
			result["status"] = "unknown"
			return result, errors.New(finish.Problem)
		}
		if !absent && (os.IsNotExist(finishErr) || finishErr == nil && finish.Status == "ready") {
			result["status"] = "pending"
			return result, nil
		}
		if finishErr != nil || finish.Status != "ready" || saved.Uncreated {
			result["status"] = "unknown"
			return result, errors.Join(errors.New("original code-only retirement did not produce a native terminal receipt"), finishErr)
		}
		return finishSelectedCodeOnly(ctx, library, task, saved, result, next, argv, apply)
	}
	if !os.IsNotExist(intentErr) || absent || task.owner.ContextState != "active" {
		result["status"] = "unknown"
		return result, errors.Join(errors.New("original stopped retirement owner is absent or its effects are unknown"), intentErr)
	}
	plan, checkout, err := prepareSelectedCodeScope(ctx, task, offer)
	if err != nil {
		result["status"] = "unknown"
		return result, err
	}
	result["branch"], result["commit"] = plan.Branch, plan.Commit
	if checkout && tool == nil {
		result["status"] = "needs_worktrunk"
		delete(result, "next")
		return result, nil
	}
	if err := verifySelectedCodeActor(ctx, task.generation); err != nil {
		result["required"] = "original_selected_code_only_retirement"
		delete(result, "next")
		return result, err
	}
	if !apply {
		result["status"] = "eligible"
		result["next"] = next("code_only_host_retirement", append(argv[:len(argv):len(argv)], "--apply"))
		return result, nil
	}
	result["status"] = "unknown"
	raw, err := nativeHostRPC(ctx, task.generation.Directory, hostRequest{Operation: hostCodeOnlyOperation,
		CodeOnly: &offer, InstanceID: instance, ContextID: task.owner.ContextID})
	if err != nil {
		return result, errors.Join(errors.New("original code-only effect offer requires readback"), err)
	}
	var accepted hostResponse
	if err := json.Unmarshal(raw, &accepted); err != nil || accepted.Status != "pending" {
		return result, errors.Join(errors.New("original code-only effect requires readback: "+accepted.Error), err)
	}
	result["status"] = "pending"
	return result, nil
}

func (task selectedCodeTask) checkoutBinding() admission.MachineSessionBinding {
	path := filepath.Join(task.owner.ProjectDir, ".worktrees", task.attempt.WorktreeName)
	physical, err := filepath.EvalSymlinks(path)
	if err == nil {
		path = physical
	}
	return admission.MachineSessionBinding{ContextID: task.owner.ContextID, ProjectDir: task.owner.ProjectDir,
		OrderID: task.orderID, StageIndex: task.stage.StageIndex, RetryCount: len(task.stage.Attempts) - 1,
		AttemptID: task.attempt.AttemptID, SessionID: task.attempt.SessionID, Runtime: task.stage.Runtime, WorktreePath: path}
}

func (task selectedCodeTask) branch() string { return "refs/heads/" + task.attempt.WorktreeName }

func (task selectedCodeTask) branchHead(ctx context.Context) (string, error) {
	raw, err := codeOnlyGit(ctx, task.control.Repository, "rev-parse", "--verify", "--end-of-options", task.branch()+"^{commit}")
	head := strings.TrimSpace(string(raw))
	if err != nil || !codeOnlyCommit.MatchString(head) {
		return "", errors.Join(errors.New("original code-only branch is unavailable"), err)
	}
	return head, nil
}
