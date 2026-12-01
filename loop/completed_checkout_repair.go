package loop

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/poteto/noodle/config"
	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/execution"
	"github.com/poteto/noodle/internal/reducer"
	"github.com/poteto/noodle/internal/state"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
	"github.com/poteto/noodle/worktree/archive"
)

// CompletedCheckoutRepair binds the original completed checkout without
// constructing or starting a second Loop. The caller owns the live dispatch
// hold and original control lock across the repair.
type CompletedCheckoutRepair struct {
	Name          string
	Operation     string
	Expected      worktree.CheckoutCandidate
	Session       loopruntime.CompletedSessionBinding
	ControlID     string
	ControlAction string
	Sources       map[string]loopruntime.SessionReadbackFileRef
	original      admission.MachineSessionBinding
}

func ReadCompletedCheckoutRepair(e *execution.Context, runtimeDir, contextID string, cfg config.Config) (CompletedCheckoutRepair, error) {
	var result CompletedCheckoutRepair
	var snapshot reducer.DurableSnapshot
	ref, err := loopruntime.ReadSessionReadbackFile(filepath.Join(runtimeDir, "state.snapshot.json"), &snapshot)
	if err != nil || snapshot.GeneratedAt.IsZero() || len(snapshot.State.Orders) > 2 ||
		len(snapshot.State.PendingReviews) != 0 || len(snapshot.State.ActionNeeded) != 0 ||
		len(cfg.Runtime.AdmittedOrders) != 1 || contextID == "" {
		return result, errors.Join(errors.New("original completed checkpoint unavailable"), err)
	}
	if err = snapshot.State.Validate(); err != nil {
		return result, err
	}
	if err = validateAdmissionSnapshot(snapshot); err != nil {
		return result, err
	}
	ledger, err := reducer.RestoreEffectLedger(snapshot.EffectLedger)
	if err != nil {
		return result, err
	}
	for id, order := range snapshot.State.Orders {
		if id == cfg.Runtime.AdmittedOrders[0] {
			continue
		}
		if id != scheduleOrderID {
			return result, errors.New("foreign order remains in the original completed checkout context")
		}
		for _, stage := range order.Stages {
			if stage.Status != state.StagePending || len(stage.Attempts) != 0 {
				return result, errors.New("original schedule retains active work")
			}
		}
	}
	order := snapshot.State.Orders[cfg.Runtime.AdmittedOrders[0]]
	if order.OrderID != cfg.Runtime.AdmittedOrders[0] || order.Status != state.OrderCompleted || len(order.Stages) != 1 {
		return result, errors.New("one original completed order required")
	}
	stage := order.Stages[0]
	owner := &Loop{projectDir: e.Root(), runtimeDir: runtimeDir, config: cfg, effectLedger: ledger,
		deps: Dependencies{Execution: e, AdmissionContext: contextID}}
	if !owner.isAdmittedLocalTask(order, stage) || stage.Runtime != "openshell" ||
		stage.Status != state.StageCompleted || stage.Merge != nil || len(stage.Attempts) != 1 {
		return result, errors.New("original completed OpenShell attempt required")
	}
	attempt := stage.Attempts[0]
	if attempt.Status != state.AttemptCompleted || !cleanupSessionName(attempt.WorktreeName) ||
		!cleanupSessionName(attempt.SessionID) || attempt.AttemptID == "" {
		return result, errors.New("original completed attempt identity differs")
	}
	_, ackPath, _ := owner.controlPaths()
	ack, err := loopruntime.ReadSessionReadbackFile(ackPath, nil)
	if err != nil {
		return result, err
	}
	expected, candidateRef, err := owner.completedCheckoutCandidate(order, stage, attempt)
	if err != nil {
		return result, err
	}
	candidate, err := readLocalTaskCandidate(candidateRef)
	if err != nil {
		return result, err
	}
	parent := filepath.Dir(candidate.Worktree)
	project, err := filepath.EvalSymlinks(filepath.Dir(parent))
	if err != nil || candidate.OrderID != order.OrderID || candidate.AttemptID != attempt.AttemptID ||
		candidate.SessionID != attempt.SessionID || !filepath.IsAbs(candidate.Worktree) ||
		project != e.Root() || filepath.Base(parent) != ".worktrees" || filepath.Base(candidate.Worktree) != attempt.WorktreeName {
		return result, errors.Join(errors.New("original completed candidate identity differs"), err)
	}
	// Even if an old reader accepts the first ACK, a repair refuses ambiguous
	// terminal history rather than selecting an effect from duplicates.
	var disposition struct {
		ControlID string `json:"control_id"`
	}
	source, action := stage.Extra[localTaskMergeKey], "merge-local-task"
	if len(stage.Extra[localTaskRetentionKey]) != 0 {
		source, action = stage.Extra[localTaskRetentionKey], "retain-local-task"
	}
	if err = json.Unmarshal(source, &disposition); err != nil {
		return result, err
	}
	if err = verifyUniqueCompletedRepairACK(ackPath, disposition.ControlID); err != nil {
		return result, err
	}
	result = CompletedCheckoutRepair{Name: attempt.WorktreeName, Expected: expected,
		Operation: owner.completedCheckoutOperation(order.OrderID, attempt.AttemptID, candidateRef),
		Session: loopruntime.CompletedSessionBinding{OrderID: order.OrderID, SessionID: attempt.SessionID,
			WorktreePath: worktree.WorktreePath(e.Root(), attempt.WorktreeName), Provider: stage.Provider,
			Model: stage.Model, StageIndex: stage.StageIndex, RetryCount: 0},
		ControlID: disposition.ControlID, ControlAction: action,
		Sources: map[string]loopruntime.SessionReadbackFileRef{"checkpoint": ref, "main_ack": ack,
			"candidate": {Path: candidateRef.Path, SHA256: candidateRef.SHA256}},
		original: admission.MachineSessionBinding{ContextID: contextID, ProjectDir: e.Root(), OrderID: order.OrderID,
			StageIndex: stage.StageIndex, RetryCount: 0, AttemptID: attempt.AttemptID, SessionID: attempt.SessionID, Runtime: stage.Runtime}}
	return result, loopruntime.VerifySessionReadbackFiles(result.Sources)
}

// MachineReclamation projects the original signed checkout closure and an
// independently verified native retirement into ordinary capacity evidence.
// The caller retains the original owner's locks and performs any settlement.
func (r CompletedCheckoutRepair) MachineReclamation(policy archive.FileRef, original admission.MachineSessionBinding, observed loopruntime.CleanupSessionReadback) (admission.MachineReclamation, error) {
	var proof admission.MachineReclamation
	if err := loopruntime.VerifySessionReadbackFiles(r.Sources); err != nil {
		return proof, err
	}
	logical := worktree.WorktreePath(r.original.ProjectDir, r.Name)
	base, err := filepath.EvalSymlinks(filepath.Dir(logical))
	expected := r.original
	expected.WorktreePath = filepath.Join(base, filepath.Base(logical))
	if err != nil || original != expected || r.Session.WorktreePath != logical {
		return proof, errors.Join(errors.New("original machine settlement binding differs"), err)
	}
	retired := observed.Execution.Retirement
	if retired == nil || retired.State != loopruntime.CleanupSessionRetired || retired.NativeDeletionOutcome == "" ||
		observed.PublishedHead != r.Expected.Head || observed.Execution.CandidateHead != r.Expected.Head {
		return proof, errors.New("original completed VM retirement evidence differs")
	}
	if err := r.verifyReclamationDispatch(observed); err != nil {
		return proof, err
	}
	packet, err := archive.ReadCheckoutPacket(policy, r.Operation)
	if err != nil {
		return proof, err
	}
	if packet.Source.Path != expected.WorktreePath || packet.Source.Head != r.Expected.Head || packet.Source.Branch != r.Expected.Branch {
		return proof, errors.New("original removed checkout identity differs")
	}
	if _, err := os.Lstat(logical); !os.IsNotExist(err) {
		return proof, fmt.Errorf("original logical checkout is not absent: %v", err)
	}
	archived, err := archive.ReadCheckoutReclamation(packet)
	if err != nil {
		return proof, err
	}
	if err := verifyCleanupRuntimeOutcome(observed, r.Session, loopruntime.StatusCompleted); err != nil {
		return proof, err
	}
	sources := map[string]loopruntime.SessionReadbackFileRef{
		"main_ack":                      r.Sources["main_ack"],
		"checkout_packet":               loopruntime.SessionReadbackFileRef(archived.Packet),
		"checkout_removal":              loopruntime.SessionReadbackFileRef(archived.Removal),
		"checkout_verification_release": loopruntime.SessionReadbackFileRef(archived.VerificationRelease),
		"native_custody":                observed.Execution.Sources["native_custody"],
	}
	if err := errors.Join(loopruntime.VerifySessionReadbackFiles(sources),
		loopruntime.VerifySessionReadbackFiles(r.Sources)); err != nil {
		return proof, err
	}
	files := make(map[string]admission.MachineSettlementFile, len(sources))
	for role, ref := range sources {
		files[role] = admission.MachineSettlementFile(ref)
	}
	return admission.MachineReclamation{Binding: original, CheckoutOperation: r.Operation, Sources: files,
		RuntimeState: retired.State, NativeAttemptID: retired.NativeAttemptID, SandboxID: retired.SandboxID,
		NativeDeletionOutcome: retired.NativeDeletionOutcome}, nil
}

func (r CompletedCheckoutRepair) verifyReclamationDispatch(observed loopruntime.CleanupSessionReadback) error {
	var dispatch struct {
		ContextID, OrderID, SessionID, AttemptID, Target, CandidateHead string
		Worker                                                          *loopruntime.OpenShellWorkerRecord
	}
	path := filepath.Join(filepath.Dir(r.Sources["checkpoint"].Path), "sessions", r.original.SessionID, "openshell-dispatch.json")
	ref, err := loopruntime.ReadSessionReadbackFile(path, &dispatch)
	if err != nil || ref != observed.Execution.Sources["openshell-dispatch.json"] ||
		dispatch.ContextID != r.original.ContextID || dispatch.OrderID != r.original.OrderID ||
		dispatch.SessionID != r.original.SessionID || dispatch.AttemptID != observed.Execution.NativeAttemptID ||
		dispatch.Target != r.Session.WorktreePath || dispatch.CandidateHead != r.Expected.Head ||
		dispatch.Worker == nil || dispatch.Worker.Identity.Sandbox.SandboxID != observed.Execution.Retirement.SandboxID {
		return errors.Join(errors.New("original OpenShell retirement dispatch binding differs"), err)
	}
	return nil
}

func verifyUniqueCompletedRepairACK(path, id string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	count := 0
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		var ack ControlAck
		if err = json.Unmarshal(lines.Bytes(), &ack); err != nil {
			return err
		}
		if ack.ID == id {
			count++
		}
	}
	if err = lines.Err(); err != nil {
		return err
	}
	if count != 1 {
		return errors.New("original completed checkout ACK is ambiguous")
	}
	return nil
}
