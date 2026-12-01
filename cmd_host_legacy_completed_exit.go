package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/filex"
	"github.com/poteto/noodle/internal/lockfile"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
)

const legacyCompletedRoutingExitError = "selected Host changed before entry publication"

// A settled legacy handoff can race the old actor's socket repair while the
// final pool fence is installed. Its normal shutdown handler remains able to
// publish the original exit witness even when its rolling loop cannot advance.
func resumeLegacyCompletedExit(ctx context.Context, library, root string, goal loopruntime.SessionReadbackFileRef,
	instance string, native emptyHostRetirementNative, apply bool,
) ([]string, error) {
	marker, err := readHostBootstrap(root)
	if os.IsNotExist(err) || err == nil && marker.Phase != legacyCompletedColdPhase {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if marker.Source.ID != instance || len(marker.Tasks) != 1 {
		return nil, errors.New("original legacy Host shutdown epoch changed")
	}
	if apply {
		lock, err := lockfile.TryLock(filepath.Join(root, "maintenance.lock"))
		if err != nil {
			return nil, err
		}
		defer lock.Close()
	}
	selected, _, err := readRetirementGoalSelection(library, goal, instance)
	if err != nil || selected.Phase != "retiring" {
		return nil, errors.Join(errors.New("original legacy Goal fence is not present"), err)
	}
	pool, generation, err := emptyRetirementPool(root, selected, true)
	if err != nil || pool.Active != "" || generation.Process != marker.Source.Process ||
		generation.Preparation == nil || len(pool.Owners) != 1 {
		return nil, errors.Join(errors.New("original legacy routing fence or generation changed"), err)
	}
	for _, owner := range pool.Owners {
		if owner.Current.TerminalCause != loop.TerminalMigrationDetach || !reflect.DeepEqual(owner.Original, marker.Tasks[0].Original) {
			return nil, errors.New("original legacy completed migration detach changed")
		}
	}
	var journal emptyHostRetirementJournal
	if _, err = loopruntime.ReadSessionReadbackFile(filepath.Join(root, "empty-retirement.json"), &journal); err != nil {
		return nil, err
	}
	var intent emptyHostRetirementIntent
	ref, err := loopruntime.ReadSessionReadbackFile(filepath.Join(root, "empty-retirement-intent.json"), &intent)
	if err != nil || ref != journal.Intent || intent.Goal != goal || intent.Generation.ID != instance ||
		intent.Generation.Process != generation.Process || intent.Generation.Binary != generation.Binary || intent.Generation.SHA != generation.SHA {
		return nil, errors.Join(errors.New("original legacy retirement intent changed"), err)
	}
	budget, err := native.budget(root)
	if err != nil {
		return nil, err
	}
	contexts, commits, err := readSettledRetirement(ctx, root, generation, pool.Owners, budget)
	if err != nil || !reflect.DeepEqual(contexts, intent.SettledOwners) {
		return nil, errors.Join(errors.New("original legacy settled contexts differ from the retirement intent"), err)
	}
	fence := admission.EmptyResidentRetirementFence{HostRoot: root, Generation: instance,
		Intent: admission.MachineSettlementFile(journal.Intent), Inventory: admission.MachineSettlementFile(intent.Inventory)}
	if _, err = budget.ReadSettledResidentRetirement(*generation.Preparation, fence, contexts); err != nil {
		return nil, err
	}
	if gone, err := native.absent(generation.Process); err != nil {
		return nil, err
	} else if gone {
		if _, err = readResidentExitWitness(root, generation); err != nil {
			return nil, err
		}
		return commits, nil
	}
	path := filepath.Join(root, "empty-retirement-cooperative-exit.json")
	var shutdown loopruntime.OpenShellRetiredActor
	if _, err = loopruntime.ReadSessionReadbackFile(path, &shutdown); !os.IsNotExist(err) {
		if err != nil || !intent.Native.SameGeneration(shutdown.Process) || shutdown.ControlMethod != "term" && shutdown.ControlMethod != "exit-observed" {
			return nil, errors.Join(errors.New("original cooperative shutdown intent differs"), err)
		}
		// A sent shutdown is a readback-only wait, even when the RPC timed out.
		return nil, nil
	}
	native.legacyRoutingExit = true
	raw, identity, err := residentRetirementResources(ctx, root, generation, native, true)
	if err != nil || !intent.Native.SameGeneration(identity) {
		return nil, errors.Join(errors.New("original legacy Host is not positively empty"), err)
	}
	var resources struct {
		RollingError string `json:"rolling_error"`
	}
	if err = json.Unmarshal(raw, &resources); err != nil || resources.RollingError != legacyCompletedRoutingExitError {
		return nil, err
	}
	if !apply {
		return commits, nil
	}
	shutdown.Process = identity
	if err = retireMaintenanceActor(ctx, &shutdown, false, func() error {
		raw, err := json.Marshal(shutdown)
		if err != nil {
			return err
		}
		return filex.WriteFileAtomicDurable(path, raw)
	}); err != nil {
		return nil, err
	}
	current, err := readHostPool(root)
	if err != nil {
		return nil, err
	}
	exited := current.Generations[instance]
	if current.Active != "" || exited.Process != generation.Process {
		return nil, errors.New("original Host generation changed after cooperative shutdown")
	}
	if _, err = readResidentExitWitness(root, exited); err != nil {
		return nil, err
	}
	return commits, nil
}
