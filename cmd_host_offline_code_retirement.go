package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/execution"
	"github.com/poteto/noodle/internal/lockfile"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
	"github.com/poteto/noodle/worktree/archive"
)

func validOfflineRetirementDigest(value string) bool {
	_, err := hex.DecodeString(value)
	return len(value) == 64 && value == strings.ToLower(value) && err == nil
}

func retireOfflineCodeOnlyHost(ctx context.Context, library, goalPath, instance, executable string, tool *archive.FileRef,
	request *loopruntime.SessionReadbackFileRef, inventories []archive.FileRef, apply bool, expectedPlan string) (map[string]any, error) {
	result := map[string]any{"schema": 1, "owner": "noodle.swap-manager", "status": "refused", "effects": []string{}}
	if tool == nil {
		return result, errors.New("offline code-only retirement needs the original Worktrunk executable")
	}
	goal, err := loopruntime.ReadSessionReadbackFile(goalPath, nil)
	if err != nil {
		return result, err
	}
	selected, _, err := readRetirementGoalSelection(library, goal, instance)
	if err != nil || selected.Phase != "ready" && selected.Phase != "retired" {
		return result, errors.Join(errors.New("original offline Goal selection is unavailable"), err)
	}
	root := selected.Root
	result["host_root"], result["host_instance_id"] = root, instance
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil || canonical != root {
		return result, errors.Join(errors.New("original offline Host root differs"), err)
	}
	// The original launch, serve and custody locks stay held through native
	// readback and all effects. No old Host or Gateway is started.
	for _, path := range []string{filepath.Join(root, "launch.lock"), filepath.Join(root, "host.lock"),
		filepath.Join(root, "openshell", "custody", "owner.lock")} {
		lock, err := lockfile.TryLockExisting(path)
		if err != nil {
			return result, fmt.Errorf("original offline retirement lock unavailable: %w", err)
		}
		defer lock.Close()
	}
	pool, err := readHostPool(root)
	generation := pool.Generations[instance]
	if err != nil || generation.ID != instance || generation.Directory != filepath.Join(root, "g", instance) ||
		pool.Active != instance && (pool.Active != "" || generation.State != "exited") {
		return result, errors.Join(errors.New("original offline Host generation differs"), err)
	}
	var external *hostOwnerBinding
	if request != nil {
		external, err = readHostOwnerBinding(request.Path)
		if err != nil || external == nil || external.Request != *request || external.HostRoot != root ||
			external.Current.HostInstanceID != instance {
			return result, errors.Join(errors.New("original external native admission request differs"), err)
		}
	}
	intentPath := filepath.Join(generation.Directory, "offline-code-only-intent.json")
	var plan offlineCodePlan
	intent, err := loopruntime.ReadSessionReadbackFile(intentPath, &plan)
	saved := err == nil
	if os.IsNotExist(err) && selected.Phase == "ready" && pool.Active == instance {
		var byCheckout map[string]archive.FileRef
		byCheckout, err = readOfflineInventoryRefs(inventories)
		if err == nil {
			plan, err = readOfflineCodePlan(ctx, selected, generation, *tool, external, byCheckout)
		}
	} else if saved && (plan.Schema != 1 || plan.Root != root || plan.Instance != instance || plan.Goal != goal ||
		plan.Profile != selected.Profile || plan.Template != selected.Template || plan.Tool != *tool || generation.Preparation == nil ||
		plan.Preparation != *generation.Preparation || len(plan.Tasks) == 0) {
		err = errors.New("saved offline plan differs from the original Host")
	}
	if err != nil {
		var hold *offlineCodeTestNamespaceHold
		if errors.As(err, &hold) && hold.OriginalRequest.Path != "" {
			result["status"], result["test_namespace"] = "test_namespace_hold", hold
		}
		return result, err
	}
	if saved && len(inventories) != 0 && !sameOfflineInventoryRefs(plan, inventories) {
		return result, errors.New("offline Test Manager inventory changed from the original saved plan")
	}
	if external != nil && !offlineCodePlanContainsRequest(plan, *external) {
		return result, errors.New("original external native admission is outside the saved offline plan")
	}
	planBytes, err := json.Marshal(plan)
	if err != nil {
		return result, err
	}
	digest := hostDigest(planBytes)
	if saved && intent.SHA256 != digest || expectedPlan != "" && expectedPlan != digest {
		return result, errors.New("offline retirement plan changed; inspect the original Host again")
	}
	argv := []string{executable, "host", "retire-completed", "--goal-file", goal.Path, "--expected-host-instance", instance,
		"--code-only", "--offline", "--worktrunk", tool.Path, "--worktrunk-sha256", tool.SHA256}
	if request != nil {
		argv = append(argv, "--offline-request-file", request.Path, "--offline-request-sha256", request.SHA256)
	}
	for _, inventory := range inventories {
		argv = append(argv, "--test-inventory", inventory.Path, "--test-inventory-sha256", inventory.SHA256)
	}
	result["plan_sha256"] = digest
	commits := make([]string, 0, len(plan.Tasks))
	for _, task := range plan.Tasks {
		if !slices.Contains(commits, task.SavedHead) {
			commits = append(commits, task.SavedHead)
		}
	}
	result["commits"] = commits
	profile, err := loopruntime.LoadOpenShellProfile(plan.Profile.Path)
	if err != nil {
		return result, err
	}
	if err = checkOfflineCodeProcesses(ctx, pool, plan, profile); err != nil {
		return result, err
	}
	result["process_group_absent"] = true
	machine, err := admission.DefaultMachineCapacityDirectory()
	if err != nil {
		return result, err
	}
	storagePresent, err := reclaimOfflineCodeRuntime(plan, false)
	if err != nil {
		return result, err
	}
	staged, err := offlineCodeRuntimeStaged(plan)
	if err != nil {
		return result, err
	}
	storagePhase, err := offlineCodeStorageState(generation.Directory, intent, storagePresent, staged)
	if err != nil {
		return result, err
	}
	budget, err := existingRetirementBudget(hostMachineGenerationOwner(root, instance))
	if err != nil {
		return result, err
	}
	if err := bindOfflineCodeWorkerSources(ctx, machine, plan, generation, profile, budget, storagePhase); err != nil {
		return result, err
	}
	if err := verifyOfflineCodeBeforeReclaim(ctx, machine, plan, generation, profile, budget, storagePhase); err != nil {
		return result, err
	}
	if storagePhase != offlineCodeStoragePending {
		if err := verifySettledOfflineCodeLeases(ctx, machine, plan, generation, intent); err != nil {
			return result, err
		}
	}
	donePath := filepath.Join(generation.Directory, "offline-code-only-done.json")
	if saved {
		var done loopruntime.SessionReadbackFileRef
		if _, err := loopruntime.ReadSessionReadbackFile(donePath, &done); err == nil {
			if done != intent {
				return result, errors.New("offline retirement completion differs from its original plan")
			}
			if err := verifyOfflineCodeTerminal(machine, plan, pool, selected); err != nil {
				return result, err
			}
			return offlineCodeRetired(result), nil
		} else if !os.IsNotExist(err) {
			return result, err
		}
	}
	if !apply {
		result["status"] = "eligible"
		result["next"] = map[string]any{"owner": "noodle.swap-manager", "operation": "code_only_host_retirement",
			"argv": append(slices.Clone(argv), "--apply", "--expected-plan-sha256", digest)}
		return result, nil
	}
	if err = budget.BindSharedQuota(filepath.Join(root, "quota"), instance); err != nil {
		return result, err
	}
	if !saved {
		intent, err = retirementImmutableFile(intentPath, planBytes)
		if err != nil {
			return result, err
		}
	}
	result["status"] = "unknown"
	result["next"] = map[string]any{"owner": "noodle.swap-manager", "operation": "code_only_host_retirement_readback", "argv": argv}
	if err := settleOfflineCodeHost(ctx, machine, plan, intent, generation, profile, library, budget, storagePhase); err != nil {
		return result, err
	}
	current, _, err := readRetirementGoalSelection(library, goal, instance)
	currentPool, poolError := readHostPool(root)
	if err = errors.Join(err, poolError, verifyOfflineCodeTerminal(machine, plan, currentPool, current)); err != nil {
		return result, err
	}
	if _, err := writeSelectedCodeFile(donePath, intent); err != nil {
		return result, err
	}
	result["effects"] = []string{"offline_code_preserved", "offline_vm_storage_reclaimed", "original_leases_returned"}
	return offlineCodeRetired(result), nil
}

func offlineCodePlanContainsRequest(plan offlineCodePlan, native hostOwnerBinding) bool {
	return slices.ContainsFunc(plan.Tasks, func(task offlineCodeTask) bool {
		return task.Lease.ContextID == native.Current.ContextID &&
			task.Sources["original_request"] == native.Request
	})
}

func settleOfflineCodeHost(ctx context.Context, machine string, plan offlineCodePlan, intent loopruntime.SessionReadbackFileRef, generation hostGeneration, profile loopruntime.OpenShellProfile, library string, budget *admission.Budget, storagePhase offlineCodeStoragePhase) error {
	if storagePhase != offlineCodeStoragePending && generation.State != "exited" {
		return errors.New("original offline Host was not fenced before storage removal")
	}
	if err := fenceOfflineCodeHost(plan, generation); err != nil {
		return err
	}
	quotaBackup := filepath.Join(generation.Directory, "offline-code-only-quota-before.json")
	raw, err := readOfflineCodeQuota(plan.QuotaSource, quotaBackup)
	if err != nil {
		return err
	}
	checkouts := make([]loopruntime.SessionReadbackFileRef, len(plan.Tasks))
	verify := func() error {
		return verifyOfflineCodeBeforeReclaim(ctx, machine, plan, generation, profile, budget, storagePhase)
	}
	for i, task := range plan.Tasks {
		if task.PreviousSettlement != nil {
			continue
		}
		ref, err := reclaimOfflineCodeCheckout(ctx, intent, plan.Tool, generation.Directory, task, storagePhase, func() error {
			return verifyOfflineCodeBeforeCheckout(ctx, machine, plan, profile, budget, task)
		})
		if err != nil {
			return err
		}
		checkouts[i] = ref
	}
	if err := verify(); err != nil {
		return err
	}
	if storagePhase != offlineCodeStorageAbsent {
		if _, err := writeSelectedCodeFile(filepath.Join(generation.Directory, offlineCodeStorageOfferFile), intent); err != nil {
			return err
		}
		if err := verify(); err != nil {
			return err
		}
		if present, err := reclaimOfflineCodeRuntime(plan, true); err != nil || present {
			return errors.Join(errors.New("original offline VM and database storage remains"), err)
		}
	}
	if _, err := writeSelectedCodeFile(filepath.Join(generation.Directory, offlineCodeStorageDoneFile), intent); err != nil {
		return err
	}
	releaseDir := filepath.Join(generation.Directory, "offline-code-only")
	if err := os.MkdirAll(releaseDir, 0700); err != nil {
		return err
	}
	if plan.Quota.LeaseID != "" {
		if err := admission.ReturnSourceResidentQuotaV3(ctx, filepath.Join(plan.Root, "quota"), releaseDir, raw, plan.Quota); err != nil {
			return err
		}
	}
	exit, err := offlineCodeResidentProof(plan, intent, releaseDir, true)
	if err != nil {
		return err
	}
	held, err := admission.ReadMachineHostReservations(machine, plan.Root)
	if err != nil {
		return err
	}
	for i, task := range plan.Tasks {
		if task.PreviousSettlement != nil {
			continue
		}
		if task.NeverCreated {
			if slices.Contains(held, task.Lease.ID) {
				if err := budget.ReturnUncreatedWorker(task.Lease, offlineCodeUncreatedSources(task, exit), func() error {
					return verifyOfflineCodeUncreatedWithoutStorage(ctx, plan, profile, task)
				}); err != nil {
					return err
				}
			}
			if err := verifyOfflineCodeUncreatedReturn(machine, task, exit); err != nil {
				return err
			}
			continue
		}
		proof, err := offlineCodeWorkerProof(plan, intent, checkouts[i], releaseDir, task, true)
		if err != nil {
			return err
		}
		if err = budget.SettleMachineSession(task.Lease, proof); err != nil {
			return err
		}
		if done, err := admission.ReadArchivedCheckoutMachineSettlement(machine, task.Lease, proof); err != nil || !done {
			return errors.Join(errors.New("original offline worker lease settlement has no exact readback"), err)
		}
	}
	resident, err := existingRetirementBudget(plan.Root + "/resident")
	if err != nil {
		return err
	}
	if err = resident.CloseResidentPreparation(plan.Preparation, func(source admission.PreparationSource) (map[string]admission.MachineSettlementFile, error) {
		if source.Bindings["host_root"] != plan.Root || source.Bindings["binary_path"] != generation.Binary ||
			source.Bindings["binary_sha256"] != generation.SHA {
			return nil, errors.New("original offline resident reservation differs")
		}
		return map[string]admission.MachineSettlementFile{"resident_exit": admission.MachineSettlementFile(exit)}, nil
	}); err != nil {
		return err
	}
	if done, err := admission.ReadOfflineCodeOnlyResidentClosure(machine, plan.Root+"/resident", plan.Preparation, admission.MachineSettlementFile(exit)); err != nil || !done {
		return errors.Join(errors.New("original offline resident closure has no exact readback"), err)
	}
	current, _, err := readRetirementGoalSelection(library, plan.Goal, plan.Instance)
	if err != nil || current.Root != plan.Root {
		return errors.Join(errors.New("original offline Goal retirement selection differs"), err)
	}
	return publishCodeOnlyGoalRetirement(goalSelectionPath(library, plan.Goal), current)
}

func verifyOfflineCodeUncreatedWithoutStorage(ctx context.Context, plan offlineCodePlan, profile loopruntime.OpenShellProfile, task offlineCodeTask) error {
	pool, err := readHostPool(plan.Root)
	if err != nil {
		return err
	}
	if pool.Active != "" || pool.Generations[plan.Instance].State != "exited" {
		return errors.New("original never-created worker Host is not fenced")
	}
	if err := checkOfflineCodeProcesses(ctx, pool, plan, profile); err != nil {
		return err
	}
	if err := verifyOfflineCodeSources(plan); err != nil {
		return err
	}
	witness, head, err := codeOnlyBranchWitness(ctx, *task.Lease.Binding, task.Control)
	if err != nil || head != task.SavedHead || loopruntime.SessionReadbackFileRef(witness["unstarted_dispatch"]) != task.Sources["unstarted_dispatch"] ||
		loopruntime.SessionReadbackFileRef(witness["canonical_snapshot"]) != task.Sources["canonical"] {
		return errors.Join(errors.New("original never-created worker evidence changed"), err)
	}
	if present, err := readCodeOnlyCheckout(ctx, *task.Lease.Binding, task.Control, task.SavedHead); err != nil || present {
		return errors.Join(errors.New("original never-created worker checkout remains"), err)
	}
	if present, err := reclaimOfflineCodeRuntime(plan, false); err != nil || present {
		return errors.Join(errors.New("original never-created worker runtime storage remains"), err)
	}
	return nil
}

func fenceOfflineCodeHost(plan offlineCodePlan, generation hostGeneration) error {
	return updateHostPool(plan.Root, func(pool *hostPool) error {
		g := pool.Generations[plan.Instance]
		if g.ID != generation.ID || g.Process != generation.Process || g.Preparation == nil ||
			*g.Preparation != plan.Preparation || g.Binary != generation.Binary || g.SHA != generation.SHA ||
			len(pool.Queue) != 0 {
			return errors.New("original offline Host changed at the routing fence")
		}
		if pool.Active == "" && g.State == "exited" {
			return nil
		}
		if pool.Active != plan.Instance {
			return errors.New("original offline Host is no longer the selected generation")
		}
		actual, err := loopruntime.ReadSessionReadbackFile(plan.Pool.Path, nil)
		if err != nil || actual != plan.Pool {
			return errors.Join(errors.New("original offline Host pool changed before fencing"), err)
		}
		g.State, pool.Active = "exited", ""
		pool.Generations[plan.Instance] = g
		return nil
	})
}

func reclaimOfflineCodeCheckout(ctx context.Context, intent loopruntime.SessionReadbackFileRef, tool archive.FileRef, dir string, task offlineCodeTask, storagePhase offlineCodeStoragePhase, verify func() error) (loopruntime.SessionReadbackFileRef, error) {
	binding, head := *task.Lease.Binding, task.SavedHead
	if !validPoolID(task.Lease.ContextID) {
		return loopruntime.SessionReadbackFileRef{}, errors.New("original offline checkout context is invalid")
	}
	// The original branch remains available before and after Worktrunk. Nothing
	// removes an uncommitted, locked or foreign checkout.
	present, err := readCodeOnlyCheckoutWithTestNamespace(ctx, binding, task.Control, head, true, task.CheckoutArchive != nil)
	if err != nil {
		return loopruntime.SessionReadbackFileRef{}, err
	}
	if storagePhase != offlineCodeStoragePending && present {
		return loopruntime.SessionReadbackFileRef{}, errors.New("original offline checkout is present after VM removal")
	}
	var preservation *archive.CheckoutReclamationEvidence
	if task.CheckoutArchive != nil {
		preservation, err = reclaimOfflineCheckoutArchive(ctx, task, tool, present, storagePhase, verify)
		if err != nil {
			return loopruntime.SessionReadbackFileRef{}, err
		}
		if present, err = readCodeOnlyCheckoutStatus(ctx, binding, task.Control, head, true); err != nil || present {
			return loopruntime.SessionReadbackFileRef{}, errors.Join(errors.New("original offline preserved checkout is not absent"), err)
		}
	} else if present {
		ref, err := hostReadbackBinaryRef(tool.Path)
		if err != nil || ref != loopruntime.SessionReadbackFileRef(tool) {
			return loopruntime.SessionReadbackFileRef{}, errors.Join(errors.New("original Worktrunk executable changed"), err)
		}
		e, err := execution.New(task.Control.Repository, retirementGitEnvironment())
		if err != nil {
			return loopruntime.SessionReadbackFileRef{}, err
		}
		app, err := worktree.NewAppWithExecution(e)
		if err != nil || app.Root != task.Control.Repository {
			return loopruntime.SessionReadbackFileRef{}, errors.Join(errors.New("original offline repository changed"), err)
		}
		guard, err := app.AcquireCheckoutUse(ctx, binding.WorktreePath)
		if err != nil {
			return loopruntime.SessionReadbackFileRef{}, err
		}
		defer guard.Close()
		if err := verify(); err != nil {
			return loopruntime.SessionReadbackFileRef{}, err
		}
		present, err := readCodeOnlyCheckoutStatus(ctx, binding, task.Control, head, true)
		if err != nil || !present {
			return loopruntime.SessionReadbackFileRef{}, errors.Join(errors.New("original offline checkout changed during removal preparation"), err)
		}
		removeErr := worktree.RemoveWithWorktrunk(ctx, tool.Path, task.Control.Repository, binding.WorktreePath, os.Environ())
		present, err = readCodeOnlyCheckoutStatus(ctx, binding, task.Control, head, true)
		if err != nil || present {
			return loopruntime.SessionReadbackFileRef{}, errors.Join(errors.New("original offline Worktrunk removal is unresolved"), removeErr, err)
		}
	}
	if err := verifyOfflineCodeBranch(ctx, task); err != nil {
		return loopruntime.SessionReadbackFileRef{}, err
	}
	path := filepath.Join(dir, "offline-code-only-checkout-"+task.Lease.ContextID+".json")
	value := struct {
		Intent                     loopruntime.SessionReadbackFileRef
		Binding                    admission.MachineSessionBinding
		Repository, Branch, Commit string
		CheckoutAbsent             bool
		TestNamespaceArchive       *archive.CheckoutReclamationEvidence `json:",omitempty"`
	}{intent, binding, task.Control.Repository, "refs/heads/" + filepath.Base(binding.WorktreePath), head, true, preservation}
	return offlineCodeEffectReceipt(path, value, storagePhase == offlineCodeStoragePending)
}

func readOfflineCodeQuota(original loopruntime.SessionReadbackFileRef, backup string) ([]byte, error) {
	data, err := os.ReadFile(backup)
	if os.IsNotExist(err) {
		if err := loopruntime.VerifySessionReadbackFiles(map[string]loopruntime.SessionReadbackFileRef{"original quota": original}); err != nil {
			return nil, err
		}
		data, err = os.ReadFile(original.Path)
		if err == nil && hostDigest(data) == original.SHA256 {
			_, err = retirementImmutableFile(backup, data)
		}
	}
	if err != nil || hostDigest(data) != original.SHA256 {
		return nil, errors.Join(errors.New("original offline quota before-image differs"), err)
	}
	return data, nil
}

func verifyOfflineCodeTerminal(machine string, plan offlineCodePlan, pool hostPool, selected goalHostSelection) error {
	if pool.Active != "" || pool.Generations[plan.Instance].State != "exited" || selected.Root != plan.Root || selected.Phase != "retired" {
		return errors.New("original offline Host retirement routing is unresolved")
	}
	if present, err := reclaimOfflineCodeRuntime(plan, false); err != nil || present {
		return errors.Join(errors.New("original offline Host runtime storage is still present or unknown"), err)
	}
	if held, err := admission.ReadMachineHostReservations(machine, plan.Root); err != nil || len(held) != 0 {
		return errors.Join(errors.New("original offline Host machine reservation remains"), err)
	}
	return nil
}

func offlineCodeRetired(result map[string]any) map[string]any {
	result["status"], result["runtime_disk_bytes"], result["process_group_absent"] = "code_only_runtime_retired", 0, true
	result["worker_lease_returned"], result["resident_lease_returned"] = true, true
	delete(result, "next")
	return result
}
