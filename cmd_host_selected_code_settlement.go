package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/execution"
	"github.com/poteto/noodle/internal/lockfile"
	"github.com/poteto/noodle/internal/state"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
	"github.com/poteto/noodle/worktree/archive"
)

const hostCodeOnlyOperation = "task_code_only_retirement"

type selectedCodeOffer struct {
	Goal, Request    loopruntime.SessionReadbackFileRef
	Attempt, Session string
	Tool             *archive.FileRef
}

type selectedCodeSettlement struct {
	Schema                         int
	Offer                          selectedCodeOffer
	Host, Instance, Commit, Branch string
	Binding                        admission.MachineSessionBinding
	Stage                          state.StageLifecycleStatus
	Outcome                        state.AttemptStatus
	Uncreated                      bool
}

type selectedCodeResult struct {
	Intent  loopruntime.SessionReadbackFileRef
	Status  string
	Problem string `json:",omitempty"`
}

func (p selectedCodeSettlement) intentPath(dir string) string {
	return filepath.Join(dir, "code-only-intent.json")
}

func prepareSelectedCodeScope(ctx context.Context, task selectedCodeTask, offer selectedCodeOffer) (selectedCodeSettlement, bool, error) {
	var plan selectedCodeSettlement
	head, err := task.branchHead(ctx)
	if err != nil {
		return plan, false, err
	}
	binding := task.checkoutBinding()
	dir, err := admission.DefaultMachineCapacityDirectory()
	if err != nil {
		return plan, false, err
	}
	machineOwner := hostMachineGenerationOwner(task.selected.Root, task.generation.ID)
	leases, err := admission.ReadMachineSessionLeases(dir, machineOwner, task.owner.ContextID, task.owner.ProjectDir)
	if err != nil {
		return plan, false, err
	}
	if len(leases) > 1 || len(leases) == 1 && (leases[0].Binding == nil || *leases[0].Binding != binding) {
		return plan, false, errors.New("original code-only worker lease changed or has undisposed attempts")
	}
	observed, err := admission.ReadMachinePreparations(dir, task.control.Preparation)
	if err != nil {
		return plan, false, err
	}
	preparation := observed[task.control.Preparation]
	if !codeOnlyControlMatches(task.control, binding, preparation, machineOwner, task.selected.Root, task.selected.Goal, task.generation) {
		return plan, false, errors.New("original code-only prepared task does not bind this worktree")
	}
	var dispatch codeOnlyDispatch
	_, err = loopruntime.ReadSessionReadbackFile(filepath.Join(task.owner.ProjectDir, ".noodle", "sessions", task.attempt.SessionID, "openshell-dispatch.json"), &dispatch)
	if err != nil {
		return plan, false, err
	}
	uncreated := dispatch.unstarted(binding, head)
	if !uncreated && !dispatch.matchesSavedCode(binding, head, task.attempt.Status) {
		return plan, false, errors.New("original stopped Worker has not published its exact retained code commit")
	}
	checkout, err := readCodeOnlyCheckout(ctx, binding, task.control, head)
	if err != nil {
		return plan, false, err
	}
	if checkout && offer.Tool != nil {
		if err := preflightCodeOnlyWorktrunk(ctx, *offer.Tool, preparation.Source, task.control.Repository); err != nil {
			return plan, false, err
		}
	}
	plan = selectedCodeSettlement{1, offer, task.selected.Root, task.generation.ID, head, task.branch(), binding, task.stage.Status, task.attempt.Status, uncreated}
	return plan, checkout, nil
}

func (d codeOnlyDispatch) matchesSavedCode(b admission.MachineSessionBinding, head string, status state.AttemptStatus) bool {
	if d.Version != 1 || d.ContextID != b.ContextID || d.OrderID != b.OrderID || d.SessionID != b.SessionID ||
		!validCodeOnlyName(d.AttemptID) || d.Target != filepath.Join(b.ProjectDir, ".worktrees", filepath.Base(b.WorktreePath)) ||
		d.Phase != "settled" || d.Outcome.Status != string(status) || !codeOnlyCommit.MatchString(head) {
		return false
	}
	if status == state.AttemptCompleted {
		return d.CandidateHead == head && d.ProgressHead == ""
	}
	return (status == state.AttemptCancelled || status == state.AttemptFailed) &&
		d.ProgressHead == head && d.CandidateHead == ""
}

func writeSelectedCodeFile(path string, value any) (loopruntime.SessionReadbackFileRef, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return loopruntime.SessionReadbackFileRef{}, err
	}
	return retirementImmutableFile(path, data)
}

// This runs in the original Host actor, serialized against attachment and
// controller rounds. Only the original Loop has in-memory native resource handles.
func (h *noodleHost) startSelectedCodeRetirement(ctx context.Context, req hostRequest) error {
	if req.CodeOnly == nil || req.InstanceID != h.instanceID || h.rolling == nil || h.rolling.retiring ||
		h.shutdown != nil || h.sourceService != nil || h.codeOnlyResult != nil || h.blocked || len(h.contexts) != 1 {
		return errors.New("original isolated Host is not available for code-only retirement")
	}
	offer := *req.CodeOnly
	library := filepath.Dir(filepath.Dir(h.controlRoot()))
	task, err := readSelectedCodeTask(library, offer.Goal.Path, h.instanceID, offer.Request.Path)
	if err != nil {
		return err
	}
	if task.request != offer.Request || task.selected.Goal != offer.Goal || task.selected.Root != h.controlRoot() ||
		task.owner.ContextID != req.ContextID || task.attempt.AttemptID != offer.Attempt || task.attempt.SessionID != offer.Session ||
		(task.phase != "parked_review" && task.phase != "stopped_progress") {
		return errors.New("original stopped retirement request or attempt changed")
	}
	for id, generation := range task.pool.Generations {
		if id == h.instanceID {
			continue
		}
		if absent, err := generation.Process.GroupAbsent(); err != nil || !absent {
			return errors.Join(errors.New("another original Host generation remains active or unknown"), err)
		}
	}
	c := h.contexts[task.owner.ContextID]
	if c == nil || c.done == nil || c.failed || c.finalizing || !c.openShell || c.receipt.RequestID != task.owner.RequestID {
		return errors.New("original code-only runtime owner changed")
	}
	owner, ok := c.runtime.(interface {
		RetireCodeOnly(context.Context, loop.CodeOnlyRetirement) error
	})
	if !ok {
		return errors.New("original Host cannot apply selected code-only retirement")
	}
	plan, checkout, err := prepareSelectedCodeScope(ctx, task, offer)
	if err != nil {
		return err
	}
	if checkout && offer.Tool == nil {
		return errors.New("original code-only checkout requires the pinned Worktrunk")
	}
	if _, err = os.Lstat(plan.intentPath(h.dir)); !os.IsNotExist(err) {
		return errors.New("original code-only effect is pending readback")
	}
	results := make(chan error, 1)
	h.codeOnlyResult = results
	generationDir := h.dir
	go func() {
		work, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		// The Host actor consumes this result and alone begins normal shutdown.
		// Even when the initiating CLI loses its reply this goroutine runs once.
		results <- executeSelectedCodeRetirement(work, generationDir, plan, task.control.Repository, owner.RetireCodeOnly,
			func(reclaimCtx context.Context, intent loopruntime.SessionReadbackFileRef) (map[string]admission.MachineSettlementFile, error) {
				return reclaimSelectedCodeCheckout(reclaimCtx, task, plan, intent)
			})
	}()
	return nil
}

func executeSelectedCodeRetirement(ctx context.Context, dir string, plan selectedCodeSettlement, repository string,
	retire func(context.Context, loop.CodeOnlyRetirement) error,
	reclaim func(context.Context, loopruntime.SessionReadbackFileRef) (map[string]admission.MachineSettlementFile, error)) error {
	var intent loopruntime.SessionReadbackFileRef
	err := retire(ctx, loop.CodeOnlyRetirement{
		Binding: plan.Binding, Repository: repository, Commit: plan.Commit, Stage: plan.Stage,
		Outcome: plan.Outcome, Uncreated: plan.Uncreated, Reclaim: func(reclaimCtx context.Context) (map[string]admission.MachineSettlementFile, error) {
			if err := reclaimCtx.Err(); err != nil {
				return nil, err
			}
			// The original Loop has passed quiescence and readback checks.
			// Persist the intent before the first reclamation effect.
			ref, err := writeSelectedCodeFile(plan.intentPath(dir), plan)
			if err != nil {
				return nil, err
			}
			intent = ref
			return reclaim(reclaimCtx, intent)
		},
	})
	if intent.Path == "" {
		if err == nil {
			return errors.New("original code-only intent was not recorded")
		}
		return err
	}
	result := selectedCodeResult{Intent: intent, Status: "ready"}
	if err != nil {
		result.Status, result.Problem = "unknown", err.Error()
	}
	_, writeErr := writeSelectedCodeFile(filepath.Join(dir, "code-only-finish.json"), result)
	return errors.Join(err, writeErr)
}

func reclaimSelectedCodeCheckout(ctx context.Context, task selectedCodeTask, plan selectedCodeSettlement,
	intent loopruntime.SessionReadbackFileRef) (map[string]admission.MachineSettlementFile, error) {
	verify := func() (bool, error) {
		if err := loopruntime.VerifySessionReadbackFiles(map[string]loopruntime.SessionReadbackFileRef{"intent": intent, "request": plan.Offer.Request}); err != nil {
			return false, err
		}
		if head, err := task.branchHead(ctx); err != nil || head != plan.Commit {
			return false, errors.Join(errors.New("original exact code branch changed"), err)
		}
		return readCodeOnlyCheckout(ctx, plan.Binding, task.control, plan.Commit)
	}
	present, err := verify()
	if err != nil {
		return nil, err
	}
	if plan.Uncreated {
		// The existing offline path handles unused checkout, resident and
		// worker accounting together after this exact actor exits.
		return nil, nil
	}
	if present {
		if plan.Offer.Tool == nil {
			return nil, errors.New("original checkout requires its pinned Worktrunk")
		}
		if err := loopruntime.VerifySessionReadbackFiles(map[string]loopruntime.SessionReadbackFileRef{"worktrunk": loopruntime.SessionReadbackFileRef(*plan.Offer.Tool)}); err != nil {
			return nil, err
		}
		e, err := execution.New(task.control.Repository, retirementGitEnvironment())
		if err != nil {
			return nil, err
		}
		app, err := worktree.NewAppWithExecution(e)
		if err != nil || app.Root != task.control.Repository {
			return nil, errors.Join(errors.New("original code-only checkout repository changed"), err)
		}
		guard, err := app.AcquireCheckoutUse(ctx, plan.Binding.WorktreePath)
		if err != nil {
			return nil, err
		}
		defer guard.Close()
		if current, err := verify(); err != nil || !current {
			return nil, errors.Join(errors.New("original code-only checkout changed"), err)
		}
		removeErr := worktree.RemoveWithWorktrunk(ctx, plan.Offer.Tool.Path, task.control.Repository, plan.Binding.WorktreePath, os.Environ())
		if current, err := verify(); err != nil || current {
			return nil, errors.Join(errors.New("original code-only checkout removal is unresolved"), err, removeErr)
		}
	}
	checkout, err := writeSelectedCodeFile(filepath.Join(task.generation.Directory, "code-only-checkout.json"), struct {
		Intent         loopruntime.SessionReadbackFileRef
		Branch, Commit string
	}{intent, plan.Branch, plan.Commit})
	if err != nil {
		return nil, err
	}
	return map[string]admission.MachineSettlementFile{"code_only_task": admission.MachineSettlementFile(intent),
		"code_only_checkout": admission.MachineSettlementFile(checkout)}, nil
}

func verifySelectedCodeActor(ctx context.Context, generation hostGeneration) error {
	ref, err := hostReadbackBinaryRef(generation.Binary)
	if err != nil || ref.SHA256 != generation.SHA {
		return errors.Join(errors.New("original runtime executable differs"), err)
	}
	caps, err := exec.CommandContext(ctx, ref.Path, "host", "capabilities").Output()
	if err != nil {
		return err
	}
	var observed map[string]json.RawMessage
	if err := json.Unmarshal(caps, &observed); err != nil {
		return err
	}
	if string(observed["selected_code_only_retirement"]) != "1" {
		return errors.New("original generation lacks selected code-only runtime settlement")
	}
	return nil
}

func finishSelectedCodeOnly(ctx context.Context, library string, task selectedCodeTask, plan selectedCodeSettlement,
	result map[string]any, next func(string, []string) map[string]any, argv []string, apply bool) (map[string]any, error) {
	result["status"] = "unknown"
	verify := func(current selectedCodeTask) error {
		g := current.generation
		if current.request != task.request || current.owner.ContextID != task.owner.ContextID ||
			current.owner.ContextState != "detached" || current.owner.TerminalCause != loop.TerminalCodeOnlyRetired ||
			g.Process != task.generation.Process || current.phase != task.phase {
			return errors.New("original stopped task ownership changed before final retirement")
		}
		for _, generation := range current.pool.Generations {
			if absent, err := generation.Process.GroupAbsent(); err != nil || !absent {
				return errors.Join(errors.New("original Host group has not exited normally"), err)
			}
		}
		if _, err := readResidentExitWitness(plan.Host, g); err != nil {
			return err
		}
		dir, err := admission.DefaultMachineCapacityDirectory()
		if err != nil {
			return err
		}
		leases, err := admission.ReadMachineSessionLeases(dir, hostMachineGenerationOwner(plan.Host, plan.Instance),
			plan.Binding.ContextID, plan.Binding.ProjectDir)
		if err != nil || len(leases) != 0 {
			return errors.Join(errors.New("original code-only worker capacity is unresolved"), err)
		}
		if head, err := current.branchHead(ctx); err != nil || head != plan.Commit || current.branch() != plan.Branch {
			return errors.Join(errors.New("original code-only branch moved after commit"), err)
		}
		if present, err := readCodeOnlyCheckout(ctx, plan.Binding, current.control, plan.Commit); err != nil || present {
			return errors.Join(errors.New("original code-only checkout is not conclusively absent"), err)
		}
		return loopruntime.VerifyRetiredGoalVMStorage(plan.Host, current.selected.Profile, current.selected.Template)
	}
	if err := verify(task); err != nil {
		return result, err
	}
	dir, err := admission.DefaultMachineCapacityDirectory()
	if err != nil {
		return result, err
	}
	if task.generation.Preparation == nil {
		return result, errors.New("original resident preparation unavailable")
	}
	preparation := *task.generation.Preparation
	observed, err := admission.ReadMachinePreparations(dir, preparation)
	if err != nil {
		return result, err
	}
	present, err := reclaimCompletedHostRuntime(plan.Host, plan.Instance, false)
	if err != nil {
		return result, err
	}
	reportRetired := func() (map[string]any, error) {
		result["status"], result["runtime_disk_bytes"] = "code_only_runtime_retired", 0
		result["resident_lease_returned"], result["worker_lease_returned"] = true, true
		result["code_only_checkout_present"] = false
		delete(result, "next")
		return result, nil
	}
	if !present && observed[preparation].Closed && task.selected.Phase == "retired" && task.pool.Active == "" {
		return reportRetired()
	}
	if !apply {
		result["status"] = "eligible"
		result["next"] = next("code_only_host_finalize_retirement", append(argv[:len(argv):len(argv)], "--apply"))
		return result, nil
	}
	selectionPath := goalSelectionPath(library, task.selected.Goal)
	launch, err := lockfile.TryLock(filepath.Join(plan.Host, "launch.lock"))
	if err != nil {
		return result, err
	}
	defer launch.Close()
	current, err := readSelectedCodeTask(library, task.selected.Goal.Path, plan.Instance, plan.Offer.Request.Path)
	if err != nil {
		return result, err
	}
	if err := verify(current); err != nil {
		return result, err
	}
	if err := returnHostResidentResources(plan.Host, current.generation); err != nil {
		return result, err
	}
	if present, err = reclaimCompletedHostRuntime(plan.Host, plan.Instance, true); err != nil || present {
		return result, errors.Join(errors.New("original stopped Host runtime remains"), err)
	}
	if err = publishCodeOnlyGoalRetirement(selectionPath, current.selected); err != nil {
		return result, err
	}
	if err = updateHostPool(plan.Host, func(pool *hostPool) error {
		generation := pool.Generations[plan.Instance]
		if pool.Active != plan.Instance && pool.Active != "" || generation.Process != current.generation.Process {
			return errors.New("original Host routing changed during code-only retirement")
		}
		generation.State = "exited"
		pool.Active, pool.Generations[plan.Instance] = "", generation
		return nil
	}); err != nil {
		return result, err
	}
	result["effects"] = []string{"code_only_runtime_retirement"}
	return reportRetired()
}
