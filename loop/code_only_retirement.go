package loop

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/reducer"
	"github.com/poteto/noodle/internal/state"
	loopruntime "github.com/poteto/noodle/runtime"
)

// CodeOnlyRetirement names a stopped attempt and its already-published branch.
// The caller is the original Host actor. It owns checkout removal and records
// its durable effect before the Loop retires this exact native VM.
type CodeOnlyRetirement struct {
	Binding    admission.MachineSessionBinding
	Repository string
	Commit     string
	Stage      state.StageLifecycleStatus
	Outcome    state.AttemptStatus
	Uncreated  bool
	Reclaim    func(context.Context) (map[string]admission.MachineSettlementFile, error)
}

type codeOnlyRuntime interface {
	cleanupSessionReader
	cleanupSessionRetirer
}

func (l *Loop) RetireCodeOnly(ctx context.Context, scope CodeOnlyRetirement) error {
	request := releaseRequest{ctx: ctx, reply: make(chan error, 1), codeOnly: &scope}
	select {
	case l.releaseRequests <- request:
	case <-l.runDone:
		return ErrReleaseBusy
	case <-ctx.Done():
		return ctx.Err()
	}
	// The original Loop owns the request after the unbuffered handoff. Keep
	// the caller's fence until its callback and the Loop's reply have settled.
	return <-request.reply
}

func (l *Loop) retireCodeOnly(ctx context.Context, scope CodeOnlyRetirement) error {
	if err := l.checkQuiescent(); err != nil {
		return err
	}
	b := scope.Binding
	order := l.canonical.Orders[b.OrderID]
	if !l.deps.CleanupCompleted || l.deps.Admission == nil || l.deps.AdmissionContext != b.ContextID ||
		len(l.config.Runtime.AdmittedOrders) != 1 || l.config.Runtime.AdmittedOrders[0] != b.OrderID ||
		b.ProjectDir != l.projectDir || len(order.Stages) != 1 || b.StageIndex != 0 {
		return errors.New("original local-only retirement owner changed")
	}
	stage := order.Stages[0]
	if len(stage.Attempts) == 0 || b.RetryCount != len(stage.Attempts)-1 || stage.Merge != nil ||
		stage.Status != scope.Stage || !l.isAdmittedLocalTask(order, stage) || stage.Runtime != "openshell" {
		return errors.New("original code-only retirement stage changed")
	}
	attempt := stage.Attempts[b.RetryCount]
	if attempt.AttemptID != b.AttemptID || attempt.SessionID != b.SessionID ||
		attempt.Status != scope.Outcome || attempt.WorktreeName != filepath.Base(b.WorktreePath) {
		return errors.New("original code-only retirement attempt changed")
	}
	if stage.Status == state.StageReview {
		row, ok := l.canonical.PendingReviews[b.OrderID]
		if !ok || row.SessionID != b.SessionID || row.StageIndex != b.StageIndex || row.WorktreeName != attempt.WorktreeName {
			return errors.New("original pending review changed")
		}
	}
	if l.effectLedger == nil {
		return errors.New("original task effect ledger is unavailable")
	}
	if err := validateSavedProgressLedger(reducer.DurableSnapshot{State: l.canonical, EffectLedger: l.effectLedger.All()}, b.OrderID); err != nil {
		return err
	}
	if scope.Uncreated {
		// Only the original offline settlement may return an uncreated
		// allocation. Here we just finish the original quiescent resident.
		if scope.Reclaim == nil {
			return errors.New("original uncreated retirement witness missing")
		}
		_, err := scope.Reclaim(ctx)
		return err
	}

	r, ok := l.deps.Runtimes[stage.Runtime].(codeOnlyRuntime)
	if !ok || scope.Reclaim == nil || scope.Commit == "" || !filepath.IsAbs(scope.Repository) {
		return errors.New("original code-only OpenShell retirement owner unavailable")
	}
	original := loopruntime.CompletedSessionBinding{OrderID: b.OrderID, SessionID: b.SessionID,
		WorktreePath: l.worktreePath(attempt.WorktreeName), Provider: stage.Provider, Model: stage.Model,
		StageIndex: b.StageIndex, RetryCount: b.RetryCount}
	expected := loopruntime.SessionStatus(attempt.Status)
	stopped, err := r.ReadCleanupSession(ctx, original, scope.Repository, expected)
	if err != nil || stopped.PublishedHead != scope.Commit {
		return errors.Join(errors.New("original stopped worker and exact code commit are unresolved"), err)
	}
	if err = verifyCleanupRuntimeOutcome(stopped, original, expected); err != nil || stopped.Execution.NativePhase == "Retiring" {
		return errors.Join(errors.New("original stopped VM retirement state requires readback"), err)
	}
	leases, err := l.deps.Admission.MachineSessionLeases(b.ContextID, b.ProjectDir)
	if err != nil {
		return err
	}
	if len(leases) > 1 || len(leases) == 1 && (leases[0].Binding == nil || *leases[0].Binding != b) {
		return errors.New("original code-only worker machine binding changed")
	}
	sources, err := scope.Reclaim(ctx)
	if err != nil {
		return err
	}
	retired, err := r.RetireCleanupSession(ctx, original, scope.Repository, expected)
	if err != nil || retired.State != loopruntime.CleanupSessionRetired || retired.OutcomeStatus != expected {
		return errors.Join(errors.New("original VM retirement and disk absence are unresolved"), err)
	}
	fresh, err := r.ReadCleanupSession(ctx, original, scope.Repository, expected)
	if err != nil || fresh.PublishedHead != scope.Commit ||
		fresh.Execution.Retirement == nil || *fresh.Execution.Retirement != retired {
		return errors.Join(errors.New("original retired VM and exact code commit readback differ"), err)
	}
	if err := verifyCleanupRuntimeOutcome(fresh, original, expected); err != nil {
		return err
	}
	if len(leases) == 0 {
		return nil
	}
	custody := fresh.Execution.Sources["native_custody"]
	sources["native_custody"] = admission.MachineSettlementFile(custody)
	if err = l.deps.Admission.SettleMachineSession(leases[0], admission.MachineReclamation{Binding: b,
		CheckoutOperation: admission.CodeOnlyCheckout, Sources: sources, RuntimeState: retired.State,
		NativeAttemptID: retired.NativeAttemptID, SandboxID: retired.SandboxID, NativeDeletionOutcome: retired.NativeDeletionOutcome}); err != nil {
		return err
	}
	held, err := l.deps.Admission.MachineSessionLeases(b.ContextID, b.ProjectDir)
	if err != nil || len(held) != 0 {
		return errors.Join(fmt.Errorf("original code-only worker capacity is still held"), err)
	}
	return nil
}
