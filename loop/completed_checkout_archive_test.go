package loop

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/poteto/noodle/internal/admission"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
	"github.com/poteto/noodle/worktree/archive"
)

func TestArchivedCompletedCheckoutConsumesOriginalSignedRemoval(t *testing.T) {
	l, cook, cmd, _ := openShellLocalTaskFixture(t, "pi")
	localTaskRealWorktree(t, l)
	completedCheckoutLoopPolicy(t, l, cook)
	l.deps.AdmissionContext = "original-context"
	cmd.Action = "retain-local-task"
	if err := l.dispatchControlCommand(cmd); err != nil {
		t.Fatal(err)
	}
	_, ack, _ := l.controlPaths()
	if err := appendAcks(ack, []ControlAck{{ID: cmd.ID, Action: cmd.Action, Status: "ok"}}); err != nil {
		t.Fatal(err)
	}
	order := l.canonical.Orders[cook.orderID]
	stage := order.Stages[0]
	attempt := stage.Attempts[0]
	expected, candidate, err := l.completedCheckoutCandidate(order, stage, attempt)
	if err != nil {
		t.Fatal(err)
	}
	dispatch := filepath.Join(l.runtimeDir, "sessions", attempt.SessionID, "openshell-dispatch.json")
	recoveryWriteJSON(t, dispatch, map[string]any{
		"Version": 1, "ContextID": l.deps.AdmissionContext, "OrderID": order.OrderID,
		"SessionID": attempt.SessionID, "Target": worktree.WorktreePath(l.deps.Execution.Root(), cook.worktreeName),
		"AttemptID": "native-attempt", "Phase": "settled",
		"Outcome": loopruntime.SessionOutcome{Status: loopruntime.StatusCompleted}, "CandidateHead": expected.Head,
		"Worker": loopruntime.OpenShellWorkerRecord{Identity: loopruntime.OpenShellIdentity{
			OrderID: order.OrderID, SessionID: attempt.SessionID, AttemptID: "native-attempt",
			Sandbox: loopruntime.OpenShellSandboxRef{SandboxID: "native-sandbox"},
		}},
	})
	policy := *l.deps.CheckoutArchivePolicy
	if _, err = ReadArchivedCompletedCheckout(l.deps.Execution, l.runtimeDir, l.deps.AdmissionContext, l.config, policy); err == nil ||
		!strings.Contains(err.Error(), "checkout has not been removed") {
		t.Fatalf("unreclaimed original checkout was not held: %v", err)
	}
	operation := l.completedCheckoutOperation(order.OrderID, attempt.AttemptID, candidate)
	app := l.deps.Worktree.(*worktree.App)
	if err = app.CompletedCheckout(context.Background(), cook.worktreeName, operation, expected, policy, true); err != nil {
		t.Fatal(err)
	}
	plan, err := ReadArchivedCompletedCheckout(l.deps.Execution, l.runtimeDir, l.deps.AdmissionContext, l.config, policy)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Expected != expected || plan.Operation != operation || len(plan.Attempts) != 1 ||
		plan.Attempts[0].Machine.AttemptID != attempt.AttemptID || plan.Attempts[0].Session.NativeAttemptID != "native-attempt" ||
		plan.Sources["checkout_verification_release"].SHA256 == "" || plan.Sources["dispatch/"+attempt.SessionID].SHA256 == "" {
		t.Fatalf("original checkout or session evidence did not survive readback: %+v", plan)
	}
}

func TestArchivedCompletedCheckoutRejectsCrossedRetirement(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, ".worktrees", "task")
	accepted := worktree.CheckoutCandidate{Head: strings.Repeat("a", 40), Branch: "refs/heads/task"}
	plan := ArchivedCompletedCheckout{Expected: accepted, Operation: "completed-checkout/test",
		Sources: map[string]loopruntime.SessionReadbackFileRef{},
		Archive: archive.CheckoutReclamationEvidence{Identity: archive.CheckoutIdentity{Path: path, Head: accepted.Head, Ref: accepted.Branch}}}
	for _, row := range []struct {
		session, canonical, native, sandbox, head string
	}{
		{"rejected", "attempt/0", "native/rejected", "sandbox/older", strings.Repeat("b", 40)},
		{"accepted", "attempt/1", "native/accepted", "sandbox/newer", accepted.Head},
	} {
		file := filepath.Join(root, row.session+".json")
		recoveryWriteJSON(t, file, row.session)
		ref, err := loopruntime.ReadSessionReadbackFile(file, nil)
		if err != nil {
			t.Fatal(err)
		}
		retry := len(plan.Attempts)
		plan.Attempts = append(plan.Attempts, ArchivedCompletedAttempt{
			Session: loopruntime.ColdCompletedSession{
				Binding:         loopruntime.CompletedSessionBinding{OrderID: "task", SessionID: row.session, WorktreePath: path, RetryCount: retry},
				NativeAttemptID: row.native, SandboxID: row.sandbox, CandidateHead: row.head,
			},
			Machine: admission.MachineSessionBinding{ContextID: "original", ProjectDir: root, OrderID: "task",
				RetryCount: retry, AttemptID: row.canonical, SessionID: row.session, Runtime: "openshell", WorktreePath: path},
			Dispatch: ref,
		})
		plan.Sources["dispatch/"+row.session] = ref
	}
	first, second := plan.Attempts[0], plan.Attempts[1]
	retired := loopruntime.CleanupSessionRetirement{State: loopruntime.CleanupSessionRetired, OutcomeStatus: loopruntime.StatusCompleted,
		SessionID: first.Session.Binding.SessionID, NativeAttemptID: first.Session.NativeAttemptID, SandboxID: first.Session.SandboxID,
		NativeDeletionOutcome: "DELETION_OUTCOME_COMPLETED"}
	other := retired
	other.SessionID, other.NativeAttemptID, other.SandboxID = second.Session.Binding.SessionID, second.Session.NativeAttemptID, second.Session.SandboxID
	crossed := retired
	crossed.SandboxID = second.Session.SandboxID
	for label, result := range map[string]loopruntime.CleanupSessionRetirement{"other attempt": other, "other sandbox": crossed} {
		t.Run(label, func(t *testing.T) {
			if _, err := plan.MachineReclamation(first.Machine, result, loopruntime.SessionReadbackFileRef{}); err == nil ||
				!strings.Contains(err.Error(), "original lease does not match its retired VM") {
				t.Fatalf("crossed retirement must fail before accepting any custody source, got %v", err)
			}
		})
	}
	custodyPath := filepath.Join(root, "custody.json")
	recoveryWriteJSON(t, custodyPath, loopruntime.OpenShellCustodyState{Version: 4})
	custody, err := loopruntime.ReadSessionReadbackFile(custodyPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = plan.MachineReclamation(first.Machine, retired, custody); err == nil ||
		!strings.Contains(err.Error(), "custody") {
		t.Fatalf("the original rejected publication passed pairing but must have its own durable retirement, got %v", err)
	}
}

func TestArchivedCompletedCheckoutRequiresOneSuccessfulDispositionACK(t *testing.T) {
	original := ControlAck{ID: "retained", Action: "retain-local-task", Status: "ok"}
	refused := original
	refused.Status = "error"
	foreign := original
	foreign.ID = "foreign"
	cases := []struct {
		name string
		acks []ControlAck
		ok   bool
	}{
		{"original", []ControlAck{foreign, original}, true},
		{"absent", []ControlAck{foreign}, false},
		{"refused", []ControlAck{refused}, false},
		{"duplicate", []ControlAck{original, original}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "control-acks.ndjson")
			if err := appendAcks(path, tc.acks); err != nil {
				t.Fatal(err)
			}
			if err := checkUniqueArchiveACK(path, original.ID, original.Action); (err == nil) != tc.ok {
				t.Fatalf("unexpected ACK verification: %v", err)
			}
		})
	}
}
