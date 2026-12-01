package loop

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/state"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
	"github.com/poteto/noodle/worktree/archive"
)

func completedCheckoutLoopPolicy(t *testing.T, l *Loop, cook *cookHandle) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("original lossless archive metadata requires macOS")
	}
	admin, err := recoveryGit(cook.worktreePath, "rev-parse", "--absolute-git-dir")
	if err != nil {
		t.Fatal(err)
	}
	// This fixture uses a raw linked checkout. Creator enrollment is exercised
	// through the separate real App.Create controls.
	recoveryWriteJSON(t, filepath.Join(admin, "noodle-incarnation.json"), strings.Repeat("a", 64))
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	codec, err := exec.LookPath("zstd")
	if err != nil {
		t.Fatal(err)
	}
	physical, err := filepath.EvalSymlinks(cook.worktreePath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := archive.Config{Roots: []string{filepath.Dir(physical)}, ArchiveRoot: filepath.Join(base, "archive"), BlobRoot: filepath.Join(base, "cas"), StateDir: filepath.Join(base, "owner"), Codec: codec, MaxItems: 1, ItemTimeoutSeconds: 30}
	for _, path := range []string{cfg.ArchiveRoot, cfg.BlobRoot, cfg.StateDir} {
		if err = os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.WriteFile(filepath.Join(cfg.StateDir, "owner.key"), []byte(strings.Repeat("k", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(base, "policy.json")
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	hash, err := archive.FileHash(path)
	if err != nil {
		t.Fatal(err)
	}
	l.deps.CheckoutArchivePolicy = &archive.FileRef{Path: path, SHA256: hash}
}

func TestCompletedCheckoutOriginalLoopConsumesBothMainDispositions(t *testing.T) {
	for _, action := range []string{"retain-local-task", "merge-local-task"} {
		t.Run(action, func(t *testing.T) {
			l, cook, cmd := localTaskReviewFixture(t)
			localTaskRealWorktree(t, l)
			completedCheckoutLoopPolicy(t, l, cook)
			cmd.Action = action
			if err := l.dispatchControlCommand(cmd); err != nil {
				t.Fatal(err)
			}
			_, ack, _ := l.controlPaths()
			if err := appendAcks(ack, []ControlAck{{ID: cmd.ID, Action: action, Status: "ok"}}); err != nil {
				t.Fatal(err)
			}
			before, err := json.Marshal(l.canonical)
			if err != nil {
				t.Fatal(err)
			}
			if err = l.cleanupCompleted(false); err != nil {
				t.Fatal("original cleanup readiness", err)
			}
			if _, err = l.verifyCompletedCheckoutReclamation(); err == nil {
				t.Fatal("readiness was mistaken for known reclamation")
			}
			if _, err = os.Stat(cook.worktreePath); err != nil {
				t.Fatal("inspect removed accepted checkout", err)
			}
			if err = l.cleanupCompleted(true); err != nil {
				t.Fatal("original cleanup apply", err)
			}
			if _, err = os.Stat(cook.worktreePath); !os.IsNotExist(err) {
				t.Fatal("original cleanup did not remove checkout", err)
			}
			if _, err = recoveryGit(l.projectDir, "rev-parse", "refs/heads/"+cook.worktreeName); err != nil {
				t.Fatal("original cleanup deleted accepted branch", err)
			}
			after, _ := json.Marshal(l.canonical)
			if string(after) != string(before) || l.canonical.Orders[cook.orderID].Status != state.OrderCompleted {
				t.Fatal("cleanup rewrote original task or failed history")
			}
			if err = l.cleanupCompleted(false); err != nil {
				t.Fatal("original cleanup could not read its completed removal", err)
			}
			rows, err := l.verifyCompletedCheckoutReclamation()
			if err != nil {
				t.Fatal("known original checkout reclamation proof failed", err)
			}
			attempt := l.canonical.Orders[cook.orderID].Stages[0].Attempts[0]
			if len(rows) != 1 || rows[0].OrderID != cook.orderID || rows[0].AttemptID != attempt.AttemptID || rows[0].SessionID != attempt.SessionID || rows[0].ControlID != cmd.ID || rows[0].ControlAction != action || rows[0].Archive.VerificationRelease.Path == "" || rows[0].MainACK.Path != ack {
				t.Fatal("reclamation proof lost original identity or sources", rows)
			}
			l.deps.CheckoutArchivePolicy = nil
			if _, err = l.verifyCompletedCheckoutReclamation(); err == nil {
				t.Fatal("legacy release was mistaken for qualified reclamation")
			}
		})
	}
}

func TestLegacyCompletedCheckoutRepairPreservesOriginalSignedOperation(t *testing.T) {
	l, cook, cmd, rt := openShellLocalTaskFixture(t, "codex")
	localTaskRealWorktree(t, l)
	completedCheckoutLoopPolicy(t, l, cook)
	l.deps.AdmissionContext = "original-context-fixture"
	var err error
	cmd.Value, err = filepath.EvalSymlinks(cmd.Value)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Action = "retain-local-task"
	if err := l.dispatchControlCommand(cmd); err != nil {
		t.Fatal(err)
	}
	_, ack, _ := l.controlPaths()
	if err := appendAcks(ack, []ControlAck{{ID: cmd.ID, Action: cmd.Action, Status: "ok"}}); err != nil {
		t.Fatal(err)
	}
	l.canonical.Orders[scheduleOrderID] = state.OrderNode{OrderID: scheduleOrderID, Status: state.OrderActive,
		Stages: []state.StageNode{{StageIndex: 0, TaskKey: "schedule", Skill: "schedule", Status: state.StagePending}}}
	if err := l.persistCanonicalCheckpoint(); err != nil {
		t.Fatal(err)
	}
	plan, err := ReadCompletedCheckoutRepair(l.deps.Execution, l.runtimeDir, l.deps.AdmissionContext, l.config)
	if err != nil {
		t.Fatal(err)
	}
	order := l.canonical.Orders[cook.orderID]
	attempt := order.Stages[0].Attempts[0]
	expected, candidate, err := l.completedCheckoutCandidate(order, order.Stages[0], attempt)
	if err != nil || plan.Name != cook.worktreeName || plan.Expected != expected ||
		plan.Operation != l.completedCheckoutOperation(cook.orderID, attempt.AttemptID, candidate) ||
		plan.Session != (loopruntime.CompletedSessionBinding{OrderID: cook.orderID, SessionID: attempt.SessionID,
			WorktreePath: worktree.WorktreePath(l.deps.Execution.Root(), cook.worktreeName), Provider: cook.stage.Provider, Model: cook.stage.Model}) ||
		plan.ControlID != cmd.ID || plan.ControlAction != cmd.Action {
		t.Fatal("repair selected a different signed checkout operation", plan, err)
	}
	originalACK := recoveryRead(t, ack)
	if err = appendAcks(ack, []ControlAck{{ID: cmd.ID, Action: cmd.Action, Status: "ok"}}); err != nil {
		t.Fatal(err)
	}
	if _, err = ReadCompletedCheckoutRepair(l.deps.Execution, l.runtimeDir, l.deps.AdmissionContext, l.config); err == nil {
		t.Fatal("repair accepted duplicate application ACK")
	}
	requestChangesWrite(t, ack, originalACK)
	if err = loopruntime.VerifySessionReadbackFiles(plan.Sources); err != nil {
		t.Fatal(err)
	}

	tool, err := exec.LookPath("wt")
	if err != nil {
		t.Skip("real Worktrunk unavailable")
	}
	tool, err = filepath.EvalSymlinks(tool)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := archive.FileHash(tool)
	if err != nil {
		t.Fatal(err)
	}
	app := l.deps.Worktree.(*worktree.App)
	physical, err := filepath.EvalSymlinks(cook.worktreePath)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := app.ReadCheckoutIdentity(physical)
	if err != nil {
		t.Fatal(err)
	}
	if err = app.ReclaimLegacyArchiveCheckout(context.Background(), plan.Name, plan.Operation, plan.Expected,
		*l.deps.CheckoutArchivePolicy, identity, archive.FileRef{Path: tool, SHA256: hash}); err != nil {
		t.Fatal(err)
	}
	// The old normal completion reader is the consumer of the exact signed
	// operation. It cannot depend on the successor's supplemental tool pin.
	l.deps.Runtimes["openshell"] = &settlementRuntime{readbackRuntime: rt,
		readCleanup: func(b loopruntime.CompletedSessionBinding, project string, status loopruntime.SessionStatus) (loopruntime.CleanupSessionReadback, error) {
			if b.SessionID != attempt.SessionID || project != app.Root || status != loopruntime.StatusCompleted {
				t.Fatal("wrong original native cleanup subject", b, status)
			}
			return loopruntime.CleanupSessionReadback{OutcomeStatus: status, PublishedHead: expected.Head,
				Execution: loopruntime.CompletedSessionReadback{NativePhase: "Stopped", StopAcknowledged: true,
					Sources: map[string]loopruntime.SessionReadbackFileRef{"original_candidate": plan.Sources["candidate"]}}}, nil
		}}
	if err = l.cleanupCompleted(false); err != nil {
		t.Fatal("original actor cleanup cannot read the signed repair", err)
	}
	rows, err := l.verifyCompletedCheckoutReclamation()
	if err != nil || len(rows) != 1 || rows[0].Operation != plan.Operation || rows[0].Head != plan.Expected.Head {
		t.Fatal("legacy signed checkout readback differs", rows, err)
	}
	if _, err = os.Lstat(cook.worktreePath); !os.IsNotExist(err) {
		t.Fatal("checkout removal not independently observed", err)
	}
	head, err := recoveryGit(app.Root, "rev-parse", expected.Branch)
	if err != nil || head != expected.Head {
		t.Fatal("repair lost the original accepted branch", head, err)
	}
	verifyCompletedCheckoutRepairReclamation(t, plan, *l.deps.CheckoutArchivePolicy, rows[0],
		admission.MachineSessionBinding{ContextID: l.deps.AdmissionContext, ProjectDir: app.Root,
			OrderID: cook.orderID, AttemptID: attempt.AttemptID, SessionID: attempt.SessionID,
			Runtime: "openshell", WorktreePath: physical})
}

func verifyCompletedCheckoutRepairReclamation(t *testing.T, plan CompletedCheckoutRepair, policy archive.FileRef, row completedCheckoutReclamation, lease admission.MachineSessionBinding) {
	t.Helper()
	retired := loopruntime.CleanupSessionRetirement{State: loopruntime.CleanupSessionRetired, OutcomeStatus: loopruntime.StatusCompleted,
		SessionID: lease.SessionID, NativeAttemptID: "original-native-attempt", SandboxID: "original-sandbox",
		NativeDeletionOutcome: "unknown"} // Fresh VM and disk absence may recover a lost native ACK.
	path := filepath.Join(filepath.Dir(plan.Sources["checkpoint"].Path), "sessions", lease.SessionID, "openshell-dispatch.json")
	dispatch := map[string]any{"ContextID": lease.ContextID, "OrderID": lease.OrderID, "SessionID": lease.SessionID,
		"AttemptID": retired.NativeAttemptID, "Target": plan.Session.WorktreePath, "CandidateHead": plan.Expected.Head,
		"Worker": loopruntime.OpenShellWorkerRecord{Identity: loopruntime.OpenShellIdentity{
			Sandbox: loopruntime.OpenShellSandboxRef{SandboxID: retired.SandboxID}}}}
	recoveryWriteJSON(t, path, dispatch)
	dispatchRef, err := loopruntime.ReadSessionReadbackFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	custodyPath := filepath.Join(t.TempDir(), "owner.json")
	recoveryWriteJSON(t, custodyPath, map[string]string{"fixture_retirement": retired.State})
	custody, err := loopruntime.ReadSessionReadbackFile(custodyPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	observed := loopruntime.CleanupSessionReadback{OutcomeStatus: loopruntime.StatusCompleted, PublishedHead: plan.Expected.Head,
		Execution: loopruntime.CompletedSessionReadback{NativePhase: "Retired", StopAcknowledged: true,
			NativeAttemptID: retired.NativeAttemptID, CandidateHead: plan.Expected.Head, Retirement: &retired,
			Sources: map[string]loopruntime.SessionReadbackFileRef{"openshell-dispatch.json": dispatchRef, "native_custody": custody}}}
	proof, err := plan.MachineReclamation(policy, lease, observed)
	if err != nil || proof.Binding != lease || proof.CheckoutOperation != row.Operation ||
		proof.RuntimeState != retired.State || proof.NativeAttemptID != retired.NativeAttemptID ||
		proof.SandboxID != retired.SandboxID || proof.NativeDeletionOutcome != "unknown" ||
		len(proof.Sources) != 5 || proof.Sources["main_ack"] != (admission.MachineSettlementFile)(row.MainACK) ||
		proof.Sources["checkout_packet"] != (admission.MachineSettlementFile)(row.Archive.Packet) ||
		proof.Sources["checkout_removal"] != (admission.MachineSettlementFile)(row.Archive.Removal) ||
		proof.Sources["checkout_verification_release"] != (admission.MachineSettlementFile)(row.Archive.VerificationRelease) ||
		proof.Sources["native_custody"] != (admission.MachineSettlementFile)(custody) {
		t.Fatal("retirement did not project the original ordinary closure", proof, err)
	}
	foreign := lease
	foreign.AttemptID = "foreign-attempt"
	if _, err = plan.MachineReclamation(policy, foreign, observed); err == nil {
		t.Fatal("another canonical attempt was accepted")
	}
	pending := observed
	pending.Execution.NativePhase, pending.Execution.Retirement = "Stopped", nil
	if _, err = plan.MachineReclamation(policy, lease, pending); err == nil {
		t.Fatal("stopped VM was mistaken for Retired")
	}
	retired.SandboxID = "foreign-sandbox"
	if _, err = plan.MachineReclamation(policy, lease, observed); err == nil {
		t.Fatal("another native VM was accepted")
	}
	retired.SandboxID = proof.SandboxID
	if err = os.WriteFile(row.Archive.VerificationRelease.Path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = plan.MachineReclamation(policy, lease, observed); err == nil {
		t.Fatal("changed signed checkout release was accepted")
	}
}
