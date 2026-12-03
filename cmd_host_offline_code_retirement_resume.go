package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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
	offlineCodeStorageStaged
	offlineCodeStorageAbsent
)

// An exact offer binds an interrupted rename or removal to the saved plan.
// Staging still requires fresh stop markers. Independently absent storage
// permits lease settlement without another disk effect.
func offlineCodeStorageState(dir string, intent loopruntime.SessionReadbackFileRef, storagePresent, staged bool) (offlineCodeStoragePhase, error) {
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
	if staged {
		if !offer || !storagePresent {
			return offlineCodeStoragePending, errors.New("original staged offline VM has no verified removal offer or storage")
		}
		return offlineCodeStorageStaged, nil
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
	if storagePhase != offlineCodeStorageAbsent || plan.Quota.LeaseID == "" {
		if err := loopruntime.VerifySessionReadbackFiles(map[string]loopruntime.SessionReadbackFileRef{"original quota": plan.QuotaSource}); err != nil {
			return err
		}
	}
	if plan.Quota.LeaseID == "" {
		raw, err := os.ReadFile(plan.QuotaSource.Path)
		if err != nil || hostDigest(raw) != plan.QuotaSource.SHA256 {
			return errors.Join(errors.New("original previously returned quota changed"), err)
		}
		if err := verifyOfflineCodeReturnedQuota(plan, raw); err != nil {
			return err
		}
	}
	if storagePhase != offlineCodeStorageAbsent {
		if err := verifyOfflineCodeVM(plan, profile, storagePhase); err != nil {
			return err
		}
	} else if present, err := reclaimOfflineCodeRuntime(plan, false); err != nil || present {
		return errors.Join(errors.New("original offline runtime storage is present after removal"), err)
	}
	if err := verifyOfflineCodePreviousSettlements(ctx, machine, plan); err != nil {
		return err
	}
	return verifyOfflineCodeLeasesAndBranches(ctx, machine, plan, generation, budget, storagePhase)
}

func verifyOfflineCodeBeforeCheckout(ctx context.Context, machine string, plan offlineCodePlan, profile loopruntime.OpenShellProfile, budget *admission.Budget, task offlineCodeTask) error {
	pool, err := readHostPool(plan.Root)
	if err != nil {
		return err
	}
	if err := checkOfflineCodeProcesses(ctx, pool, plan, profile); err != nil {
		return err
	}
	if pool.Active != "" || pool.Generations[plan.Instance].State != "exited" {
		return errors.New("original offline Host lost its checkout reclamation fence")
	}
	if err := loopruntime.VerifySessionReadbackFiles(task.Sources); err != nil {
		return err
	}
	if err := loopruntime.VerifySessionReadbackFiles(map[string]loopruntime.SessionReadbackFileRef{
		"goal": plan.Goal, "profile": plan.Profile, "template": plan.Template, "residents": plan.ResidentSource, "original quota": plan.QuotaSource,
	}); err != nil {
		return err
	}
	var custody loopruntime.OpenShellCustodyState
	ref, err := loopruntime.ReadSessionReadbackFile(plan.Custody.Path, &custody)
	if err != nil || ref != plan.Custody {
		return errors.Join(errors.New("original offline VM custody differs"), err)
	}
	if task.NeverCreated {
		if err := verifyOfflineCodeVM(plan, profile, offlineCodeStoragePending); err != nil {
			return err
		}
	} else if err := loopruntime.VerifyOfflineCodeOnlyStoppedSession(profile, custody, task.Session); err != nil {
		return err
	}
	if err := verifyOfflineCodeBranch(ctx, task); err != nil {
		return err
	}
	held, err := admission.ReadMachineHostReservations(machine, plan.Root)
	if err != nil || !slices.Equal(offlineCodePendingLeaseIDs(plan), held) {
		return errors.Join(errors.New("original offline Host machine reservations changed before checkout reclamation"), err)
	}
	return budget.VerifyOfflineCodeOnlyWorkerLease(task.Lease)
}

func verifyOfflineCodeVM(plan offlineCodePlan, profile loopruntime.OpenShellProfile, storagePhase offlineCodeStoragePhase) error {
	var custody loopruntime.OpenShellCustodyState
	ref, err := loopruntime.ReadSessionReadbackFile(plan.Custody.Path, &custody)
	if err != nil || ref != plan.Custody {
		return errors.Join(errors.New("original offline VM custody differs"), err)
	}
	profile.Gateway.ControlRoot = plan.Root
	sessions := make([]loopruntime.ColdCompletedSession, 0, len(plan.Tasks))
	for _, task := range plan.Tasks {
		if !task.NeverCreated {
			sessions = append(sessions, task.Session)
			continue
		}
		if task.Lease.Binding == nil || slices.ContainsFunc(custody.Records, func(row loopruntime.OpenShellCustodyRecord) bool {
			return row.Task.SessionID == task.Lease.Binding.SessionID
		}) {
			return errors.New("original never-created worker has native VM custody or incomplete identity")
		}
	}
	if storagePhase == offlineCodeStorageStaged {
		return loopruntime.VerifyStagedOfflineCodeOnlySessions(profile, custody, sessions, plan.Instance)
	}
	return loopruntime.VerifyOfflineCodeOnlySessions(profile, custody, sessions)
}

func bindOfflineCodeWorkerSources(ctx context.Context, machine string, plan offlineCodePlan, generation hostGeneration, profile loopruntime.OpenShellProfile,
	budget *admission.Budget, storagePhase offlineCodeStoragePhase) error {
	if err := loopruntime.VerifyOpenShellProfileSource(profile, plan.Profile); err != nil {
		return err
	}
	var held []string
	if storagePhase == offlineCodeStorageAbsent && slices.ContainsFunc(plan.Tasks, func(task offlineCodeTask) bool { return task.NeverCreated }) {
		var err error
		held, err = admission.ReadMachineHostReservations(machine, plan.Root)
		if err != nil {
			return err
		}
	}
	missingUncreated := func(task offlineCodeTask) bool {
		return storagePhase == offlineCodeStorageAbsent && task.NeverCreated && !slices.Contains(held, task.Lease.ID)
	}
	refs := make([]admission.PreparationRef, 0, len(plan.Tasks))
	for _, task := range plan.Tasks {
		if task.PreviousSettlement == nil && !missingUncreated(task) {
			refs = append(refs, task.Control.Preparation)
		}
	}
	preparations, err := admission.ReadMachinePreparations(machine, refs...)
	if err != nil {
		return err
	}
	for _, task := range plan.Tasks {
		if task.PreviousSettlement != nil || missingUncreated(task) {
			continue
		}
		preparation := preparations[task.Control.Preparation]
		if task.Lease.Binding == nil || !codeOnlyControlMatches(task.Control, *task.Lease.Binding, preparation,
			hostMachineGenerationOwner(plan.Root, plan.Instance), plan.Root, plan.Goal, generation) {
			return errors.New("original offline worker resource preparation differs")
		}
		roots, err := offlineCodeWorkerResourceRoots(ctx, plan.Root, profile, task, preparation)
		if err != nil {
			return err
		}
		budget.BindResourceSource(task.Lease.ContextID, "openshell", func(runtime string) (admission.ResourceClaim, error) {
			if runtime != "openshell" {
				return admission.ResourceClaim{}, errors.New("original offline worker resource runtime differs")
			}
			return loopruntime.OpenShellPreparedWorkerResourceClaim(profile, roots...)
		})
	}
	return nil
}

func verifyOfflineCodePreviousSettlements(ctx context.Context, machine string, plan offlineCodePlan) error {
	var custody loopruntime.OpenShellCustodyState
	for _, task := range plan.Tasks {
		if task.PreviousSettlement == nil {
			continue
		}
		if custody.Records == nil {
			ref, err := loopruntime.ReadSessionReadbackFile(plan.Custody.Path, &custody)
			if err != nil || ref != plan.Custody {
				return errors.Join(errors.New("original offline archived custody differs"), err)
			}
		}
		lease, proof, err := admission.ReadOfflineArchivedCheckout(machine, plan.Root, hostMachineGenerationOwner(plan.Root, plan.Instance),
			task.Lease.ContextID, task.Control.ControlRoot, task.Control.Preparation)
		if err != nil || !reflect.DeepEqual(lease, task.Lease) || !reflect.DeepEqual(proof, *task.PreviousSettlement) ||
			proof.NativeAttemptID != task.Session.NativeAttemptID || proof.SandboxID != task.Session.SandboxID {
			return errors.Join(errors.New("original offline archived worker machine settlement changed"), err)
		}
		if err := loopruntime.VerifyOfflineArchivedCheckoutCustody(custody, task.Session, proof.NativeDeletionOutcome); err != nil {
			return err
		}
		if present, err := readCodeOnlyCheckout(ctx, *task.Lease.Binding, task.Control, task.SavedHead); err != nil || present {
			return errors.Join(errors.New("original previously archived checkout is still present or unverified"), err)
		}
	}
	return nil
}

func offlineCodeWorkerResourceRoots(ctx context.Context, hostRoot string, profile loopruntime.OpenShellProfile, task offlineCodeTask, preparation admission.PreparationObservation) ([]string, error) {
	bindings := preparation.Source.Bindings
	var roots []string
	if bindings["profile"] != profile.SourceSHA256 ||
		json.Unmarshal([]byte(bindings["planned_roots"]), &roots) != nil || len(roots) < 5 ||
		roots[0] != hostRoot || roots[1] != task.Control.ControlRoot {
		return nil, errors.New("original offline worker profile or resource roots differ")
	}
	for _, root := range roots {
		if !filepath.IsAbs(root) || filepath.Clean(root) != root {
			return nil, errors.New("original offline worker resource path is not absolute and clean")
		}
	}
	common, err := codeOnlyGit(ctx, task.Control.Repository, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || strings.TrimSpace(string(common)) != roots[2] {
		return nil, errors.Join(errors.New("original offline worker repository resource root differs"), err)
	}
	runtimeDir, err := filepath.EvalSymlinks(filepath.Join(task.Control.ControlRoot, ".noodle"))
	if err != nil || runtimeDir != filepath.Join(roots[3], ".noodle") {
		return nil, errors.Join(errors.New("original offline worker storage resource root differs"), err)
	}
	return roots, nil
}

func verifyOfflineCodeLeasesAndBranches(ctx context.Context, machine string, plan offlineCodePlan, generation hostGeneration, budget *admission.Budget, storagePhase offlineCodeStoragePhase) error {
	preparations, err := admission.ReadMachinePreparations(machine, plan.Preparation)
	resident := preparations[plan.Preparation]
	if err != nil || resident.Owner != plan.Root+"/resident" || resident.Source.Purpose != "host-resident" ||
		resident.Source.Bindings["host_root"] != plan.Root || resident.Source.Bindings["binary_path"] != generation.Binary ||
		resident.Source.Bindings["binary_sha256"] != generation.SHA || resident.SessionBound || !resident.EffectsPossible ||
		(storagePhase != offlineCodeStorageAbsent && resident.Closed) {
		return errors.Join(errors.New("original offline resident preparation differs"), err)
	}
	expected := offlineCodePendingLeaseIDs(plan)
	held, err := admission.ReadMachineHostReservations(machine, plan.Root)
	if err != nil {
		return err
	}
	for _, task := range plan.Tasks {
		if err := verifyOfflineCodeBranch(ctx, task); err != nil {
			return err
		}
		if task.PreviousSettlement != nil || storagePhase == offlineCodeStorageAbsent && task.NeverCreated && !slices.Contains(held, task.Lease.ID) {
			continue
		}
		if err := budget.VerifyOfflineCodeOnlyWorkerLease(task.Lease); err != nil {
			return err
		}
	}
	if storagePhase == offlineCodeStorageAbsent {
		for _, id := range held {
			if !slices.Contains(expected, id) {
				return errors.New("original offline Host has unaccounted machine reservations")
			}
		}
		return nil
	}
	if !slices.Equal(expected, held) {
		return errors.New("original offline Host machine reservations changed before reclamation")
	}
	return nil
}

func offlineCodePendingLeaseIDs(plan offlineCodePlan) []string {
	expected := []string{plan.Preparation.ID}
	for _, task := range plan.Tasks {
		if task.PreviousSettlement == nil {
			expected = append(expected, task.Lease.ID)
		}
	}
	slices.Sort(expected)
	return expected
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
		if task.PreviousSettlement != nil {
			continue
		}
		checkout, err := reclaimOfflineCodeCheckout(ctx, intent, plan.Tool, generation.Directory, task, offlineCodeStorageAbsent, nil)
		if err != nil {
			return err
		}
		if slices.Contains(held, task.Lease.ID) {
			continue
		}
		if task.NeverCreated {
			exit, err := offlineCodeResidentProof(plan, intent, releaseDir, false)
			if err != nil {
				return err
			}
			if err := verifyOfflineCodeUncreatedReturn(machine, task, exit); err != nil {
				return err
			}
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

func offlineCodeUncreatedSources(task offlineCodeTask, exit loopruntime.SessionReadbackFileRef) map[string]admission.MachineSettlementFile {
	return map[string]admission.MachineSettlementFile{
		"canonical_snapshot": admission.MachineSettlementFile(task.Sources["canonical"]),
		"unstarted_dispatch": admission.MachineSettlementFile(task.Sources["unstarted_dispatch"]),
		"resident_exit":      admission.MachineSettlementFile(exit),
	}
}

func verifyOfflineCodeUncreatedReturn(machine string, task offlineCodeTask, exit loopruntime.SessionReadbackFileRef) error {
	if !task.NeverCreated || task.Lease.Binding == nil || task.Lease.ID != task.Lease.ContextID {
		return errors.New("original offline never-created audit has no exact worker binding")
	}
	audit, err := admission.ReadReturnedUncreatedWorker(machine, task.Lease.Owner, task.Lease.ContextID, task.Control.ControlRoot)
	if err != nil || audit.Binding() != *task.Lease.Binding || audit.Preparation().Reference != task.Control.Preparation ||
		!reflect.DeepEqual(audit.Sources, offlineCodeUncreatedSources(task, exit)) {
		return errors.Join(errors.New("original offline never-created worker return does not match"), err)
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
