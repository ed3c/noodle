package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/lockfile"
	"github.com/poteto/noodle/internal/procx"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/spf13/cobra"
)

type offlineRetentionPlan struct {
	Schema                                                 int
	Root, Instance                                         string
	Goal, Profile, Template, Pool, ResidentSource, Custody loopruntime.SessionReadbackFileRef
	Preparation                                            admission.PreparationRef
	Inventory                                              admission.OfflineRetentionInventory
}

func newHostOfflineRetentionCmd() *cobra.Command {
	var goal, instance, expected string
	var apply bool
	cmd := &cobra.Command{
		Use:   "retain-offline",
		Short: "Fence future disk growth for an original offline Host without returning its leases or removing storage",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			result := map[string]any{"schema": 1, "owner": "noodle.swap-manager", "status": "refused", "effects": []string{}}
			var err error
			if !validPoolID(instance) || (apply && !validOfflineRetirementDigest(expected)) || (!apply && expected != "") {
				err = errors.New("offline retention requires the exact original generation and an apply plan digest")
			} else {
				err = retainOfflineHost(cmd.Context(), goal, instance, expected, apply, result)
			}
			if err != nil {
				result["error"] = err.Error()
			}
			return errors.Join(err, json.NewEncoder(cmd.OutOrStdout()).Encode(result))
		},
	}
	cmd.Flags().StringVar(&goal, "goal-file", "", "Original Goal FileRef path")
	cmd.Flags().StringVar(&instance, "expected-host-instance", "", "Original recorded Host generation")
	cmd.Flags().StringVar(&expected, "expected-plan-sha256", "", "Exact native offline-retention plan digest")
	cmd.Flags().BoolVar(&apply, "apply", false, "Consume the selected no-growth fence without reclaiming")
	_ = cmd.MarkFlagRequired("goal-file")
	_ = cmd.MarkFlagRequired("expected-host-instance")
	return cmd
}

func retainOfflineHost(ctx context.Context, goalPath, instance, expected string, apply bool, result map[string]any) error {
	goal, err := loopruntime.ReadSessionReadbackFile(goalPath, nil)
	if err != nil {
		return err
	}
	library, err := goalHostStateRoot(goal.Path)
	if err != nil {
		return err
	}
	selected, _, err := readRetirementGoalSelection(library, goal, instance)
	if err != nil || selected.Phase != "ready" && selected.Phase != "retired" {
		return errors.Join(errors.New("original offline retention Goal selection differs"), err)
	}
	root := selected.Root
	result["host_root"], result["host_instance_id"] = root, instance
	if real, err := filepath.EvalSymlinks(root); err != nil || real != root {
		return errors.Join(errors.New("original offline retained Host root is not canonical"), err)
	}
	var fences []*lockfile.Lock
	paths := []string{filepath.Join(root, "launch.lock"), filepath.Join(root, "host.lock"),
		filepath.Join(root, "openshell", "custody", "owner.lock"), filepath.Join(root, "pool.lock")}
	for _, path := range paths {
		lock, err := lockfile.TryLockExisting(path)
		if err != nil {
			return err
		}
		fences = append(fences, lock)
		defer lock.Close()
	}
	pool, err := readHostPool(root)
	generation := pool.Generations[instance]
	if err != nil || generation.ID != instance || generation.Preparation == nil ||
		generation.Directory != filepath.Join(root, "g", instance) || len(pool.Queue) != 0 ||
		(pool.Active != instance && !(pool.Active == "" && generation.State == "exited")) {
		return errors.Join(errors.New("original offline retention Host generation differs or has queued work"), err)
	}
	budget, err := existingRetirementBudget(root + "/resident")
	if err != nil {
		return err
	}
	inventory, recorded, err := budget.ReadOfflineRetention(root)
	if err != nil {
		return err
	}
	if recorded != nil {
		if recorded.Generation != instance || recorded.Resident != *generation.Preparation || expected != "" && recorded.Evidence.SHA256 != expected {
			return errors.New("original offline retained Host generation or plan differs")
		}
		if len(inventory.Leases) != 0 {
			if _, _, _, err := readOfflineRetentionProof(ctx, selected, pool, generation, recorded.Inventory); err != nil {
				return err
			}
		}
		result["retained_leases"], result["retained_disk_peak_bytes"] = len(inventory.Leases), inventory.DiskPeakBytes
		result["plan_sha256"], result["status"] = recorded.Evidence.SHA256, "retained_offline"
		result["runtime_storage_preserved"], result["process_group_absent"] = true, true
		return nil
	}
	if err := verifyOriginalOfflineRetentionEntry(root, pool); err != nil {
		return err
	}
	plan, profile, attested, err := readOfflineRetentionProof(ctx, selected, pool, generation, inventory)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	digest := hostDigest(raw)
	if apply && digest != expected {
		return errors.New("original offline retained Host plan changed; run a fresh readback")
	}
	result["plan_sha256"], result["retained_leases"], result["retained_disk_peak_bytes"] = digest, len(inventory.Leases), inventory.DiskPeakBytes
	result["runtime_storage_preserved"], result["process_group_absent"] = true, true
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return err
	}
	argv := []string{executable, "host", "retain-offline", "--goal-file", goal.Path, "--expected-host-instance", instance}
	if !apply {
		result["status"] = "eligible"
		result["next"] = map[string]any{"owner": "noodle.swap-manager", "operation": "offline_retained_capacity_fence",
			"argv": append(argv, "--apply", "--expected-plan-sha256", digest)}
		return nil
	}
	result["status"] = "unknown"
	result["next"] = map[string]any{"owner": "noodle.swap-manager", "operation": "offline_retained_capacity_readback", "argv": argv}
	ref, err := retirementImmutableFile(filepath.Join(generation.Directory, "offline-retained-capacity-"+digest+".json"), raw)
	if err != nil {
		return err
	}
	if err := checkOfflineCodeProcesses(ctx, pool, attested, profile); err != nil {
		return err
	}
	proof := admission.OfflineRetainedHost{Root: root, Generation: instance, Resident: plan.Preparation, Inventory: inventory, Evidence: admission.MachineSettlementFile(ref)}
	if err := budget.FenceOfflineRetention(proof, func() error {
		for i, fence := range fences {
			if !fence.HoldsExisting(paths[i]) {
				return errors.New("original offline retained Host exclusion changed")
			}
		}
		if err := verifyOriginalOfflineRetentionEntry(root, pool); err != nil {
			return err
		}
		return loopruntime.VerifySessionReadbackFiles(map[string]loopruntime.SessionReadbackFileRef{
			"pool": plan.Pool, "custody": plan.Custody, "resident": plan.ResidentSource, "profile": plan.Profile, "template": plan.Template, "goal": plan.Goal,
		})
	}); err != nil {
		return err
	}
	_, recorded, err = budget.ReadOfflineRetention(root)
	if err != nil || recorded == nil || !reflect.DeepEqual(proof, *recorded) {
		return errors.Join(errors.New("original offline retained machine acknowledgement unavailable"), err)
	}
	result["status"], result["effects"] = "retained_offline", []string{"original_host_future_growth_fenced"}
	delete(result, "next")
	return nil
}

// Old offline progress restore can write checkout data without obtaining a
// machine reservation, but only for a standalone Host with original root
// records. Old archive/rejected-review starts require their original pool
// maintenance hold. Reject both lineages under the original pool lock.
func verifyOriginalOfflineRetentionEntry(root string, pool hostPool) error {
	for _, name := range []string{"residents.json", "receipts.json", "maintenance.lock"} {
		if _, err := os.Lstat(filepath.Join(root, name)); !os.IsNotExist(err) {
			return errors.Join(errors.New("original offline Host has a standalone or maintenance writer entry"), err)
		}
	}
	for _, owner := range pool.Owners {
		if owner.State != "owned" && owner.State != "terminal" || owner.MaintenanceHold != "" || owner.ControllerOnly || owner.RoundState != nil {
			return errors.New("original offline Host has a nonterminal owner transition or alternate writer")
		}
	}
	return nil
}

func readOfflineRetentionProof(ctx context.Context, selected goalHostSelection, pool hostPool, generation hostGeneration,
	inventory admission.OfflineRetentionInventory) (offlineRetentionPlan, loopruntime.OpenShellProfile, offlineCodePlan, error) {
	root := selected.Root
	plan := offlineRetentionPlan{Schema: 1, Root: root, Instance: generation.ID, Goal: selected.Goal, Profile: selected.Profile,
		Template: selected.Template, Preparation: *generation.Preparation, Inventory: inventory}
	attested := offlineCodePlan{Root: root, Instance: generation.ID, Processes: map[string]procx.ProcessRecord{}}
	var profile loopruntime.OpenShellProfile
	if inventory.Leases[plan.Preparation.ID] == "" || generation.SourceService != nil {
		return plan, profile, attested, errors.New("original offline resident reserve is missing or is a protected Source")
	}
	if err := verifyGenerationPreparation(root, generation.Binary, generation.SHA, plan.Preparation); err != nil {
		return plan, profile, attested, err
	}
	if err := loopruntime.VerifyRetiredGoalVMStorage(root, selected.Profile, selected.Template); err != nil {
		return plan, profile, attested, err
	}
	profile, err := loopruntime.LoadOpenShellProfile(selected.Profile.Path)
	if err != nil {
		return plan, profile, attested, err
	}
	profile.Gateway.ControlRoot = root
	attested.OwnersSHA, err = managedOwnersSHA(pool.Owners, "")
	if err != nil {
		return plan, profile, attested, err
	}
	for id, original := range pool.Generations {
		if original.State == "starting" {
			return plan, profile, attested, errors.New("original offline Host has a starting generation")
		}
		attested.Processes[id] = original.Process
	}
	if plan.Pool, err = loopruntime.ReadSessionReadbackFile(filepath.Join(root, "pool.json"), nil); err != nil {
		return plan, profile, attested, err
	}
	var custody loopruntime.OpenShellCustodyState
	plan.Custody, err = loopruntime.ReadSessionReadbackFile(filepath.Join(root, "openshell", "custody", "owner.json"), &custody)
	if err != nil || custody.ControlRoot != root || custody.Binding.StateRoot != filepath.Dir(plan.Custody.Path) {
		return plan, profile, attested, errors.Join(errors.New("original offline retained Gateway custody differs"), err)
	}
	var residents map[string]admission.Resident
	plan.ResidentSource, err = loopruntime.ReadSessionReadbackFile(filepath.Join(generation.Directory, "residents.json"), &residents)
	if err != nil || len(residents) != 1 {
		return plan, profile, attested, errors.Join(errors.New("original offline retained resident is missing or ambiguous"), err)
	}
	guard, err := loopruntime.OpenShellGatewayGuardID(profile.Gateway)
	attested.Resident = residents[profile.Gateway.Resident.Name]
	if err != nil || attested.Resident.ID != profile.Gateway.Resident.Name || attested.Resident.GuardID != guard {
		return plan, profile, attested, errors.Join(errors.New("original offline retained resident identity differs"), err)
	}
	return plan, profile, attested, checkOfflineCodeProcesses(ctx, pool, attested, profile)
}
