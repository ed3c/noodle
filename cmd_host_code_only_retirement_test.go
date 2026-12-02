package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/poteto/noodle/internal/admission"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
	"github.com/poteto/noodle/worktree/archive"
)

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
