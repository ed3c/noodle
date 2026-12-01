package loop

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/poteto/noodle/config"
	"github.com/poteto/noodle/internal/execution"
	"github.com/poteto/noodle/internal/reducer"
	"github.com/poteto/noodle/internal/state"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
)

// CompletedCheckoutRepair binds the original completed checkout without
// constructing or starting a second Loop. The caller owns the live dispatch
// hold and original control lock across the repair.
type CompletedCheckoutRepair struct {
	Name      string
	Operation string
	Expected  worktree.CheckoutCandidate
	Sources   map[string]loopruntime.SessionReadbackFileRef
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
	source := stage.Extra[localTaskMergeKey]
	if len(stage.Extra[localTaskRetentionKey]) != 0 {
		source = stage.Extra[localTaskRetentionKey]
	}
	if err = json.Unmarshal(source, &disposition); err != nil {
		return result, err
	}
	if err = verifyUniqueCompletedRepairACK(ackPath, disposition.ControlID); err != nil {
		return result, err
	}
	result = CompletedCheckoutRepair{Name: attempt.WorktreeName, Expected: expected,
		Operation: owner.completedCheckoutOperation(order.OrderID, attempt.AttemptID, candidateRef),
		Sources: map[string]loopruntime.SessionReadbackFileRef{"checkpoint": ref, "main_ack": ack,
			"candidate": {Path: candidateRef.Path, SHA256: candidateRef.SHA256}}}
	return result, loopruntime.VerifySessionReadbackFiles(result.Sources)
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
