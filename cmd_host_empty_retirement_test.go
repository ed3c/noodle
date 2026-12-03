package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/lockfile"
	"github.com/poteto/noodle/internal/procx"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree/archive"
)

func emptyRetirementControllerFixture(t *testing.T, fault string) (string, string, *admission.Budget, *noodleHost, emptyHostRetirementNative) {
	t.Helper()
	root, goal, template, binary := goalHostFixture(t)
	return emptyRetirementControllerFixtureAt(t, fault, root, goal, template, binary, "")
}

func emptyRetirementControllerFixtureAt(t *testing.T, fault, root, goal, template, binary, operation string) (string, string, *admission.Budget, *noodleHost, emptyHostRetirementNative) {
	t.Helper()
	isolatedGoalTemplatePath(t, root)
	owner := filepath.Join(root, "owner")
	id := strings.Repeat("b", 32)
	host := filepath.Join(owner, "h", id[:16])
	if err := os.MkdirAll(filepath.Join(owner, "goals"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(host, 0700); err != nil {
		t.Fatal(err)
	}
	materialized, err := loopruntime.MaterializeGoalOpenShellProfile(template, host, "127.0.0.1:12345")
	if err != nil {
		t.Fatal(err)
	}
	goalRef, err := loopruntime.ReadSessionReadbackFile(goal, nil)
	if err != nil {
		t.Fatal(err)
	}
	binaryRef, err := hostReadbackBinaryRef(binary)
	if err != nil {
		t.Fatal(err)
	}
	selected := goalHostSelection{Schema: 2, Goal: goalRef, Root: host, Template: materialized.Template, Profile: materialized.Profile, Noodle: binaryRef, Phase: "ready"}
	b := admission.NewBudget(9)
	if err = b.BindMachineCapacity(filepath.Join(root, "machine"), host+"/resident"); err != nil {
		t.Fatal(err)
	}
	claim := admission.ResourceClaim{Source: "original-owner-empty-resident-fixture", MemoryBytes: 10, CPUs: 1, DiskBytes: 20, DiskPaths: []string{root}, Policy: admission.CapacityPolicy{MemoryBytes: 1000, CPUs: 8, DiskSafetyBytes: 10, RecoverySamples: 2}}
	source := admission.PreparationSource{Purpose: "host-resident", Bindings: map[string]string{
		"host_root": host, "native_root": owner, "goal_path": goalRef.Path, "goal_sha256": goalRef.SHA256,
		"binary_path": binaryRef.Path, "binary_sha256": binaryRef.SHA256, "template_path": materialized.Template.Path, "template_sha256": materialized.Template.SHA256, "template_policy": materialized.TemplatePolicySHA256}}
	if operation != "" {
		operationRef, err := loopruntime.ReadSessionReadbackFile(operation, nil)
		if err != nil {
			t.Fatal(err)
		}
		selected.Operation = &operationRef
		source.Bindings["operation_path"], source.Bindings["operation_sha256"] = operationRef.Path, operationRef.SHA256
	}
	ref, err := b.PrepareMachineResources(context.Background(), source, claim, hostShutdownTestSampler{})
	if err != nil {
		t.Fatal(err)
	}
	if err = b.StartPreparationEffects(ref); err != nil {
		t.Fatal(err)
	}
	selected.Preparation = ref
	if err = saveGoalHostSelection(filepath.Join(owner, "goals", hostDigest([]byte(goalRef.Path+"\x00"+goalRef.SHA256))+".json"), selected); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(host, "g", id)
	if err = os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	generation := hostGeneration{ID: id, Directory: directory, Binary: binary, SHA: binaryRef.SHA256, Preparation: &ref, State: "active", Process: procx.ProcessRecord{PID: os.Getpid(), SessionID: id, StartedAt: time.Now().UTC()}}
	if err = updateHostPool(host, func(pool *hostPool) error { pool.Active = id; pool.Generations[id] = generation; return nil }); err != nil {
		t.Fatal(err)
	}
	if err = b.BindSharedQuota(filepath.Join(host, "quota"), id); err != nil {
		t.Fatal(err)
	}
	residents, err := admission.OpenResidents(directory)
	if err != nil {
		t.Fatal(err)
	}
	h := &noodleHost{dir: directory, instanceID: id, binaryPath: binary, binarySHA: binaryRef.SHA256, budget: b, residents: residents, contexts: map[string]*hostContext{}, rolling: &hostRolling{root: host, carry: map[string]rollingCarry{}}}
	identity := procx.NativeIdentity{PID: os.Getpid(), UID: os.Getuid(), StartSec: 1, Version: 1, Token: []byte("explicit test-only native identity")}
	exited := false
	native := emptyHostRetirementNative{
		budget:  func(string) (*admission.Budget, error) { return b, nil },
		observe: func(int) (procx.NativeIdentity, error) { return identity, nil },
		absent:  func(procx.ProcessRecord) (bool, error) { return exited, nil },
		rpc: func(ctx context.Context, actual string, req hostRequest) (json.RawMessage, error) {
			if actual != directory || req.Operation != "resources" {
				return nil, errors.New("foreign native readback")
			}
			// A serial actor also needs this lock for socket repair. The Owner
			// must never hold it while waiting for a resource RPC to complete.
			lock, err := lockfile.TryLock(filepath.Join(host, "pool.lock"))
			if err != nil {
				return nil, errors.New("resources barrier waited on its own pool lock")
			}
			lock.Close()
			pool, err := readHostPool(host)
			if err != nil {
				return nil, err
			}
			if pool.Active == "" {
				if fault == "raced-owner" {
					if err := updateHostPool(host, func(p *hostPool) error {
						p.Owners[strings.Repeat("c", 32)] = hostTaskOwner{State: "admitting"}
						return nil
					}); err != nil {
						return nil, err
					}
				} else if fault != "missing-witness" && !exited {
					if !h.advanceRolling(ctx) {
						return nil, errors.New("original inactive empty Actor did not retire")
					}
					if err := h.saveResidentExitWitness(); err != nil {
						return nil, err
					}
					exited = true
					if fault == "lost-actor-ack" {
						return nil, errors.New("original Actor reply was lost after witness")
					}
				}
			}
			return json.Marshal(h.resources())
		}}
	return owner, goal, b, h, native
}

func TestEmptyHostRetirementOriginalActorWitnessReturnsSameRow(t *testing.T) {
	for _, fault := range []string{"none", "lost-actor-ack"} {
		t.Run(fault, func(t *testing.T) {
			owner, goal, budget, h, native := emptyRetirementControllerFixture(t, fault)
			result, err := retireEmptyGoalHost(context.Background(), owner, goal, true, native)
			if err != nil || result["status"] != "retired" {
				t.Fatal("original empty retirement did not converge", result, err)
			}
			if snapshot := budget.Snapshot().MachineCapacity; snapshot == nil || snapshot.Leases != 0 {
				t.Fatal("original resident row remained held", snapshot)
			}
			pool, err := readHostPool(h.controlRoot())
			if err != nil || pool.Active != "" || pool.Generations[h.instanceID].ResidentExit == nil {
				t.Fatal("original Actor witness or fence was lost", pool, err)
			}
			for range 2 {
				again, err := retireEmptyGoalHost(context.Background(), owner, goal, false, native)
				if err != nil || again["status"] != "retired" {
					t.Fatal("original retirement readback lost closure", again, err)
				}
			}
			if _, err = os.Stat(filepath.Join(h.controlRoot(), "openshell", "profile.json")); err != nil {
				t.Fatal("retirement deleted original profile", err)
			}
		})
	}
}

func TestPinnedEmptyHostRetirementFencesOnlyItsOriginalUnusedGeneration(t *testing.T) {
	owner, goal, budget, h, native := emptyRetirementControllerFixture(t, "none")
	root := h.controlRoot()
	goalRef, err := loopruntime.ReadSessionReadbackFile(goal, nil)
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err = filepath.EvalSymlinks(binary)
	if err != nil {
		t.Fatal(err)
	}
	before, err := readHostPool(root)
	if err != nil {
		t.Fatal(err)
	}
	unpinned, err := retireEmptyGoalHost(t.Context(), owner, goal, false, native)
	legacy := []string{os.Args[0], "host", "retire-empty", "--goal-file", goal, "--apply"}
	if err != nil || unpinned["status"] != "empty_actor_observed" ||
		!reflect.DeepEqual(unpinned["next"].(map[string]any)["argv"], legacy) {
		t.Fatalf("original unpinned offer changed: %+v %v", unpinned, err)
	}
	native.pinnedCLI, native.expectedInstance = true, h.instanceID
	offer, err := retireEmptyGoalHost(t.Context(), owner, goal, false, native)
	argv := []string{binary, "host", "retire-empty", "--goal-file", goal, "--expected-host-instance", h.instanceID, "--apply"}
	next := map[string]any{"owner": "Noodle.Host", "operation": "empty_host_retirement", "argv": argv}
	if err != nil || offer["status"] != "empty_actor_observed" || offer["goal"] != goalRef ||
		offer["host_instance_id"] != h.instanceID || offer["host_root"] != root || !reflect.DeepEqual(offer["next"], next) {
		t.Fatalf("pinned offer did not bind the original generation: %+v %v", offer, err)
	}
	for _, variant := range []struct {
		name, reason string
		bound        bool
	}{
		{name: "replacement"},
		{name: "owner", reason: "other generations, requests or version queue"},
		{name: "invalid pin", reason: "original Host instance is invalid"},
		{name: "missing resident preparation", reason: "original resident preparation is missing", bound: true},
		{name: "foreign resident identity", reason: "original empty resident identity is missing, foreign or protected"},
		{name: "control checkout", reason: "original empty Host has control or custody evidence", bound: true},
	} {
		t.Run(variant.name, func(t *testing.T) {
			if err := updateHostPool(root, func(pool *hostPool) error {
				switch variant.name {
				case "replacement":
					replacement := pool.Generations[h.instanceID]
					replacement.ID = strings.Repeat("c", 32)
					replacement.Directory = filepath.Join(root, "g", replacement.ID)
					replacement.Process.SessionID = replacement.ID
					delete(pool.Generations, h.instanceID)
					pool.Generations[replacement.ID], pool.Active = replacement, replacement.ID
				case "owner":
					pool.Owners = map[string]hostTaskOwner{strings.Repeat("d", 32): {State: "terminal"}}
				case "missing resident preparation":
					generation := pool.Generations[h.instanceID]
					generation.Preparation = nil
					pool.Generations[h.instanceID] = generation
				case "foreign resident identity":
					generation := pool.Generations[h.instanceID]
					generation.SHA = strings.Repeat("e", 64)
					pool.Generations[h.instanceID] = generation
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if variant.name == "control checkout" {
				control := filepath.Join(root, "controls", "original-checkout")
				if err := os.MkdirAll(control, 0700); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Remove(control); err != nil {
						t.Error(err)
					}
				})
			}
			defer func() {
				if err := updateHostPool(root, func(pool *hostPool) error { *pool = before; return nil }); err != nil {
					t.Error(err)
				}
			}()
			observe := native
			if variant.name == "invalid pin" {
				observe.expectedInstance = "unknown"
			}
			observe.rpc = func(context.Context, string, hostRequest) (json.RawMessage, error) {
				t.Error("foreign or nonempty Host received an RPC")
				return nil, errors.New("unexpected RPC")
			}
			for _, apply := range []bool{false, true} {
				refused, err := retireEmptyGoalHost(t.Context(), owner, goal, apply, observe)
				if err == nil || refused["status"] != "refused" || refused["next"] != nil ||
					len(refused["effects"].([]string)) != 0 || !strings.Contains(err.Error(), variant.reason) ||
					budget.Snapshot().MachineCapacity.Leases != 1 {
					t.Fatalf("apply=%v did not preserve the original refusal: %+v %v", apply, refused, err)
				}
				if want := variant.name == "missing resident preparation"; errors.Is(err, errOriginalResidentPreparationMissing) != want {
					t.Fatalf("apply=%v missing preparation was misclassified: %v", apply, err)
				}
				if !apply && variant.bound {
					if refused["host_instance_id"] != h.instanceID || refused["host_pid"] != os.Getpid() {
						t.Fatalf("refusal lost verified original binding: %+v", refused)
					}
				} else if refused["host_instance_id"] != nil || refused["host_pid"] != nil {
					t.Fatalf("refusal claimed an unverified binding: %+v", refused)
				}
			}
			for _, name := range []string{"empty-retirement.json", "empty-retirement-intent.json"} {
				if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
					t.Fatalf("foreign or nonempty Host received %s: %v", name, err)
				}
			}
		})
	}

	result, err := retireEmptyGoalHost(t.Context(), owner, goal, true, native)
	if err != nil || result["status"] != "retired" || result["lease_returned"] != true || result["process_group_absent"] != true ||
		result["next"] != nil || budget.Snapshot().MachineCapacity.Leases != 0 {
		t.Fatalf("original pinned retirement did not return its own resources: %+v %v", result, err)
	}
	for _, apply := range []bool{false, true} {
		known, err := retireEmptyGoalHost(t.Context(), owner, goal, apply, native)
		if err != nil || known["status"] != "retired" || known["lease_returned"] != true || known["process_group_absent"] != true ||
			known["resident_exit"] != result["resident_exit"] || known["next"] != nil || len(known["effects"].([]string)) != 0 {
			t.Fatalf("apply=%v did not read fresh proof without replay: %+v %v", apply, known, err)
		}
		if _, estimated := known["runtime_disk_bytes"]; estimated {
			t.Fatal("empty retirement fabricated disk reclamation")
		}
	}
	native.absent = func(procx.ProcessRecord) (bool, error) { return false, nil }
	if known, err := retireEmptyGoalHost(t.Context(), owner, goal, false, native); err == nil || known["status"] == "retired" {
		t.Fatalf("saved journal alone proved current original process absence: %+v %v", known, err)
	}
}

func replaceEmptyRetirementFixtureGoal(t *testing.T, owner, goalFile, originalRoot string) (string, []byte) {
	t.Helper()
	goal, err := loopruntime.ReadSessionReadbackFile(goalFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	path := goalSelectionPath(owner, goal)
	var original map[string]json.RawMessage
	if _, err = loopruntime.ReadSessionReadbackFile(path, &original); err != nil {
		t.Fatal(err)
	}
	original["frozen_extension"] = json.RawMessage(`{"evidence":"original"}`)
	successorRoot := filepath.Join(owner, "h", "successor")
	if successorRoot == originalRoot {
		t.Fatal("fixture replacement reused original root")
	}
	if err = os.MkdirAll(successorRoot, 0700); err != nil {
		t.Fatal(err)
	}
	operationFile := filepath.Join(owner, "successor-operation")
	if err = os.WriteFile(operationFile, []byte("another original operation"), 0600); err != nil {
		t.Fatal(err)
	}
	operation, err := loopruntime.ReadSessionReadbackFile(operationFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	instance := strings.Repeat("d", 32)
	if err = updateHostPool(successorRoot, func(pool *hostPool) error {
		pool.Generations[instance] = hostGeneration{ID: instance, Directory: filepath.Join(successorRoot, "g", instance)}
		pool.Active = instance
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	state, err := json.Marshal(map[string]any{"schema": 2, "goal": goal, "phase": "ready",
		"operation": operation, "host_root": successorRoot, "frozen_extension": "successor",
		"previous": []map[string]json.RawMessage{original}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, state, 0600); err != nil {
		t.Fatal(err)
	}
	return path, state
}

func TestPinnedHistoricalEmptyHostRetirementPreservesSuccessor(t *testing.T) {
	owner, goal, budget, h, native := emptyRetirementControllerFixture(t, "none")
	path, before := replaceEmptyRetirementFixtureGoal(t, owner, goal, h.controlRoot())
	native.pinnedCLI, native.expectedInstance = true, h.instanceID
	read := func(apply bool) map[string]any {
		t.Helper()
		result, err := retireEmptyGoalHost(t.Context(), owner, goal, apply, native)
		if err != nil || result["host_root"] != h.controlRoot() || result["host_instance_id"] != h.instanceID {
			t.Fatalf("historical Goal did not retain the exact original Host: %+v %v", result, err)
		}
		return result
	}
	plan := read(false)
	if plan["status"] != "empty_actor_observed" || plan["next"] == nil {
		t.Fatalf("original idle historical Host did not offer its exact continuation: %+v", plan)
	}
	completedNative := native
	completedNative.pinnedCLI = false
	completed, err := retireCompletedGoalHost(t.Context(), owner, goal, h.instanceID, h.binaryPath, true, completedNative)
	if err == nil || !strings.Contains(err.Error(), "no completed worker history") || completed["next"] != nil {
		t.Fatalf("completed Host retirement accepted an empty history: %+v %v", completed, err)
	}
	if err = updateHostPool(h.controlRoot(), func(pool *hostPool) error {
		pool.Owners[strings.Repeat("e", 32)] = hostTaskOwner{State: "admitting"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if busy, err := retireEmptyGoalHost(t.Context(), owner, goal, true, native); err == nil || busy["next"] != nil ||
		budget.Snapshot().MachineCapacity.Leases != 1 {
		t.Fatalf("empty retirement admitted a historical owner with work: %+v %v", busy, err)
	}
	if busy, err := retireCompletedGoalHost(t.Context(), owner, goal, h.instanceID, h.binaryPath, true, completedNative); err == nil ||
		!strings.Contains(err.Error(), "unresolved or foreign execution") || busy["next"] != nil {
		t.Fatalf("completed retirement admitted a historical owner with work: %+v %v", busy, err)
	}
	if err = updateHostPool(h.controlRoot(), func(pool *hostPool) error {
		delete(pool.Owners, strings.Repeat("e", 32))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	result := read(true)
	if result["status"] != "retired" || result["lease_returned"] != true || result["process_group_absent"] != true ||
		budget.Snapshot().MachineCapacity.Leases != 0 || read(false)["status"] != "retired" {
		t.Fatalf("historical Host did not close its original Actor and lease: %+v", result)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	selection := func(raw []byte, expectedPhase string) map[string]json.RawMessage {
		t.Helper()
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		var previous []map[string]json.RawMessage
		if err := json.Unmarshal(fields["previous"], &previous); err != nil || len(previous) != 1 {
			t.Fatalf("unexpected Goal history: %s %v", fields["previous"], err)
		}
		if phase := string(previous[0]["phase"]); phase != expectedPhase {
			t.Fatalf("unexpected original phase: %s", phase)
		}
		delete(previous[0], "phase")
		fields["previous"], _ = json.Marshal(previous)
		return fields
	}
	if !reflect.DeepEqual(selection(before, `"ready"`), selection(after, `"retired"`)) {
		t.Fatalf("historical retirement changed more than the original phase: %s", after)
	}
}

func TestPinnedEmptyHostPendingEffectOnlyReturnsReadback(t *testing.T) {
	owner, goal, budget, h, native := emptyRetirementControllerFixture(t, "missing-witness")
	replaceEmptyRetirementFixtureGoal(t, owner, goal, h.controlRoot())
	native.pinnedCLI, native.expectedInstance = true, h.instanceID
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	pending, err := retireEmptyGoalHost(ctx, owner, goal, true, native)
	if err == nil || pending["status"] != "unknown" || budget.Snapshot().MachineCapacity.Leases != 1 {
		t.Fatalf("unknown original effect returned capacity: %+v %v", pending, err)
	}
	next := pending["next"].(map[string]any)
	args := next["argv"].([]string)
	if next["operation"] != "empty_host_retirement_readback" ||
		!reflect.DeepEqual(args[1:], []string{
			"host", "retire-empty", "--goal-file", goal, "--expected-host-instance", h.instanceID,
		}) {
		t.Fatalf("unknown effect returned an unsafe next: %+v", next)
	}
	for _, apply := range []bool{false, true} {
		pending, err = retireEmptyGoalHost(t.Context(), owner, goal, apply, native)
		if err != nil || pending["status"] != "fenced" || !reflect.DeepEqual(pending["next"], next) ||
			len(pending["effects"].([]string)) != 0 || budget.Snapshot().MachineCapacity.Leases != 1 {
			t.Fatalf("apply=%v did not preserve the original unknown retirement: %+v %v", apply, pending, err)
		}
	}
}

func TestRetireEmptyRejectsAnExplicitEmptyHostInstance(t *testing.T) {
	cmd := newHostEmptyRetirementCmd()
	cmd.SetArgs([]string{"--goal-file", "/unused", "--expected-host-instance=", "--apply"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err == nil || err.Error() != "original Host instance is missing" {
		t.Fatalf("explicit empty pin became an unpinned call: %v", err)
	}
}

func TestEmptyHostRetirementPreservesRacedOwnerAndMissingWitness(t *testing.T) {
	for _, fault := range []string{"raced-owner", "missing-witness"} {
		t.Run(fault, func(t *testing.T) {
			owner, goal, budget, h, native := emptyRetirementControllerFixture(t, fault)
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			result, err := retireEmptyGoalHost(ctx, owner, goal, true, native)
			if err == nil || result["status"] == "retired" || budget.Snapshot().MachineCapacity.Leases != 1 {
				t.Fatal("unknown retirement returned original resident resources", result, err)
			}
			if fault == "raced-owner" {
				pool, err := readHostPool(h.controlRoot())
				if err != nil || len(pool.Owners) != 1 {
					t.Fatal("raced owner was removed or relabelled", err)
				}
			}
		})
	}
}

func TestEmptyHostRetirementSlowFenceNeverReturnsCapacity(t *testing.T) {
	owner, goal, budget, h, native := emptyRetirementControllerFixture(t, "none")
	native.verify = func(refs map[string]loopruntime.SessionReadbackFileRef) error {
		// Trigger the actual old Actor tick while the entire fence callback is
		// inside the pool transaction. Wait for its original lock timeout rather
		// than assuming that hashing/fsync will finish within one second.
		done := make(chan bool, 1)
		go func() { done <- h.advanceRolling(context.Background()) }()
		if <-done || h.rolling.failure == "" {
			return errors.New("old Actor lock-poison counterexample was not reached")
		}
		return loopruntime.VerifySessionReadbackFiles(refs)
	}
	result, err := retireEmptyGoalHost(context.Background(), owner, goal, true, native)
	if err == nil || result["status"] == "retired" || h.rolling.failure == "" || budget.Snapshot().MachineCapacity.Leases != 1 {
		t.Fatal("slow pool transaction became a false completed retirement", result, err)
	}
}

func settleRetirementFixtureWorker(t *testing.T, h *noodleHost, budget *admission.Budget) string {
	t.Helper()
	repository := preparationRepository(t)
	ctx := context.Background()
	gitDir := filepath.Join(repository, ".git")
	raw, err := retirementGit(ctx, gitDir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(string(raw))
	const candidate = "refs/archive/original-worker"
	const branch = "original-worker"
	if err := retirementGit(ctx, gitDir, "update-ref", candidate, head).Run(); err != nil {
		t.Fatal(err)
	}
	host := h.controlRoot()
	pool, err := readHostPool(host)
	if err != nil {
		t.Fatal(err)
	}
	_, claim, _, err := budget.ReadPreparation(*pool.Generations[h.instanceID].Preparation)
	if err != nil {
		t.Fatal(err)
	}
	binding := admission.MachineSessionBinding{
		ContextID: strings.Repeat("c", 32), ProjectDir: repository, OrderID: "original-order",
		AttemptID: "original-attempt", SessionID: "original-session", Runtime: "openshell",
		WorktreePath: filepath.Join(repository, ".worktrees", branch),
	}
	worker := admission.NewBudget(admission.DefaultWorkerLimit)
	machine := filepath.Dir(budget.Snapshot().MachineCapacity.ReadbackSource)
	if err := worker.BindMachineCapacity(machine, filepath.Join(host, "generation", h.instanceID)); err != nil {
		t.Fatal(err)
	}
	worker.Register(binding.ContextID)
	worker.BindResourceSource(binding.ContextID, binding.Runtime, func(string) (admission.ResourceClaim, error) { return claim, nil })
	for i := claim.Policy.RecoverySamples; i >= 0; i-- {
		worker.Observe(admission.Sample{At: time.Now().Add(-time.Duration(i) * time.Millisecond), Pressure: admission.Normal}, nil)
	}
	permit, err := worker.TryAcquireTask(binding.ContextID, binding.OrderID, binding.Runtime)
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Release()
	if err = permit.StartResourceEffects(); err != nil {
		t.Fatal(err)
	}
	if err = permit.BindSession(binding); err != nil {
		t.Fatal(err)
	}
	leases, err := worker.MachineSessionLeases(binding.ContextID, binding.ProjectDir)
	if err != nil || len(leases) != 1 {
		t.Fatal("original Worker lease unavailable", leases, err)
	}
	permit.Release()
	proof := admission.MachineReclamation{
		Binding: binding, CheckoutOperation: "original-reclamation", RuntimeState: "retired",
		NativeAttemptID: "original-native-attempt", SandboxID: "original-sandbox",
		NativeDeletionOutcome: "DELETION_OUTCOME_COMPLETED", Sources: map[string]admission.MachineSettlementFile{},
	}
	if raw, err := retirementGit(ctx, gitDir, "worktree", "add", "-b", branch, binding.WorktreePath, head).CombinedOutput(); err != nil {
		t.Fatalf("create original checkout fixture: %v: %s", err, raw)
	}
	linkPath := filepath.Join(binding.WorktreePath, ".git")
	link, err := os.ReadFile(linkPath)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(linkPath)
	if err != nil {
		t.Fatal(err)
	}
	admin, ok := strings.CutPrefix(strings.TrimSpace(string(link)), "gitdir: ")
	if !ok || !filepath.IsAbs(admin) || !info.Mode().IsRegular() {
		t.Fatal("original checkout Git link is invalid", linkPath)
	}
	branchRef := "refs/heads/" + branch
	packet, err := json.Marshal(archive.CheckoutPacket{
		Schema: 1, Phase: "verified", Pool: gitDir, CandidateRef: candidate,
		Request: archive.CheckoutRequest{
			Operation: proof.CheckoutOperation,
			Identity:  archive.CheckoutIdentity{Repo: gitDir, Path: binding.WorktreePath, Registration: admin, Head: head, Ref: branchRef},
		},
		Source: archive.Source{Path: binding.WorktreePath, Head: head, Common: gitDir, Admin: admin, Branch: branchRef},
		CheckoutLink: archive.Entry{
			Kind: "file", Mode: uint32(info.Mode().Perm()), Size: info.Size(),
			MtimeNS: info.ModTime().UnixNano(), Hash: hostDigest(link),
			Metadata: archive.Metadata{Xattrs: map[string]string{}}, HasMetadata: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := retirementGit(ctx, gitDir, "worktree", "remove", binding.WorktreePath).CombinedOutput(); err != nil {
		t.Fatalf("remove original checkout fixture: %v: %s", err, raw)
	}
	for role, data := range map[string][]byte{
		"checkout_packet": packet, "checkout_removal": []byte("original checkout removed"),
		"checkout_verification_release": []byte("original verification released"), "main_ack": []byte("original settlement accepted"),
	} {
		path := filepath.Join(repository, role+".json")
		ref, err := retirementImmutableFile(path, data)
		if err != nil {
			t.Fatal(err)
		}
		proof.Sources[role] = admission.MachineSettlementFile(ref)
	}
	if err = worker.SettleMachineSession(leases[0], proof); err != nil {
		t.Fatal(err)
	}
	requestID := strings.Repeat("d", 32)
	receipt := hostReceipt{
		HostInstanceID: h.instanceID, HostPID: os.Getpid(), HostDir: host, BinaryPath: h.binaryPath, BinarySHA256: h.binarySHA,
		RequestID: requestID, ContextID: binding.ContextID, ProjectDir: repository, ContextState: "detached", TerminalCause: loop.TerminalAutoCompleted,
	}
	if err = updateHostPool(host, func(pool *hostPool) error {
		pool.Owners[requestID] = hostTaskOwner{State: "terminal", Original: receipt, Current: receipt}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return head
}

func TestCompletedHostRetirementHoldRequiresExactScope(t *testing.T) {
	owner, goal, budget, host, native := emptyRetirementControllerFixture(t, "none")
	head := settleRetirementFixtureWorker(t, host, budget)
	if err := updateHostPool(host.controlRoot(), func(pool *hostPool) error {
		for id, task := range pool.Owners {
			task.Original.HoldHostRetirement, task.Current.HoldHostRetirement = true, true
			pool.Owners[id] = task
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	leases := budget.Snapshot().MachineCapacity.Leases
	for _, expected := range []string{"", strings.Repeat("f", 40)} {
		native.expectedSettledCommit = expected
		result, err := retireCompletedGoalHost(context.Background(), owner, goal, host.instanceID, host.binaryPath, true, native)
		if err == nil || result["status"] == "retired" {
			t.Fatal("unbound retirement unexpectedly went through", result, err)
		}
		pool, err := readHostPool(host.controlRoot())
		if err != nil || pool.Active != host.instanceID || budget.Snapshot().MachineCapacity.Leases != leases {
			t.Fatal("unbound retirement changed original Host or reservation", pool, err)
		}
	}
	native.expectedSettledCommit = head
	plan, err := retireCompletedGoalHost(context.Background(), owner, goal, host.instanceID, host.binaryPath, false, native)
	if err != nil || plan["status"] != "eligible" {
		t.Fatal("exact settlement unavailable", plan, err)
	}
	next := plan["next"].(map[string]any)["argv"].([]string)
	if !slices.Equal(next[len(next)-3:], []string{"--expected-settled-commit", head, "--apply"}) {
		t.Fatal("native continuation did not preserve expected commit", next)
	}
	detached, err := retireCompletedGoalHost(context.Background(), owner, goal, host.instanceID, host.binaryPath, true, native)
	if err != nil || detached["status"] != "retired" || detached["lease_returned"] != true {
		t.Fatal("the exact original settlement did not retire", detached, err)
	}
	pool, err := readHostPool(host.controlRoot())
	if err != nil || pool.Active != "" || budget.Snapshot().MachineCapacity.Leases != 0 {
		t.Fatal("commit-scoped retirement did not close the original Host and lease", pool, err)
	}
}

func TestCompletedHostRetirementContinuesAfterOriginalExit(t *testing.T) {
	for _, phase := range []string{"prepared", "fenced"} {
		t.Run(phase, func(t *testing.T) {
			owner, goal, budget, host, native := emptyRetirementControllerFixture(t, "missing-witness")
			head := settleRetirementFixtureWorker(t, host, budget)
			pool, err := readHostPool(host.controlRoot())
			if err != nil {
				t.Fatal(err)
			}
			original := pool.Owners[strings.Repeat("d", 32)].Current
			requestPath := filepath.Join(owner, "original-request.json")
			request := hostRequestBinding{
				Schema: 1, RequestID: original.RequestID, Operation: "attach", ProjectDir: original.ProjectDir,
				Status: "accepted", RequiredHostInstanceID: host.instanceID, HostDir: host.controlRoot(),
				BinarySHA256: host.binarySHA,
			}
			if err := saveHostRequest(requestPath, request); err != nil {
				t.Fatal(err)
			}
			receipts, err := json.Marshal([]hostReceipt{original})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = retirementImmutableFile(filepath.Join(host.dir, "receipts.json"), receipts); err != nil {
				t.Fatal(err)
			}
			native.expectedSettledCommit = head
			rpc := native.rpc
			if phase == "prepared" {
				native.rpc = func(ctx context.Context, dir string, request hostRequest) (json.RawMessage, error) {
					pool, err := readHostPool(host.controlRoot())
					if err != nil || pool.Active == "" {
						return nil, errors.New("original barrier reply unavailable before journal checkpoint")
					}
					return rpc(ctx, dir, request)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			interrupted, err := retireCompletedGoalHost(ctx, owner, goal, host.instanceID, host.binaryPath, true, native)
			if err == nil || interrupted["status"] != "unknown" || budget.Snapshot().MachineCapacity.Leases != 1 {
				t.Fatal("interrupted retirement unexpectedly returned capacity", interrupted, err)
			}
			native.rpc = func(context.Context, string, hostRequest) (json.RawMessage, error) {
				t.Fatal("retirement continuation called the original Host")
				return nil, nil
			}
			stopped := true
			native.absent = func(procx.ProcessRecord) (bool, error) { return stopped, nil }
			retire := func(apply bool) map[string]any {
				t.Helper()
				result, err := retireCompletedGoalHost(t.Context(), owner, goal, host.instanceID, host.binaryPath, apply, native)
				if err != nil {
					t.Fatal("original retirement unavailable", result, err)
				}
				return result
			}
			pending := retire(false)
			journal := pending["native_retirement"].(map[string]any)["journal"].(emptyHostRetirementJournal)
			if journal.Phase != phase || pending["status"] != "unknown" || retire(true)["status"] != "unknown" {
				t.Fatal("missing original exit witness granted a retirement effect", pending)
			}
			if result, err := readSettledHostRequest(t.Context(), original.ProjectDir, requestPath, native); err == nil {
				t.Fatal("detached request readback accepted missing exit evidence", result)
			}
			if err = host.saveResidentExitWitness(); err != nil {
				t.Fatal(err)
			}
			stopped = false
			if pending := retire(false); pending["status"] != "unknown" {
				t.Fatal("witness without process-group absence granted a retirement effect", pending)
			}
			stopped = true
			detached, err := readSettledHostRequest(t.Context(), original.ProjectDir, requestPath, native)
			if err != nil || detached.ContextState != "detached" || detached.RequestID != original.RequestID ||
				budget.Snapshot().MachineCapacity.Leases != 1 {
				t.Fatal("the original request is detached before its separate resident lease is returned", detached, err)
			}
			native.expectedSettledCommit = strings.Repeat("f", 40)
			if pending := retire(false); pending["status"] != "unknown" {
				t.Fatal("foreign commit granted a retirement effect", pending)
			}
			native.expectedSettledCommit = head
			plan := retire(false)
			argv := []string{host.binaryPath, "host", "retire-completed", "--goal-file", goal, "--expected-host-instance", host.instanceID, "--expected-settled-commit", head, "--apply"}
			next := map[string]any{"owner": "noodle.swap-manager", "operation": "completed_host_retirement", "argv": argv}
			if plan["status"] != "eligible" || !reflect.DeepEqual(plan["next"], next) ||
				budget.Snapshot().MachineCapacity.Leases != 1 {
				t.Fatal("original exit did not offer the exact continuation", plan)
			}
			for _, apply := range []bool{true, false} {
				result := retire(apply)
				if result["status"] != "retired" || result["lease_returned"] != true ||
					result["runtime_disk_bytes"] != 0 || result["process_group_absent"] != true ||
					!reflect.DeepEqual(result["commits"], []string{head}) ||
					budget.Snapshot().MachineCapacity.Leases != 0 {
					t.Fatal("original continuation failed to close the same lifetime", result)
				}
			}
		})
	}
}

func TestCompletedHostRetirementWaitsForExitAfterSocketEOF(t *testing.T) {
	owner, goal, budget, host, native := emptyRetirementControllerFixture(t, "missing-witness")
	settleRetirementFixtureWorker(t, host, budget)
	rpc := native.rpc
	sawEOF := false
	native.rpc = func(ctx context.Context, dir string, request hostRequest) (json.RawMessage, error) {
		pool, err := readHostPool(host.controlRoot())
		if err != nil {
			return nil, err
		}
		if pool.Active == "" {
			sawEOF = true
			return nil, io.EOF
		}
		return rpc(ctx, dir, request)
	}
	afterEOF := 0
	native.absent = func(procx.ProcessRecord) (bool, error) {
		if !sawEOF {
			return false, nil
		}
		afterEOF++
		if afterEOF == 2 {
			return false, host.saveResidentExitWitness()
		}
		return afterEOF > 2, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	result, err := retireCompletedGoalHost(ctx, owner, goal, host.instanceID, host.binaryPath, true, native)
	if err != nil || !sawEOF || result["status"] != "retired" ||
		result["lease_returned"] != true || budget.Snapshot().MachineCapacity.Leases != 0 {
		t.Fatal("automatic retirement lost the original exit race", result, err)
	}
}

func TestHostGoalDistinctOperationContinuesWhileOriginalRetires(t *testing.T) {
	root, goal, template, binary := goalHostFixture(t)
	oldOperation := filepath.Join(root, "old-operation.json")
	newOperation := filepath.Join(root, "new-operation.json")
	newBinary := filepath.Join(root, "new-noodle")
	for path, content := range map[string]string{
		oldOperation: "original operation",
		newOperation: "next operation",
		newBinary:    "next release",
	} {
		if err := os.WriteFile(path, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}
	owner, _, budget, host, native := emptyRetirementControllerFixtureAt(
		t, "missing-witness", root, goal, template, binary, oldOperation,
	)
	head := settleRetirementFixtureWorker(t, host, budget)
	native.expectedSettledCommit = head
	goalRef, err := loopruntime.ReadSessionReadbackFile(goal, nil)
	if err != nil {
		t.Fatal(err)
	}
	selectionPath := goalSelectionPath(owner, goalRef)
	readSelection := func() goalHostSelection {
		t.Helper()
		var selected goalHostSelection
		if _, err := loopruntime.ReadSessionReadbackFile(selectionPath, &selected); err != nil {
			t.Fatal(err)
		}
		return selected
	}
	selection := readSelection()
	older := selection
	older.Root = filepath.Join(owner, "h", "older")
	older.Phase, older.Operation = "retired", nil
	if err := os.MkdirAll(older.Root, 0700); err != nil {
		t.Fatal(err)
	}
	selection.Previous = []goalHostSelection{older}
	if err := saveGoalHostSelection(selectionPath, selection); err != nil {
		t.Fatal(err)
	}
	oldResources := native.rpc
	native.rpc = func(ctx context.Context, dir string, request hostRequest) (json.RawMessage, error) {
		pool, err := readHostPool(host.controlRoot())
		if err != nil {
			return nil, err
		}
		if pool.Active == "" {
			return nil, errors.New("the original post-fence response was lost")
		}
		return oldResources(ctx, dir, request)
	}
	interrupted, err := retireCompletedGoalHost(t.Context(), owner, goal, host.instanceID, host.binaryPath, true, native)
	if err == nil || interrupted["status"] != "unknown" || readSelection().Phase != "retiring" ||
		budget.Snapshot().MachineCapacity.Leases != 1 {
		t.Fatal("original interrupted retirement did not preserve its resident reservation", interrupted, err)
	}
	native.rpc = func(context.Context, string, hostRequest) (json.RawMessage, error) {
		t.Fatal("original Host was called during detached retirement")
		return nil, nil
	}
	journalPath := filepath.Join(host.controlRoot(), "empty-retirement.json")
	var originalJournal emptyHostRetirementJournal
	if _, err = loopruntime.ReadSessionReadbackFile(journalPath, &originalJournal); err != nil || originalJournal.Phase != "prepared" {
		t.Fatal("original prepared retirement checkpoint unavailable", originalJournal, err)
	}
	server := &goalHostFixtureServer{}
	launch := server.launch(t)
	before := readSelection()
	reject := func(operation string) {
		t.Helper()
		if got, err := ensureFixtureGoalHost(t.Context(), owner, goal, template, newBinary, operation, launch); err == nil ||
			server.launches != 0 || !reflect.DeepEqual(readSelection(), before) {
			t.Fatal("unproven handoff changed the original selection", got, err)
		}
	}
	reject(oldOperation)
	if err = os.Remove(journalPath); err != nil {
		t.Fatal(err)
	}
	reject(newOperation)
	foreign := originalJournal
	foreign.Intent.SHA256 = strings.Repeat("f", 64)
	if err = saveEmptyHostRetirement(journalPath, foreign); err != nil {
		t.Fatal(err)
	}
	reject(newOperation)
	if err = saveEmptyHostRetirement(journalPath, originalJournal); err != nil {
		t.Fatal(err)
	}

	next, err := ensureFixtureGoalHost(t.Context(), owner, goal, template, newBinary, newOperation, launch)
	if err != nil || next.Status != "ready" || next.HostRoot == host.controlRoot() || next.Noodle.Path != newBinary || server.launches != 1 {
		t.Fatal("next operation could not start a fresh Host during original retirement", next, err)
	}
	selected := readSelection()
	original := before
	original.Previous = nil
	if !reflect.DeepEqual(selected.Previous, []goalHostSelection{older, original}) ||
		budget.Snapshot().MachineCapacity.Leases != 1 {
		t.Fatal("successor selection changed original retirement evidence or returned the old lease", selected)
	}
	if _, err = ensureFixtureGoalHost(t.Context(), owner, goal, template, newBinary, oldOperation, launch); err == nil || server.launches != 1 {
		t.Fatal("old operation restarted after successor selection", err)
	}
	if again, err := ensureFixtureGoalHost(t.Context(), owner, goal, template, newBinary, newOperation, launch); err != nil ||
		again.HostRoot != next.HostRoot || server.launches != 1 {
		t.Fatal("successor operation was not idempotent", again, err)
	}

	if err = host.saveResidentExitWitness(); err != nil {
		t.Fatal(err)
	}
	native.absent = func(procx.ProcessRecord) (bool, error) { return true, nil }
	completed, err := retireCompletedGoalHost(t.Context(), owner, goal, host.instanceID, host.binaryPath, true, native)
	if err != nil || completed["status"] != "retired" || completed["lease_returned"] != true ||
		!reflect.DeepEqual(completed["commits"], []string{head}) || budget.Snapshot().MachineCapacity.Leases != 0 {
		t.Fatal("original historical retirement could not continue after successor launch", completed, err)
	}
	selected.Previous[1].Phase = "retired"
	if after := readSelection(); !reflect.DeepEqual(after, selected) {
		t.Fatal("historical retirement modified the successor or unrelated historical selection", after)
	}
}

func TestHostGoalCanDispatchDuringOriginalExitWait(t *testing.T) {
	t.Run("successor dispatch", func(t *testing.T) { testHostGoalExitWithRetiringSibling(t, true) })
	t.Run("current closure", func(t *testing.T) { testHostGoalExitWithRetiringSibling(t, false) })
}

func testHostGoalExitWithRetiringSibling(t *testing.T, successor bool) {
	t.Helper()
	root, goal, template, binary := goalHostFixture(t)
	owner, _, budget, host, native := emptyRetirementControllerFixtureAt(
		t, "missing-witness", root, goal, template, binary, "",
	)
	head := settleRetirementFixtureWorker(t, host, budget)
	native.expectedSettledCommit = head
	goalRef, err := loopruntime.ReadSessionReadbackFile(goal, nil)
	if err != nil {
		t.Fatal(err)
	}
	selectionPath := goalSelectionPath(owner, goalRef)
	readSelection := func() goalHostSelection {
		t.Helper()
		var selected goalHostSelection
		if _, err := loopruntime.ReadSessionReadbackFile(selectionPath, &selected); err != nil {
			t.Fatal(err)
		}
		return selected
	}
	selection := readSelection()
	sibling := selection
	sibling.Root, sibling.Phase = filepath.Join(owner, "h", "sibling"), "retiring"
	if err := os.MkdirAll(sibling.Root, 0700); err != nil {
		t.Fatal(err)
	}
	selection.Previous = []goalHostSelection{sibling}
	if err := saveGoalHostSelection(selectionPath, selection); err != nil {
		t.Fatal(err)
	}
	operation := filepath.Join(root, "next-operation.json")
	if err := os.WriteFile(operation, []byte("next independent operation"), 0600); err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(host.controlRoot(), "empty-retirement.json")
	waiting, finished := make(chan struct{}, 1), make(chan struct{})
	var kernelExited atomic.Bool
	native.absent = func(procx.ProcessRecord) (bool, error) {
		var journal emptyHostRetirementJournal
		if _, err := loopruntime.ReadSessionReadbackFile(journalPath, &journal); err == nil && journal.Phase == "fenced" {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
		return kernelExited.Load(), nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer func() {
		cancel()
		<-finished
	}()
	var result map[string]any
	var effectErr error
	go func() {
		defer close(finished)
		result, effectErr = retireCompletedGoalHost(ctx, owner, goal, host.instanceID, host.binaryPath, true, native)
	}()
	select {
	case <-waiting:
	case <-finished:
		t.Fatal("original retirement ended before its exit wait", result, effectErr)
	case <-time.After(15 * time.Second):
		t.Fatal("original retirement did not enter its exit wait")
	}
	finishSibling := func() {
		t.Helper()
		before, err := json.Marshal(sibling)
		if err != nil {
			t.Fatal(err)
		}
		lockCtx, stop := context.WithTimeout(t.Context(), 3*time.Second)
		defer stop()
		lock, err := lockfile.Acquire(lockCtx, selectionPath+".lock")
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err = saveEmptyRetirementGoalPhase(selectionPath, before, sibling.Root, "retired"); err != nil {
			t.Fatal("historical sibling retirement fixture failed", err)
		}
	}
	finishSibling()
	if successor {
		server := &goalHostFixtureServer{}
		admissionCtx, stop := context.WithTimeout(t.Context(), 3*time.Second)
		defer stop()
		next, err := ensureFixtureGoalHost(admissionCtx, owner, goal, template, binary, operation, server.launch(t))
		if err != nil || next.Status != "ready" || next.HostRoot == host.controlRoot() || server.launches != 1 ||
			budget.Snapshot().MachineCapacity.Leases != 1 {
			t.Fatal("next operation depended on the original process exiting first", next, err)
		}
	}
	expected := readSelection()
	if successor {
		if len(expected.Previous) != 2 || expected.Previous[1].Root != host.controlRoot() {
			t.Fatal("successor lost the original retirement selection", expected.Previous)
		}
		expected.Previous[1].Phase = "retired"
	} else {
		if len(expected.Previous) != 1 {
			t.Fatal("current retirement lost its historical sibling", expected.Previous)
		}
		expected.Phase = "retired"
	}
	sibling.Phase = "retired"
	if !reflect.DeepEqual(expected.Previous[0], sibling) {
		t.Fatal("independent sibling did not preserve its own retirement", expected.Previous)
	}
	select {
	case <-finished:
		t.Fatal("original retirement ended before its exit witness", result, effectErr)
	default:
	}
	if err = host.saveResidentExitWitness(); err != nil {
		t.Fatal(err)
	}
	kernelExited.Store(true)
	select {
	case <-finished:
		if effectErr != nil || result["status"] != "retired" || result["lease_returned"] != true ||
			budget.Snapshot().MachineCapacity.Leases != 0 {
			t.Fatal("original retirement did not finish separately", result, effectErr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("original retirement did not consume its final witness")
	}
	if after := readSelection(); !reflect.DeepEqual(after, expected) {
		t.Fatal("original retirement changed another selection", after)
	}
}
