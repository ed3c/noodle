package runtime

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	pb "github.com/NVIDIA/OpenShell/sdk/go/proto/openshellv1"
	"github.com/poteto/noodle/internal/workspaceartifacts"
)

// ReadOfflineCodeOnlySession observes a sealed result or saved progress and
// its original publication without contacting the former Host or Gateway.
// The caller still owns the Git branch, lease and exclusive offline fence.
func ReadOfflineCodeOnlySession(ctx context.Context, runtimeDir, contextID, repository string, binding CompletedSessionBinding) (ColdCompletedSession, SessionReadbackFileRef, error) {
	var empty ColdCompletedSession
	var ref SessionReadbackFileRef
	if !filepath.IsAbs(runtimeDir) || !filepath.IsAbs(repository) || !filepath.IsAbs(binding.WorktreePath) ||
		contextID == "" || binding.OrderID == "" || binding.SessionID == "" || filepath.Base(binding.SessionID) != binding.SessionID ||
		binding.SessionID == "." || binding.SessionID == ".." || binding.StageIndex < 0 || binding.RetryCount < 0 {
		return empty, ref, fmt.Errorf("offline code-only dispatch binding is incomplete")
	}
	dir := filepath.Join(runtimeDir, "sessions", binding.SessionID)
	var receipt openShellDispatchReceipt
	ref, err := ReadSessionReadbackFile(filepath.Join(dir, "openshell-dispatch.json"), &receipt)
	if err != nil {
		return empty, ref, err
	}
	if receipt.Version != 1 || receipt.ContextID != contextID || receipt.OrderID != binding.OrderID ||
		receipt.SessionID != binding.SessionID || receipt.Target != binding.WorktreePath || receipt.AttemptID == "" ||
		receipt.Phase != "settled" || receipt.Error != "" || receipt.Worker == nil || receipt.Maintenance != nil ||
		receipt.Worker.Boundary != OpenShellBoundaryStopped || receipt.Worker.StopPending || receipt.Worker.StopError != "" || receipt.ProgressSource == nil {
		return empty, ref, fmt.Errorf("offline code-only dispatch is not a settled publication: %s", binding.SessionID)
	}
	identity := receipt.Worker.Identity
	if identity.OrderID != binding.OrderID || identity.SessionID != binding.SessionID ||
		identity.AttemptID != receipt.AttemptID || identity.Sandbox.SandboxID == "" {
		return empty, ref, fmt.Errorf("offline code-only dispatch sandbox differs: %s", binding.SessionID)
	}
	var head string
	switch receipt.Outcome.Status {
	case StatusCompleted:
		if receipt.Outcome.ExitCode == 0 && receipt.Outcome.HasDeliverable && receipt.ProgressHead == "" {
			head = receipt.CandidateHead
		}
	case StatusCancelled, StatusFailed:
		if !receipt.Outcome.HasDeliverable && receipt.CandidateHead == "" {
			head = receipt.ProgressHead
		}
	}
	if head == "" {
		return empty, ref, fmt.Errorf("offline code-only dispatch has no original published commit: %s", binding.SessionID)
	}
	if err := verifyCleanupProgressArchives(ctx, dir, receipt); err != nil {
		return empty, ref, err
	}
	if err := workspaceartifacts.VerifyRetainedPublication(ctx, repository, receipt.Baseline, receipt.Delivery, head); err != nil {
		return empty, ref, err
	}
	if err := VerifySessionReadbackFiles(map[string]SessionReadbackFileRef{"dispatch": ref, "progress": *receipt.ProgressSource}); err != nil {
		return empty, ref, err
	}
	return ColdCompletedSession{Binding: binding, NativeAttemptID: receipt.AttemptID, SandboxID: identity.Sandbox.SandboxID,
		CandidateHead: head, OutcomeStatus: receipt.Outcome.Status, OfflineDispatch: &ref}, ref, nil
}

// VerifyOfflineCodeOnlySessions checks the original stopped VM inventory for a
// whole inactive Gateway. Sessions from different orders may share it, but none
// can be omitted. This check proves neither executable absence nor retirement.
func VerifyOfflineCodeOnlySessions(profile OpenShellProfile, custody OpenShellCustodyState, sessions []ColdCompletedSession) error {
	return verifyOfflineCodeOnlySessions(profile, custody, sessions, "")
}

// VerifyStagedOfflineCodeOnlySessions reads the exact VM retirement sibling.
// Its caller must hold original custody and verify the saved removal offer.
func VerifyStagedOfflineCodeOnlySessions(profile OpenShellProfile, custody OpenShellCustodyState, sessions []ColdCompletedSession, instance string) error {
	if raw, err := hex.DecodeString(instance); err != nil || len(raw) != 16 || strings.ToLower(instance) != instance {
		return fmt.Errorf("original staged VM Host instance differs")
	}
	return verifyOfflineCodeOnlySessions(profile, custody, sessions, instance)
}

func verifyOfflineCodeOnlySessions(profile OpenShellProfile, custody OpenShellCustodyState, sessions []ColdCompletedSession, stagedInstance string) error {
	for _, session := range sessions {
		switch session.OutcomeStatus {
		case StatusCompleted, StatusCancelled, StatusFailed:
		default:
			return fmt.Errorf("offline code-only session has unknown original outcome: %s", session.Binding.SessionID)
		}
	}
	storage, err := verifyColdCompletedCustody(profile, custody, len(sessions))
	if err != nil {
		return err
	}
	physicalRoot := storage.Root
	if stagedInstance != "" {
		if _, err := os.Lstat(storage.Root); filepath.Base(storage.Root) != "vm" || !os.IsNotExist(err) {
			return fmt.Errorf("original VM state directory is not exclusively staged")
		}
		physicalRoot = filepath.Join(filepath.Dir(storage.Root), ".vm-retiring-"+stagedInstance)
	}
	return verifyColdStoppedSet(storage, physicalRoot, custody.Records, sessions, verifyOfflineDispatchCustody)
}

// VerifyOfflineCodeOnlyStoppedSession refreshes the stop evidence for the one
// checkout about to be removed. The caller first verified the whole immutable
// custody and will verify the full inventory again before VM removal.
func VerifyOfflineCodeOnlyStoppedSession(profile OpenShellProfile, custody OpenShellCustodyState, session ColdCompletedSession) error {
	if session.CandidateHead == "" || session.SandboxID == "" || session.NativeAttemptID == "" || session.Binding.SessionID == "" {
		return fmt.Errorf("original offline stopped session is incomplete")
	}
	subject := OpenShellTask{session.Binding.OrderID, session.NativeAttemptID, session.Binding.SessionID}
	for _, record := range custody.Records {
		if record.Task != subject {
			continue
		}
		if record.Retirement != nil || record.Worker.Identity.Sandbox.SandboxID != session.SandboxID {
			return fmt.Errorf("original offline stopped sandbox differs: %s", session.SandboxID)
		}
		switch session.OutcomeStatus {
		case StatusCompleted:
			if err := validateCompletedRecord(record, record.Worker.Identity); err != nil {
				return err
			}
		case StatusFailed, StatusCancelled:
			if err := validateProgressRecord(record, record.Worker.Identity); err != nil {
				return err
			}
		default:
			return fmt.Errorf("original offline code-only session outcome is unknown")
		}
		if err := verifyOfflineDispatchCustody(session, record); err != nil {
			return err
		}
		storage, err := openShellVMStorageForProfile(profile)
		if err != nil {
			return err
		}
		if present, err := storage.sandboxPresent(session.SandboxID); err != nil || !present {
			return errors.Join(fmt.Errorf("original stopped sandbox storage is missing: %s", session.SandboxID), err)
		}
		return verifyPersistedVMStop(filepath.Join(storage.Root, "sandboxes"), session.SandboxID)
	}
	return fmt.Errorf("original offline stopped session differs: %s", subject.SessionID)
}

// VerifyOfflineArchivedCheckoutCustody binds a prior machine settlement to its
// immutable per-session native retirement inside the current custody ledger.
// The caller still verifies the physical inventory through the full stop set.
func VerifyOfflineArchivedCheckoutCustody(custody OpenShellCustodyState, session ColdCompletedSession, outcome string) error {
	for _, record := range custody.Records {
		if record.Task != (OpenShellTask{session.Binding.OrderID, session.NativeAttemptID, session.Binding.SessionID}) {
			continue
		}
		retirement := record.Retirement
		if session.OfflineDispatch == nil || record.Worker.Identity.Sandbox.SandboxID != session.SandboxID || retirement == nil ||
			!retirement.Retired || !retirement.Acknowledged || pb.DeletionOutcome(retirement.Outcome).String() != outcome ||
			retirement.Sources["openshell-dispatch.json"] != *session.OfflineDispatch {
			break
		}
		return VerifySessionReadbackFiles(retirement.Sources)
	}
	return fmt.Errorf("original offline archived checkout native retirement differs: %s", session.Binding.SessionID)
}

func verifyOfflineDispatchCustody(session ColdCompletedSession, record OpenShellCustodyRecord) error {
	var receipt openShellDispatchReceipt
	if session.OfflineDispatch == nil {
		return fmt.Errorf("offline code-only session is missing original dispatch: %s", session.Binding.SessionID)
	}
	ref, err := ReadSessionReadbackFile(session.OfflineDispatch.Path, &receipt)
	if err != nil {
		return err
	}
	if ref != *session.OfflineDispatch || receipt.Worker == nil || receipt.Worker.Identity != record.Worker.Identity ||
		receipt.Outcome.Status != session.OutcomeStatus || receipt.Target != session.Binding.WorktreePath ||
		filepath.Base(ref.Path) != "openshell-dispatch.json" || filepath.Base(filepath.Dir(ref.Path)) != session.Binding.SessionID {
		return fmt.Errorf("offline code-only dispatch and native custody differ: %s", session.Binding.SessionID)
	}
	head := receipt.CandidateHead
	if session.OutcomeStatus != StatusCompleted {
		head = receipt.ProgressHead
	}
	if head != session.CandidateHead {
		return fmt.Errorf("offline code-only original publication changed: %s", session.Binding.SessionID)
	}
	stopID := ""
	if record.ProgressStop != nil {
		stopID = record.ProgressStop.Command.RequestID
	}
	if _, err := readSavedProgress(filepath.Dir(ref.Path), receipt, record.Exec.Command, stopID); err != nil {
		return err
	}
	if receipt.Progress.ExitCode != receipt.Outcome.ExitCode {
		return fmt.Errorf("offline code-only original harness outcome differs: %s", session.Binding.SessionID)
	}
	return nil
}
