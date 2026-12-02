package loop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"testing/synctest"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/state"
	loopruntime "github.com/poteto/noodle/runtime"
)

type codeOnlyFixtureRuntime struct {
	*readbackRuntime
	head    string
	retired bool
	session string
}

func (r *codeOnlyFixtureRuntime) ReadCleanupSession(_ context.Context, b loopruntime.CompletedSessionBinding, _ string, expected loopruntime.SessionStatus) (loopruntime.CleanupSessionReadback, error) {
	result, err := r.read(b)
	if r.retired {
		done, retireErr := r.RetireCleanupSession(context.Background(), b, "", expected)
		if retireErr != nil {
			return loopruntime.CleanupSessionReadback{}, retireErr
		}
		result.NativePhase, result.Retirement = "Retired", &done
		result.Sources["native_custody"] = result.Sources["dispatch"]
	}
	return loopruntime.CleanupSessionReadback{OutcomeStatus: expected, PublishedHead: r.head, Execution: result}, err
}

func (r *codeOnlyFixtureRuntime) RetireCleanupSession(_ context.Context, b loopruntime.CompletedSessionBinding, _ string, expected loopruntime.SessionStatus) (loopruntime.CleanupSessionRetirement, error) {
	r.retired = true
	r.session = b.SessionID
	return loopruntime.CleanupSessionRetirement{OutcomeStatus: expected, SessionID: b.SessionID, NativeAttemptID: "native-attempt",
		SandboxID: "original-sandbox", State: loopruntime.CleanupSessionRetired, NativeDeletionOutcome: "observed_absent"}, nil
}

func TestSelectedCodeRetirementKeepsParkedReviewAndRejectsStaleAttempt(t *testing.T) {
	l, cook, _, runtime := openShellLocalTaskFixture(t, "codex")
	l.deps.CleanupCompleted, l.deps.AdmissionContext, l.deps.Admission = true, "original-context", admission.NewBudget(1)
	canonicalBefore := l.canonical.Orders[cook.orderID]
	reviewBefore := l.canonical.PendingReviews[cook.orderID]
	attempt := canonicalBefore.Stages[0].Attempts[0]
	head, err := recoveryGit(cook.worktreePath, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	owner := &codeOnlyFixtureRuntime{readbackRuntime: runtime, head: head}
	l.deps.Runtimes["openshell"] = owner
	intentPath := filepath.Join(t.TempDir(), "code-only-intent.json")
	checkouts := 0
	scope := CodeOnlyRetirement{Binding: admission.MachineSessionBinding{ContextID: l.deps.AdmissionContext,
		ProjectDir: l.projectDir, OrderID: cook.orderID, AttemptID: "stale", SessionID: attempt.SessionID, WorktreePath: cook.worktreePath},
		Repository: l.projectDir, Commit: head, Stage: state.StageReview, Outcome: state.AttemptCompleted,
		Reclaim: func(context.Context) (map[string]admission.MachineSettlementFile, error) {
			if err := os.WriteFile(intentPath, []byte(head), 0600); err != nil {
				return nil, err
			}
			checkouts++
			return nil, nil
		},
	}
	if err := l.retireCodeOnly(t.Context(), scope); err == nil || checkouts != 0 || owner.retired {
		t.Fatalf("stale code-only attempt reached checkout/native VM: %v", err)
	}
	scope.Binding.AttemptID = attempt.AttemptID
	l.watcherCount.Add(1)
	busy := l.retireCodeOnly(t.Context(), scope)
	l.watcherCount.Add(-1)
	if _, err := os.Lstat(intentPath); !errors.Is(busy, ErrReleaseBusy) || !os.IsNotExist(err) || checkouts != 0 || owner.retired {
		t.Fatalf("busy code-only request recorded an intent or started reclamation: %v (intent: %v)", busy, err)
	}
	if err := l.retireCodeOnly(t.Context(), scope); err != nil {
		t.Fatal(err)
	}
	if recorded, err := os.ReadFile(intentPath); err != nil || string(recorded) != head {
		t.Fatalf("quiescent retry did not record the exact commit before reclamation: %v", err)
	}
	if checkouts != 1 || owner.session != attempt.SessionID ||
		!reflect.DeepEqual(l.canonical.Orders[cook.orderID], canonicalBefore) ||
		!reflect.DeepEqual(l.canonical.PendingReviews[cook.orderID], reviewBefore) {
		t.Fatal("code-only retirement changed the original pending review or skipped its original resource owner")
	}
}

func TestSelectedCodeRetirementKeepsFenceAfterLoopAcceptsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		l := &Loop{releaseRequests: make(chan releaseRequest), runDone: make(chan struct{})}
		result := make(chan error, 1)
		go func() { result <- l.RetireCodeOnly(ctx, CodeOnlyRetirement{}) }()
		request := <-l.releaseRequests
		cancel()
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("retirement released the Host fence before the Loop replied: %v", err)
		default:
		}
		request.reply <- ErrReleaseBusy
		if err := <-result; !errors.Is(err, ErrReleaseBusy) {
			t.Fatalf("retirement lost the original Loop reply: %v", err)
		}
	})
}
