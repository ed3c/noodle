package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/lockfile"
	"github.com/poteto/noodle/internal/state"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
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
func retireCodeOnlyHost(ctx context.Context, library, goalPath, instance, executable string, apply bool) (map[string]any, error) {
	result := map[string]any{"schema": 1, "owner": "noodle.swap-manager", "status": "refused"}
	if !validPoolID(instance) {
		return result, errors.New("code-only retirement requires an exact original Host instance")
	}
	goal, err := loopruntime.ReadSessionReadbackFile(goalPath, nil)
	if err != nil {
		return result, err
	}
	selectionPath := goalSelectionPath(library, goal)
	if apply {
		lock, err := lockfile.Acquire(ctx, selectionPath+".lock")
		if err != nil {
			return result, err
		}
		defer lock.Close()
	}
	selected, historical, err := readRetirementGoalSelection(library, goal, instance)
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
	}
	pool, err := readHostPool(host)
	generation := pool.Generations[instance]
	fenced := selected.Phase == "retired" && pool.Active == "" && generation.State == "exited"
	if err != nil || generation.ID != instance || generation.SourceService != nil ||
		(pool.Active != instance && !fenced) || len(pool.Owners) != 1 {
		return result, errors.Join(errors.New("code-only retirement requires one isolated original Host owner"), err)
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
	var owner hostTaskOwner
	for _, owner = range pool.Owners {
	}
	current := owner.Current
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
	checkout := filepath.Join(binding.ProjectDir, ".worktrees", filepath.Base(binding.WorktreePath))
	for _, path := range []string{binding.WorktreePath, checkout} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return result, errors.New("original Worker checkout still exists or its removal is unknown")
		}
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
	if err := loopruntime.VerifySessionReadbackFiles(map[string]loopruntime.SessionReadbackFileRef{
		"task": {Path: control.Task.Path, SHA256: control.Task.SHA256},
	}); err != nil {
		return result, err
	}
	sources, err := codeOnlyBranchWitness(ctx, binding, control)
	if err != nil {
		return result, err
	}
	sources["resident_exit"] = admission.MachineSettlementFile{Path: exit.Path, SHA256: exit.SHA256}
	if len(leases) == 0 && !reflect.DeepEqual(sources, archivedSources) {
		return result, errors.New("original returned code-only Worker evidence changed")
	}
	result["code_only_sources"] = sources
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
		if observed[preparation].Closed && len(leases) == 0 && fenced {
			result["status"], result["runtime_disk_bytes"], result["resident_lease_returned"] = "code_only_runtime_retired", 0, true
			result["worker_lease_returned"] = len(leases) == 0
			return result, nil
		}
	}
	if !apply {
		result["status"] = "eligible"
		result["code_only_worker_lease_held"], result["runtime_storage_present"] = len(leases) != 0, present
		result["next"] = map[string]any{"owner": "noodle.swap-manager", "operation": "code_only_host_retirement",
			"argv": []string{executable, "host", "retire-completed", "--goal-file", goal.Path, "--expected-host-instance", instance, "--code-only", "--apply"}}
		return result, nil
	}
	result["status"] = "unknown"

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
		if err := budget.ReturnUncreatedWorker(lease, sources, func() error {
			absent, err := generation.Process.GroupAbsent()
			if err != nil || !absent {
				return errors.Join(errors.New("original code-only process group is running or unknown"), err)
			}
			if err := loopruntime.VerifySessionReadbackFiles(map[string]loopruntime.SessionReadbackFileRef{
				"control": controlRef, "task": {Path: control.Task.Path, SHA256: control.Task.SHA256},
			}); err != nil {
				return err
			}
			fresh, err := codeOnlyBranchWitness(ctx, *lease.Binding, control)
			if err != nil {
				return err
			}
			fresh["resident_exit"] = sources["resident_exit"]
			if !reflect.DeepEqual(fresh, sources) {
				return errors.New("original code-only sources changed before returning the worker")
			}
			return nil
		}); err != nil {
			return result, err
		}
	}
	if leases, err := admission.ReadMachineSessionLeases(dir, machineOwner, current.ContextID, current.ProjectDir); err != nil || len(leases) != 0 {
		return result, errors.Join(errors.New("original code-only worker capacity is still held"), err)
	}
	historicalRoot := ""
	if historical {
		historicalRoot = host
	}
	before, err := emptyRetirementSelectionPreimage(selectionPath, historicalRoot)
	if err != nil {
		return result, err
	}
	if err := saveEmptyRetirementGoalPhase(selectionPath, before, historicalRoot, "retired"); err != nil {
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
	result["effects"] = []string{"code_only_runtime_retirement"}
	return result, nil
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

func codeOnlyBranchWitness(ctx context.Context, b admission.MachineSessionBinding, control worktree.TaskControl) (map[string]admission.MachineSettlementFile, error) {
	runtimeDir := filepath.Join(b.ProjectDir, ".noodle")
	var snapshot struct {
		State state.State `json:"state"`
	}
	snapshotRef, err := loopruntime.ReadSessionReadbackFile(filepath.Join(runtimeDir, "state.snapshot.json"), &snapshot)
	if err != nil {
		return nil, err
	}
	order := snapshot.State.Orders[b.OrderID]
	if order.OrderID != b.OrderID || b.StageIndex < 0 || b.StageIndex >= len(order.Stages) {
		return nil, errors.New("original code-only order or stage differs")
	}
	stage := order.Stages[b.StageIndex]
	if stage.StageIndex != b.StageIndex || stage.Runtime != b.Runtime || stage.Merge != nil ||
		b.RetryCount < 0 || b.RetryCount >= len(stage.Attempts) {
		return nil, errors.New("original code-only stage or attempt differs")
	}
	attempt := stage.Attempts[b.RetryCount]
	if attempt.AttemptID != b.AttemptID || attempt.SessionID != b.SessionID ||
		attempt.WorktreeName != filepath.Base(b.WorktreePath) ||
		(attempt.Status != state.AttemptFailed && attempt.Status != state.AttemptCancelled) {
		return nil, errors.New("original code-only attempt does not have a terminal non-delivery")
	}
	var dispatch codeOnlyDispatch
	ref, err := loopruntime.ReadSessionReadbackFile(filepath.Join(runtimeDir, "sessions", b.SessionID, "openshell-dispatch.json"), &dispatch)
	if err != nil {
		return nil, err
	}
	branch := "refs/heads/" + attempt.WorktreeName
	command := exec.CommandContext(ctx, "git", "-C", control.Repository, "rev-parse", "--verify", "--end-of-options", branch+"^{commit}")
	command.Env = retirementGitEnvironment()
	raw, err := command.Output()
	if err != nil || !dispatch.unstarted(b, strings.TrimSpace(string(raw))) {
		return nil, errors.Join(errors.New("original code-only branch or pre-creation outcome is unavailable"), err)
	}
	list := exec.CommandContext(ctx, "git", "-C", control.Repository, "worktree", "list", "--porcelain", "-z")
	list.Env = retirementGitEnvironment()
	listing, err := list.Output()
	if err != nil || !strings.HasPrefix(string(listing), "worktree ") {
		return nil, errors.Join(errors.New("original code-only worktree registration unavailable"), err)
	}
	entries := strings.Split(string(listing), "\x00")
	if slices.Contains(entries, "worktree "+b.WorktreePath) || slices.Contains(entries, "worktree "+dispatch.Target) ||
		slices.Contains(entries, "branch "+branch) {
		return nil, errors.New("original code-only Worker checkout is still registered")
	}
	return map[string]admission.MachineSettlementFile{
		"unstarted_dispatch": {Path: ref.Path, SHA256: ref.SHA256},
		"canonical_snapshot": {Path: snapshotRef.Path, SHA256: snapshotRef.SHA256},
	}, nil
}
