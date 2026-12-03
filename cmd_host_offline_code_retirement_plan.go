package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/procx"
	"github.com/poteto/noodle/internal/reducer"
	"github.com/poteto/noodle/internal/state"
	"github.com/poteto/noodle/internal/statever"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
	"github.com/poteto/noodle/worktree/archive"
)

type offlineCodeTask struct {
	Lease              admission.MachineSessionLease
	Control            worktree.TaskControl
	Session            loopruntime.ColdCompletedSession
	SavedHead          string
	Sources            map[string]loopruntime.SessionReadbackFileRef
	PreviousSettlement *admission.MachineReclamation `json:",omitempty"`
	NeverCreated       bool                          `json:",omitempty"`
	CheckoutArchive    *offlineCodeCheckoutArchive   `json:",omitempty"`
}

type offlineCodePlan struct {
	OwnersSHA                                                           string
	Processes                                                           map[string]procx.ProcessRecord
	Schema                                                              int
	Root, Instance                                                      string
	Goal, Profile, Template, Pool, Custody, ResidentSource, QuotaSource loopruntime.SessionReadbackFileRef
	Resident                                                            admission.Resident
	Quota                                                               admission.SourceResidentQuotaReturn
	Preparation                                                         admission.PreparationRef
	Tool                                                                archive.FileRef
	Tasks                                                               []offlineCodeTask
}

func readOfflineCodePlan(ctx context.Context, selected goalHostSelection, generation hostGeneration, tool archive.FileRef,
	external *hostOwnerBinding, inventories map[string]archive.FileRef) (offlineCodePlan, error) {
	root := selected.Root
	plan := offlineCodePlan{Schema: 1, Root: root, Instance: generation.ID, Goal: selected.Goal, Profile: selected.Profile, Template: selected.Template, Tool: tool}
	if generation.Preparation == nil || generation.Process.PID <= 0 || generation.Process.SessionID != generation.ID ||
		generation.Process.StartedAt.IsZero() || generation.SourceService != nil ||
		generation.Directory != filepath.Join(root, "g", generation.ID) {
		return plan, errors.New("original offline Host generation or resident preparation is incomplete")
	}
	plan.Preparation = *generation.Preparation
	if err := verifyGenerationPreparation(root, generation.Binary, generation.SHA, plan.Preparation); err != nil {
		return plan, err
	}
	if err := loopruntime.VerifyRetiredGoalVMStorage(root, selected.Profile, selected.Template); err != nil {
		return plan, err
	}
	pool, err := readHostPool(root)
	if err != nil || pool.Active != generation.ID || len(pool.Queue) != 0 || len(pool.Owners) == 0 {
		return plan, errors.Join(errors.New("original offline Host pool is unavailable or has competing work"), err)
	}
	plan.OwnersSHA, err = managedOwnersSHA(pool.Owners, "")
	if err != nil {
		return plan, err
	}
	plan.Processes = make(map[string]procx.ProcessRecord, len(pool.Generations))
	for id, historical := range pool.Generations {
		plan.Processes[id] = historical.Process
	}
	if plan.Pool, err = loopruntime.ReadSessionReadbackFile(filepath.Join(root, "pool.json"), nil); err != nil {
		return plan, err
	}
	profile, err := loopruntime.LoadOpenShellProfile(selected.Profile.Path)
	if err != nil {
		return plan, err
	}
	// Match ordinary Host and archived-checkout custody. The independently
	// validated Goal-owned profile provides paths, while the Host owns custody.
	profile.Gateway.ControlRoot = root
	residents := map[string]admission.Resident{}
	plan.ResidentSource, err = loopruntime.ReadSessionReadbackFile(filepath.Join(generation.Directory, "residents.json"), &residents)
	if err != nil || len(residents) != 1 {
		return plan, errors.Join(errors.New("original offline OpenShell resident is missing or ambiguous"), err)
	}
	guard, err := loopruntime.OpenShellGatewayGuardID(profile.Gateway)
	plan.Resident = residents[profile.Gateway.Resident.Name]
	if err != nil || plan.Resident.ID != profile.Gateway.Resident.Name || plan.Resident.GuardID != guard {
		return plan, errors.Join(errors.New("original offline OpenShell resident identity differs"), err)
	}
	if err := checkOfflineCodeProcesses(ctx, pool, plan, profile); err != nil {
		return plan, err
	}
	var custody loopruntime.OpenShellCustodyState
	plan.Custody, err = loopruntime.ReadSessionReadbackFile(filepath.Join(root, "openshell", "custody", "owner.json"), &custody)
	if err != nil {
		return plan, err
	}
	machine, err := admission.DefaultMachineCapacityDirectory()
	if err != nil {
		return plan, err
	}
	contexts := make([]string, 0, len(pool.Owners))
	expectedLeases := []string{plan.Preparation.ID}
	sessions := make([]loopruntime.ColdCompletedSession, 0, len(pool.Owners))
	keys := make([]string, 0, len(pool.Owners))
	for key := range pool.Owners {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	usedInventories := 0
	for _, key := range keys {
		var native *hostOwnerBinding
		if external != nil && external.Original.RequestID == key {
			native = external
		}
		task, taskErr := readOfflineCodeTask(ctx, machine, selected, generation, pool.Owners[key], key, tool, native, inventories)
		if taskErr != nil {
			return plan, fmt.Errorf("original offline context %s: %w", key, taskErr)
		}
		if slices.Contains(contexts, task.Lease.ContextID) {
			return plan, errors.New("original offline Host context is duplicated")
		}
		contexts = append(contexts, task.Lease.ContextID)
		if task.PreviousSettlement == nil {
			expectedLeases = append(expectedLeases, task.Lease.ID)
		} else if err := loopruntime.VerifyOfflineArchivedCheckoutCustody(custody, task.Session, task.PreviousSettlement.NativeDeletionOutcome); err != nil {
			return plan, err
		}
		if !task.NeverCreated {
			sessions = append(sessions, task.Session)
		}
		if task.CheckoutArchive != nil {
			usedInventories++
		}
		plan.Tasks = append(plan.Tasks, task)
	}
	if usedInventories != len(inventories) {
		return plan, errors.New("offline Test Manager inventory does not name exactly the held original checkouts")
	}
	if err := loopruntime.VerifyOfflineCodeOnlySessions(profile, custody, sessions); err != nil {
		return plan, err
	}
	if _, err := reclaimOfflineCodeRuntime(plan, false); err != nil {
		return plan, err
	}
	held, err := admission.ReadMachineHostReservations(machine, root)
	slices.Sort(expectedLeases)
	if err != nil || !slices.Equal(expectedLeases, held) {
		return plan, errors.Join(errors.New("original offline Host has unaccounted machine reservations"), err)
	}
	var quota struct {
		Leases map[string]json.RawMessage `json:"leases"`
	}
	plan.QuotaSource, err = loopruntime.ReadSessionReadbackFile(filepath.Join(root, "quota", "quota.json"), &quota)
	if err != nil || len(quota.Leases) > 1 {
		return plan, errors.Join(errors.New("original offline Host quota has unaccounted allocations"), err)
	}
	raw, err := os.ReadFile(plan.QuotaSource.Path)
	if err != nil || hostDigest(raw) != plan.QuotaSource.SHA256 {
		return plan, errors.Join(errors.New("original offline quota changed during readback"), err)
	}
	if len(quota.Leases) == 0 {
		err = verifyOfflineCodeReturnedQuota(plan, raw)
	} else {
		plan.Quota, err = admission.PrepareSourceResidentQuotaReturnV3(raw, generation.ID, contexts, plan.Resident.ID)
	}
	if err != nil {
		return plan, err
	}
	return plan, verifyOfflineCodeSources(plan)
}

func verifyOfflineCodeReturnedQuota(plan offlineCodePlan, raw []byte) error {
	resident := plan.Resident
	if resident.State != "exited" || resident.PID <= 0 || resident.ProcessGroup <= 0 ||
		resident.Started == "" || resident.Error != "" || len(resident.Contexts) != 0 {
		return errors.New("original offline resident exit is required to read back previously returned quota")
	}
	for _, consumer := range resident.ConsumerLeases {
		if consumer.State != "released" {
			return errors.New("original offline resident consumer quota is unreturned")
		}
	}
	contexts := make([]string, 0, len(plan.Tasks))
	for _, task := range plan.Tasks {
		contexts = append(contexts, task.Lease.ContextID)
	}
	released := slices.Clone(resident.Released)
	slices.Sort(contexts)
	slices.Sort(released)
	if len(contexts) == 0 || !slices.Equal(contexts, released) {
		return errors.New("original offline resident release does not match its exact contexts")
	}
	return admission.VerifyEmptySourceResidentQuotaV3(raw)
}

func readOfflineCodeTask(ctx context.Context, machine string, selected goalHostSelection, generation hostGeneration, owner hostTaskOwner, key string,
	tool archive.FileRef, native *hostOwnerBinding, inventories map[string]archive.FileRef) (offlineCodeTask, error) {
	var task offlineCodeTask
	current := owner.Current
	if owner.MaintenanceHold != "" || owner.Original.HoldHostRetirement || current.HoldHostRetirement ||
		!current.CleanupCompleted || current.RequestID != key || current.HostInstanceID != generation.ID ||
		current.HostDir != selected.Root || filepath.Dir(filepath.Dir(current.ProjectDir)) != filepath.Join(selected.Root, "controls") {
		return task, errors.New("original local-only context differs or holds publication retirement")
	}
	control, err := loopruntime.ReadSessionReadbackFile(filepath.Join(filepath.Dir(current.ProjectDir), "control.json"), &task.Control)
	if err != nil || task.Control.Schema != 2 || task.Control.Status != "prepared" || task.Control.ControlRoot != current.ProjectDir {
		return task, errors.Join(errors.New("original offline checkout control differs"), err)
	}
	var semantic map[string]json.RawMessage
	input, err := loopruntime.ReadSessionReadbackFile(task.Control.Task.Path, &semantic)
	if err != nil || input != loopruntime.SessionReadbackFileRef(task.Control.Task) || semantic["github_submission"] != nil || semantic["authorization"] != nil {
		return task, errors.Join(errors.New("original offline task source or local-only authority differs"), err)
	}
	if native == nil {
		requestPath := filepath.Join(filepath.Dir(input.Path), "owner", "admission", "host-request.json")
		native, err = readHostOwnerBinding(requestPath)
	}
	if err != nil || native == nil || native.Current != current || native.Original.RequestID != key ||
		native.AdmissionBinary.SHA256 != generation.SHA || native.ExecutionBinary.SHA256 != generation.SHA {
		return task, errors.Join(errors.New("original offline native admission differs"), err)
	}
	machineOwner := hostMachineGenerationOwner(selected.Root, generation.ID)
	rows, err := admission.ReadMachineSessionLeases(machine, machineOwner, current.ContextID, current.ProjectDir)
	if err != nil || len(rows) > 1 || len(rows) == 1 && rows[0].Binding == nil {
		return task, errors.Join(errors.New("original offline worker lease is missing or ambiguous"), err)
	}
	if len(rows) == 0 {
		if owner.State != "terminal" {
			return task, errors.New("original offline worker lease is missing")
		}
		lease, proof, err := admission.ReadOfflineArchivedCheckout(machine, selected.Root, machineOwner, current.ContextID, current.ProjectDir, task.Control.Preparation)
		if err != nil {
			return task, err
		}
		task.Lease, task.PreviousSettlement = lease, &proof
	} else {
		task.Lease = rows[0]
	}
	binding := *task.Lease.Binding
	prepared, err := admission.ReadMachinePreparations(machine, task.Control.Preparation)
	preparation := prepared[task.Control.Preparation]
	if err != nil || !codeOnlyControlMatches(task.Control, binding, preparation, machineOwner, selected.Root, selected.Goal, generation) {
		return task, errors.Join(errors.New("original offline machine preparation differs"), err)
	}
	runtimeDir := filepath.Join(current.ProjectDir, ".noodle")
	var snapshot reducer.DurableSnapshot
	stateRef, err := loopruntime.ReadSessionReadbackFile(filepath.Join(runtimeDir, "state.snapshot.json"), &snapshot)
	order := snapshot.State.Orders[binding.OrderID]
	if err != nil || snapshot.State.SchemaVersion != statever.Current || snapshot.EffectLedger == nil ||
		order.OrderID != binding.OrderID || len(order.Stages) != 1 || binding.StageIndex != 0 {
		return task, errors.Join(errors.New("original offline order snapshot differs"), err)
	}
	stage := order.Stages[0]
	retry := binding.RetryCount
	if stage.StageIndex != 0 || stage.Runtime != "openshell" || stage.Merge != nil || retry != 0 || len(stage.Attempts) != 1 ||
		stage.TaskKey != "local-task" || stage.Skill != "local-task" {
		return task, errors.New("original offline work contains an unaccounted order, merge or attempt")
	}
	attempt := stage.Attempts[retry]
	if attempt.AttemptID != binding.AttemptID || attempt.SessionID != binding.SessionID ||
		attempt.WorktreeName != filepath.Base(binding.WorktreePath) ||
		(attempt.Status != state.AttemptCompleted && attempt.Status != state.AttemptCancelled && attempt.Status != state.AttemptFailed) {
		return task, errors.New("original offline worker attempt is not terminal")
	}
	for _, effect := range snapshot.EffectLedger {
		if effect.Status == reducer.EffectLedgerRunning || effect.Status == reducer.EffectLedgerFailed {
			return task, fmt.Errorf("original offline task effect %s is unresolved", effect.EffectID)
		}
	}
	completed := loopruntime.CompletedSessionBinding{OrderID: binding.OrderID, SessionID: binding.SessionID,
		WorktreePath: filepath.Join(current.ProjectDir, ".worktrees", attempt.WorktreeName), Provider: stage.Provider, Model: stage.Model, StageIndex: binding.StageIndex, RetryCount: retry}
	session, dispatch, err := loopruntime.ReadOfflineCodeOnlySession(ctx, runtimeDir, current.ContextID, task.Control.Repository, completed)
	task.Sources = native.Sources
	delete(task.Sources, "host_pool")
	task.Sources["control"], task.Sources["task"], task.Sources["canonical"] = control, input, stateRef
	if err != nil {
		witness, head, unstartedErr := codeOnlyBranchWitness(ctx, binding, task.Control)
		if unstartedErr != nil || task.PreviousSettlement != nil ||
			loopruntime.SessionReadbackFileRef(witness["canonical_snapshot"]) != stateRef {
			return task, errors.Join(errors.New("original offline stopped or never-created worker receipt differs"), err, unstartedErr)
		}
		task.NeverCreated, task.SavedHead = true, head
		task.Sources["unstarted_dispatch"] = loopruntime.SessionReadbackFileRef(witness["unstarted_dispatch"])
	} else {
		task.Session, task.Sources["dispatch"] = session, dispatch
		if string(session.OutcomeStatus) != string(attempt.Status) {
			if attempt.Status != state.AttemptFailed || session.OutcomeStatus != loopruntime.StatusCompleted {
				return task, errors.New("original offline stopped worker outcome differs")
			}
			history, err := loop.ReadRejectedReviewHistory(runtimeDir, binding.OrderID)
			if err != nil || history.Head != session.CandidateHead || history.Sources["canonical_snapshot"] != stateRef ||
				!slices.Equal(history.Attempts, []loop.RejectedReviewAttempt{{StageIndex: binding.StageIndex, AttemptID: binding.AttemptID, SessionID: binding.SessionID}}) {
				return task, errors.Join(errors.New("original completed worker differs from the rejected review"), err)
			}
			task.Sources["rejected_review_events"] = history.Sources["rejected_review_events"]
		}
	}
	if proof := task.PreviousSettlement; proof != nil && (proof.NativeAttemptID != session.NativeAttemptID || proof.SandboxID != session.SandboxID) {
		return task, errors.New("original prior machine settlement names another VM or attempt")
	}
	branch := "refs/heads/" + attempt.WorktreeName
	raw, err := codeOnlyGit(ctx, task.Control.Repository, "rev-parse", "--verify", "--end-of-options", branch+"^{commit}")
	savedHead := strings.TrimSpace(string(raw))
	if err != nil || !codeOnlyCommit.MatchString(savedHead) || task.NeverCreated && savedHead != task.SavedHead {
		return task, errors.Join(errors.New("original offline branch has no exact committed head"), err)
	}
	task.SavedHead = savedHead
	if !task.NeverCreated {
		if _, err := codeOnlyGit(ctx, task.Control.Repository, "merge-base", "--is-ancestor", session.CandidateHead, task.SavedHead); err != nil {
			return task, errors.Join(errors.New("original offline publication is not preserved on its original branch"), err)
		}
	}
	checkout, err := readCodeOnlyCheckoutStatus(ctx, binding, task.Control, task.SavedHead, true)
	var hold *offlineCodeTestNamespaceHold
	if errors.As(err, &hold) {
		hold.ContextID, hold.OriginalRequest = task.Lease.ContextID, native.Request
		if inventory, ok := inventories[hold.Repository]; ok {
			checkout, err = readCodeOnlyCheckoutWithTestNamespace(ctx, binding, task.Control, task.SavedHead, true, true)
			if err == nil && !checkout {
				err = errors.New("original offline Test namespace checkout disappeared")
			}
			if err == nil && task.PreviousSettlement != nil {
				err = errors.New("original previously archived worktree unexpectedly exists")
			}
			if err == nil {
				task.CheckoutArchive, err = readOfflineCheckoutArchive(ctx, task, tool, inventory, preparation.Source, generation.ID, hold.Namespace)
			}
		}
	}
	if err != nil {
		return task, err
	}
	if checkout {
		if task.PreviousSettlement != nil {
			return task, errors.New("original previously archived worktree unexpectedly exists")
		}
		if err := preflightCodeOnlyWorktrunk(ctx, tool, preparation.Source, task.Control.Repository); err != nil {
			return task, err
		}
	}
	return task, loopruntime.VerifySessionReadbackFiles(task.Sources)
}

func verifyOfflineCodeSources(plan offlineCodePlan) error {
	files := map[string]loopruntime.SessionReadbackFileRef{"goal": plan.Goal, "profile": plan.Profile,
		"template": plan.Template, "custody": plan.Custody, "residents": plan.ResidentSource}
	if err := loopruntime.VerifySessionReadbackFiles(files); err != nil {
		return err
	}
	for _, task := range plan.Tasks {
		if err := loopruntime.VerifySessionReadbackFiles(task.Sources); err != nil {
			return err
		}
	}
	return nil
}

func checkOfflineCodeProcesses(ctx context.Context, pool hostPool, plan offlineCodePlan, profile loopruntime.OpenShellProfile) error {
	ownersSHA, err := managedOwnersSHA(pool.Owners, "")
	if err != nil || ownersSHA != plan.OwnersSHA || len(pool.Queue) != 0 || len(plan.Processes) != len(pool.Generations) {
		return errors.Join(errors.New("original offline Host owners, generations or pending versions changed"), err)
	}
	for key, generation := range pool.Generations {
		if expected, ok := plan.Processes[key]; !ok || expected != generation.Process {
			return errors.New("original offline Host kernel identity changed")
		}
		if generation.SourceService != nil || generation.Process.PID <= 0 || generation.Process.SessionID != generation.ID || generation.Process.StartedAt.IsZero() {
			return errors.New("original offline Host generation is missing process identity or is the protected Source")
		}
		absent, err := procx.ProcessGroupAbsent(generation.Process.PID)
		if err != nil || !absent {
			return errors.Join(errors.New("original offline Host process group still exists or is unknown"), err)
		}
	}
	resident := plan.Resident
	if resident.PID <= 0 || resident.ProcessGroup <= 0 || resident.Started == "" {
		return errors.New("original offline Gateway process identity is incomplete")
	}
	for _, id := range []int{resident.PID, resident.ProcessGroup} {
		absent, err := procx.ProcessGroupAbsent(id)
		if err != nil || !absent {
			return errors.Join(errors.New("original offline Gateway process group still exists or is unknown"), err)
		}
	}
	for _, child := range resident.ObservedDescendants {
		if child.PID <= 0 || child.ProcessGroup <= 0 || child.Started == "" {
			return errors.New("original offline Gateway descendant identity is incomplete")
		}
		for _, id := range []int{child.PID, child.ProcessGroup} {
			absent, err := procx.ProcessGroupAbsent(id)
			if err != nil || !absent {
				return errors.Join(errors.New("original offline Gateway descendant still exists or is unknown"), err)
			}
		}
	}
	endpoint, err := url.Parse(profile.Gateway.Binding.Gateway)
	if err != nil || endpoint.Scheme != "https" || endpoint.User != nil || endpoint.Port() == "" || !net.ParseIP(endpoint.Hostname()).IsLoopback() {
		return errors.New("original offline Gateway endpoint is not an exact local listener")
	}
	connection, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", endpoint.Host)
	if err == nil {
		_ = connection.Close()
		return errors.New("original offline Gateway has a listener")
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return errors.New("original offline Gateway listener is unresolved")
	}
	return verifyOfflineCodeHandles(ctx, filepath.Join(plan.Root, "openshell"))
}

func verifyOfflineCodeHandles(ctx context.Context, dir string) error {
	if goruntime.GOOS != "darwin" {
		return errors.New("offline OpenShell retirement requires native macOS process and open-file observation")
	}
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil || canonical != dir {
		return errors.Join(errors.New("original offline OpenShell runtime directory differs"), err)
	}
	check, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(check, "/usr/sbin/lsof", "-nP", "-Fpn", "+D", dir)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	raw, err := cmd.CombinedOutput()
	// A missing result is evidence only when lsof actually completed its scan.
	// The offline operation itself holds an open custody lock in this tree.
	var failure *exec.ExitError
	if check.Err() != nil || err != nil && (!errors.As(err, &failure) || failure.ExitCode() != 1) {
		return errors.New("original offline VM and database open-file observation failed")
	}
	if !offlineCodeHandleScan(string(raw), os.Getpid(), filepath.Join(dir, "custody", "owner.lock")) {
		return errors.New("original offline VM or database still has open handles, or scan is incomplete")
	}
	return nil
}

func offlineCodeHandleScan(raw string, pid int, ownLock string) bool {
	if raw == "" {
		return true
	}
	want := fmt.Sprintf("p%d", pid)
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	return len(lines) == 3 && lines[0] == want && strings.HasPrefix(lines[1], "f") && lines[2] == "n"+ownLock
}
