package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/execution"
	"github.com/poteto/noodle/internal/ingest"
	"github.com/poteto/noodle/internal/stringx"
	"github.com/poteto/noodle/internal/workspaceartifacts"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
)

// ensureSkillFresh verifies the skill is resolvable via the registry.
// If not found, it rebuilds the registry once and retries.
// Returns true if the skill exists after potential rebuild.
func (l *Loop) ensureSkillFresh(skillName string) bool {
	if _, ok := l.registry.ByKey(skillName); ok {
		return true
	}
	l.rebuildRegistry()
	_, ok := l.registry.ByKey(skillName)
	return ok
}

type spawnOptions struct {
	attempt     int
	resume      string
	displayName string // preserved across retries; empty = compute from session ID
}

func (l *Loop) atMaxConcurrency() bool {
	maxCooks := l.config.Concurrency.MaxConcurrency
	if maxCooks <= 0 {
		maxCooks = 1
	}
	return len(l.cooks.activeCooksByOrder)+len(l.cooks.adoptedTargets) >= maxCooks
}

func (l *Loop) spawnCook(ctx context.Context, cand dispatchCandidate, order Order, opts spawnOptions) error {
	runtimeName := nonEmpty(cand.Stage.Runtime, "process")
	admissionOrder := cand.OrderID
	attempt := &admission.MachineAttempt{StageIndex: cand.StageIndex, RetryCount: opts.attempt}
	if isScheduleStage(cand.Stage) {
		runtimeName = l.config.Runtime.Default
		admissionOrder = ""
		attempt = nil
	}
	if err := l.requireAdmittedOrder(cand.OrderID); err != nil {
		return err
	}
	return l.withWorkerAdmission(ctx, runtimeName, admissionOrder, attempt, func(ctx context.Context) error { return l.spawnCookAdmitted(ctx, cand, order, opts) })
}

func (l *Loop) spawnCookAdmitted(ctx context.Context, cand dispatchCandidate, order Order, opts spawnOptions) error {
	if isScheduleStage(cand.Stage) {
		return l.spawnSchedule(ctx, order, opts.attempt, opts.resume)
	}

	stage := cand.Stage
	instructions, reasoning, err := l.remoteTaskInputs(cand)
	if err != nil {
		return err
	}
	var taskScope *workspaceartifacts.LocalTaskScope
	if instructions != nil {
		app, ok := l.deps.Worktree.(*worktree.App)
		if !ok || app.IntegrationBranch == "" {
			return fmt.Errorf("local task integration owner is unbound")
		}
		var prompt struct {
			WritePaths     []string         `json:"write_paths"`
			Role           *taskRoleFile    `json:"task_role"`
			PriorCandidate localTaskFileRef `json:"prior_candidate"`
		}
		if err := json.Unmarshal([]byte(stage.Prompt), &prompt); err != nil {
			return fmt.Errorf("local task candidate scope: %w", err)
		}
		taskScope = &workspaceartifacts.LocalTaskScope{IntegrationBranch: app.IntegrationBranch, WritePaths: prompt.WritePaths}
		if prompt.Role != nil {
			prior, err := readLocalTaskCandidate(prompt.PriorCandidate)
			if err != nil {
				return fmt.Errorf("local task role prior candidate: %w", err)
			}
			if prior.OrderID != cand.OrderID || prior.Worktree != l.worktreePath(cookBaseName(cand.OrderID, cand.StageIndex, stage.TaskKey)) || len(prior.WritePaths) == 0 {
				return fmt.Errorf("local task role prior candidate custody differs")
			}
			taskScope.WritePaths, taskScope.RoleWritePaths, taskScope.PriorCandidateHead = prior.WritePaths, prompt.WritePaths, prior.Head
		}
	}
	interruption, err := l.interruptionForDispatch(cand, opts.attempt)
	if err != nil {
		return err
	}

	// Belt-and-suspenders: give the registry one last chance to pick up
	// the skill before dispatch, in case fsnotify missed an event.
	if skillName := strings.TrimSpace(stage.Skill); skillName != "" {
		l.ensureSkillFresh(skillName)
	}

	name := cookBaseName(cand.OrderID, cand.StageIndex, stage.TaskKey)
	if taskScope != nil {
		if name == taskScope.IntegrationBranch {
			return fmt.Errorf("local task worker branch collides with the integration branch")
		}
		taskScope.CommitRef = "refs/heads/" + name
	}

	preserveReview, err := l.localTaskRevisionForDispatch(cand, opts.attempt)
	if err != nil {
		return err
	}
	created, err := l.ensureWorktree(name)
	if err != nil {
		return fmt.Errorf("create worktree %s: %w", name, err)
	}

	// Guard: only one cook may use a worktree at a time.
	for _, active := range l.cooks.activeCooksByOrder {
		if active.worktreeName == name {
			return fmt.Errorf("worktree %s already in use by session %s", name, active.session.ID())
		}
	}

	resumePrompt := opts.resume
	if interruption != nil {
		resumePrompt = stringx.JoinNonEmpty("\n\n", resumePrompt, fmt.Sprintf("Continue original order after owner-confirmed interruption of session %s. Retain existing tracked and untracked work. Original evidence: %s. No terminal outcome was observed. Recheck unknown effects before repeating them.", interruption.Custody.SessionID, interruptionPath(l.projectDir, cand.OrderID, interruption.Custody.Subject)))
	}
	worktreePath := l.worktreePath(name)
	if !created {
		if opts.attempt > 0 && interruption == nil && !preserveReview && !l.retainTaskData(cand.OrderID) {
			resetWorktreeState(worktreePath, l.deps.Execution)
		}
		if hint := worktreeResumeContext(worktreePath, name, l.deps.Execution); hint != "" {
			resumePrompt = stringx.JoinNonEmpty("\n\n", hint, resumePrompt)
		}
	}
	roleKey, roleSkill, err := l.taskRole(cand)
	if err != nil {
		return err
	}
	methodStage := stage
	methodStage.Skill = roleSkill
	prompt := buildCookPrompt(cand.OrderID, methodStage, order.Plan, order.Title, order.Rationale, resumePrompt)

	taskType, _ := l.registry.ByKey(stage.TaskKey)
	req := loopruntime.DispatchRequest{
		InstructionBundle: instructions,
		LocalTaskScope:    taskScope,
		ReasoningLevel:    reasoning,
		Name:              name,
		Prompt:            prompt,
		Provider:          nonEmpty(stage.Provider, l.config.Routing.Defaults.Provider),
		Model:             nonEmpty(stage.Model, l.config.Routing.Defaults.Model),
		Skill:             roleSkill,
		TaskRole:          roleKey,
		WorktreePath:      worktreePath,
		TaskKey:           taskType.Key,
		Runtime:           nonEmpty(stage.Runtime, "process"),
		DisplayName:       opts.displayName,
		Title:             order.Title,
		RetryCount:        opts.attempt,
		EnvVars: map[string]string{
			"NOODLE_PROJECT_DIR": l.projectDir,
			"NOODLE_ORDER_ID":    cand.OrderID,
			"NOODLE_STAGE_INDEX": strconv.Itoa(cand.StageIndex),
		},
	}
	req.ResumeSessionID, err = l.resumeTaskSessionID(cand, opts.attempt)
	if err != nil {
		return err
	}
	if req.ResumeSessionID != "" {
		req, err = l.degradedTaskDispatch(cand, opts.attempt, req)
		if err != nil {
			if errors.Is(err, errDispatchUnknown) {
				return l.retainUnknownDispatch(ctx, err)
			}
			return err
		}
	}
	attemptID := dispatchAttemptID(cand.OrderID, cand.StageIndex, opts.attempt)
	if interruption != nil {
		if err := offerInterruptionDispatch(l.projectDir, *interruption, attemptID, l.deps.Execution); err != nil {
			return err
		}
	}
	l.emitEvent(ingest.EventDispatchRequested, map[string]any{
		"order_id":    cand.OrderID,
		"stage_index": cand.StageIndex,
		"attempt_id":  attemptID,
	})

	session, fallbackOutcome, err := l.dispatchSession(ctx, req)
	if err != nil {
		if interruption != nil {
			return fmt.Errorf("interruption dispatch outcome unresolved; readback pending: %w", err)
		}
		return l.handleCookDispatchFailure(cand, stage, name, created, attemptID, err)
	}
	if err := l.ensureOrderStageStatus(cand.OrderID, cand.StageIndex, StageStatusActive); err != nil {
		l.logger.Warn("mirror active stage status failed",
			"order", cand.OrderID,
			"stage", cand.StageIndex,
			"error", err)
	}

	displayName := strings.TrimSpace(opts.displayName)
	if displayName == "" {
		displayName = stringx.KitchenName(session.ID())
	}

	dispatchedRuntime := stringx.Normalize(req.Runtime)
	if fallbackOutcome.Class == AgentStartFailureClassFallback {
		dispatchedRuntime = stringx.Normalize(fallbackOutcome.SelectedRuntime)
	}
	if dispatchedRuntime == "" {
		dispatchedRuntime = "process"
	}

	cook := &cookHandle{
		cookIdentity: cookIdentity{
			orderID:    cand.OrderID,
			stageIndex: cand.StageIndex,
			stage:      stage,
			plan:       order.Plan,
		},
		orderStatus:       order.Status,
		session:           session,
		worktreeName:      name,
		worktreePath:      req.WorktreePath,
		attempt:           opts.attempt,
		generation:        l.nextDispatchGeneration(),
		displayName:       displayName,
		dispatchedRuntime: dispatchedRuntime,
	}
	l.trackCookStarted(cook)
	l.cooks.activeCooksByOrder[cand.OrderID] = cook
	l.startSessionWatcher(ctx, cook, false)

	// Emit V2 canonical state events for dispatch.
	completed := map[string]any{
		"order_id":      cand.OrderID,
		"stage_index":   cand.StageIndex,
		"attempt_id":    attemptID,
		"session_id":    session.ID(),
		"worktree_name": name,
	}
	if interruption != nil {
		if err := l.emitEventChecked(ingest.EventDispatchCompleted, completed); err != nil {
			return err
		}
		if err := recordInterruptionDispatch(l.projectDir, *interruption, attemptID, session.ID()); err != nil {
			return err
		}
	} else {
		l.emitEvent(ingest.EventDispatchCompleted, completed)
	}

	l.logger.Info("cook dispatched", "order", cand.OrderID, "stage", cand.StageIndex, "session", session.ID(), "worktree", name, "attempt", opts.attempt)
	return nil
}

func (l *Loop) dispatchSession(ctx context.Context, req loopruntime.DispatchRequest) (loopruntime.SessionHandle, RuntimeFallbackOutcome, error) {
	if l.deps.Admission != nil && ctx.Value(admissionKey{}) == nil {
		return nil, RuntimeFallbackOutcome{}, fmt.Errorf("worker dispatch lacks original resource admission")
	}
	req.RequireGroupExit = l.deps.Admission != nil
	runtimeName := stringx.Normalize(req.Runtime)
	if runtimeName == "" {
		runtimeName = stringx.Normalize(l.config.Runtime.Default)
	}
	if runtimeName == "" {
		runtimeName = "process"
	}
	if runtimeName == "codex-app-server" {
		req.RequireGroupExit = false // The shared daemon is not a worker-owned OS group.
	}

	if err := l.requireAdmittedOrder(req.EnvVars["NOODLE_ORDER_ID"]); err != nil {
		return nil, RuntimeFallbackOutcome{}, err
	}
	if err := l.requireProcessOrder(runtimeName, req.EnvVars["NOODLE_ORDER_ID"]); err != nil {
		return nil, RuntimeFallbackOutcome{}, err
	}
	runtime := l.deps.Runtimes[runtimeName]
	if runtime == nil {
		notConfigured := newRuntimeNotConfiguredError(runtimeName)
		return nil, RuntimeFallbackOutcome{}, classifyAgentStartFailure(runtimeName, notConfigured)
	}

	req.Runtime = runtimeName
	session, err := runtime.Dispatch(ctx, req)
	if err == nil {
		session = l.retainDispatched(ctx, session, req)
		return session, RuntimeFallbackOutcome{}, nil
	}
	if runtimeName == "openshell" || runtimeName == "codex-app-server" {
		// OpenShell returns a handle before any native mutation. An error here
		// certifies local preflight refusal; neither fallback nor custody is needed.
		return nil, RuntimeFallbackOutcome{}, classifyAgentStartFailure(runtimeName, err)
	}
	if runtimeName != "process" {
		if l.deps.Admission != nil {
			return nil, RuntimeFallbackOutcome{}, l.retainUnknownDispatch(ctx, err)
		}
		if fallback := l.deps.Runtimes["process"]; fallback != nil {
			if err := l.requireProcessOrder("process", req.EnvVars["NOODLE_ORDER_ID"]); err != nil {
				return nil, RuntimeFallbackOutcome{}, err
			}
			if err := l.requireAdmittedOrder(req.EnvVars["NOODLE_ORDER_ID"]); err != nil {
				return nil, RuntimeFallbackOutcome{}, err
			}
			l.logger.Warn("runtime dispatch failed, falling back to process", "runtime", runtimeName, "error", err)
			req.Runtime = "process"
			req.DispatchWarning = fmt.Sprintf("%s dispatch failed: %v", runtimeName, err)
			outcome := newRuntimeFallbackOutcome(
				runtimeName,
				"process",
				"runtime fallback used process dispatcher",
				err,
			)
			fallbackSession, fallbackErr := fallback.Dispatch(ctx, req)
			if fallbackErr != nil {
				return nil, outcome, classifyAgentStartFailure("process", fallbackErr)
			}
			fallbackSession = l.retainDispatched(ctx, fallbackSession, req)
			return fallbackSession, outcome, nil
		}
	}
	return nil, RuntimeFallbackOutcome{}, classifyAgentStartFailure(runtimeName, err)
}

func (l *Loop) handleCookDispatchFailure(cand dispatchCandidate, stage Stage, worktreeName string, created bool, attemptID string, err error) error {
	if errors.Is(err, errDispatchUnknown) {
		return err
	}
	if created && !l.retainTaskData(cand.OrderID) {
		_ = l.deps.Worktree.Cleanup(worktreeName, worktree.CleanupOpts{Force: true})
	}
	envelope, ok := asDispatchFailureEnvelope(err)
	if !ok {
		envelope = classifyAgentStartFailure(stage.Runtime, err)
	}

	reason := "dispatch failed: " + envelope.Error()
	if err := l.mutateOrdersState(func(orders *OrdersFile) (bool, error) {
		updated, err := failStage(*orders, cand.OrderID, reason)
		if err != nil {
			return false, err
		}
		*orders = updated
		return true, nil
	}); err != nil {
		return err
	}
	cook := &cookHandle{
		cookIdentity: cookIdentity{
			orderID:    cand.OrderID,
			stageIndex: cand.StageIndex,
			stage:      stage,
		},
	}
	l.recordStageFailure(cook, reason, OrderFailureClassStageTerminal, nil)
	l.emitEvent(ingest.EventStageFailed, map[string]any{
		"order_id":      cand.OrderID,
		"stage_index":   cand.StageIndex,
		"attempt_id":    attemptID,
		"worktree_name": worktreeName,
		"error":         reason,
	})
	l.forwardToScheduler(cook, "dispatch_failed", reason, nil)
	l.classifyOrderHard(
		"cycle.dispatch_terminal",
		OrderFailureClassStageTerminal,
		cand.OrderID,
		cand.StageIndex,
		reason,
		err,
	)
	l.logger.Warn("cook dispatch failed; order marked failed",
		"order", cand.OrderID, "stage", cand.StageIndex, "error", err, "class", envelope.Class)
	return nil
}

func (l *Loop) worktreePath(name string) string {
	return filepath.Join(l.projectDir, ".worktrees", name)
}

// resetWorktreeState discards uncommitted changes in a worktree so the next
// agent starts from a clean working tree. Committed progress on the worktree
// branch is preserved. Errors are logged but not fatal — a dirty worktree is
// better than failing to dispatch.
func resetWorktreeState(worktreePath string, execCtx ...*execution.Context) {
	// Reset tracked files to HEAD.
	checkout := boundGitCommand(firstExecution(execCtx), worktreePath, "-C", worktreePath, "checkout", ".")
	checkout.Stdout, checkout.Stderr = nil, nil
	_ = checkout.Run()

	// Remove untracked files and directories.
	clean := boundGitCommand(firstExecution(execCtx), worktreePath, "-C", worktreePath, "clean", "-fd")
	clean.Stdout, clean.Stderr = nil, nil
	_ = clean.Run()
}

func (l *Loop) ensureWorktree(name string) (bool, error) {
	path := l.worktreePath(name)
	ensureCustody := func() error {
		if owner, ok := l.deps.Worktree.(*worktree.App); ok {
			return owner.EnsureCustody(name)
		}
		return nil
	}
	info, err := os.Stat(path)
	if err == nil {
		if !info.IsDir() {
			return false, fmt.Errorf("worktree path %s is not a directory", path)
		}
		return false, ensureCustody()
	}
	if !os.IsNotExist(err) {
		return false, fmt.Errorf("stat worktree path %s: %w", path, err)
	}

	if err := l.deps.Worktree.Create(name); err != nil {
		if isWorktreeAlreadyExistsError(err) {
			return false, ensureCustody()
		}
		return false, err
	}
	return true, nil
}

func dispatchAttemptID(orderID string, stageIndex, attempt int) string {
	return fmt.Sprintf("%s-%d-attempt-%d", strings.TrimSpace(orderID), stageIndex, attempt)
}
