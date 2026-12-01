package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"

	"github.com/BurntSushi/toml"
	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/filex"
	"github.com/poteto/noodle/internal/lockfile"
	"github.com/poteto/noodle/internal/procx"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree/archive"
)

const legacyCompletedColdPhase = "legacy-completed-settlement"

// The installed native fixture verified that this driver restores the exact
// stopped sandbox without launching compute and can delete it after reopening.
const legacyColdQualifiedDriver = "ff4d9a9ebd22b26b6fba23345414641150d3178f24bea4d8f3cdc0336cccd8da"

type legacyColdResources struct {
	Protocol  string              `json:"protocol"`
	PID       int                 `json:"host_pid"`
	Instance  string              `json:"host_instance_id"`
	Root      string              `json:"host_root"`
	Directory string              `json:"host_dir"`
	Binary    string              `json:"binary_path"`
	SHA       string              `json:"binary_sha256"`
	Contexts  *int                `json:"contexts"`
	Resources *admission.Snapshot `json:"resources"`
	Residents *struct {
		Records []admission.Resident `json:"records"`
		Error   *string              `json:"error"`
	} `json:"residents"`
}

func readLegacyColdResources(ctx context.Context, r legacyCompletedCheckout) (legacyColdResources, error) {
	var evidence legacyColdResources
	raw, err := nativeHostRPC(ctx, r.owner.GenerationDir, hostRequest{Operation: "resources"})
	if err != nil {
		return evidence, err
	}
	if err = json.Unmarshal(raw, &evidence); err != nil {
		return evidence, err
	}
	g := r.generation
	if evidence.Protocol != hostProtocol || evidence.Root != r.owner.HostRoot || evidence.Directory != g.Directory ||
		evidence.PID != g.Process.PID || evidence.Instance != g.ID || evidence.Binary != g.Binary || evidence.SHA != g.SHA ||
		evidence.Contexts == nil || evidence.Resources == nil || evidence.Resources.Active != 0 ||
		evidence.Resources.UnresolvedResidents != 0 || evidence.Residents == nil || evidence.Residents.Error != nil ||
		evidence.Residents.Records == nil || len(evidence.Residents.Records) != 1 {
		return evidence, errors.New("original dedicated Host resource scope is unresolved")
	}
	return evidence, nil
}

func legacyColdProfile(root string) (loopruntime.OpenShellProfile, loopruntime.SessionReadbackFileRef, error) {
	var profile loopruntime.OpenShellProfile
	materialized, err := loopruntime.ReadGoalOpenShellProfile(root)
	if err != nil {
		return profile, loopruntime.SessionReadbackFileRef{}, err
	}
	profile, err = loopruntime.LoadOpenShellProfile(materialized.Profile.Path)
	if err != nil {
		return profile, loopruntime.SessionReadbackFileRef{}, err
	}
	profile.Gateway.ControlRoot = root
	if err = loopruntime.VerifyRetiredGoalVMStorage(root, materialized.Profile, materialized.Template); err != nil {
		return profile, loopruntime.SessionReadbackFileRef{}, err
	}
	var config struct {
		OpenShell struct {
			Drivers struct {
				VM struct {
					Directory string `toml:"driver_dir"`
				} `toml:"vm"`
			} `toml:"drivers"`
		} `toml:"openshell"`
	}
	if _, err = toml.DecodeFile(profile.Gateway.Binding.ConfigSource, &config); err != nil {
		return profile, loopruntime.SessionReadbackFileRef{}, err
	}
	base := config.OpenShell.Drivers.VM.Directory
	if !filepath.IsAbs(base) {
		return profile, loopruntime.SessionReadbackFileRef{}, errors.New("original VM driver path is unavailable")
	}
	driver, err := legacyColdDriverRef(filepath.Join(base, "openshell-driver-vm"))
	if err != nil || driver.SHA256 != legacyColdQualifiedDriver {
		return profile, driver, errors.Join(errors.New("original VM driver has no verified stopped-reopen capability"), err)
	}
	return profile, driver, nil
}

func legacyColdDriverRef(path string) (loopruntime.SessionReadbackFileRef, error) {
	var ref loopruntime.SessionReadbackFileRef
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return ref, errors.Join(errors.New("original VM driver path is not canonical"), err)
	}
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Mode().Perm()&0111 == 0 {
		return ref, errors.Join(errors.New("original VM driver is unavailable"), err)
	}
	digest, err := archive.FileHash(path)
	if err != nil {
		return ref, err
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return ref, errors.Join(errors.New("original VM driver changed during readback"), err)
	}
	return loopruntime.SessionReadbackFileRef{Path: path, SHA256: digest}, nil
}

func legacyColdSandbox(r legacyCompletedCheckout, profile loopruntime.OpenShellProfile) (string, error) {
	var custody loopruntime.OpenShellCustodyState
	_, err := loopruntime.ReadSessionReadbackFile(filepath.Join(profile.Gateway.Binding.StateRoot, "owner.json"), &custody)
	if err != nil {
		return "", err
	}
	if custody.ControlRoot != r.owner.HostRoot || custody.Binding != profile.Gateway.Binding || custody.Blocked != "" ||
		len(custody.Records) != 1 || len(custody.PendingRetained) != 0 {
		return "", errors.New("original dedicated OpenShell custody is unresolved")
	}
	record := custody.Records[0]
	sandbox := record.Worker.Identity.Sandbox.SandboxID
	if sandbox == "" || record.Task.OrderID != r.checkout.Session.OrderID || record.Task.SessionID != r.checkout.Session.SessionID ||
		record.Stopped == nil || !record.StopAcknowledged || record.Worker.StopPending {
		return "", errors.New("original accepted sandbox has no recorded stopped boundary")
	}
	return sandbox, nil
}

func legacyColdJournal(r legacyCompletedCheckout) string {
	return filepath.Join(r.owner.GenerationDir, "legacy-completed-detach")
}

func legacyColdBootstrap(r legacyCompletedCheckout, executable string) (bool, error) {
	marker, err := readHostBootstrap(r.owner.HostRoot)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if marker.Phase != legacyCompletedColdPhase || marker.Target != executable || marker.Source.ID != r.generation.ID ||
		marker.Source.Process != r.generation.Process || len(marker.Tasks) != 1 ||
		marker.Tasks[0].Request.RequestID != r.owner.Original.RequestID || marker.Tasks[0].RequestFile != r.owner.Request.Path {
		return false, errors.New("another original maintenance epoch is present")
	}
	ref, err := hostReadbackBinaryRef(marker.Target)
	if err != nil || ref.SHA256 != marker.TargetSHA {
		return false, errors.Join(errors.New("original compatible executor changed"), err)
	}
	return true, nil
}

func beginLegacyColdBootstrap(ctx context.Context, r legacyCompletedCheckout, executable string) error {
	var binding hostRequestBinding
	request, err := loopruntime.ReadSessionReadbackFile(r.owner.Request.Path, &binding)
	if err != nil || request != r.owner.Request {
		return errors.Join(errors.New("original immutable native admission changed"), err)
	}
	ref, err := hostReadbackBinaryRef(executable)
	if err != nil {
		return err
	}
	identity, err := legacyProcessIdentity(ctx, r.generation.Process.PID, r.generation.Binary)
	if err != nil {
		return err
	}
	if err = loopruntime.VerifySessionReadbackFiles(r.sources); err != nil {
		return err
	}
	marker := hostBootstrap{Schema: 1, Phase: legacyCompletedColdPhase, Target: ref.Path, TargetSHA: ref.SHA256,
		Source: r.generation, ProcessIdentity: identity,
		Tasks: []hostBootstrapTask{{Original: r.owner.Original, Request: binding, RequestFile: r.owner.Request.Path, PauseConfirmed: true}}}
	return saveHostBootstrap(r.owner.HostRoot, marker)
}

func legacyColdBudget(r legacyCompletedCheckout, profile loopruntime.OpenShellProfile) (*admission.Budget, error) {
	budget, err := preparationBudget(hostMachineGenerationOwner(r.owner.HostRoot, r.generation.ID))
	if err != nil {
		return nil, err
	}
	if err = budget.BindSharedQuota(filepath.Join(r.owner.HostRoot, "quota"), r.generation.ID); err != nil {
		return nil, err
	}
	budget.Register(r.owner.Current.ContextID)
	budget.BindResourceSource(r.owner.Current.ContextID, "openshell", func(runtime string) (admission.ResourceClaim, error) {
		if runtime != "openshell" {
			return admission.ResourceClaim{}, errors.New("original settlement runtime changed")
		}
		return loopruntime.OpenShellPreparedWorkerResourceClaim(profile, r.planned...)
	})
	return budget, nil
}

func legacyColdLease(budget *admission.Budget, r legacyCompletedCheckout) (admission.MachineSessionLease, error) {
	rows, err := budget.MachineSessionLeases(r.owner.Current.ContextID, r.app.Root)
	if err != nil {
		return admission.MachineSessionLease{}, err
	}
	if len(rows) != 1 || rows[0].Binding == nil || rows[0].Binding.SessionID != r.checkout.Session.SessionID ||
		rows[0].Binding.OrderID != r.checkout.Session.OrderID || rows[0].ID != r.owner.Current.ContextID {
		return admission.MachineSessionLease{}, errors.New("exact original completed machine lease unavailable")
	}
	return rows[0], nil
}

func legacyColdOriginalExited(r legacyCompletedCheckout, resource legacyColdResources, profile loopruntime.OpenShellProfile) (bool, error) {
	resident := resource.Residents.Records[0]
	if *resource.Contexts != 0 || resource.Resources.Residents != 0 || resource.Resources.Allocations != 0 ||
		resident.State != "exited" || len(resident.Contexts) != 0 || resident.ForceAfterGrace || resident.ForceRequested != "" {
		return false, nil
	}
	if resident.PID <= 1 || resident.ProcessGroup != resident.PID {
		return false, errors.New("original Gateway process-group evidence is incomplete")
	}
	absent, err := (procx.ProcessRecord{PID: resident.ProcessGroup}).GroupAbsent()
	if err != nil || !absent {
		return false, err
	}
	for _, child := range resident.ObservedDescendants {
		if child.ProcessGroup == resident.ProcessGroup {
			continue
		}
		if child.ProcessGroup <= 1 {
			return false, errors.New("original Gateway child has no verified process group")
		}
		absent, err = (procx.ProcessRecord{PID: child.ProcessGroup}).GroupAbsent()
		if err != nil || !absent {
			return false, err
		}
	}
	lock, err := lockfile.TryLockExisting(filepath.Join(profile.Gateway.Binding.StateRoot, "owner.lock"))
	if err != nil {
		var busy *lockfile.AlreadyLockedError
		if errors.As(err, &busy) {
			return false, nil
		}
		return false, err
	}
	return true, lock.Close()
}

func legacyColdRetirementNext(executable string, goal loopruntime.SessionReadbackFileRef, instance string) map[string]any {
	return map[string]any{"owner": "noodle.swap-manager", "operation": "completed_host_retirement_readback",
		"argv": []string{executable, "host", "retire-completed", "--goal-file", goal.Path, "--expected-host-instance", instance}}
}

func readLegacyColdSettled(ctx context.Context, r legacyCompletedCheckout) bool {
	pool, err := readHostPool(r.owner.HostRoot)
	if err != nil || r.generation.Preparation == nil || len(pool.Owners) != 1 {
		return false
	}
	budget, err := existingRetirementBudget(r.owner.HostRoot + "/resident")
	if err != nil {
		return false
	}
	_, commits, err := readSettledRetirement(ctx, r.owner.HostRoot, r.generation, pool.Owners, budget)
	return err == nil && len(commits) == 1 && commits[0] == r.checkout.Expected.Head
}

func settleLegacyCompletedHost(ctx context.Context, project, request, instance string, apply bool) (map[string]any, error) {
	result := map[string]any{"schema": 1, "owner": "noodle.swap-manager", "status": "unknown_effect", "effects": []string{}}
	r, err := readLegacyCompletedCheckoutSource(ctx, project, request, instance, true)
	if err != nil {
		return result, err
	}
	result["host_root"], result["host_instance_id"], result["request"] = r.owner.HostRoot, instance, r.owner.Request
	archiveEvidence, err := r.archiveReadback()
	if err != nil || archiveEvidence == nil {
		return result, errors.Join(errors.New("original signed completed checkout reclamation required"), err)
	}
	result["archive"], result["code"] = archiveEvidence, r.checkout.Expected
	paused, err := observeCompletedCheckoutPause(r.runtime, filepath.Join(r.runtime, "completed-checkout-repair-pause.json"))
	if err != nil || !paused {
		return result, errors.Join(errors.New("original completed checkout dispatch hold required"), err)
	}
	profile, driver, err := legacyColdProfile(r.owner.HostRoot)
	if err != nil {
		return result, err
	}
	result["driver"] = driver
	sandbox, err := legacyColdSandbox(r, profile)
	if err != nil {
		return result, err
	}
	result["sandbox_id"] = sandbox
	resources, err := readLegacyColdResources(ctx, r)
	if err != nil {
		return result, err
	}
	if resources.Resources.MachineCapacity == nil || resources.Resources.MachineCapacity.Policy != admission.MachineAdmissionPolicy ||
		resources.Resources.MachineCapacity.Reason != "original machine reclamation source missing: checkout_packet" {
		return result, errors.New("original legacy ledger incompatibility is unproved")
	}
	budget, err := legacyColdBudget(r, profile)
	if err != nil {
		return result, err
	}
	goal := loopruntime.SessionReadbackFileRef{Path: r.task.Source.Bindings["goal_path"], SHA256: r.task.Source.Bindings["goal_sha256"]}
	if err = loopruntime.VerifySessionReadbackFiles(map[string]loopruntime.SessionReadbackFileRef{"goal": goal}); err != nil {
		return result, err
	}
	executable, err := os.Executable()
	if err != nil {
		return result, err
	}
	read := []string{executable, "--project-dir", project, "host", "cleanup", "--request-file", request, "--instance-id", instance, "--settle-legacy-completed"}
	next := map[string]any{"owner": "noodle.swap-manager", "operation": "settle_legacy_completed", "argv": append(append([]string(nil), read...), "--apply")}
	readback := map[string]any{"owner": "noodle.swap-manager", "operation": "read_legacy_completed_settlement", "argv": read}
	result["next"] = readback
	directory := legacyColdJournal(r)
	started, err := legacyColdBootstrap(r, executable)
	if err != nil {
		return result, err
	}
	if started && r.owner.Current.ContextState == "detached" && readLegacyColdSettled(ctx, r) {
		result["status"], result["next"] = "original_worker_settled", legacyColdRetirementNext(executable, goal, instance)
		return result, nil
	}
	lease, err := legacyColdLease(budget, r)
	if err != nil {
		return result, err
	}
	if r.owner.Current.ContextState == "active" {
		resident := resources.Residents.Records[0]
		if *resources.Contexts != 1 || resources.Resources.Residents != 1 || resources.Resources.Allocations != 1 ||
			resident.State != "running" || len(resident.Contexts) != 1 || resident.Contexts[0] != r.owner.Current.ContextID ||
			len(resident.ConsumerLeases) != 0 || resident.ForceAfterGrace {
			return result, errors.New("original Gateway has foreign or unresolved users")
		}
	} else if !started {
		return result, errors.New("original completed settlement has no matching maintenance epoch")
	}
	if r.owner.Current.ContextState == "detached" {
		intent := filepath.Join(directory, "gateway-open-intent.json")
		_, intentErr := os.Lstat(intent)
		if intentErr != nil && !os.IsNotExist(intentErr) {
			return result, intentErr
		}
		if intentErr == nil {
			if _, receiptErr := os.Lstat(filepath.Join(directory, "vm-retirement.json")); receiptErr != nil {
				return result, errors.Join(errors.New("original Gateway reopen effect is unknown; no repeat"), receiptErr)
			}
		}
	}
	if !apply {
		result["status"], result["next"] = "eligible", next
		return result, nil
	}
	lock, err := lockfile.TryLock(filepath.Join(r.owner.HostRoot, "maintenance.lock"))
	if err != nil {
		return result, err
	}
	defer lock.Close()
	if err = os.MkdirAll(directory, 0700); err != nil {
		return result, err
	}
	fresh, err := readLegacyCompletedCheckoutSource(ctx, project, request, instance, true)
	if err != nil || !reflect.DeepEqual(r.sources, fresh.sources) || !r.kernel.SameGeneration(fresh.kernel) {
		return result, errors.Join(errors.New("original completed handoff changed before apply"), err)
	}
	started, err = legacyColdBootstrap(fresh, executable)
	if err != nil {
		return result, err
	}
	detachIntent := filepath.Join(directory, "detach-intent.json")
	if fresh.owner.Current.ContextState == "active" {
		if _, statErr := os.Lstat(detachIntent); os.IsNotExist(statErr) {
			if _, err = fresh.originalCleanup(ctx); err != nil {
				return result, err
			}
		} else if statErr != nil {
			return result, statErr
		}
	}
	if !started {
		if err = beginLegacyColdBootstrap(ctx, fresh, executable); err != nil {
			return result, err
		}
		result["effects"] = []string{"original_admission_fenced"}
	}
	// Keep the original pool socket stable. The durable bootstrap phase is the
	// native client's admission fence. Replacing that socket can strand the old
	// actor's cooperative exit when its repair races with final pool fencing.
	if fresh.owner.Current.ContextState == "active" {
		req := bootstrapTaskRequest(hostBootstrapTask{Original: fresh.owner.Current})
		req.Operation = "detach"
		detached, err := legacyDetachOnce(ctx, fresh.owner.GenerationDir, detachIntent, req)
		if err != nil || detached.Status != "ok" || detached.ContextState != "detached" || detached.TerminalCause != loop.TerminalMigrationDetach {
			return result, errors.Join(errors.New("original normal detach requires fresh native readback"), err)
		}
		result["status"], result["next"] = "waiting_original_gateway_exit", next
		result["effects"] = append(result["effects"].([]string), "original_completed_context_detached")
		return result, nil
	}
	resources, err = readLegacyColdResources(ctx, fresh)
	if err != nil {
		return result, err
	}
	closed, err := legacyColdOriginalExited(fresh, resources, profile)
	if err != nil || !closed {
		if err == nil {
			result["status"], result["next"] = "waiting_original_gateway_exit", next
		}
		return result, err
	}
	return applyLegacyColdSettlement(ctx, result, fresh, profile, sandbox, directory, budget, lease, goal, executable)
}

func writeLegacyColdRecord(path string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if previous, err := os.ReadFile(path); err == nil {
		if string(previous) != string(raw) {
			return errors.New("original completed handoff record changed")
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return filex.WriteFileAtomicDurable(path, raw)
}

func applyLegacyColdSettlement(ctx context.Context, result map[string]any, r legacyCompletedCheckout,
	profile loopruntime.OpenShellProfile, sandbox, directory string, budget *admission.Budget,
	lease admission.MachineSessionLease, goal loopruntime.SessionReadbackFileRef, executable string,
) (map[string]any, error) {
	var observed loopruntime.CleanupSessionReadback
	path := filepath.Join(directory, "vm-retirement.json")
	if _, err := loopruntime.ReadSessionReadbackFile(path, &observed); os.IsNotExist(err) {
		intent := filepath.Join(directory, "gateway-open-intent.json")
		if _, err = os.Lstat(intent); !os.IsNotExist(err) {
			return result, errors.Join(errors.New("original Gateway reopen effect is unknown; no repeat"), err)
		}
		accounting, err := admission.OpenResidents(directory)
		if err != nil {
			return result, err
		}
		accounting.BindBudget(budget)
		gateway, err := loopruntime.NewOpenShellGateway(accounting, budget, profile.Gateway)
		if gateway != nil {
			defer gateway.Close()
		}
		if err != nil {
			return result, err
		}
		runtime, err := loopruntime.NewOpenShellRuntime(loopruntime.OpenShellRuntimeConfig{RuntimeDir: r.runtime,
			ContextID: r.owner.Current.ContextID, Gateway: gateway, Profile: profile, MaxConcurrent: 1})
		if err != nil {
			return result, err
		}
		if err = writeLegacyColdRecord(intent, map[string]any{"instance": r.generation.ID, "sandbox_id": sandbox, "request": r.owner.Request}); err != nil {
			return result, err
		}
		observed, err = runtime.RecoverCompletedSessionAfterDetach(ctx, r.checkout.Session, r.app.Root, sandbox)
		if err != nil {
			return result, err
		}
		if err = writeLegacyColdRecord(path, observed); err != nil {
			return result, err
		}
	} else if err != nil {
		return result, err
	}
	proof, err := r.checkout.MachineReclamation(r.policy, *lease.Binding, observed)
	if err != nil {
		return result, err
	}
	witness := legacyCompletedDetachWitness{Schema: 1, Request: r.owner.Request, Receipt: r.owner.Current,
		Process: r.generation.Process, Binding: *lease.Binding, CheckoutOperation: proof.CheckoutOperation}
	witnessPath := filepath.Join(directory, r.owner.Current.RequestID+".json")
	if err = writeLegacyColdRecord(witnessPath, witness); err != nil {
		return result, err
	}
	ref, err := loopruntime.ReadSessionReadbackFile(witnessPath, nil)
	if err != nil {
		return result, err
	}
	proof.Sources[legacyCompletedDetachRole] = admission.MachineSettlementFile(ref)
	if err = budget.SettleMachineSession(lease, proof); err != nil {
		return result, err
	}
	result["status"], result["effects"] = "original_worker_settled", []string{"original_vm_retired", "original_worker_lease_settled"}
	result["next"] = legacyColdRetirementNext(executable, goal, r.generation.ID)
	return result, nil
}
