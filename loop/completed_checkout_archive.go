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

// ArchivedCompletedCheckout binds a single completed order to its signed,
// already removed checkout and the exact original OpenShell publications.
type ArchivedCompletedCheckout struct {
	Expected  worktree.CheckoutCandidate
	Operation string
	Archive   archive.CheckoutReclamationEvidence
	Sources   map[string]loopruntime.SessionReadbackFileRef
	Attempts  []ArchivedCompletedAttempt
}

type ArchivedCompletedAttempt struct {
	Session  loopruntime.ColdCompletedSession
	Machine  admission.MachineSessionBinding
	Dispatch loopruntime.SessionReadbackFileRef
}

// ReadArchivedCompletedCheckout does not run a Loop, remove a checkout or
// settle a lease. The maintenance owner supplies the original config and policy.
func ReadArchivedCompletedCheckout(e *execution.Context, runtimeDir, contextID string, cfg config.Config, policy archive.FileRef) (ArchivedCompletedCheckout, error) {
	var plan ArchivedCompletedCheckout
	if e == nil || contextID == "" || !filepath.IsAbs(runtimeDir) || len(cfg.Runtime.AdmittedOrders) != 1 {
		return plan, errors.New("original completed checkout context is unavailable")
	}
	var snapshot reducer.DurableSnapshot
	checkpoint, err := loopruntime.ReadSessionReadbackFile(filepath.Join(runtimeDir, "state.snapshot.json"), &snapshot)
	if err != nil || snapshot.GeneratedAt.IsZero() || len(snapshot.State.PendingReviews) != 0 || len(snapshot.State.ActionNeeded) != 0 {
		return plan, errors.Join(errors.New("original completed checkpoint is unavailable"), err)
	}
	if err = validateAdmissionSnapshot(snapshot); err != nil {
		return plan, err
	}
	ledger, err := reducer.RestoreEffectLedger(snapshot.EffectLedger)
	if err != nil {
		return plan, err
	}
	orderID := cfg.Runtime.AdmittedOrders[0]
	for id, other := range snapshot.State.Orders {
		if id == orderID {
			continue
		}
		if id != scheduleOrderID {
			return plan, errors.New("another order belongs to the original completed context")
		}
		for _, stage := range other.Stages {
			if stage.Status != state.StagePending || len(stage.Attempts) != 0 {
				return plan, errors.New("original completed context has scheduler work")
			}
		}
	}
	order := snapshot.State.Orders[orderID]
	if order.OrderID != orderID || order.Status != state.OrderCompleted || len(order.Stages) != 1 {
		return plan, errors.New("one original completed order is required")
	}
	stage := order.Stages[0]
	owner := &Loop{projectDir: e.Root(), runtimeDir: runtimeDir, config: cfg, effectLedger: ledger,
		deps: Dependencies{Execution: e, AdmissionContext: contextID}}
	if !owner.isAdmittedLocalTask(order, stage) || stage.Runtime != "openshell" ||
		stage.Status != state.StageCompleted || stage.Merge != nil || len(stage.Attempts) == 0 {
		return plan, errors.New("original completed OpenShell task is unavailable")
	}
	last := stage.Attempts[len(stage.Attempts)-1]
	if last.Status != state.AttemptCompleted || !cleanupSessionName(last.WorktreeName) || !cleanupSessionName(last.SessionID) {
		return plan, errors.New("original final completed attempt differs")
	}
	expected, candidateRef, err := owner.completedCheckoutCandidate(order, stage, last)
	if err != nil {
		return plan, err
	}
	candidate, err := readLocalTaskCandidate(candidateRef)
	if err != nil {
		return plan, err
	}
	publication, err := loopruntime.ReadSessionReadbackFile(candidateRef.Path, nil)
	if err != nil || publication.SHA256 != candidateRef.SHA256 {
		return plan, errors.Join(errors.New("original final candidate source changed"), err)
	}
	logical := worktree.WorktreePath(e.Root(), last.WorktreeName)
	candidateParent := filepath.Dir(candidate.Worktree)
	candidateRepo, err := filepath.EvalSymlinks(filepath.Dir(candidateParent))
	if candidate.OrderID != orderID || candidate.AttemptID != last.AttemptID ||
		candidate.SessionID != last.SessionID || candidate.Head != expected.Head ||
		err != nil || candidateRepo != e.Root() || filepath.Base(candidateParent) != ".worktrees" || filepath.Base(candidate.Worktree) != last.WorktreeName {
		return plan, errors.Join(errors.New("original final candidate differs from the accepted checkout"), err)
	}
	_, ackPath, _ := owner.controlPaths()
	ack, err := loopruntime.ReadSessionReadbackFile(ackPath, nil)
	if err != nil {
		return plan, err
	}
	var disposition struct {
		ControlID string `json:"control_id"`
	}
	source, action := stage.Extra[localTaskMergeKey], "merge-local-task"
	if retained := stage.Extra[localTaskRetentionKey]; len(retained) != 0 {
		source, action = retained, "retain-local-task"
	}
	if err = json.Unmarshal(source, &disposition); err != nil {
		return plan, err
	}
	if err = checkUniqueArchiveACK(ack.Path, disposition.ControlID, action); err != nil {
		return plan, err
	}
	operation := owner.completedCheckoutOperation(orderID, last.AttemptID, candidateRef)
	archived, err := readArchivedCheckout(e, logical, operation, expected, policy)
	if err != nil {
		return plan, err
	}
	plan = ArchivedCompletedCheckout{Expected: expected, Operation: operation, Archive: archived,
		Sources: map[string]loopruntime.SessionReadbackFileRef{
			"canonical_snapshot":            checkpoint,
			"main_ack":                      ack,
			"accepted_candidate":            publication,
			"checkout_packet":               loopruntime.SessionReadbackFileRef(archived.Packet),
			"checkout_removal":              loopruntime.SessionReadbackFileRef(archived.Removal),
			"checkout_verification_release": loopruntime.SessionReadbackFileRef(archived.VerificationRelease),
		}}
	entries, err := os.ReadDir(filepath.Join(runtimeDir, "sessions"))
	if err != nil || len(entries) != len(stage.Attempts) {
		return ArchivedCompletedCheckout{}, errors.Join(errors.New("original completed session set differs"), err)
	}
	sessions := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			return ArchivedCompletedCheckout{}, errors.New("original completed session directory is ambiguous")
		}
		sessions[entry.Name()] = true
	}
	for retry, attempt := range stage.Attempts {
		if attempt.AttemptID == "" || attempt.WorktreeName != last.WorktreeName || !cleanupSessionName(attempt.SessionID) || !sessions[attempt.SessionID] {
			return ArchivedCompletedCheckout{}, errors.New("original completed attempt has a foreign checkout or session")
		}
		delete(sessions, attempt.SessionID)
		if retry < len(stage.Attempts)-1 {
			if !cleanupReviewRejected(attempt) {
				return ArchivedCompletedCheckout{}, fmt.Errorf("original attempt %q has no completed rejected publication", attempt.AttemptID)
			}
			history, err := owner.cleanupReviewHistory(order, stage, retry)
			if err != nil {
				return ArchivedCompletedCheckout{}, err
			}
			plan.Sources["rejected_review_events"] = history
		}
		binding := loopruntime.CompletedSessionBinding{OrderID: orderID, SessionID: attempt.SessionID, WorktreePath: logical,
			Provider: stage.Provider, Model: stage.Model, StageIndex: stage.StageIndex, RetryCount: retry}
		session, dispatch, err := loopruntime.ReadColdCompletedSession(runtimeDir, contextID, binding)
		if err != nil {
			return ArchivedCompletedCheckout{}, err
		}
		if retry == len(stage.Attempts)-1 && session.CandidateHead != expected.Head {
			return ArchivedCompletedCheckout{}, errors.New("original final VM publication differs from the accepted commit")
		}
		plan.Attempts = append(plan.Attempts, ArchivedCompletedAttempt{Session: session, Dispatch: dispatch,
			Machine: admission.MachineSessionBinding{ContextID: contextID, ProjectDir: e.Root(), OrderID: orderID, StageIndex: stage.StageIndex,
				RetryCount: retry, AttemptID: attempt.AttemptID, SessionID: attempt.SessionID, Runtime: stage.Runtime, WorktreePath: archived.Identity.Path}})
		plan.Sources["dispatch/"+attempt.SessionID] = dispatch
	}
	if err = loopruntime.VerifySessionReadbackFiles(plan.Sources); err != nil {
		return ArchivedCompletedCheckout{}, err
	}
	return plan, nil
}

func readArchivedCheckout(e *execution.Context, logical, operation string, expected worktree.CheckoutCandidate, policy archive.FileRef) (archive.CheckoutReclamationEvidence, error) {
	var empty archive.CheckoutReclamationEvidence
	if _, err := os.Lstat(logical); !os.IsNotExist(err) {
		return empty, fmt.Errorf("original archived checkout has not been removed: %v", err)
	}
	packet, err := archive.ReadCheckoutPacket(policy, operation)
	if err != nil {
		return empty, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(logical))
	if err != nil || packet.Source.Path != filepath.Join(parent, filepath.Base(logical)) ||
		packet.Source.Head != expected.Head || packet.Source.Branch != expected.Branch {
		return empty, errors.Join(errors.New("original signed checkout differs from the accepted checkout"), err)
	}
	branch, err := recoveryGitWithExecution(e, e.Root(), "show-ref", "--verify", "--hash", expected.Branch)
	if err != nil || branch != expected.Head {
		return empty, errors.Join(errors.New("original accepted branch is missing or changed"), err)
	}
	tree, err := recoveryGitWithExecution(e, e.Root(), "rev-parse", "--verify", "--end-of-options", expected.Head+"^{tree}")
	if err != nil || tree != expected.Tree {
		return empty, errors.Join(errors.New("original accepted checkout tree differs"), err)
	}
	archived, err := archive.ReadCheckoutReclamation(packet)
	if err != nil {
		return empty, err
	}
	if archived.Identity.Path != packet.Source.Path || archived.Identity.Head != expected.Head || archived.Identity.Ref != expected.Branch {
		return empty, errors.New("original signed reclamation identity differs from the accepted checkout")
	}
	return archived, nil
}

func checkUniqueArchiveACK(path, id, action string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	count := 0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var ack ControlAck
		if err := json.Unmarshal(scanner.Bytes(), &ack); err != nil {
			return err
		}
		if ack.ID == id {
			if id == "" || ack.Action != action || ack.Status != "ok" {
				return errors.New("original final disposition ACK was not successful")
			}
			count++
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if count != 1 {
		return errors.New("original final disposition ACK is absent or ambiguous")
	}
	return nil
}

// MachineReclamation pairs a single held lease only with its own VM result.
// The proof keeps the accepted checkout archive even when the lease belongs
// to an earlier rejected publication with a different candidate HEAD.
func (p ArchivedCompletedCheckout) MachineReclamation(lease admission.MachineSessionBinding, retired loopruntime.CleanupSessionRetirement, custody loopruntime.SessionReadbackFileRef) (admission.MachineReclamation, error) {
	var empty admission.MachineReclamation
	if lease.RetryCount < 0 || lease.RetryCount >= len(p.Attempts) {
		return empty, errors.New("original lease has no matching archived attempt")
	}
	attempt := p.Attempts[lease.RetryCount]
	if lease != attempt.Machine || p.Operation == "" || retired.SessionID != attempt.Session.Binding.SessionID ||
		retired.NativeAttemptID != attempt.Session.NativeAttemptID || retired.SandboxID != attempt.Session.SandboxID ||
		retired.State != loopruntime.CleanupSessionRetired || retired.OutcomeStatus != loopruntime.StatusCompleted || retired.NativeDeletionOutcome == "" {
		return empty, errors.New("original lease does not match its retired VM")
	}
	if p.Archive.Identity.Path != lease.WorktreePath || p.Archive.Identity.Head != p.Expected.Head || p.Archive.Identity.Ref != p.Expected.Branch ||
		p.Sources["checkout_packet"] != loopruntime.SessionReadbackFileRef(p.Archive.Packet) ||
		p.Sources["checkout_removal"] != loopruntime.SessionReadbackFileRef(p.Archive.Removal) ||
		p.Sources["checkout_verification_release"] != loopruntime.SessionReadbackFileRef(p.Archive.VerificationRelease) ||
		p.Sources["dispatch/"+lease.SessionID] != attempt.Dispatch {
		return empty, errors.New("original lease checkout or dispatch evidence differs")
	}
	if err := loopruntime.VerifySessionReadbackFiles(p.Sources); err != nil {
		return empty, err
	}
	if err := loopruntime.VerifyArchivedRetirementReadback(custody, attempt.Session, retired); err != nil {
		return empty, err
	}
	files := make(map[string]admission.MachineSettlementFile, len(p.Sources)+1)
	for role, ref := range p.Sources {
		files[role] = admission.MachineSettlementFile(ref)
	}
	files["native_custody"] = admission.MachineSettlementFile(custody)
	return admission.MachineReclamation{Binding: lease, CheckoutOperation: p.Operation, Sources: files,
		RuntimeState: retired.State, NativeAttemptID: retired.NativeAttemptID, SandboxID: retired.SandboxID,
		NativeDeletionOutcome: retired.NativeDeletionOutcome}, nil
}
