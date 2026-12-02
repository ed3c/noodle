package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
)

// ColdCompletedSession names an original stopped publication. A rejected
// review can still have a completed native publication in its own session.
type ColdCompletedSession struct {
	Binding                                   CompletedSessionBinding
	NativeAttemptID, SandboxID, CandidateHead string
	OutcomeStatus                             SessionStatus           `json:",omitempty"`
	OfflineDispatch                           *SessionReadbackFileRef `json:",omitempty"`
}

// ReadColdCompletedSession binds a canonical attempt to its original settled
// dispatch. It does not start a runtime or give retirement authority.
func ReadColdCompletedSession(runtimeDir, contextID string, binding CompletedSessionBinding) (ColdCompletedSession, SessionReadbackFileRef, error) {
	if !filepath.IsAbs(runtimeDir) || !filepath.IsAbs(binding.WorktreePath) || binding.OrderID == "" || binding.SessionID == "" || filepath.Base(binding.SessionID) != binding.SessionID || binding.SessionID == "." || binding.SessionID == ".." || contextID == "" {
		return ColdCompletedSession{}, SessionReadbackFileRef{}, errors.New("original cold dispatch binding is incomplete")
	}
	var receipt openShellDispatchReceipt
	ref, err := ReadSessionReadbackFile(filepath.Join(runtimeDir, "sessions", binding.SessionID, "openshell-dispatch.json"), &receipt)
	if err != nil {
		return ColdCompletedSession{}, ref, err
	}
	if receipt.Version != 1 || receipt.ContextID != contextID || receipt.OrderID != binding.OrderID ||
		receipt.SessionID != binding.SessionID || receipt.Target != binding.WorktreePath || receipt.AttemptID == "" ||
		receipt.Phase != "settled" || receipt.Error != "" || receipt.Worker == nil || receipt.Maintenance != nil ||
		receipt.Outcome.Status != StatusCompleted || receipt.Outcome.ExitCode != 0 || receipt.CandidateHead == "" || receipt.ProgressHead != "" {
		return ColdCompletedSession{}, ref, fmt.Errorf("original cold dispatch is not the settled publication: %s", binding.SessionID)
	}
	identity := receipt.Worker.Identity
	if identity.OrderID != binding.OrderID || identity.SessionID != binding.SessionID ||
		identity.AttemptID != receipt.AttemptID || identity.Sandbox.SandboxID == "" {
		return ColdCompletedSession{}, ref, fmt.Errorf("original cold dispatch sandbox differs: %s", binding.SessionID)
	}
	return ColdCompletedSession{Binding: binding, NativeAttemptID: receipt.AttemptID,
		SandboxID: identity.Sandbox.SandboxID, CandidateHead: receipt.CandidateHead}, ref, nil
}

// AcquireArchivedCheckoutMaintenance verifies all persisted stopped VM evidence
// under the original custody owner before the driver can see the state directory.
func (o *OpenShellGateway) AcquireArchivedCheckoutMaintenance(ctx context.Context, profile OpenShellProfile, contextID string,
	sessions []ColdCompletedSession, archiveSources map[string]SessionReadbackFileRef, beforeStart func() error) error {
	sources, err := archivedCheckoutRetirementSources(archiveSources)
	if err != nil {
		return err
	}
	if !o.mu.TryLock() {
		return fmt.Errorf("original gateway operation in progress")
	}
	defer o.mu.Unlock()
	if contextID == "" || beforeStart == nil || o.closed || o.attempted || o.serviceOnly || o.custody == nil {
		return fmt.Errorf("archived checkout retirement requires a newly reserved original Gateway")
	}
	if err := VerifySessionReadbackFiles(sources); err != nil {
		return err
	}
	original, err := archivedCheckoutGatewaySpec(profile)
	if err != nil {
		return err
	}
	guard, err := OpenShellGatewayGuardID(original)
	if err != nil {
		return err
	}
	current, err := OpenShellGatewayGuardID(o.spec)
	if err != nil || current != guard {
		return fmt.Errorf("archived checkout retirement original Gateway differs")
	}
	if err := VerifyColdCompletedSessions(profile, o.custody.Snapshot(), sessions); err != nil {
		return err
	}
	return o.acquireRetirementMaintenanceLocked(ctx, contextID, beforeStart)
}

// RetireArchivedCheckoutSessions reuses the retirement-only owner to verify
// every original publication and settle that same custody set.
func (o *OpenShellGateway) RetireArchivedCheckoutSessions(ctx context.Context, profile OpenShellProfile, residentContext, originalContext, runtimeDir, repository string,
	sessions []ColdCompletedSession, archiveSources map[string]SessionReadbackFileRef) ([]CleanupSessionRetirement, error) {
	sources, err := archivedCheckoutRetirementSources(archiveSources)
	if err != nil {
		return nil, err
	}
	selection := make([]stoppedRetirementAttempt, len(sessions))
	for i, session := range sessions {
		selection[i] = stoppedRetirementAttempt{session.Binding, session.NativeAttemptID, session.CandidateHead, session.SandboxID}
	}
	return o.retireStoppedSessions(ctx, profile, residentContext, originalContext, runtimeDir, repository, selection, sources,
		func(state OpenShellCustodyState) error { return VerifyColdCompletedSessions(profile, state, sessions) })
}

// VerifyArchivedRetirementReadback ties a session result to its final durable
// custody row, including the original native deletion outcome.
func VerifyArchivedRetirementReadback(custody SessionReadbackFileRef, session ColdCompletedSession, result CleanupSessionRetirement) error {
	record, err := readArchivedRetirementRecord(custody, session)
	if err != nil {
		return err
	}
	observed := retirementResult(record)
	observed.OutcomeStatus = StatusCompleted
	if observed != result {
		return fmt.Errorf("original archived retirement receipt differs: %s", session.Binding.SessionID)
	}
	return nil
}

// ReadArchivedRetirementReadback recovers an exact durable archive-owned result
// when the final maintenance receipt was not saved. It cannot replay Delete.
func ReadArchivedRetirementReadback(custody SessionReadbackFileRef, session ColdCompletedSession, sources map[string]SessionReadbackFileRef) (CleanupSessionRetirement, error) {
	record, err := readArchivedRetirementRecord(custody, session)
	if err != nil {
		return CleanupSessionRetirement{}, err
	}
	if err := validateArchivedCheckoutRetirementSources(sources); err != nil {
		return CleanupSessionRetirement{}, err
	}
	for role, expected := range sources {
		if record.Retirement.Sources[role] != expected {
			return CleanupSessionRetirement{}, fmt.Errorf("original archived retirement source differs: %s", role)
		}
	}
	if err := VerifySessionReadbackFiles(record.Retirement.Sources); err != nil {
		return CleanupSessionRetirement{}, err
	}
	storage := record.Retirement.Storage
	if _, err := os.Lstat(storage.Root); os.IsNotExist(err) {
		// Following Host retirement the stock storage owner can reclaim the
		// entire VM tree. Its canonical parent must still be the same root.
		original := filepath.Dir(storage.Root)
		if parent, err := filepath.EvalSymlinks(original); err != nil || parent != original {
			return CleanupSessionRetirement{}, fmt.Errorf("original archived VM storage parent differs: %w", err)
		}
	} else {
		present, diskErr := storage.sandboxPresent(session.SandboxID)
		if err != nil || diskErr != nil || present {
			return CleanupSessionRetirement{}, errors.Join(errors.New("original archived sandbox disk remains present or unknown"), err, diskErr)
		}
	}
	result := retirementResult(record)
	result.OutcomeStatus = StatusCompleted
	return result, nil
}

func readArchivedRetirementRecord(custody SessionReadbackFileRef, session ColdCompletedSession) (OpenShellCustodyRecord, error) {
	var state OpenShellCustodyState
	ref, err := ReadSessionReadbackFile(custody.Path, &state)
	if err != nil {
		return OpenShellCustodyRecord{}, err
	}
	if ref != custody || custody.Path != filepath.Join(state.Binding.StateRoot, "owner.json") {
		return OpenShellCustodyRecord{}, fmt.Errorf("original archived retirement custody changed")
	}
	if err := validateOpenShellCustodyLedger(state); err != nil {
		return OpenShellCustodyRecord{}, err
	}
	if state.Blocked != "" || len(state.PendingRetained) != 0 {
		return OpenShellCustodyRecord{}, fmt.Errorf("original archived retirement custody remains unresolved")
	}
	task := OpenShellTask{session.Binding.OrderID, session.NativeAttemptID, session.Binding.SessionID}
	var matched OpenShellCustodyRecord
	for _, record := range state.Records {
		if record.Task != task {
			continue
		}
		if matched.Name != "" || record.Worker.Identity.Sandbox.SandboxID != session.SandboxID ||
			record.Retirement == nil || !record.Retirement.Retired {
			return OpenShellCustodyRecord{}, fmt.Errorf("original archived retirement custody result differs or remains unresolved: %s", task.SessionID)
		}
		if err := validateCompletedRecord(record, record.Worker.Identity); err != nil {
			return OpenShellCustodyRecord{}, err
		}
		matched = record
	}
	if matched.Name == "" {
		return OpenShellCustodyRecord{}, fmt.Errorf("original archived retirement custody has no session: %s", task.SessionID)
	}
	return matched, nil
}

func archivedCheckoutRetirementSources(sources map[string]SessionReadbackFileRef) (map[string]SessionReadbackFileRef, error) {
	copy := maps.Clone(sources)
	return copy, validateArchivedCheckoutRetirementSources(copy)
}

func validateArchivedCheckoutRetirementSources(sources map[string]SessionReadbackFileRef) error {
	for _, role := range []string{"canonical_snapshot", "main_ack", "accepted_candidate", "checkout_packet",
		"checkout_removal", "checkout_verification_release", "original_gateway_normal_wait"} {
		if sources[role].Path == "" {
			return fmt.Errorf("original archived checkout retirement source missing: %s", role)
		}
	}
	// Bind every supplied input, including the per-session dispatch and review
	// evidence. Native custody cannot bind itself as an immutable Delete source.
	for _, role := range []string{"native_custody", "archive_recovery_disposition", "rejected_review_release"} {
		if _, exists := sources[role]; exists {
			return fmt.Errorf("unexpected archived checkout retirement source: %s", role)
		}
	}
	return nil
}

func archivedCheckoutGatewaySpec(profile OpenShellProfile) (OpenShellGatewaySpec, error) {
	spec := profile.Gateway
	root, err := filepath.EvalSymlinks(spec.Binding.StateRoot)
	if err != nil {
		return OpenShellGatewaySpec{}, err
	}
	spec.Binding.StateRoot = root
	spec.ControlRoot, err = filepath.EvalSymlinks(spec.ControlRoot)
	if err != nil {
		return OpenShellGatewaySpec{}, err
	}
	return spec, nil
}

// VerifyColdCompletedSessions checks the whole inventory. The driver can see
// every persisted VM on startup, so nothing outside the exact stopped set may
// exist, even if the lease to settle happens to name only one session.
func VerifyColdCompletedSessions(profile OpenShellProfile, custody OpenShellCustodyState, sessions []ColdCompletedSession) error {
	storage, err := verifyColdCompletedCustody(profile, custody, len(sessions))
	if err != nil {
		return err
	}
	return verifyColdCompletedSet(storage, custody.Records, sessions)
}

func verifyColdCompletedCustody(profile OpenShellProfile, custody OpenShellCustodyState, sessions int) (openShellVMStorage, error) {
	var none openShellVMStorage
	spec, err := archivedCheckoutGatewaySpec(profile)
	if err != nil {
		return none, err
	}
	if custody.Blocked != "" || sessions == 0 || len(custody.Records) != sessions || len(custody.PendingRetained) != 0 ||
		custody.Binding != spec.Binding || custody.ControlRoot != spec.ControlRoot || !openShellCustodySupportsProfile(custody, spec) {
		return none, fmt.Errorf("completed session recovery has unresolved or foreign custody")
	}
	if err := validateOpenShellCustodyLedger(custody); err != nil {
		return none, err
	}
	if custody.Handover != nil {
		if err := verifyCustodyHandover(*custody.Handover, custody); err != nil {
			return none, err
		}
	}
	for _, credential := range custody.Credentials {
		if credential.Pending != nil || credential.SourceReadPending ||
			(!credential.InstallationObserved && (credential.MutationID != "" || len(credential.TargetReceipts) != 0)) {
			return none, fmt.Errorf("original archived checkout Gateway has an unresolved credential effect")
		}
	}
	return openShellVMStorageBinding(profile)
}

func verifyColdCompletedSet(storage openShellVMStorage, records []OpenShellCustodyRecord, sessions []ColdCompletedSession) error {
	for i, session := range sessions {
		binding, first := session.Binding, sessions[0].Binding
		if binding.RetryCount != i || binding.OrderID != first.OrderID || binding.StageIndex != first.StageIndex ||
			binding.WorktreePath != first.WorktreePath {
			return fmt.Errorf("original completed archived checkout attempt set differs")
		}
	}
	return verifyColdStoppedSet(storage, storage.Root, records, sessions, nil)
}

func verifyColdStoppedSet(storage openShellVMStorage, physicalRoot string, records []OpenShellCustodyRecord, sessions []ColdCompletedSession,
	verifyOffline func(ColdCompletedSession, OpenShellCustodyRecord) error) error {
	if len(records) != len(sessions) {
		return fmt.Errorf("original custody session count differs")
	}
	byTask := make(map[OpenShellTask]OpenShellCustodyRecord, len(records))
	for _, record := range records {
		byTask[record.Task] = record
	}
	present := make(map[string]bool, len(records))
	sandboxes, nativeAttempts, sessionIDs := map[string]bool{}, map[string]bool{}, map[string]bool{}
	root := filepath.Join(physicalRoot, "sandboxes")
	for _, session := range sessions {
		binding := session.Binding
		if session.CandidateHead == "" || session.NativeAttemptID == "" || binding.SessionID == "" ||
			nativeAttempts[session.NativeAttemptID] || sessionIDs[binding.SessionID] {
			return fmt.Errorf("original completed archived checkout attempt set differs")
		}
		nativeAttempts[session.NativeAttemptID], sessionIDs[binding.SessionID] = true, true
		task := OpenShellTask{binding.OrderID, session.NativeAttemptID, binding.SessionID}
		record, ok := byTask[task]
		id := session.SandboxID
		if !ok || id == "" || sandboxes[id] || record.Worker.Identity.Sandbox.SandboxID != id {
			return fmt.Errorf("original completed sandbox identity differs: %s", task.SessionID)
		}
		delete(byTask, task)
		sandboxes[id] = true
		verifyRecord := validateCompletedRecord
		if verifyOffline != nil && (session.OutcomeStatus == StatusFailed || session.OutcomeStatus == StatusCancelled) {
			verifyRecord = validateProgressRecord
		}
		if err := verifyRecord(record, record.Worker.Identity); err != nil {
			return err
		}
		if verifyOffline != nil {
			if err := verifyOffline(session, record); err != nil {
				return err
			}
		}
		if record.Retirement != nil && (verifyOffline == nil || !record.Retirement.Retired || record.Retirement.Storage != storage) {
			return fmt.Errorf("original sandbox retirement is already recorded: %s", id)
		}
		exists, err := storage.sandboxPresentAt(physicalRoot, id)
		if err != nil {
			return err
		}
		if record.Retirement != nil {
			if exists {
				return fmt.Errorf("original previously retired sandbox still has storage: %s", id)
			}
			if err := VerifySessionReadbackFiles(record.Retirement.Sources); err != nil {
				return err
			}
			continue
		}
		if !exists {
			return fmt.Errorf("original stopped sandbox storage is missing: %s", id)
		}
		present[id] = true
		if err := verifyPersistedVMStop(root, id); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(entries) != len(present) {
		return fmt.Errorf("original cold Gateway VM storage count differs")
	}
	for _, entry := range entries {
		if !entry.IsDir() || !present[entry.Name()] {
			return fmt.Errorf("original cold Gateway has foreign VM storage: %s", entry.Name())
		}
	}
	return nil
}

func verifyPersistedVMStop(root, id string) error {
	marker := filepath.Join(root, id, "stopped")
	before, err := ReadSessionReadbackFile(marker, nil)
	if err != nil {
		return err
	}
	if before.Path != marker {
		return fmt.Errorf("original persisted VM stop marker path differs: %s", id)
	}
	raw, err := os.ReadFile(marker)
	if err != nil || string(raw) != "stopped\n" {
		return errors.Join(fmt.Errorf("original persisted VM stop marker differs"), err)
	}
	return VerifySessionReadbackFiles(map[string]SessionReadbackFileRef{"stopped_vm": before})
}
