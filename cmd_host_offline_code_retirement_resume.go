package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/poteto/noodle/internal/admission"
	loopruntime "github.com/poteto/noodle/runtime"
)

const (
	offlineCodeStorageOfferFile = "offline-code-only-storage-offer.json"
	offlineCodeStorageDoneFile  = "offline-code-only-storage-done.json"
)

type offlineCodeStoragePhase int

const (
	offlineCodeStoragePending offlineCodeStoragePhase = iota
	offlineCodeStorageAbsent
)

// An exact offer survives an interrupted removal. With storage independently
// absent, it allows lease settlement to continue without another disk effect.
// An absent tree and the saved retirement intent alone are insufficient.
func offlineCodeStorageState(dir string, intent loopruntime.SessionReadbackFileRef, storagePresent bool) (offlineCodeStoragePhase, error) {
	offer, err := readOfflineCodeStorageCheckpoint(dir, offlineCodeStorageOfferFile, intent)
	if err != nil {
		return offlineCodeStoragePending, err
	}
	done, err := readOfflineCodeStorageCheckpoint(dir, offlineCodeStorageDoneFile, intent)
	if err != nil {
		return offlineCodeStoragePending, err
	}
	if done && (!offer || storagePresent) {
		return offlineCodeStoragePending, errors.New("original offline storage completion conflicts with current storage or removal offer")
	}
	if storagePresent {
		return offlineCodeStoragePending, nil
	}
	if !offer {
		return offlineCodeStoragePending, errors.New("original offline storage is absent without its verified removal offer")
	}
	return offlineCodeStorageAbsent, nil
}

func readOfflineCodeStorageCheckpoint(dir, name string, intent loopruntime.SessionReadbackFileRef) (bool, error) {
	var recorded loopruntime.SessionReadbackFileRef
	path := filepath.Join(dir, name)
	ref, err := loopruntime.ReadSessionReadbackFile(path, &recorded)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil || ref.Path != path || intent.Path != filepath.Join(dir, "offline-code-only-intent.json") ||
		!validOfflineRetirementDigest(intent.SHA256) || recorded != intent {
		return false, errors.Join(fmt.Errorf("original offline storage checkpoint differs: %s", name), err)
	}
	return true, nil
}

func verifyOfflineCodeBeforeReclaim(ctx context.Context, machine string, plan offlineCodePlan, generation hostGeneration, profile loopruntime.OpenShellProfile, budget *admission.Budget, storagePhase offlineCodeStoragePhase) error {
	pool, err := readHostPool(plan.Root)
	if err != nil {
		return err
	}
	if err := checkOfflineCodeProcesses(ctx, pool, plan, profile); err != nil {
		return err
	}
	if err := verifyOfflineCodeSources(plan); err != nil {
		return err
	}
	if err := loopruntime.VerifyRetiredGoalVMStorage(plan.Root, plan.Profile, plan.Template); err != nil {
		return err
	}
	if storagePhase == offlineCodeStoragePending {
		if err := loopruntime.VerifySessionReadbackFiles(map[string]loopruntime.SessionReadbackFileRef{"original quota": plan.QuotaSource}); err != nil {
			return err
		}
		if err := verifyOfflineCodeVM(plan, profile); err != nil {
			return err
		}
	} else if present, err := reclaimOfflineCodeRuntime(plan, false); err != nil || present {
		return errors.Join(errors.New("original offline runtime storage is present after removal"), err)
	}
	return verifyOfflineCodeLeasesAndBranches(ctx, machine, plan, generation, budget, storagePhase)
}

func verifyOfflineCodeVM(plan offlineCodePlan, profile loopruntime.OpenShellProfile) error {
	var custody loopruntime.OpenShellCustodyState
	ref, err := loopruntime.ReadSessionReadbackFile(plan.Custody.Path, &custody)
	if err != nil || ref != plan.Custody {
		return errors.Join(errors.New("original offline VM custody differs"), err)
	}
	profile.Gateway.ControlRoot = plan.Root
	sessions := make([]loopruntime.ColdCompletedSession, 0, len(plan.Tasks))
	for _, task := range plan.Tasks {
		sessions = append(sessions, task.Session)
	}
	return loopruntime.VerifyOfflineCodeOnlySessions(profile, custody, sessions)
}

func verifyOfflineCodeLeasesAndBranches(ctx context.Context, machine string, plan offlineCodePlan, generation hostGeneration, budget *admission.Budget, storagePhase offlineCodeStoragePhase) error {
	preparations, err := admission.ReadMachinePreparations(machine, plan.Preparation)
	resident := preparations[plan.Preparation]
	if err != nil || resident.Owner != plan.Root+"/resident" || resident.Source.Purpose != "host-resident" ||
		resident.Source.Bindings["host_root"] != plan.Root || resident.Source.Bindings["binary_path"] != generation.Binary ||
		resident.Source.Bindings["binary_sha256"] != generation.SHA || resident.SessionBound || !resident.EffectsPossible ||
		(storagePhase == offlineCodeStoragePending && resident.Closed) {
		return errors.Join(errors.New("original offline resident preparation differs"), err)
	}
	expected := []string{plan.Preparation.ID}
	for _, task := range plan.Tasks {
		if err := verifyOfflineCodeBranch(ctx, task); err != nil {
			return err
		}
		if err := budget.VerifyOfflineCodeOnlyWorkerLease(task.Lease); err != nil {
			return err
		}
		expected = append(expected, task.Lease.ID)
	}
	held, err := admission.ReadMachineHostReservations(machine, plan.Root)
	if err != nil {
		return err
	}
	if storagePhase == offlineCodeStorageAbsent {
		for _, id := range held {
			if !slices.Contains(expected, id) {
				return errors.New("original offline Host has unaccounted machine reservations")
			}
		}
		return nil
	}
	slices.Sort(expected)
	if !slices.Equal(expected, held) {
		return errors.New("original offline Host machine reservations changed before reclamation")
	}
	return nil
}

func verifyOfflineCodeBranch(ctx context.Context, task offlineCodeTask) error {
	if task.Lease.Binding == nil || !codeOnlyCommit.MatchString(task.SavedHead) {
		return errors.New("original offline branch has no exact committed head")
	}
	branch := "refs/heads/" + filepath.Base(task.Lease.Binding.WorktreePath)
	raw, err := codeOnlyGit(ctx, task.Control.Repository, "rev-parse", "--verify", "--end-of-options", branch+"^{commit}")
	if err != nil || strings.TrimSpace(string(raw)) != task.SavedHead {
		return errors.Join(fmt.Errorf("original offline branch commit changed: %s", branch), err)
	}
	return nil
}

func verifySettledOfflineCodeLeases(ctx context.Context, machine string, plan offlineCodePlan, generation hostGeneration, intent loopruntime.SessionReadbackFileRef) error {
	if generation.State != "exited" {
		return errors.New("original offline Host was not fenced before storage removal")
	}
	held, err := admission.ReadMachineHostReservations(machine, plan.Root)
	if err != nil {
		return err
	}
	releaseDir := filepath.Join(generation.Directory, "offline-code-only")
	for _, task := range plan.Tasks {
		checkout, err := reclaimOfflineCodeCheckout(ctx, intent, plan.Tool, generation.Directory, task, offlineCodeStorageAbsent, nil)
		if err != nil {
			return err
		}
		if slices.Contains(held, task.Lease.ID) {
			continue
		}
		proof, err := offlineCodeWorkerProof(plan, intent, checkout, releaseDir, task, false)
		if err != nil {
			return err
		}
		if done, err := admission.ReadArchivedCheckoutMachineSettlement(machine, task.Lease, proof); err != nil || !done {
			return errors.Join(errors.New("original offline worker settlement changed during resume"), err)
		}
	}
	if !slices.Contains(held, plan.Preparation.ID) {
		exit, err := offlineCodeResidentProof(plan, intent, releaseDir, false)
		if err != nil {
			return err
		}
		if done, err := admission.ReadOfflineCodeOnlyResidentClosure(machine, plan.Root+"/resident", plan.Preparation, admission.MachineSettlementFile(exit)); err != nil || !done {
			return errors.Join(errors.New("original offline resident closure changed during resume"), err)
		}
	}
	return nil
}

func offlineCodeWorkerProof(plan offlineCodePlan, intent, checkout loopruntime.SessionReadbackFileRef, releaseDir string, task offlineCodeTask, write bool) (admission.MachineReclamation, error) {
	if !validPoolID(task.Lease.ContextID) || task.Lease.Binding == nil {
		return admission.MachineReclamation{}, errors.New("original offline task scope changed")
	}
	receipt := admission.OfflineCodeOnlySettlementReceipt{
		Schema: 1, HostRoot: plan.Root, Generation: plan.Instance, LeaseID: task.Lease.ID, Binding: *task.Lease.Binding,
		NativeAttemptID: task.Session.NativeAttemptID, SandboxID: task.Session.SandboxID, StorageAbsent: true,
		Intent: admission.MachineSettlementFile(intent), Checkout: admission.MachineSettlementFile(checkout),
		Custody: admission.MachineSettlementFile(plan.Custody),
	}
	ref, err := offlineCodeEffectReceipt(filepath.Join(releaseDir, task.Lease.ContextID+"-storage.json"), receipt, write)
	if err != nil {
		return admission.MachineReclamation{}, err
	}
	return admission.MachineReclamation{Binding: receipt.Binding, CheckoutOperation: admission.CodeOnlyCheckout,
		RuntimeState: "retired", NativeAttemptID: receipt.NativeAttemptID, SandboxID: receipt.SandboxID,
		NativeDeletionOutcome: admission.OfflineHostStorageAbsent, Sources: map[string]admission.MachineSettlementFile{
			"code_only_task": admission.MachineSettlementFile(ref), "code_only_checkout": receipt.Checkout, "native_custody": receipt.Custody,
		}}, nil
}

func offlineCodeResidentProof(plan offlineCodePlan, intent loopruntime.SessionReadbackFileRef, releaseDir string, write bool) (loopruntime.SessionReadbackFileRef, error) {
	return offlineCodeEffectReceipt(filepath.Join(releaseDir, "resident-offline-end.json"), struct {
		Intent                            loopruntime.SessionReadbackFileRef
		OriginalResident                  loopruntime.SessionReadbackFileRef
		Instance                          string
		ProcessGroupAbsent, StorageAbsent bool
	}{intent, plan.ResidentSource, plan.Instance, true, true}, write)
}

func offlineCodeEffectReceipt(path string, value any, write bool) (loopruntime.SessionReadbackFileRef, error) {
	if write {
		return writeSelectedCodeFile(path, value)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return loopruntime.SessionReadbackFileRef{}, err
	}
	ref, err := loopruntime.ReadSessionReadbackFile(path, nil)
	if err != nil || ref.Path != path || ref.SHA256 != hostDigest(raw) {
		return loopruntime.SessionReadbackFileRef{}, errors.Join(fmt.Errorf("original offline receipt changed: %s", filepath.Base(path)), err)
	}
	return ref, nil
}
