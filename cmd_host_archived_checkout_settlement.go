package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"time"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/lockfile"
	"github.com/poteto/noodle/internal/procx"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
)

func verifyArchivedHostReservations(s archivedCheckoutSource, expected []string) error {
	observed, err := admission.ReadMachineHostReservations(s.machine, s.binding.HostRoot)
	slices.Sort(expected)
	if err != nil || !slices.Equal(expected, observed) {
		return errors.Join(errors.New("original archived Host has missing or unrelated machine reservations"), err)
	}
	return nil
}

func (p archivedCheckoutRetirement) releasedOwner(hold, state string) hostTaskOwner {
	o := p.OwnerBefore
	o.State, o.ControllerOnly, o.MaintenanceHold = state, true, hold
	o.Current.ContextState, o.Current.TerminalCause = "detached", loop.TerminalMigrationDetach
	if state == "ready" {
		o.RoundState = &loop.HostContinuation{Mode: p.LoopMode, DispatchState: loop.StatePaused}
	}
	return o
}

func finishArchivedCheckoutRetirement(ctx context.Context, p archivedCheckoutRetirement, intent loopruntime.SessionReadbackFileRef, s archivedCheckoutSource,
	result map[string]any, apply bool, next func(bool)) (map[string]any, error) {
	root := s.binding.HostRoot
	hold := archivedCheckoutRetirementHold + intent.SHA256
	requestID := p.OwnerBefore.Current.RequestID
	current := s.pool.Owners[requestID]
	_, released, err := readArchivedReleaseAttempts(p, intent)
	if err != nil || !released {
		return result, errors.Join(errors.New("original archived release offer is missing"), err)
	}
	terminal, err := releaseMarker(intent.Path+".terminal-offer", intent.SHA256)
	if err != nil {
		return result, err
	}
	expected := p.releasedOwner(hold, current.State)
	// A prior binary's round reconciliation may retain the actual detached
	// round while copying its receipt into terminal state. This is distinct
	// from the transient terminal state preceding publication of that round.
	if current.State == "terminal" && !terminal {
		if current.RoundState == nil {
			result["status"] = "waiting_original_release"
			next(false)
			return result, nil
		}
		expected.RoundState = p.releasedOwner(hold, "ready").RoundState
	}
	if !sameArchivedHostState(current, expected) {
		return result, errors.New("original archived owner does not match its held normal exit")
	}
	original := rejectedReviewReleasePlan{
		OwnerBefore: p.OwnerBefore, Generation: p.Generation, Host: p.Host, Gateway: p.Gateway, Resident: p.Resident,
	}
	originalExit, err := readOriginalGatewayNormalExit(original)
	if err == nil && s.pool.Active == p.Generation.ID {
		_, identity, resourceErr := residentRetirementResources(ctx, root, p.Generation, nativeEmptyHostRetirement(), true)
		if resourceErr != nil || !p.Host.Process.SameGeneration(identity) {
			err = errors.Join(errors.New("original archived Host zero-context readback unavailable"), resourceErr)
		}
	}
	if err != nil {
		result["status"] = "waiting_original_gateway_exit"
		next(false)
		return result, err
	}
	sources := maps.Clone(s.checkout.Sources)
	sources["original_gateway_normal_wait"] = originalExit
	sources["retirement_intent"] = intent
	result["original_gateway_exit"] = originalExit

	maintenanceOffer := intent.Path + ".maintenance-offer"
	offered, err := releaseMarker(maintenanceOffer, intent.SHA256)
	if err != nil {
		return result, err
	}
	if !offered {
		result["status"] = "eligible_for_vm_retirement"
		next(true)
		if !apply {
			return result, nil
		}
		if err := verifyArchivedHostReservations(s, []string{p.Lease.ID, p.Generation.Preparation.ID}); err != nil {
			return result, err
		}
		if err = runArchivedMaintenance(ctx, p, intent, s, sources); err != nil {
			// An offer bound to the native launch is readback-only. A refused
			// preflight leaves no offer and can be checked again after the lock clears.
			if sent, readErr := releaseMarker(maintenanceOffer, intent.SHA256); readErr != nil || sent {
				result["status"] = "waiting_maintenance_readback"
				next(false)
			}
			return result, err
		}
	}
	maintenance, err := readArchivedMaintenance(p, intent, s, sources)
	if err != nil {
		result["status"] = "waiting_maintenance_readback"
		next(false)
		return result, err
	}
	custody := maintenance.Sources["native_custody"]
	proof, err := s.checkout.MachineReclamation(*p.Lease.Binding, maintenance.Retirements[p.Lease.Binding.RetryCount], custody)
	if err != nil {
		return result, err
	}
	for _, role := range []string{"original_gateway_normal_wait", "retirement_intent", "maintenance_before", "maintenance_exit"} {
		proof.Sources[role] = admission.MachineSettlementFile(maintenance.Sources[role])
	}
	settled, err := admission.ReadArchivedCheckoutMachineSettlement(s.machine, p.Lease, proof)
	if err != nil {
		return result, err
	}
	result["vm_retirements"], result["maintenance_sources"] = maintenance.Retirements, maintenance.Sources
	if !settled {
		result["status"] = "eligible_for_lease_settlement"
		next(true)
		if !apply {
			return result, nil
		}
		budget, err := archivedRetirementBudget(p, s)
		if err != nil {
			return result, err
		}
		writeErr := budget.SettleMachineSession(p.Lease, proof)
		settled, err = admission.ReadArchivedCheckoutMachineSettlement(s.machine, p.Lease, proof)
		if !settled || err != nil {
			return result, errors.Join(errors.New("original worker settlement remains unread"), writeErr, err)
		}
	}
	result["settled_lease_id"] = p.Lease.ID

	if current.RoundState != nil {
		result["status"] = "eligible_for_host_retirement"
		next(true)
		if !apply {
			return result, nil
		}
		if err = saveHostStorageBytes(intent.Path+".terminal-offer", []byte(intent.SHA256)); err != nil {
			return result, err
		}
		if err = updateHostPool(root, func(pool *hostPool) error {
			if _, err := p.generation(*pool); err != nil {
				return err
			}
			if !sameArchivedHostState(pool.Owners[requestID], expected) {
				return errors.New("original ready owner changed before terminal sealing")
			}
			pool.Owners[requestID] = p.releasedOwner(hold, "terminal")
			return nil
		}); err != nil {
			return result, err
		}
	}
	scope := func(pool hostPool) (hostGeneration, error) {
		g, err := p.generation(pool)
		if err != nil {
			return g, err
		}
		if !sameArchivedHostState(pool.Owners[requestID], p.releasedOwner(hold, "terminal")) {
			return g, errors.New("original closed archived owner changed before controller retirement")
		}
		return g, nil
	}
	var controller rejectedReviewRoundRelease
	if apply {
		controller, err = retireOriginalController(ctx, root, p.Host, p.Gateway, scope, intent, nil, nil, controller)
	} else {
		controller, err = readRetiringController(root, p.Host, p.Gateway, scope, nil, nil, controller)
	}
	if err != nil {
		return result, err
	}
	result["status"] = controller.Status
	if controller.Status != "source_host_retired" {
		next(true)
		return result, nil
	}
	result["source_exit"] = controller.SourceExit
	fence, err := lockfile.TryLockExisting(filepath.Join(root, "pool.lock"))
	if err != nil {
		return result, err
	}
	defer fence.Close()
	remaining, err := reclaimFailedReviewRuntimeStorage(root, p.Generation.ID, s.reservation.Profile, s.reservation.Template, custody, apply, func() error {
		if !fence.HoldsExisting(filepath.Join(root, "pool.lock")) {
			return errors.New("original archived controller fence changed")
		}
		observed, err := readRetiringController(root, p.Host, p.Gateway, scope, nil, nil, rejectedReviewRoundRelease{})
		if err != nil || observed.Status != "source_host_retired" {
			return errors.Join(errors.New("original archived controller retirement not verified"), err)
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	if remaining {
		result["status"] = "eligible_for_runtime_storage_reclamation"
		next(true)
		return result, nil
	}
	result["status"], result["source_generated_disk_bytes"] = "retired", 0
	result["source_process_count"], result["source_rss_bytes"] = 0, 0
	delete(result, "next")
	return result, nil
}

func archivedRetirementBudget(p archivedCheckoutRetirement, s archivedCheckoutSource) (*admission.Budget, error) {
	budget, err := preparationBudget(p.Lease.Owner)
	if err != nil {
		return nil, err
	}
	if err := budget.BindSharedQuota(filepath.Join(s.binding.HostRoot, "quota"), p.Generation.ID); err != nil {
		return nil, err
	}
	budget.BindResourceSource(p.Lease.ContextID, "openshell", func(runtime string) (admission.ResourceClaim, error) {
		if runtime != "openshell" {
			return admission.ResourceClaim{}, errors.New("original archived worker profile differs")
		}
		return loopruntime.OpenShellPreparedWorkerResourceClaim(s.profile, s.roots...)
	})
	return budget, nil
}

func runArchivedMaintenance(ctx context.Context, p archivedCheckoutRetirement, intent loopruntime.SessionReadbackFileRef, s archivedCheckoutSource,
	sources map[string]loopruntime.SessionReadbackFileRef) error {
	if err := verifyOfflineHostGrowth(s.binding.HostRoot); err != nil {
		return err
	}
	directory := intent.Path + ".maintenance"
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	residents, err := admission.OpenResidents(directory)
	if err != nil {
		return err
	}
	rows, err := residents.Snapshot()
	if err != nil || len(rows) != 0 {
		return errors.Join(errors.New("original archived maintenance resident already recorded"), err)
	}
	budget, err := archivedRetirementBudget(p, s)
	if err != nil {
		return err
	}
	maintContext := "archived-checkout-maintenance-" + intent.SHA256
	budget.Register(maintContext)
	defer budget.Unregister(maintContext)
	gateway, err := loopruntime.NewOpenShellGateway(residents, budget, s.profile.Gateway)
	if err != nil {
		if gateway != nil {
			return errors.Join(err, gateway.Close())
		}
		return err
	}
	opened := gateway.AcquireArchivedCheckoutMaintenance(ctx, s.profile, maintContext, p.sessions(), sources, func() error {
		if err := verifyOfflineHostGrowth(s.binding.HostRoot); err != nil {
			return err
		}
		return saveHostStorageBytes(intent.Path+".maintenance-offer", []byte(intent.SHA256))
	})
	rows, err = residents.Snapshot()
	if err != nil || len(rows) != 1 {
		if len(rows) == 0 && opened != nil && err == nil {
			return errors.Join(opened, gateway.Close())
		}
		return errors.Join(opened, err, gateway.Close(), errors.New("original archived maintenance Gateway resident unavailable"))
	}
	before := rows[0]
	if opened == nil {
		binary, err := hostReadbackBinaryRef(s.profile.Gateway.Resident.Argv[0])
		if err != nil || binary != p.Gateway.Binary {
			opened = errors.Join(errors.New("original archived maintenance Gateway binary differs"), err)
		} else {
			actor, err := observeSessionActor(before.PID, binary)
			if err != nil || actor.Process.ParentPID != os.Getpid() || actor.Process.Group != before.ProcessGroup {
				opened = errors.Join(errors.New("original archived maintenance Gateway ancestry differs"), err)
			} else {
				record := rejectedReviewMaintenanceBefore{Schema: 1, Release: intent, Resident: before, Gateway: actor, Sources: sources}
				_, opened = saveArchivedRetirementRecord(intent.Path+".maintenance-before", record)
			}
		}
	}
	if opened == nil {
		_, opened = gateway.RetireArchivedCheckoutSessions(ctx, s.profile, maintContext, s.binding.Current.ContextID,
			s.runtime, s.binding.Current.ProjectDir, p.sessions(), sources)
	}
	_, stopErr := gateway.Release(maintContext)
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	waitErr := residents.WaitClosed(drain)
	return errors.Join(opened, stopErr, waitErr, gateway.Close())
}

func readArchivedMaintenance(p archivedCheckoutRetirement, intent loopruntime.SessionReadbackFileRef, s archivedCheckoutSource,
	sources map[string]loopruntime.SessionReadbackFileRef) (rejectedReviewMaintenanceReceipt, error) {
	result := rejectedReviewMaintenanceReceipt{Schema: 1, Release: intent}
	var before rejectedReviewMaintenanceBefore
	begin, err := loopruntime.ReadSessionReadbackFile(intent.Path+".maintenance-before", &before)
	if err != nil || before.Schema != 1 || before.Release != intent || before.Resident.ForceAfterGrace ||
		before.Resident.PID != before.Gateway.Process.PID || before.Resident.ProcessGroup != before.Gateway.Process.Group ||
		before.Gateway.Binary != p.Gateway.Binary || !reflect.DeepEqual(before.Sources, sources) {
		return result, errors.Join(errors.New("original archived maintenance start remains unread"), err)
	}
	var final map[string]admission.Resident
	exit, err := loopruntime.ReadSessionReadbackFile(filepath.Join(intent.Path+".maintenance", "residents.json"), &final)
	if err != nil || len(final) != 1 || final[before.Resident.ID].StopRequested == "" {
		return result, errors.Join(errors.New("original archived maintenance normal exit remains unread"), err)
	}
	if err = admission.VerifyResidentNormalExit(before.Resident, final[before.Resident.ID]); err != nil {
		return result, err
	}
	if gone, err := procx.ObserveNativeExit(before.Gateway.Process); err != nil || !gone {
		return result, errors.Join(errors.New("original archived maintenance Gateway still present or unknown"), err)
	}
	if absent, err := procx.ProcessGroupAbsent(before.Gateway.Process.Group); err != nil || !absent {
		return result, errors.Join(errors.New("original archived maintenance Gateway process group remains unresolved"), err)
	}
	custody, err := loopruntime.ObserveRetiredGoalVMCustody(s.binding.HostRoot, s.reservation.Profile, s.reservation.Template)
	if err != nil {
		return result, err
	}
	for _, attempt := range p.Attempts {
		row, err := loopruntime.ReadArchivedRetirementReadback(custody, attempt.Session, sources)
		if err != nil {
			return result, fmt.Errorf("original archived VM retirement readback: %w", err)
		}
		result.Retirements = append(result.Retirements, row)
	}
	result.Sources = maps.Clone(sources)
	result.Sources["maintenance_before"], result.Sources["maintenance_exit"], result.Sources["native_custody"] = begin, exit, custody
	return result, loopruntime.VerifySessionReadbackFiles(result.Sources)
}
