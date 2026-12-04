package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/poteto/noodle/config"
	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/execution"
	"github.com/poteto/noodle/internal/lockfile"
	"github.com/poteto/noodle/internal/procx"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
	"github.com/poteto/noodle/worktree/archive"
)

type legacyCompletedCheckout struct {
	owner      *hostOwnerBinding
	generation hostGeneration
	kernel     procx.NativeIdentity
	runtime    string
	app        *worktree.App
	policy     archive.FileRef
	pinnedTool *archive.FileRef
	orderID    string
	checkout   loop.CompletedCheckoutRepair
	sources    map[string]loopruntime.SessionReadbackFileRef
}

func readLegacyCompletedCheckout(ctx context.Context, project, requestFile, instance string, tool, inventory archive.FileRef) (legacyCompletedCheckout, error) {
	var result legacyCompletedCheckout
	if !validPoolID(instance) {
		return result, errors.New("original cleanup instance must be explicit")
	}
	owner, err := readHostOwnerBinding(requestFile)
	if err != nil {
		return result, err
	}
	var binding hostRequestBinding
	request, err := loopruntime.ReadSessionReadbackFile(requestFile, &binding)
	if err != nil || request != owner.Request || binding.Status != "accepted" || binding.RequiredHostInstanceID != instance ||
		owner.Original.ProjectDir != project || owner.Current.ContextState != "active" ||
		owner.Original.HostInstanceID != instance || owner.Current.HostInstanceID != instance ||
		owner.Current.ContextID != owner.Original.ContextID || !owner.Current.CleanupCompleted {
		return result, errors.Join(errors.New("original active completed-cleanup request differs"), err)
	}
	pool, err := readHostPool(owner.HostRoot)
	if err != nil {
		return result, err
	}
	entry := pool.Owners[binding.RequestID]
	g := pool.Generations[instance]
	if pool.Active != instance || g.State != "active" || len(pool.Queue) != 0 || g.Process.PID != owner.Current.HostPID ||
		g.Process.SessionID != instance || g.Process.StartedAt.IsZero() || g.SourceService != nil ||
		entry.State != "owned" || entry.MaintenanceHold != "" || entry.ContextInputs == nil {
		return result, errors.New("original active Host owner is not available for completed checkout repair")
	}
	if err := verifyCompletedCheckoutScope(pool, binding.RequestID, inventory != (archive.FileRef{})); err != nil {
		return result, err
	}
	kernel, err := readCompletedCheckoutKernel(ctx, g)
	if err != nil {
		return result, err
	}
	storage := entry.ContextInputs.StorageRoot
	runtime, err := filepath.EvalSymlinks(filepath.Join(project, ".noodle"))
	if err != nil || !filepath.IsAbs(storage) || runtime != filepath.Join(storage, ".noodle") {
		return result, errors.Join(errors.New("original physical task runtime differs"), err)
	}
	worktrees, err := filepath.EvalSymlinks(filepath.Join(project, ".worktrees"))
	if err != nil || worktrees != filepath.Join(storage, ".worktrees") ||
		filepath.Dir(filepath.Dir(project)) != filepath.Join(owner.HostRoot, "controls") {
		return result, errors.Join(errors.New("original Creator storage differs"), err)
	}
	var control worktree.TaskControl
	controlRef, err := loopruntime.ReadSessionReadbackFile(filepath.Join(filepath.Dir(project), "control.json"), &control)
	if err != nil || control.Schema != 2 || control.Status != "prepared" || control.ControlRoot != project {
		return result, errors.Join(errors.New("original task control differs"), err)
	}
	taskRef, err := loopruntime.ReadSessionReadbackFile(control.Task.Path, nil)
	if err != nil || taskRef.Path != control.Task.Path || taskRef.SHA256 != control.Task.SHA256 {
		return result, errors.Join(errors.New("original task control input changed"), err)
	}
	cfgPath := binding.ConfigPath
	if cfgPath == "" {
		cfgPath = filepath.Join(project, config.DefaultConfigPath)
	}
	cfgRef, err := loopruntime.ReadSessionReadbackFile(cfgPath, nil)
	raw, readErr := readHostRequestConfig(hostRequest{ProjectDir: project, ConfigPath: binding.ConfigPath})
	if err != nil || readErr != nil || cfgRef.SHA256 != binding.ConfigSHA256 || hostDigest(raw) != cfgRef.SHA256 {
		return result, errors.Join(errors.New("original accepted configuration differs"), err, readErr)
	}
	cfg, err := config.Parse(raw)
	if err != nil || len(cfg.Runtime.AdmittedOrders) != 1 ||
		cfg.Runtime.OpenShell.Profile != filepath.Join(owner.HostRoot, "openshell", "profile.json") {
		return result, errors.Join(errors.New("original admitted OpenShell task differs"), err)
	}
	machine, err := admission.DefaultMachineCapacityDirectory()
	if err != nil {
		return result, err
	}
	rows, err := admission.ReadMachinePreparations(machine, control.Preparation)
	if err != nil {
		return result, err
	}
	task := rows[control.Preparation]
	bindings := task.Source.Bindings
	if task.Source.Purpose != "task-preparation" || !task.EffectsPossible || !task.Promoted || task.Closed ||
		task.ContextID != owner.Current.ContextID || task.Runtime != "openshell" || task.OrderID != cfg.Runtime.AdmittedOrders[0] ||
		task.Owner != hostMachineGenerationOwner(owner.HostRoot, instance) || bindings["control_root"] != project ||
		bindings["host_root"] != owner.HostRoot || bindings["task_path"] != taskRef.Path || bindings["task_sha256"] != taskRef.SHA256 ||
		bindings["execution_binary"] != g.Binary+"/"+g.SHA {
		return result, errors.New("original admitted task preparation differs")
	}
	var roots []string
	if json.Unmarshal([]byte(bindings["planned_roots"]), &roots) != nil || len(roots) < 4 || roots[3] != storage {
		return result, errors.New("original task preparation archive storage differs")
	}
	policy, err := exitedArchivePolicyWithWorktrunk(bindings, roots, &tool)
	if err != nil {
		return result, err
	}
	arch, err := archive.LoadConfig(policy.Path)
	if err != nil {
		return result, err
	}
	e, err := execution.New(project, completedRepairEnvironment(entry.ContextInputs.Home))
	if err != nil {
		return result, err
	}
	app, err := worktree.NewAppWithExecution(e)
	if err != nil || app.Root != project || app.CommonDir != roots[2] {
		return result, errors.Join(errors.New("original bound Git repository differs"), err)
	}
	checkout, err := loop.ReadCompletedCheckoutRepair(e, runtime, owner.Current.ContextID, cfg)
	if err != nil {
		return result, err
	}
	sources := owner.Sources
	sources["task_control"], sources["task"], sources["configuration"] = controlRef, taskRef, cfgRef
	sources["archive_policy"] = loopruntime.SessionReadbackFileRef(policy)
	codec, err := archivePreparationFile(bindings["codec"])
	if err != nil {
		return result, err
	}
	sources["archive_codec"] = codec
	for role, ref := range checkout.Sources {
		sources[role] = ref
	}
	return legacyCompletedCheckout{owner: owner, generation: g, kernel: kernel, runtime: runtime, app: app,
		policy: policy, pinnedTool: arch.Worktrunk, orderID: cfg.Runtime.AdmittedOrders[0], checkout: checkout,
		sources: sources}, loopruntime.VerifySessionReadbackFiles(sources)
}

func completedRepairEnvironment(home string) []string {
	env := []string{"HOME=" + home, "GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1"}
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "PATH=") || strings.HasPrefix(entry, "TMPDIR=") {
			env = append(env, entry)
		}
	}
	return env
}

func readCompletedCheckoutKernel(ctx context.Context, g hostGeneration) (procx.NativeIdentity, error) {
	id, err := procx.ObserveNativeIdentity(g.Process.PID)
	if err != nil || !id.SameGeneration(id) || id.UID != os.Getuid() || id.Zombie || id.Stopped {
		return id, errors.Join(errors.New("original live Host process identity differs"), err)
	}
	if _, err = legacyProcessIdentity(ctx, g.Process.PID, g.Binary); err != nil {
		return id, err
	}
	return id, nil
}

type originalCompletedCleanup struct {
	hostResponse
	Next map[string]json.RawMessage `json:"next"`
}

func (r legacyCompletedCheckout) originalCleanup(ctx context.Context, verifiedNamespace string) (originalCompletedCleanup, error) {
	var observed originalCompletedCleanup
	binary := r.owner.ExecutionBinary
	sources := map[string]loopruntime.SessionReadbackFileRef{"original_request": r.owner.Request, "execution_binary": binary}
	if err := loopruntime.VerifySessionReadbackFiles(sources); err != nil {
		return observed, err
	}
	ctx, cancel := context.WithTimeout(ctx, hostRequestReplyTimeout+5*time.Second)
	defer cancel()
	original := r.owner.Current
	command := exec.CommandContext(ctx, binary.Path, "--project-dir", original.ProjectDir, "host", "cleanup",
		"--request-file", r.owner.Request.Path, "--instance-id", original.HostInstanceID)
	command.Env = append(r.app.Execution.Environ(), "NOODLE_HOST_DIR="+r.owner.HostRoot)
	command.WaitDelay = time.Second
	raw, runErr := command.Output()
	if err := json.Unmarshal(raw, &observed); err != nil || ctx.Err() != nil {
		observed.Status = "unknown_effect"
		return observed, errors.Join(errors.New("original cleanup CLI output unavailable"), runErr, err, ctx.Err())
	}
	if verifiedNamespace != "" && reflect.DeepEqual(observed.hostReceipt, original) &&
		observed.Status == "unknown_effect" && observed.Next == nil && verifiedTestNamespaceHold(runErr, observed.Error, r.orderID, verifiedNamespace) {
		return observed, loopruntime.VerifySessionReadbackFiles(sources)
	}
	if runErr != nil || observed.Status != "eligible" || observed.Error != "" ||
		!reflect.DeepEqual(observed.hostReceipt, original) {
		return observed, errors.Join(fmt.Errorf("original cleanup eligibility unavailable: %s %s", observed.Status, observed.Error), runErr)
	}
	expected, err := boundCleanupNext(observed.hostResponse, r.owner.Request.Path)
	if err != nil {
		return observed, err
	}
	rawExpected, err := json.Marshal(expected)
	if err != nil {
		return observed, err
	}
	var expectedNext map[string]json.RawMessage
	if err = json.Unmarshal(rawExpected, &expectedNext); err != nil || !reflect.DeepEqual(observed.Next, expectedNext) {
		return observed, errors.Join(errors.New("original cleanup continuation differs"), err)
	}
	return observed, loopruntime.VerifySessionReadbackFiles(sources)
}

func verifiedTestNamespaceHold(runErr error, message, order, namespace string) bool {
	var failure *exec.ExitError
	return errors.As(runErr, &failure) && failure.ExitCode() == 1 && order != "" &&
		message == fmt.Sprintf("completed checkout %s remains held: foreign Test namespace HOLD; original owner inventory required: %s (<nil>)", order, namespace)
}

func (r legacyCompletedCheckout) archiveReadback(inventory archive.FileRef) (*archive.CheckoutReclamationEvidence, error) {
	logical := worktree.WorktreePath(r.app.Root, r.checkout.Name)
	packet, err := archive.ReadCheckoutPacket(r.policy, r.checkout.Operation)
	if os.IsNotExist(err) {
		if _, statErr := os.Lstat(logical); statErr != nil {
			return nil, errors.Join(errors.New("original checkout absent without preservation evidence"), statErr)
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if inventory != (archive.FileRef{}) && packet.Request.Inventory != inventory {
		return nil, errors.New("original checkout preservation Test Manager inventory differs")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(logical))
	if err != nil || packet.Source.Path != filepath.Join(parent, r.checkout.Name) ||
		packet.Source.Head != r.checkout.Expected.Head || packet.Source.Branch != r.checkout.Expected.Branch {
		return nil, errors.New("original checkout preservation identity differs")
	}
	if _, err = os.Lstat(logical); !os.IsNotExist(err) {
		return nil, errors.New("original checkout repair journal exists without terminal absence; readback only")
	}
	reclaimed, err := archive.ReadCheckoutReclamation(packet)
	return &reclaimed, err
}

func (r legacyCompletedCheckout) unreservedCheckout(ctx context.Context) (archive.CheckoutIdentity, error) {
	var empty archive.CheckoutIdentity
	logical := worktree.WorktreePath(r.app.Root, r.checkout.Name)
	custody, err := worktree.ReadCustody(ctx, r.app.Execution, logical)
	if err != nil {
		return empty, err
	}
	identity, err := r.app.ReadCheckoutIdentity(custody.Physical)
	if err != nil || identity.Head != r.checkout.Expected.Head || identity.Ref != r.checkout.Expected.Branch {
		return empty, errors.Join(errors.New("original checkout no longer matches the completed disposition"), err)
	}
	err = archive.VerifyCheckoutUnreserved(archive.CheckoutRequest{Operation: r.checkout.Operation,
		Identity: identity, Config: r.policy})
	return identity, err
}

func repairLegacyCompletedCheckout(ctx context.Context, project, requestFile, instance string, tool, inventory archive.FileRef, apply bool) (map[string]any, error) {
	result := map[string]any{"schema": 1, "owner": "noodle.swap-manager", "status": "refused", "effects": []string{}}
	repair, err := readLegacyCompletedCheckout(ctx, project, requestFile, instance, tool, inventory)
	if err != nil {
		return result, err
	}
	if repair.pinnedTool != nil && (inventory == (archive.FileRef{}) || *repair.pinnedTool != tool) {
		return result, errors.New("repair must preserve the original Worktrunk pin")
	}
	if inventory != (archive.FileRef{}) {
		result["test_inventory"] = inventory
	}
	result["request"], result["host_root"], result["host_instance_id"] = repair.owner.Request, repair.owner.HostRoot, instance
	result["context_id"] = repair.owner.Current.ContextID
	result["operation"], result["archive_policy"], result["worktrunk"] = repair.checkout.Operation, repair.policy, tool
	result["code"] = map[string]string{"branch": repair.checkout.Expected.Branch, "commit": repair.checkout.Expected.Head,
		"tree": repair.checkout.Expected.Tree}

	var observed originalCompletedCleanup
	observe := func(source legacyCompletedCheckout, verifiedNamespace string) error {
		var err error
		observed, err = source.originalCleanup(ctx, verifiedNamespace)
		if err != nil && observed.Status == "unknown_effect" {
			result["status"] = "unknown_effect"
		}
		return err
	}
	archiveEvidence, err := repair.archiveReadback(inventory)
	if err != nil {
		return result, err
	}
	finish := func(evidence *archive.CheckoutReclamationEvidence) (map[string]any, error) {
		result["status"], result["archive"], result["original_cleanup"] = "checkout_reclaimed", evidence, observed
		result["next"] = observed.Next
		return result, nil
	}
	if archiveEvidence != nil {
		if err = observe(repair, ""); err != nil {
			return result, err
		}
		return finish(archiveEvidence)
	}

	preflight := worktree.PreflightLegacyWorktrunkRemoval
	if repair.pinnedTool != nil {
		preflight = worktree.PreflightWorktrunkRemoval
	}
	if err = preflight(ctx, tool, project, repair.app.Execution.Environ()); err != nil {
		return result, err
	}
	identity, err := repair.unreservedCheckout(ctx)
	if err != nil {
		return result, err
	}
	verifiedNamespace := ""
	if inventory != (archive.FileRef{}) {
		if err = repair.app.CheckCompletedCheckoutInventory(ctx, repair.checkout.Name, repair.checkout.Expected, repair.policy, inventory); err != nil {
			return result, err
		}
		verifiedNamespace = filepath.Join(identity.Registration, "soodles-test-requests.noindex")
	}
	executable, err := os.Executable()
	if err != nil {
		return result, err
	}
	argv := []string{executable, "--project-dir", project, "host", "cleanup",
		"--request-file", repair.owner.Request.Path, "--instance-id", instance, "--repair-completed-checkout",
		"--worktrunk", tool.Path, "--worktrunk-sha256", tool.SHA256}
	if inventory != (archive.FileRef{}) {
		argv = append(argv, "--test-inventory", inventory.Path, "--test-inventory-sha256", inventory.SHA256)
	}
	next := map[string]any{"owner": "noodle.swap-manager", "operation": "repair_completed_checkout",
		"argv": append(append([]string(nil), argv...), "--apply")}
	pausePath := filepath.Join(repair.runtime, "completed-checkout-repair-pause.json")
	if !apply {
		if _, err := os.Lstat(pausePath); err == nil {
			held, err := observeCompletedCheckoutPause(repair.runtime, pausePath)
			if err != nil {
				return result, err
			}
			if !held {
				result["status"] = "waiting_original_pause"
				return result, nil
			}
		} else if !os.IsNotExist(err) {
			return result, err
		}
		if err = observe(repair, verifiedNamespace); err != nil {
			return result, err
		}
		result["status"], result["next"] = "eligible", next
		return result, nil
	}
	epoch, err := lockfile.TryLock(filepath.Join(repair.owner.HostRoot, "maintenance.lock"))
	if err != nil {
		return result, err
	}
	defer epoch.Close()
	// The canonical completed task and current Host authorize only a pause.
	// Original cleanup eligibility is required once dispatch is held.
	held, pauseRequested, err := holdCompletedCheckoutDispatch(ctx, repair, pausePath)
	if err != nil {
		result["status"] = "unknown_effect"
		return result, err
	}
	if !held {
		result["status"], result["next"] = "waiting_original_pause", next
		if pauseRequested {
			result["effects"] = []string{"original_pause_requested"}
		}
		return result, nil
	}

	fresh, err := readLegacyCompletedCheckout(ctx, project, requestFile, instance, tool, inventory)
	if err != nil || !reflect.DeepEqual(repair.checkout, fresh.checkout) ||
		!reflect.DeepEqual(repair.sources, fresh.sources) || !repair.kernel.SameGeneration(fresh.kernel) {
		return result, errors.Join(errors.New("original checkout or Host sources changed at pause"), err)
	}
	if err = observe(fresh, verifiedNamespace); err != nil {
		return result, err
	}

	poolLock, err := lockfile.TryLockExisting(filepath.Join(fresh.owner.HostRoot, "pool.lock"))
	if err != nil {
		return result, err
	}
	defer poolLock.Close()
	controlLock, err := lockfile.TryLockExisting(filepath.Join(fresh.runtime, "control.lock"))
	if err != nil {
		return result, err
	}
	defer controlLock.Close()
	if err = verifyCompletedCheckoutHold(ctx, fresh, pausePath); err != nil {
		return result, err
	}
	pool, err := readHostPool(fresh.owner.HostRoot)
	if err != nil {
		return result, err
	}
	if err = verifyCompletedCheckoutScope(pool, fresh.owner.Current.RequestID, inventory != (archive.FileRef{})); err != nil {
		return result, err
	}

	current, err := fresh.unreservedCheckout(ctx)
	if err != nil || current != identity {
		return result, errors.Join(errors.New("original checkout incarnation changed after the dispatch hold"), err)
	}

	result["status"] = "unknown_effect"
	if inventory == (archive.FileRef{}) {
		err = fresh.app.ReclaimLegacyArchiveCheckout(ctx, fresh.checkout.Name, fresh.checkout.Operation,
			fresh.checkout.Expected, fresh.policy, identity, tool)
	} else {
		var legacyTool *archive.FileRef
		if fresh.pinnedTool == nil {
			legacyTool = &tool
		}
		err = fresh.app.ReclaimCompletedCheckoutWithInventory(ctx, fresh.checkout.Name, fresh.checkout.Operation,
			fresh.checkout.Expected, fresh.policy, inventory, identity, legacyTool, nil)
	}
	if err != nil {
		return result, err
	}
	archiveEvidence, err = fresh.archiveReadback(inventory)
	if err != nil || archiveEvidence == nil {
		return result, errors.Join(errors.New("original checkout reclamation readback unavailable"), err)
	}
	result["effects"] = []string{"original_completed_checkout_reclaimed"}
	if inventory != (archive.FileRef{}) {
		// The original release is qualified separately after the native locks close.
		result["status"], result["archive"] = "checkout_reclaimed", archiveEvidence
		result["next"] = map[string]any{"owner": "noodle.swap-manager", "operation": "repair_completed_checkout_readback", "argv": argv}
		return result, nil
	}
	return finish(archiveEvidence)
}

func holdCompletedCheckoutDispatch(ctx context.Context, r legacyCompletedCheckout, path string) (held, requested bool, err error) {
	pool, err := lockfile.TryLockExisting(filepath.Join(r.owner.HostRoot, "pool.lock"))
	if err != nil {
		return false, false, err
	}
	defer pool.Close()
	lock, err := lockfile.TryLockExisting(filepath.Join(r.runtime, "control.lock"))
	if err != nil {
		return false, false, err
	}
	defer lock.Close()
	if err = loopruntime.VerifySessionReadbackFiles(r.sources); err != nil {
		return false, false, err
	}
	now, err := readCompletedCheckoutKernel(ctx, r.generation)
	if err != nil || !r.kernel.SameGeneration(now) {
		return false, false, errors.Join(errors.New("original Host process changed before completed checkout pause"), err)
	}
	if info, err := os.Lstat(filepath.Join(r.runtime, "orders-next.json")); err != nil && !os.IsNotExist(err) ||
		err == nil && (!info.Mode().IsRegular() || info.Size() != 0) {
		return false, false, errors.Join(errors.New("original orders-next.json is pending or changed"), err)
	}
	info, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) || err == nil && !info.Mode().IsRegular() {
		return false, false, errors.Join(errors.New("original pause intent source is not regular"), err)
	}
	first := os.IsNotExist(err)
	held, err = legacyPauseCaptureLocked(r.runtime, path, false)
	return held, first && err == nil, err
}

func verifyCompletedCheckoutHold(ctx context.Context, r legacyCompletedCheckout, path string) error {
	if err := loopruntime.VerifySessionReadbackFiles(r.sources); err != nil {
		return err
	}
	now, err := readCompletedCheckoutKernel(ctx, r.generation)
	if err != nil || !r.kernel.SameGeneration(now) {
		return errors.Join(errors.New("original Host process changed during completed checkout repair"), err)
	}
	held, err := observeCompletedCheckoutPause(r.runtime, path)
	if err != nil || !held {
		return errors.Join(errors.New("original completed checkout dispatch hold unavailable"), err)
	}
	for _, name := range []string{"control.ndjson", "orders-next.json"} {
		info, err := os.Lstat(filepath.Join(r.runtime, name))
		if err != nil && !os.IsNotExist(err) || err == nil && (!info.Mode().IsRegular() || info.Size() != 0) {
			return errors.Join(fmt.Errorf("original %s is pending or changed", name), err)
		}
	}
	return loopruntime.VerifySessionReadbackFiles(r.sources)
}

func observeCompletedCheckoutPause(runtimeDir, path string) (bool, error) {
	var pause legacyModeIntent
	if _, err := loopruntime.ReadSessionReadbackFile(path, &pause); err != nil {
		return false, err
	}
	ack, err := os.ReadFile(filepath.Join(runtimeDir, "control-ack.ndjson"))
	if err != nil {
		return false, err
	}
	return legacyPauseObserved(runtimeDir, pause, ack)
}
