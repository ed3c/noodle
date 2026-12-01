package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/poteto/noodle/config"
	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/execution"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
)

type archivedCheckoutSource struct {
	binding     *hostOwnerBinding
	request     hostRequestBinding
	pool        hostPool
	runtime     string
	machine     string
	roots       []string
	preparation admission.PreparationRef
	profile     loopruntime.OpenShellProfile
	reservation loopruntime.GoalProfileReceipt
	checkout    loop.ArchivedCompletedCheckout
	refs        map[string]loopruntime.SessionReadbackFileRef
}

func readArchivedCheckoutSource(request loopruntime.SessionReadbackFileRef, binding hostRequestBinding, instance, hold string) (archivedCheckoutSource, error) {
	var result archivedCheckoutSource
	owner, err := readHostOwnerBindingWithHold(request.Path, hold)
	if err != nil {
		return result, err
	}
	if owner.Request != request || owner.HostRoot != binding.HostDir || owner.Original.HostInstanceID != instance ||
		owner.Current.HostInstanceID != instance || owner.Original.ContextID != owner.Current.ContextID || !owner.Current.CleanupCompleted {
		return result, errors.New("original completed cleanup context differs")
	}
	pool, err := readHostPool(owner.HostRoot)
	if err != nil {
		return result, err
	}
	row := pool.Owners[binding.RequestID]
	generation := pool.Generations[instance]
	if row.ContextInputs == nil || row.Current != owner.Current || generation.Preparation == nil {
		return result, errors.New("original Host owner or preparation is unavailable")
	}
	project, storage := owner.Current.ProjectDir, row.ContextInputs.StorageRoot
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
	raw, err := readHostRequestConfig(hostRequest{ProjectDir: project, ConfigPath: binding.ConfigPath})
	if err != nil || hostDigest(raw) != binding.ConfigSHA256 {
		return result, errors.Join(errors.New("original accepted configuration differs"), err)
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
	rows, err := admission.ReadMachinePreparations(machine, control.Preparation, *generation.Preparation)
	if err != nil {
		return result, err
	}
	task := rows[control.Preparation]
	b := task.Source.Bindings
	if task.Source.Purpose != "task-preparation" || !task.EffectsPossible || !task.Promoted || !task.SessionBound ||
		task.ContextID != owner.Current.ContextID || task.Runtime != "openshell" || task.OrderID != cfg.Runtime.AdmittedOrders[0] ||
		task.Owner != hostMachineGenerationOwner(owner.HostRoot, instance) || b["control_root"] != project ||
		b["host_root"] != owner.HostRoot || b["task_path"] != control.Task.Path || b["task_sha256"] != control.Task.SHA256 ||
		b["repository"] != control.Repository || b["head"] != control.Head || b["execution_binary"] != generation.Binary+"/"+generation.SHA {
		return result, errors.New("original admitted task preparation differs")
	}
	var roots []string
	if json.Unmarshal([]byte(b["planned_roots"]), &roots) != nil || len(roots) < 5 ||
		roots[0] != owner.HostRoot || roots[1] != project || roots[3] != storage {
		return result, errors.New("original task preparation archive storage differs")
	}
	policy, err := exitedArchivePolicy(b, roots)
	if err != nil {
		return result, err
	}
	reservation, err := loopruntime.ReadGoalOpenShellReservation(owner.HostRoot)
	resident := rows[*generation.Preparation]
	residentSource := resident.Source.Bindings
	if err != nil || resident.Source.Purpose != "host-resident" || !resident.EffectsPossible ||
		residentSource["host_root"] != owner.HostRoot || residentSource["binary_path"] != generation.Binary ||
		residentSource["binary_sha256"] != generation.SHA || residentSource["template_path"] != reservation.Template.Path ||
		residentSource["template_sha256"] != reservation.Template.SHA256 || residentSource["template_policy"] != reservation.TemplatePolicySHA256 ||
		reservation.Profile.SHA256 != b["profile"] {
		return result, errors.Join(errors.New("original resident preparation or profile differs"), err)
	}
	profile, err := loadSessionObserverProfile(reservation.Profile.Path, reservation.Profile)
	if err != nil || profile.Gateway.Resident.ForceAfterGrace {
		return result, errors.Join(errors.New("original maintenance Gateway source differs or permits force"), err)
	}
	profile.Gateway.ControlRoot = owner.HostRoot
	if !filepath.IsAbs(row.ContextInputs.Home) {
		return result, errors.New("original archive reader home is unavailable")
	}
	// Archive verification only reads the original local Git objects. It does
	// not need the old worker's credentials or permit replacement objects.
	environment := []string{"HOME=" + row.ContextInputs.Home, "GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1"}
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "PATH=") || strings.HasPrefix(entry, "TMPDIR=") {
			environment = append(environment, entry)
		}
	}
	e, err := execution.New(project, environment)
	if err != nil {
		return result, err
	}
	app, err := worktree.NewAppWithExecution(e)
	if err != nil || app.Root != project || app.CommonDir != roots[2] {
		return result, errors.Join(errors.New("original archived Git repository differs"), err)
	}
	checkout, err := loop.ReadArchivedCompletedCheckout(e, runtime, owner.Current.ContextID, cfg, policy)
	if err != nil {
		return result, err
	}
	codec, err := archivePreparationFile(b["codec"])
	if err != nil {
		return result, err
	}
	sources := maps.Clone(checkout.Sources)
	// The original actor can append its pause ACK and checkpoint before detach.
	delete(sources, "canonical_snapshot")
	delete(sources, "main_ack")
	sources["task_control"], sources["archive_policy"], sources["archive_codec"] = controlRef, loopruntime.SessionReadbackFileRef(policy), codec
	sources["task"] = loopruntime.SessionReadbackFileRef{Path: control.Task.Path, SHA256: control.Task.SHA256}
	sources["goal"] = loopruntime.SessionReadbackFileRef{Path: b["goal_path"], SHA256: b["goal_sha256"]}
	sources["profile"], sources["template"] = reservation.Profile, reservation.Template
	return archivedCheckoutSource{owner, binding, pool, runtime, machine, roots, control.Preparation, profile, reservation, checkout, sources},
		loopruntime.VerifySessionReadbackFiles(sources)
}

func readArchivedRetirementPlan(ctx context.Context, source archivedCheckoutSource) (archivedCheckoutRetirement, error) {
	var plan archivedCheckoutRetirement
	o := source.binding
	before := source.pool.Owners[o.Current.RequestID]
	g := source.pool.Generations[o.Current.HostInstanceID]
	if before.State != "owned" || before.ControllerOnly || before.MaintenanceHold != "" || before.RoundState != nil ||
		o.Current.ContextState != "active" || g.ID != source.pool.Active || g.State != "active" || g.SourceService != nil {
		return plan, errors.New("archived retirement requires the original dedicated active owner")
	}
	plan = archivedCheckoutRetirement{Schema: 1, Request: o.Request, Generation: g, OwnerBefore: before,
		Operation: source.checkout.Operation, Head: source.checkout.Expected.Head, Attempts: source.checkout.Attempts, Sources: source.refs}
	if _, err := plan.generation(source.pool); err != nil {
		return plan, err
	}
	frame, err := readSessionObserverFrame(ctx, o, o.Request.Path, source.profile.Gateway)
	if err != nil {
		return plan, err
	}
	var resources sessionObserverResources
	if err = json.Unmarshal(frame.Resources, &resources); err != nil || resources.Resources == nil || resources.Resources.Active == nil ||
		*resources.Resources.Active != 0 || resources.Resources.Quota == nil || resources.Resources.Quota.Allocations != 1 ||
		resources.Resources.Quota.Residents != 1 || resources.Resources.Quota.Owned != 1 || frame.Resident.ForceAfterGrace ||
		len(frame.Resident.Contexts) != 1 || frame.Resident.Contexts[0] != o.Current.ContextID || len(frame.Resident.ConsumerLeases) != 0 {
		return plan, errors.Join(errors.New("original checkout requires one exclusive Gateway and zero active workers"), err)
	}
	if g.Process.PID != frame.Host.Process.PID || g.Process.SessionID != g.ID || g.Process.StartedAt.IsZero() {
		return plan, errors.New("original archived Host process generation differs")
	}
	plan.Host, plan.Gateway, plan.Resident = frame.Host, frame.Gateway, frame.Resident
	rawStatus, err := os.ReadFile(filepath.Join(source.runtime, "status.json"))
	if err != nil {
		return plan, err
	}
	plan.LoopMode, _, err = readMaintenanceStatus(rawStatus)
	if err != nil {
		return plan, err
	}
	if err := verifyArchivedStoppedInventory(source, plan.sessions()); err != nil {
		return plan, err
	}
	leases, err := admission.ReadMachineSessionLeases(source.machine, hostMachineGenerationOwner(o.HostRoot, g.ID), o.Current.ContextID, o.Current.ProjectDir)
	if err != nil || len(leases) != 1 || leases[0].Binding == nil {
		return plan, errors.Join(errors.New("exact original archived worker lease unavailable"), err)
	}
	lease := leases[0]
	retry := lease.Binding.RetryCount
	if lease.ID != source.preparation.ID || retry < 0 || retry >= len(plan.Attempts) || *lease.Binding != plan.Attempts[retry].Machine {
		return plan, errors.New("original worker lease belongs to a different archived attempt")
	}
	plan.Lease = lease
	// The promoted task preparation is the worker nonce. No other Host
	// reservation can be omitted from the retirement bound.
	want := []string{g.Preparation.ID, lease.ID}
	if err := verifyArchivedHostReservations(source, want); err != nil {
		return plan, err
	}
	return plan, nil
}

func (p archivedCheckoutRetirement) generation(pool hostPool) (hostGeneration, error) {
	old, ok := pool.Generations[p.Generation.ID]
	frozen := old
	frozen.State, frozen.ResidentExit = p.Generation.State, p.Generation.ResidentExit
	if !ok || !sameArchivedHostState(frozen, p.Generation) || old.Preparation == nil || len(pool.Owners) != 1 ||
		(pool.Active == old.ID && old.State != "active") ||
		(pool.Active == "" && old.State != "retiring" && old.State != "exiting" && old.State != "exited") ||
		(pool.Active != "" && pool.Active != old.ID) {
		return old, errors.New("original archived Host generation or routing changed")
	}
	for id, other := range pool.Generations {
		if id != old.ID && generationLive(other) {
			return old, errors.New("original archived Host has another live generation")
		}
	}
	for _, pending := range pool.Queue {
		if pending.State == "queued" || pending.State == "starting" || pending.State == "blocked" {
			return old, errors.New("original archived Host has a competing version request")
		}
	}
	return old, nil
}

func (p archivedCheckoutRetirement) verify(s archivedCheckoutSource) error {
	if p.Operation != s.checkout.Operation || p.Head != s.checkout.Expected.Head || !reflect.DeepEqual(p.Attempts, s.checkout.Attempts) ||
		!reflect.DeepEqual(p.Sources, s.refs) || p.Lease.Binding == nil || p.Lease.ID != s.preparation.ID ||
		p.Lease.ContextID != s.binding.Current.ContextID || p.Lease.Owner != hostMachineGenerationOwner(s.binding.HostRoot, p.Generation.ID) {
		return errors.New("original archived candidate, attempt inventory or evidence changed")
	}
	retry := p.Lease.Binding.RetryCount
	if retry < 0 || retry >= len(p.Attempts) || *p.Lease.Binding != p.Attempts[retry].Machine {
		return errors.New("original archived retirement intent names a different worker attempt")
	}
	return nil
}

func (p archivedCheckoutRetirement) sessions() []loopruntime.ColdCompletedSession {
	sessions := make([]loopruntime.ColdCompletedSession, 0, len(p.Attempts))
	for _, attempt := range p.Attempts {
		sessions = append(sessions, attempt.Session)
	}
	return sessions
}

func verifyArchivedStoppedInventory(source archivedCheckoutSource, sessions []loopruntime.ColdCompletedSession) error {
	var custody loopruntime.OpenShellCustodyState
	if _, err := loopruntime.ReadSessionReadbackFile(filepath.Join(source.profile.Gateway.Binding.StateRoot, "owner.json"), &custody); err != nil {
		return err
	}
	return loopruntime.VerifyColdCompletedSessions(source.profile, custody, sessions)
}
