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
	"regexp"
	"slices"
	"strings"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/execution"
	"github.com/poteto/noodle/internal/lockfile"
	"github.com/poteto/noodle/internal/state"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
	"github.com/poteto/noodle/worktree/archive"
)

var codeOnlyCommit = regexp.MustCompile(`^[a-f0-9]{40}$`)

type codeOnlyDispatch struct {
	Version                                                 int
	ContextID, OrderID, AttemptID, SessionID, Phase, Target string
	CandidateHead, ProgressHead                             string
	Worker, Progress, ProgressSource, Delivery, Maintenance json.RawMessage
	Baseline                                                struct{ Head string }
	Outcome                                                 struct {
		Status         string
		HasDeliverable bool
	}
}

func (d codeOnlyDispatch) unstarted(b admission.MachineSessionBinding, head string) bool {
	if d.Version != 1 || b.Runtime != "openshell" || d.ContextID != b.ContextID || d.OrderID != b.OrderID ||
		!validCodeOnlyName(d.AttemptID) || d.SessionID != b.SessionID || !codeOnlyCommit.MatchString(head) ||
		d.Target != filepath.Join(b.ProjectDir, ".worktrees", filepath.Base(b.WorktreePath)) ||
		d.Baseline.Head != head || d.CandidateHead != "" || d.ProgressHead != "" || d.Outcome.HasDeliverable ||
		(d.Phase != "credential_waiting" && d.Phase != "prepared") ||
		(d.Outcome.Status != "failed" && d.Outcome.Status != "cancelled") {
		return false
	}
	for _, field := range []json.RawMessage{d.Worker, d.Progress, d.ProgressSource, d.Delivery, d.Maintenance} {
		if len(field) != 0 && string(field) != "null" {
			return false
		}
	}
	return true
}

// Retiring an abandoned, never-created Worker uses the code already on its own
// branch. The original task outcome remains failed/cancelled. This route needs
// neither an active Host nor an accepted product review.
func retireCodeOnlyHost(ctx context.Context, library, goalPath, instance, executable string, tool *archive.FileRef, apply bool) (map[string]any, error) {
	result := map[string]any{"schema": 1, "owner": "noodle.swap-manager", "status": "refused"}
	if !validPoolID(instance) {
		return result, errors.New("code-only retirement requires an exact original Host instance")
	}
	goal, err := loopruntime.ReadSessionReadbackFile(goalPath, nil)
	if err != nil {
		return result, err
	}
	selected, _, err := readRetirementGoalSelection(library, goal, instance)
	if err != nil || (selected.Phase != "ready" && selected.Phase != "retired") {
		return result, errors.Join(errors.New("original code-only Goal selection unavailable"), err)
	}
	host := selected.Root
	if canonical, err := filepath.EvalSymlinks(host); err != nil || canonical != host {
		return result, errors.New("original code-only Host path changed")
	}
	if apply {
		launch, err := lockfile.TryLock(filepath.Join(host, "launch.lock"))
		if err != nil {
			return result, err
		}
		defer launch.Close()
		actor, err := lockfile.TryLock(filepath.Join(host, "host.lock"))
		if err != nil {
			return result, err
		}
		defer actor.Close()
		fresh, _, err := readRetirementGoalSelection(library, goal, instance)
		if err != nil || !sameCodeOnlyGoalSelection(selected, fresh) {
			return result, errors.Join(errors.New("original code-only Goal selection changed"), err)
		}
		selected = fresh
	}
	pool, err := readHostPool(host)
	generation := pool.Generations[instance]
	fenced := selected.Phase == "retired" && pool.Active == "" && generation.State == "exited"
	if err != nil || generation.ID != instance || generation.SourceService != nil ||
		(pool.Active != instance && !fenced) || len(pool.Owners) != 1 {
		return result, errors.Join(errors.New("code-only retirement requires one isolated original Host owner"), err)
	}
	var owner hostTaskOwner
	for _, owner = range pool.Owners {
	}
	current := owner.Current
	if owner.Original.HoldHostRetirement || current.HoldHostRetirement {
		return result, errors.New("original owner holds retirement pending commit verification")
	}
	for _, other := range pool.Generations {
		absent, err := other.Process.GroupAbsent()
		if err != nil || !absent {
			return result, errors.Join(errors.New("original Host process group is running or unknown"), err)
		}
	}
	exit, err := readResidentExitWitness(host, generation)
	if err != nil {
		return result, err
	}
	if err = loopruntime.VerifyRetiredGoalVMStorage(host, selected.Profile, selected.Template); err != nil {
		return result, err
	}
	dir, err := admission.DefaultMachineCapacityDirectory()
	if err != nil {
		return result, err
	}
	if owner.MaintenanceHold != "" || current.HostInstanceID != instance || current.HostDir != host ||
		current.HostPID != generation.Process.PID || current.BinarySHA256 != generation.SHA ||
		current.BinaryPath != generation.Binary || !validPoolID(current.ContextID) {
		return result, errors.New("original code-only context identity changed")
	}
	machineOwner := hostMachineGenerationOwner(host, instance)
	leases, err := admission.ReadMachineSessionLeases(dir, machineOwner, current.ContextID, current.ProjectDir)
	if err != nil {
		return result, err
	}
	if len(leases) > 1 {
		return result, errors.New("code-only retirement does not cover multiple Worker lifetimes")
	}
	result["host_root"], result["host_instance_id"], result["process_group_absent"] = host, instance, true
	result["effects"] = []string{}
	var binding admission.MachineSessionBinding
	var preparation admission.PreparationObservation
	var archivedSources map[string]admission.MachineSettlementFile
	if len(leases) == 1 {
		lease := leases[0]
		if lease.Binding == nil || lease.ID != current.ContextID {
			return result, errors.New("original code-only Worker binding is missing or foreign")
		}
		binding = *lease.Binding
	} else {
		audit, err := admission.ReadReturnedUncreatedWorker(dir, machineOwner, current.ContextID, current.ProjectDir)
		if err != nil {
			return result, err
		}
		binding, archivedSources, preparation = audit.Binding(), audit.Sources, audit.Preparation()
	}
	if !validCodeOnlyName(binding.SessionID) || !validCodeOnlyName(filepath.Base(binding.WorktreePath)) ||
		binding.ProjectDir != current.ProjectDir || !strings.HasPrefix(binding.ProjectDir, filepath.Join(host, "controls")+string(os.PathSeparator)) {
		return result, errors.New("original code-only Worker binding is missing or foreign")
	}
	var control worktree.TaskControl
	controlRef, err := loopruntime.ReadSessionReadbackFile(filepath.Join(filepath.Dir(binding.ProjectDir), "control.json"), &control)
	if err != nil {
		return result, err
	}
	if len(leases) == 1 {
		observed, err := admission.ReadMachinePreparations(dir, control.Preparation)
		if err != nil {
			return result, err
		}
		preparation = observed[control.Preparation]
	}
	if !codeOnlyControlMatches(control, binding, preparation, machineOwner, host, goal, generation) {
		return result, errors.New("original code-only task preparation or control repository differs")
	}
	controlSources := map[string]loopruntime.SessionReadbackFileRef{
		"control": controlRef,
		"task":    {Path: control.Task.Path, SHA256: control.Task.SHA256},
	}
	if err := loopruntime.VerifySessionReadbackFiles(controlSources); err != nil {
		return result, err
	}
	sources, head, err := codeOnlyBranchWitness(ctx, binding, control)
	if err != nil {
		return result, err
	}
	sources["resident_exit"] = admission.MachineSettlementFile{Path: exit.Path, SHA256: exit.SHA256}
	if len(leases) == 0 && !reflect.DeepEqual(sources, archivedSources) {
		return result, errors.New("original returned code-only Worker evidence changed")
	}
	result["code_only_sources"] = sources
	checkout, err := readCodeOnlyCheckout(ctx, binding, control, head)
	if err != nil {
		return result, err
	}
	result["code_only_checkout_present"] = checkout
	if checkout && len(leases) == 0 {
		return result, errors.New("original checkout reappeared after returning the Worker allocation")
	}
	present, err := reclaimCompletedHostRuntime(host, instance, false)
	if err != nil {
		return result, err
	}
	if !present {
		preparation := *generation.Preparation
		observed, err := admission.ReadMachinePreparations(dir, preparation)
		if err != nil {
			return result, err
		}
		if !checkout && observed[preparation].Closed && len(leases) == 0 && fenced {
			result["status"], result["runtime_disk_bytes"], result["resident_lease_returned"] = "code_only_runtime_retired", 0, true
			result["worker_lease_returned"] = len(leases) == 0
			return result, nil
		}
	}
	argv := []string{executable, "host", "retire-completed", "--goal-file", goal.Path, "--expected-host-instance", instance, "--code-only"}
	if tool != nil {
		argv = append(argv, "--worktrunk", tool.Path, "--worktrunk-sha256", tool.SHA256)
	}
	if checkout {
		if tool == nil {
			result["status"] = "needs_worktrunk"
			if apply {
				return result, errors.New("original checkout removal needs an exact Worktrunk FileRef")
			}
			return result, nil
		}
		if err := preflightCodeOnlyWorktrunk(ctx, *tool, preparation.Source, control.Repository); err != nil {
			return result, err
		}
	}
	if !apply {
		result["status"] = "eligible"
		result["code_only_worker_lease_held"], result["runtime_storage_present"] = len(leases) != 0, present
		result["next"] = map[string]any{"owner": "noodle.swap-manager", "operation": "code_only_host_retirement",
			"argv": append(argv, "--apply")}
		return result, nil
	}
	result["status"] = "unknown"
	result["next"] = map[string]any{"owner": "noodle.swap-manager", "operation": "code_only_host_retirement_readback", "argv": argv}

	verifyEvidence := func(wantCheckout bool) error {
		absent, err := generation.Process.GroupAbsent()
		if err != nil || !absent {
			return errors.Join(errors.New("original code-only process group is running or unknown"), err)
		}
		if err := loopruntime.VerifySessionReadbackFiles(controlSources); err != nil {
			return err
		}
		if freshExit, err := readResidentExitWitness(host, generation); err != nil || freshExit != exit {
			return errors.Join(errors.New("original code-only resident exit proof changed"), err)
		}
		fresh, committed, err := codeOnlyBranchWitness(ctx, binding, control)
		if err != nil {
			return err
		}
		fresh["resident_exit"] = sources["resident_exit"]
		if head != committed || !reflect.DeepEqual(fresh, sources) {
			return errors.New("original code-only sources changed")
		}
		actual, err := readCodeOnlyCheckout(ctx, binding, control, committed)
		if err != nil || actual != wantCheckout {
			return errors.Join(errors.New("original code-only checkout readback differs"), err)
		}
		return nil
	}
	if checkout {
		e, err := execution.New(control.Repository, retirementGitEnvironment())
		if err != nil {
			return result, err
		}
		app, err := worktree.NewAppWithExecution(e)
		if err != nil || app.Root != control.Repository {
			return result, errors.Join(errors.New("original checkout repository changed"), err)
		}
		guard, err := app.AcquireCheckoutUse(ctx, binding.WorktreePath)
		if err != nil {
			return result, err
		}
		defer guard.Close()
		if err := verifyEvidence(true); err != nil {
			return result, err
		}
		removeErr := worktree.RemoveWithWorktrunk(ctx, tool.Path, control.Repository, binding.WorktreePath, os.Environ())
		if err := verifyEvidence(false); err != nil {
			return result, errors.Join(errors.New("original Worktrunk removal readback unresolved"), removeErr, err)
		}
		result["code_only_checkout_present"] = false
		result["effects"] = []string{"code_only_checkout_removal"}
	}

	if err = returnHostResidentResources(host, generation); err != nil {
		return result, err
	}
	if present, err = reclaimCompletedHostRuntime(host, instance, true); err != nil || present {
		return result, errors.Join(errors.New("original code-only runtime storage remains"), err)
	}
	if len(leases) == 1 {
		lease := leases[0]
		budget, err := preparationBudget(machineOwner)
		if err != nil {
			return result, err
		}
		if err := budget.BindSharedQuota(filepath.Join(host, "quota"), instance); err != nil {
			return result, err
		}
		if err := budget.ReturnUncreatedWorker(lease, sources, func() error { return verifyEvidence(false) }); err != nil {
			return result, err
		}
	}
	if leases, err := admission.ReadMachineSessionLeases(dir, machineOwner, current.ContextID, current.ProjectDir); err != nil || len(leases) != 0 {
		return result, errors.Join(errors.New("original code-only worker capacity is still held"), err)
	}
	if err := publishCodeOnlyGoalRetirement(goalSelectionPath(library, goal), selected); err != nil {
		return result, err
	}
	if err := updateHostPool(host, func(p *hostPool) error {
		g := p.Generations[instance]
		if p.Active != instance || g.Process != generation.Process {
			return errors.New("original code-only Host routing changed")
		}
		g.State = "exited"
		p.Active, p.Generations[instance] = "", g
		return nil
	}); err != nil {
		return result, err
	}
	result["status"], result["runtime_disk_bytes"], result["resident_lease_returned"] = "code_only_runtime_retired", 0, true
	result["worker_lease_returned"] = true
	result["effects"] = append(result["effects"].([]string), "code_only_runtime_retirement")
	delete(result, "next")
	return result, nil
}

func sameCodeOnlyGoalSelection(original, fresh goalHostSelection) bool {
	if fresh.Phase != "ready" && fresh.Phase != "retired" {
		return false
	}
	// A new operation may move the original selection into history while the
	// old root's custody remains locked.
	original.Phase, original.Previous, fresh.Previous = fresh.Phase, nil, nil
	return reflect.DeepEqual(original, fresh)
}

func publishCodeOnlyGoalRetirement(path string, original goalHostSelection) error {
	// The Goal lock only serializes routing publication. Cleanup holds the
	// original root's own locks and never waits on another operation here.
	lock, err := lockfile.TryLock(path + ".lock")
	if err != nil {
		return fmt.Errorf("original code-only Goal publication needs readback: %w", err)
	}
	defer lock.Close()
	var current goalHostSelection
	if _, err := loopruntime.ReadSessionReadbackFile(path, &current); err != nil || current.Goal != original.Goal ||
		(current.Schema != 1 && current.Schema != 2) || current.Root == "" {
		return errors.Join(errors.New("original code-only Goal selection unavailable"), err)
	}
	historicalRoot := ""
	if current.Root != original.Root {
		historicalRoot = original.Root
	}
	before, err := emptyRetirementSelectionPreimage(path, historicalRoot)
	if err != nil {
		return err
	}
	var fresh goalHostSelection
	if err := json.Unmarshal(before, &fresh); err != nil || !sameCodeOnlyGoalSelection(original, fresh) {
		return errors.Join(errors.New("original code-only Goal selection changed"), err)
	}
	if fresh.Phase == "retired" {
		return nil
	}
	return saveEmptyRetirementGoalPhase(path, before, historicalRoot, "retired")
}

func validCodeOnlyName(name string) bool {
	return name != "." && name != ".." && name != "" && filepath.Base(name) == name && !strings.ContainsAny(name, "\\/")
}

func codeOnlyControlMatches(control worktree.TaskControl, binding admission.MachineSessionBinding, preparation admission.PreparationObservation,
	machineOwner, host string, goal loopruntime.SessionReadbackFileRef, generation hostGeneration) bool {
	source := preparation.Source
	fields := source.Bindings
	return control.Status == "prepared" && control.ControlRoot == binding.ProjectDir && filepath.IsAbs(control.Repository) &&
		preparation.Reference == control.Preparation && preparation.Reference.ID == binding.ContextID &&
		preparation.Owner == machineOwner && preparation.ContextID == binding.ContextID &&
		preparation.OrderID == binding.OrderID && preparation.Runtime == binding.Runtime &&
		preparation.Promoted && preparation.SessionBound && source.Purpose == "task-preparation" &&
		fields["control_root"] == control.ControlRoot && fields["repository"] == control.Repository && fields["head"] == control.Head &&
		fields["task_path"] == control.Task.Path && fields["task_sha256"] == control.Task.SHA256 &&
		fields["host_root"] == host && fields["goal_path"] == goal.Path && fields["goal_sha256"] == goal.SHA256 &&
		fields["execution_binary"] == generation.Binary+"/"+generation.SHA
}

func codeOnlyBranchWitness(ctx context.Context, b admission.MachineSessionBinding, control worktree.TaskControl) (map[string]admission.MachineSettlementFile, string, error) {
	runtimeDir := filepath.Join(b.ProjectDir, ".noodle")
	var snapshot struct {
		State state.State `json:"state"`
	}
	snapshotRef, err := loopruntime.ReadSessionReadbackFile(filepath.Join(runtimeDir, "state.snapshot.json"), &snapshot)
	if err != nil {
		return nil, "", err
	}
	order := snapshot.State.Orders[b.OrderID]
	if order.OrderID != b.OrderID || b.StageIndex < 0 || b.StageIndex >= len(order.Stages) {
		return nil, "", errors.New("original code-only order or stage differs")
	}
	stage := order.Stages[b.StageIndex]
	if stage.StageIndex != b.StageIndex || stage.Runtime != b.Runtime || stage.Merge != nil ||
		b.RetryCount < 0 || b.RetryCount != len(stage.Attempts)-1 {
		return nil, "", errors.New("original code-only stage or current attempt differs")
	}
	attempt := stage.Attempts[b.RetryCount]
	if attempt.AttemptID != b.AttemptID || attempt.SessionID != b.SessionID ||
		attempt.WorktreeName != filepath.Base(b.WorktreePath) ||
		(attempt.Status != state.AttemptFailed && attempt.Status != state.AttemptCancelled) {
		return nil, "", errors.New("original code-only attempt does not have a terminal non-delivery")
	}
	var dispatch codeOnlyDispatch
	ref, err := loopruntime.ReadSessionReadbackFile(filepath.Join(runtimeDir, "sessions", b.SessionID, "openshell-dispatch.json"), &dispatch)
	if err != nil {
		return nil, "", err
	}
	branch := "refs/heads/" + attempt.WorktreeName
	raw, err := codeOnlyGit(ctx, control.Repository, "rev-parse", "--verify", "--end-of-options", branch+"^{commit}")
	head := strings.TrimSpace(string(raw))
	if err != nil || !dispatch.unstarted(b, head) {
		return nil, "", errors.Join(errors.New("original code-only branch or pre-creation outcome is unavailable"), err)
	}
	return map[string]admission.MachineSettlementFile{
		"unstarted_dispatch": {Path: ref.Path, SHA256: ref.SHA256},
		"canonical_snapshot": {Path: snapshotRef.Path, SHA256: snapshotRef.SHA256},
	}, head, nil
}

func readCodeOnlyCheckout(ctx context.Context, b admission.MachineSessionBinding, control worktree.TaskControl, head string) (bool, error) {
	return readCodeOnlyCheckoutStatus(ctx, b, control, head, false)
}

func readCodeOnlyCheckoutStatus(ctx context.Context, b admission.MachineSessionBinding, control worktree.TaskControl, head string, offline bool) (bool, error) {
	return readCodeOnlyCheckoutWithTestNamespace(ctx, b, control, head, offline, false)
}

func readCodeOnlyCheckoutWithTestNamespace(ctx context.Context, b admission.MachineSessionBinding, control worktree.TaskControl, head string, offline, preserveTestNamespace bool) (bool, error) {
	path, name := b.WorktreePath, filepath.Base(b.WorktreePath)
	logical := filepath.Join(b.ProjectDir, ".worktrees", name)
	branch := "refs/heads/" + name
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == control.Repository ||
		path == control.ControlRoot || name == control.Branch {
		return false, errors.New("original Worker checkout is not a separate worktree")
	}
	info, statErr := os.Lstat(path)
	present := statErr == nil
	if !present && !os.IsNotExist(statErr) {
		return false, fmt.Errorf("original Worker checkout readback: %w", statErr)
	}
	if present {
		canonical, err := filepath.EvalSymlinks(path)
		if err != nil || !info.IsDir() || canonical != path {
			return false, errors.Join(errors.New("original physical Worker checkout differs"), err)
		}
		alias, err := filepath.EvalSymlinks(logical)
		if err != nil || alias != path {
			return false, errors.Join(errors.New("original logical Worker checkout differs"), err)
		}
	} else if _, err := os.Lstat(logical); !os.IsNotExist(err) {
		return false, errors.New("original logical Worker checkout still exists or is unknown")
	}
	listing, err := codeOnlyGit(ctx, control.Repository, "worktree", "list", "--porcelain", "-z")
	if err != nil || !strings.HasPrefix(string(listing), "worktree ") {
		return false, errors.Join(errors.New("original code-only worktree registration unavailable"), err)
	}
	matches := 0
	for _, row := range strings.Split(string(listing), "\x00\x00") {
		fields := strings.Split(row, "\x00")
		hasPhysical := slices.Contains(fields, "worktree "+path)
		hasPath := hasPhysical || slices.Contains(fields, "worktree "+logical)
		hasBranch := slices.Contains(fields, "branch "+branch)
		if !hasPath && !hasBranch {
			continue
		}
		if !present || !hasPhysical || !hasBranch || !slices.Contains(fields, "HEAD "+head) ||
			slices.ContainsFunc(fields, func(field string) bool {
				return field == "locked" || strings.HasPrefix(field, "locked ") ||
					field == "prunable" || strings.HasPrefix(field, "prunable ")
			}) {
			return false, errors.New("original code-only Worker worktree registration changed or is protected")
		}
		matches++
	}
	if !present {
		return false, nil
	}
	if matches != 1 {
		return false, errors.New("original Worker checkout does not have exactly one Git registration")
	}
	admin, err := codeOnlyGit(ctx, path, "rev-parse", "--absolute-git-dir")
	adminDir := strings.TrimSpace(string(admin))
	if err != nil || !filepath.IsAbs(adminDir) {
		return false, errors.Join(errors.New("original Worker Git metadata is unavailable"), err)
	}
	namespace := filepath.Join(adminDir, "soodles-test-requests.noindex")
	if info, err := os.Lstat(namespace); !os.IsNotExist(err) {
		if err != nil || !info.IsDir() {
			return false, fmt.Errorf("foreign Test namespace HOLD; original archive preservation required (%v)", err)
		}
		if !preserveTestNamespace {
			return false, &offlineCodeTestNamespaceHold{Repository: path, Namespace: namespace}
		}
	}
	for _, marker := range []string{
		"index.lock", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "REBASE_HEAD", "rebase-merge", "rebase-apply", "sequencer", "BISECT_START",
	} {
		if _, err := os.Lstat(filepath.Join(adminDir, marker)); !os.IsNotExist(err) {
			return false, fmt.Errorf("original Worker checkout has pending or unknown Git state: %s", marker)
		}
	}
	index, err := codeOnlyGit(ctx, path, "ls-files", "-v", "-z")
	if err != nil {
		return false, errors.Join(errors.New("original Worker index readback is unavailable"), err)
	}
	for row := range strings.SplitSeq(string(index), "\x00") {
		if len(row) != 0 && (row[0] == 'S' || 'a' <= row[0] && row[0] <= 'z') {
			return false, errors.New("original Worker checkout index may hide working files")
		}
	}
	status, err := codeOnlyGit(ctx, path, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=matching", "--ignore-submodules=none")
	if err == nil && len(status) != 0 && offline {
		err = verifyOfflineIgnoredDependencies(ctx, path, index, status)
		if err == nil {
			return true, nil
		}
	}
	if err != nil || len(status) != 0 {
		return false, errors.Join(errors.New("original Worker checkout has uncommitted files or Git status is unavailable"), err)
	}
	return true, nil
}

func codeOnlyGit(ctx context.Context, repository string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-c", "core.fsmonitor=false", "-C", repository}, args...)...)
	command.Env = retirementGitEnvironment()
	return command.Output()
}

func preflightCodeOnlyWorktrunk(ctx context.Context, tool archive.FileRef, source admission.PreparationSource, repository string) error {
	var roots []string
	if err := json.Unmarshal([]byte(source.Bindings["planned_roots"]), &roots); err != nil {
		return fmt.Errorf("original checkout archive roots are unavailable: %w", err)
	}
	policy, err := exitedArchivePolicyWithWorktrunk(source.Bindings, roots, &tool)
	if err != nil {
		return err
	}
	config, err := archive.LoadConfig(policy.Path)
	if err != nil {
		return err
	}
	if config.Worktrunk == nil {
		return worktree.PreflightLegacyWorktrunkRemoval(ctx, tool, repository, os.Environ())
	}
	if *config.Worktrunk != tool {
		return errors.New("Worktrunk differs from the original checkout archive pin")
	}
	return worktree.PreflightWorktrunkRemoval(ctx, tool, repository, os.Environ())
}
