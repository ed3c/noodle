package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// RecoverCompletedSessionAfterDetach takes no dispatch path. Its caller holds
// the original maintenance/admission fence, verified the signed checkout
// removal and original detachment, and supplied a newly constructed Gateway
// for the same profile after the old local child and listener closed.
func (r *OpenShellRuntime) RecoverCompletedSessionAfterDetach(ctx context.Context, binding CompletedSessionBinding, repository, sandboxID string) (observed CleanupSessionReadback, err error) {
	gateway := r.config.Gateway
	expected := r.config.Profile.Gateway.Binding
	expected.StateRoot, err = filepath.EvalSymlinks(expected.StateRoot)
	if err != nil {
		return observed, err
	}
	if !gateway.mu.TryLock() {
		return observed, fmt.Errorf("original cold Gateway operation is in progress")
	}
	fresh := !gateway.attempted && !gateway.closed && gateway.custody != nil && !gateway.serviceOnly &&
		gateway.spec.Binding == expected
	gateway.mu.Unlock()
	if !fresh || !filepath.IsAbs(repository) {
		return observed, fmt.Errorf("completed session recovery requires a newly reserved original Gateway")
	}

	storage, err := openShellVMStorageForProfile(r.config.Profile)
	if err != nil {
		return observed, err
	}
	custody := gateway.custody.Snapshot()
	if custody.Blocked != "" || len(custody.Records) != 1 || len(custody.PendingRetained) != 0 {
		return observed, fmt.Errorf("completed session recovery requires one original VM and resolved custody")
	}
	record := custody.Records[0]
	identity := record.Worker.Identity
	if record.Task.SessionID != binding.SessionID || record.Task.OrderID != binding.OrderID ||
		sandboxID == "" || identity.Sandbox.SandboxID != sandboxID || record.Retained {
		return observed, fmt.Errorf("original completed sandbox identity differs")
	}
	if err = validateCompletedRecord(record, identity); err != nil {
		return observed, err
	}
	if err = verifyColdCompletedVM(storage, record); err != nil {
		return observed, err
	}
	defer func() {
		// Acquire can publish a guarded original child before readiness fails.
		// Only that generation may release it. Close refuses unresolved local
		// obligations if the acquisition could not return an original handle.
		if !gateway.mu.TryLock() {
			err = errors.Join(err, fmt.Errorf("original recovery Gateway release remains unresolved"))
			return
		}
		bound := gateway.generation != nil
		gateway.mu.Unlock()
		if !bound {
			err = errors.Join(err, gateway.Close())
			return
		}
		if _, releaseErr := gateway.Release(r.config.ContextID); releaseErr != nil {
			err = errors.Join(err, releaseErr)
			return
		}
		wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), gateway.spec.ReadinessTimeout)
		defer cancel()
		if waitErr := gateway.residents.WaitClosed(wait); waitErr != nil {
			err = errors.Join(err, waitErr)
			return
		}
		err = errors.Join(err, gateway.Close())
	}()
	if _, err = gateway.Acquire(ctx, r.config.ContextID); err != nil {
		return observed, err
	}

	// Normal cleanup verifies the original completed publication and runtime
	// archive sources, then reads back or conditionally retires this exact VM.
	retired, err := r.RetireCleanupSession(ctx, binding, repository, StatusCompleted)
	if err != nil {
		return observed, err
	}
	if retired.SandboxID != sandboxID || retired.NativeAttemptID != record.Task.AttemptID ||
		retired.SessionID != binding.SessionID || retired.State != CleanupSessionRetired {
		return observed, fmt.Errorf("original cold completed VM retirement remains unresolved")
	}
	observed, err = r.ReadCleanupSession(ctx, binding, repository, StatusCompleted)
	if err == nil && (observed.Execution.Retirement == nil || *observed.Execution.Retirement != retired) {
		err = fmt.Errorf("original cold completed VM retirement readback differs")
	}
	return observed, err
}

// The driver restores every persisted nonterminal VM on start. The same
// privacy boundary as the original dedicated gateway must be proven before
// launching that driver, while the caller excludes other custody writers.
func verifyColdCompletedVM(storage openShellVMStorage, record OpenShellCustodyRecord) error {
	id := record.Worker.Identity.Sandbox.SandboxID
	present, err := storage.sandboxPresent(id)
	if err != nil {
		return err
	}
	root := filepath.Join(storage.Root, "sandboxes")
	entries, err := os.ReadDir(root)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if !present {
		if record.Retirement != nil && len(entries) == 0 {
			return nil
		}
		return fmt.Errorf("original stopped VM storage or retirement proof is missing")
	}
	if len(entries) != 1 || entries[0].Name() != id || !entries[0].IsDir() ||
		record.Retirement != nil && record.Retirement.Retired {
		return fmt.Errorf("original cold Gateway has foreign, reappeared or ambiguous VM storage")
	}
	marker := filepath.Join(root, id, "stopped")
	before, err := ReadSessionReadbackFile(marker, nil)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(marker)
	if err != nil || string(raw) != "stopped\n" {
		return errors.Join(fmt.Errorf("original persisted VM stop marker differs"), err)
	}
	return VerifySessionReadbackFiles(map[string]SessionReadbackFileRef{"stopped_vm": before})
}
