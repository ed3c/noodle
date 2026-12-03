package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/lockfile"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
	"github.com/poteto/noodle/worktree/archive"
)

func TestCodeOnlyRetirementPublishesOnlyOriginalGoalRowAfterNewDispatch(t *testing.T) {
	root, goalPath, template, binary := goalHostFixture(t)
	originalOperation := filepath.Join(root, "original-operation.json")
	newOperation := filepath.Join(root, "new-operation.json")
	newBinary := filepath.Join(root, "new-noodle")
	for path, content := range map[string]string{
		originalOperation: "original operation", newOperation: "next operation", newBinary: "next binary",
	} {
		if err := os.WriteFile(path, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}
	server := &goalHostFixtureServer{}
	first, err := ensureFixtureGoalHost(t.Context(), root, goalPath, template, binary, originalOperation, server.launch(t))
	if err != nil || first.Status != "ready" {
		t.Fatalf("original fixture not ready: %+v %v", first, err)
	}
	path := goalSelectionPath(root, first.Goal)
	var original goalHostSelection
	if _, err := loopruntime.ReadSessionReadbackFile(path, &original); err != nil {
		t.Fatal(err)
	}

	// Keep both original actor locks across the distinct operation, as during
	// Worktrunk and runtime reclamation. The successor owns a different root.
	for _, name := range []string{"launch.lock", "host.lock"} {
		guard, err := lockfile.TryLock(filepath.Join(first.HostRoot, name))
		if err != nil {
			t.Fatal(err)
		}
		defer guard.Close()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	next, err := ensureFixtureGoalHost(ctx, root, goalPath, template, newBinary, newOperation, server.launch(t))
	if err != nil || next.Status != "ready" || next.HostRoot == first.HostRoot || next.Noodle.Path != newBinary {
		t.Fatalf("same Goal's new operation waited for the original actor: %+v %v", next, err)
	}
	read := func() []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	before := read()
	goalGuard, err := lockfile.TryLock(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	if err := publishCodeOnlyGoalRetirement(path, original); err == nil {
		t.Fatal("retirement waited on or bypassed a busy Goal publication")
	}
	if err = goalGuard.Close(); err != nil {
		t.Fatal(err)
	}
	wrong := original
	wrong.Operation = &loopruntime.SessionReadbackFileRef{Path: newOperation}
	if err := publishCodeOnlyGoalRetirement(path, wrong); err == nil || !bytes.Equal(before, read()) {
		t.Fatalf("stale retirement changed the Goal: %v", err)
	}
	if err := publishCodeOnlyGoalRetirement(path, original); err != nil {
		t.Fatal(err)
	}
	var got goalHostSelection
	if err := json.Unmarshal(read(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Root != next.HostRoot || got.Noodle != next.Noodle || got.Phase != "ready" ||
		len(got.Previous) != 1 || got.Previous[0].Root != first.HostRoot || got.Previous[0].Phase != "retired" ||
		got.Previous[0].Noodle != first.Noodle {
		t.Fatalf("retirement changed successor or lost predecessor: %+v", got)
	}
	after := read()
	if err := publishCodeOnlyGoalRetirement(path, original); err != nil || !bytes.Equal(after, read()) {
		t.Fatalf("completed publication did not read back idempotently: %v", err)
	}
}

func TestCodeOnlyRetirementRefusesOriginalSettlementHold(t *testing.T) {
	owner, goal, budget, host, _ := emptyRetirementControllerFixture(t, "missing-witness")
	settleRetirementFixtureWorker(t, host, budget)
	var selected hostReceipt
	if err := updateHostPool(host.controlRoot(), func(pool *hostPool) error {
		for id, task := range pool.Owners {
			task.Original.HoldHostRetirement, task.Current.HoldHostRetirement = true, true
			selected = task.Current
			pool.Owners[id] = task
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	request := filepath.Join(owner, "held-request.json")
	writeOwnerJSON(t, request, hostRequestBinding{
		Schema: 1, Operation: "attach", Status: "accepted", HostDir: host.controlRoot(),
		ProjectDir: selected.ProjectDir, RequestID: selected.RequestID, RequiredHostInstanceID: host.instanceID,
		CleanupCompleted: true, HoldHostRetirement: true,
	})
	initial := budget.Snapshot().MachineCapacity.Leases
	for name, retire := range map[string]func() (map[string]any, error){
		"offline": func() (map[string]any, error) {
			return retireCodeOnlyHost(t.Context(), owner, goal, host.instanceID, host.binaryPath, nil, true)
		},
		"selected": func() (map[string]any, error) {
			return retireSelectedCodeOnlyHost(t.Context(), owner, goal, host.instanceID, host.binaryPath,
				request, "original-attempt", "original-session", nil, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			result, err := retire()
			if err == nil || !strings.Contains(err.Error(), "holds retirement") || result["status"] != "refused" {
				t.Fatal("code-only path did not preserve the original held settlement", result, err)
			}
			pool, err := readHostPool(host.controlRoot())
			if err != nil || pool.Active != host.instanceID || budget.Snapshot().MachineCapacity.Leases != initial {
				t.Fatal("code-only refusal altered the held Host or lease", pool, err)
			}
		})
	}
}

func TestCodeOnlyRetirementDiscriminatesCreationAndDeliverables(t *testing.T) {
	binding := admission.MachineSessionBinding{
		ContextID: "context", OrderID: "order", AttemptID: "canonical", SessionID: "session", Runtime: "openshell",
		ProjectDir: "/control/checkout", WorktreePath: "/physical/.worktrees/worker",
	}
	const head = "0123456789012345678901234567890123456789"
	for _, phase := range []string{"credential_waiting", "prepared"} {
		receipt := codeOnlyDispatch{
			Version: 1, ContextID: "context", OrderID: "order", AttemptID: "native", SessionID: "session",
			Target: filepath.Join(binding.ProjectDir, ".worktrees", "worker"),
			Phase:  phase,
		}
		receipt.Baseline.Head = head
		receipt.Outcome.Status = "failed"
		if !receipt.unstarted(binding, head) {
			t.Fatalf("pre-creation failure was rejected: %s", phase)
		}
		receipt.Worker = []byte(`{}`)
		if receipt.unstarted(binding, head) {
			t.Fatalf("a published worker was treated as absent: %s", phase)
		}
		receipt.Worker = nil
		target := receipt.Target
		receipt.Target = "/other/.worktrees/worker"
		if receipt.unstarted(binding, head) {
			t.Fatalf("foreign dispatch checkout was accepted: %s", phase)
		}
		receipt.Target = target
		receipt.Outcome.HasDeliverable = true
		if receipt.unstarted(binding, head) {
			t.Fatalf("a deliverable was treated as absent: %s", phase)
		}
	}
}

func TestCodeOnlyControlRejectsARepositoryWithTheSameCommit(t *testing.T) {
	ref := admission.PreparationRef{ID: "original", SHA256: "bound"}
	binding := admission.MachineSessionBinding{ContextID: ref.ID, OrderID: "order", Runtime: "openshell", ProjectDir: "/host/checkout"}
	control := worktree.TaskControl{Status: "prepared", Preparation: ref, ControlRoot: binding.ProjectDir, Repository: "/original/repo",
		Head: "same-commit", Task: worktree.ControlSource{Path: "/task", SHA256: "task"}}
	goal := loopruntime.SessionReadbackFileRef{Path: "/goal", SHA256: "goal"}
	generation := hostGeneration{Binary: "/binary", SHA: "binary"}
	preparation := admission.PreparationObservation{
		Reference: ref, Owner: "owner", ContextID: ref.ID, OrderID: binding.OrderID, Runtime: binding.Runtime,
		Promoted: true, SessionBound: true, Source: admission.PreparationSource{
			Purpose: "task-preparation", Bindings: map[string]string{
				"control_root": control.ControlRoot, "repository": control.Repository, "head": control.Head,
				"task_path": control.Task.Path, "task_sha256": control.Task.SHA256, "host_root": "/host",
				"goal_path": goal.Path, "goal_sha256": goal.SHA256, "execution_binary": "/binary/binary",
			},
		},
	}
	if !codeOnlyControlMatches(control, binding, preparation, "owner", "/host", goal, generation) {
		t.Fatal("the original prepared repository did not match")
	}
	control.Repository = "/other/repo"
	if codeOnlyControlMatches(control, binding, preparation, "owner", "/host", goal, generation) {
		t.Fatal("matching commits did not authorize a different repository")
	}
}

func TestCodeOnlyCheckoutPreservesOriginalBranch(t *testing.T) {
	ctx := context.Background()
	root := canonicalRetirementTemp(t)
	repo := filepath.Join(root, "repository")
	project := filepath.Join(root, "control")
	base := filepath.Join(root, "physical")
	for _, dir := range []string{repo, project, base} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = retirementGitEnvironment()
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run(repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("ignored-evidence\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run(repo, "add", ".gitignore")
	run(repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Preserve fixture base")
	head := run(repo, "rev-parse", "HEAD")
	checkout := filepath.Join(base, "noodle-worker")
	binding := admission.MachineSessionBinding{WorktreePath: checkout, ProjectDir: project}
	control := worktree.TaskControl{Repository: repo, ControlRoot: project, Branch: "control"}
	if err := os.Symlink(base, filepath.Join(project, ".worktrees")); err != nil {
		t.Fatal(err)
	}
	run(repo, "worktree", "add", "-qb", "noodle-worker", filepath.Join(project, ".worktrees", "noodle-worker"), head)
	assert := func(want bool, wantError bool) {
		t.Helper()
		present, err := readCodeOnlyCheckout(ctx, binding, control, head)
		if (err != nil) != wantError || present != want {
			t.Fatalf("checkout readback = %v, %v", present, err)
		}
	}
	assert(true, false)
	foreign := filepath.Join(run(checkout, "rev-parse", "--absolute-git-dir"), "soodles-test-requests.noindex")
	if err := os.Mkdir(foreign, 0700); err != nil {
		t.Fatal(err)
	}
	assert(false, true)
	if present, err := readCodeOnlyCheckoutStatus(ctx, binding, control, head, true); present ||
		err == nil || !strings.Contains(err.Error(), "foreign Test namespace HOLD") {
		t.Fatalf("offline settlement bypassed Test inventory: %t, %v", present, err)
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	run(repo, "worktree", "lock", checkout)
	assert(false, true)
	run(repo, "worktree", "unlock", checkout)
	for _, hidden := range []string{"assume-unchanged", "skip-worktree"} {
		run(checkout, "update-index", "--"+hidden, ".gitignore")
		assert(false, true)
		run(checkout, "update-index", "--no-"+hidden, ".gitignore")
	}
	indexLock := filepath.Join(run(checkout, "rev-parse", "--absolute-git-dir"), "index.lock")
	if err := os.WriteFile(indexLock, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	assert(false, true)
	if err := os.Remove(indexLock); err != nil {
		t.Fatal(err)
	}
	ignored := filepath.Join(checkout, "ignored-evidence")
	if err := os.WriteFile(ignored, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	assert(false, true)
	if err := os.Remove(ignored); err != nil {
		t.Fatal(err)
	}
	tool := os.Getenv("NOODLE_TEST_WORKTRUNK")
	if tool == "" {
		run(repo, "worktree", "remove", checkout)
	} else {
		ref, err := hostReadbackBinaryRef(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := worktree.PreflightWorktrunkRemoval(ctx, archive.FileRef(ref), repo, os.Environ()); err != nil {
			t.Fatal(err)
		}
		if err := worktree.RemoveWithWorktrunk(ctx, ref.Path, repo, checkout, os.Environ()); err != nil {
			t.Fatal(err)
		}
	}
	assert(false, false)
	if retained := run(repo, "rev-parse", "--verify", "refs/heads/noodle-worker"); retained != head {
		t.Fatalf("worker ref changed: %s", retained)
	}
	run(repo, "worktree", "add", "-q", filepath.Join(root, "foreign"), "noodle-worker")
	assert(false, true)
}

func TestCodeOnlyRetirementRejectsIncompleteOrUnrelatedWorktrunkFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--code-only", "--worktrunk", "/fixture/wt"},
		{"--code-only", "--worktrunk-sha256", strings.Repeat("b", 64)},
		{"--code-only", "--worktrunk", "wt", "--worktrunk-sha256", strings.Repeat("b", 64)},
		{"--worktrunk", "/fixture/wt", "--worktrunk-sha256", strings.Repeat("b", 64)},
	} {
		cmd := newHostCompletedRetirementCmd()
		cmd.SetArgs(append([]string{"--goal-file", "/fixture/goal"}, args...))
		if err := cmd.Execute(); err == nil || !strings.Contains(strings.ToLower(err.Error()), "worktrunk") {
			t.Fatalf("args %v: %v", args, err)
		}
	}
}

func TestCodeOnlyWorktrunkRequiresOriginalNativePolicyPin(t *testing.T) {
	root := canonicalRetirementTemp(t)
	d := func(name string) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	storage, policies := d("storage"), d("policies")
	base := filepath.Join(storage, ".worktrees")
	if err := os.Mkdir(base, 0700); err != nil {
		t.Fatal(err)
	}
	binary := func(name string) archive.FileRef {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '[]\\n'\n"), 0500); err != nil {
			t.Fatal(err)
		}
		digest, err := archive.FileHash(path)
		if err != nil {
			t.Fatal(err)
		}
		return archive.FileRef{Path: path, SHA256: digest}
	}
	tool, codec, different := binary("wt-original"), binary("zstd"), binary("wt-other")
	key := hostDigest([]byte(base))
	cfg := archive.Config{Roots: []string{base}, ArchiveRoot: d("archive"), BlobRoot: d("blobs"), StateDir: d("state"), Codec: codec.Path,
		MaxItems: 1, ItemTimeoutSeconds: 1, Worktrunk: &tool}
	roots, err := json.Marshal([]string{root, root, root, storage, root, cfg.ArchiveRoot, cfg.BlobRoot, cfg.StateDir, policies})
	if err != nil {
		t.Fatal(err)
	}
	binding := map[string]string{"codec": codec.Path + "/" + codec.SHA256, "planned_roots": string(roots)}
	source := admission.PreparationSource{Bindings: binding}
	writePolicy := func(config archive.Config, key string) {
		t.Helper()
		path := filepath.Join(policies, key+".json")
		data, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		frozen, err := json.Marshal(hostArchivePlan{Config: config, Path: path})
		if err != nil {
			t.Fatal(err)
		}
		binding["archive"] = "native-default/" + hostDigest(frozen)
	}
	writePolicy(cfg, key+"-"+hostDigest([]byte(tool.Path+"\x00"+tool.SHA256)))
	if err := preflightCodeOnlyWorktrunk(t.Context(), tool, source, root); err != nil {
		t.Fatal(err)
	}
	if err := preflightCodeOnlyWorktrunk(t.Context(), different, source, root); err == nil {
		t.Fatal("matching bytes under a different tool path replaced the original pin")
	}
	cfg.Worktrunk = nil
	writePolicy(cfg, key)
	if err := preflightCodeOnlyWorktrunk(t.Context(), different, source, root); err != nil {
		t.Fatal("legacy original without a pin rejected the supervised immutable tool", err)
	}
	if err := os.Chmod(different.Path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := preflightCodeOnlyWorktrunk(t.Context(), different, source, root); err == nil {
		t.Fatal("legacy original accepted a mutable tool")
	}
}
