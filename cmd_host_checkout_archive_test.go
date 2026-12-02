//go:build darwin && cgo

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/poteto/noodle/config"
	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/execution"
	"github.com/poteto/noodle/loop"
	"github.com/poteto/noodle/worktree/archive"
)

func TestHostCheckoutArchiveUsesPhysicalCreatorWithoutChangingEnvironment(t *testing.T) {
	req := hostTestRequest(t, t.TempDir())
	req.Environment = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH"), "ORIGINAL_ARCHIVE_CONTEXT=unchanged"}
	if err := exec.Command("git", "init", req.ProjectDir).Run(); err != nil {
		t.Fatal(err)
	}
	raw, err := readHostRequestConfig(req)
	if err != nil {
		t.Fatal(err)
	}
	storage, err := prepareHostStorage(context.Background(), req, raw)
	if err != nil {
		t.Fatal(err)
	}
	e, err := execution.New(req.ProjectDir, req.Environment)
	if err != nil {
		t.Fatal(err)
	}
	before := e.Environ()
	policy, err := prepareHostCheckoutArchive(context.Background(), e)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := archive.LoadConfig(policy.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Roots, []string{filepath.Join(storage, ".worktrees")}) || !reflect.DeepEqual(before, e.Environ()) {
		t.Fatal("archive setup guessed physical root or changed execution environment")
	}
	if again, err := prepareHostCheckoutArchive(context.Background(), e); err != nil || *again != *policy {
		t.Fatal("same Host policy was not read back", again, err)
	}
	key := filepath.Join(cfg.StateDir, "owner.key")
	if info, err := os.Stat(key); err != nil || info.Size() != 32 || info.Mode().Perm()&0077 != 0 {
		t.Fatal("original archive owner key was not safely provisioned", err)
	}
	originalKey, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(policy.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(policy.Path, append(data, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	// Different formatting remains the same original policy; setup preserves
	// its bytes and binds the actual file instead of overwriting it.
	changed, err := prepareHostCheckoutArchive(context.Background(), e)
	if err != nil || changed.SHA256 == policy.SHA256 {
		t.Fatal("setup overwrote the original policy bytes", changed, err)
	}
	if err = os.WriteFile(key, []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = prepareHostCheckoutArchive(context.Background(), e); err == nil {
		t.Fatal("setup overwrote or accepted a foreign key")
	}
	if err = os.WriteFile(key, originalKey, 0600); err != nil {
		t.Fatal(err)
	}
	home, _ := e.Lookup("HOME")
	defaultPath := filepath.Join(home, ".config", "noodle", "worktree-archive.json")
	if err = os.MkdirAll(filepath.Dir(defaultPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(defaultPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	selected, err := prepareHostCheckoutArchive(context.Background(), e)
	actualDefault, resolveErr := filepath.EvalSymlinks(defaultPath)
	if err != nil || resolveErr != nil || selected.Path != actualDefault {
		t.Fatal("Host ignored the existing original default policy", selected, err)
	}
}

func TestHostCheckoutArchivePinsWorktrunkWithoutReplacingLegacyPolicy(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	bin := t.TempDir()
	env := []string{"HOME=" + t.TempDir(), "PATH=" + bin}
	if err := os.WriteFile(filepath.Join(bin, "zstd"), []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	e, err := execution.New(root, env)
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(root, ".worktrees")
	legacy, err := planHostCheckoutArchive(ctx, e, base)
	if err != nil || legacy.Config.Worktrunk != nil {
		t.Fatalf("legacy policy: %+v, %v", legacy, err)
	}
	tool := filepath.Join(bin, "wt")
	if err = os.WriteFile(tool, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	tool, err = filepath.EvalSymlinks(tool)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := archive.FileHash(tool)
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := planHostCheckoutArchive(ctx, e, base)
	expected := archive.FileRef{Path: tool, SHA256: digest}
	if err != nil || pinned.Config.Worktrunk == nil || *pinned.Config.Worktrunk != expected {
		t.Fatalf("Worktrunk policy: %+v, %v", pinned, err)
	}
	if pinned.Path == legacy.Path || pinned.Config.StateDir != legacy.Config.StateDir {
		t.Fatalf("policy location lost the original archive owner: %+v", pinned)
	}
}

func TestHeldGoalHostKeepsCheckoutArchiveAndExplicitCleanup(t *testing.T) {
	ctx := context.Background()
	root := preparationRepository(t)
	req := hostTestRequest(t, root)
	req.Environment = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH")}
	req.CleanupCompleted = true
	req.HoldHostRetirement = true
	profile := hostDeferralProfile(t)
	data := []byte(fmt.Sprintf("mode='manual'\n[server]\nenabled=false\n[runtime]\nadmitted_orders=['original-task']\n[runtime.openshell]\nprofile=%q\n", profile))
	if err := os.WriteFile(filepath.Join(root, config.DefaultConfigPath), data, 0600); err != nil {
		t.Fatal(err)
	}
	req.ConfigSHA256 = hostDigest(data)
	h := &noodleHost{prepareContext: fixtureTaskPreparation, dir: t.TempDir(), instanceID: "instance",
		binaryPath: "/native/noodle", binarySHA: "test-binary", budget: admission.NewBudget(2), completed: make(chan string, 4)}
	residents, err := admission.OpenResidents(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	h.residents = residents
	h.residents.BindBudget(h.budget)
	now := time.Now().Add(-time.Second)
	for i := range 4 {
		h.budget.Observe(admission.Sample{At: now.Add(time.Duration(i) * time.Millisecond), Pressure: admission.Normal}, nil)
	}
	var policy *archive.FileRef
	h.newRuntime = func(_ string, _ string, _ config.Config, deps loop.Dependencies) hostRuntime {
		if deps.CleanupCompleted {
			policy = deps.CheckoutArchivePolicy
		}
		return &fakeHostRuntime{ready: make(chan struct{}), released: make(chan struct{})}
	}
	t.Cleanup(func() {
		for _, c := range h.contexts {
			if c.done != nil {
				c.cancel()
				h.finish(c, <-c.done)
			}
		}
		wait, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := h.residents.WaitClosed(wait); err != nil {
			t.Error(err)
		}
		if h.openShell != nil {
			if err := h.openShell.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	// Exercise attachment and explicit cleanup with the original OpenShell test
	// fixture. The fake runtime exposes the terminal cause; the Loop's separate
	// cleanup tests exercise the physical archive and worker lease settlement.
	attached := h.attach(ctx, req)
	if attached.Status != "ok" || !attached.HoldHostRetirement || !attached.CleanupCompleted || policy == nil {
		t.Fatalf("held Goal lost its original checkout policy: %+v policy=%v", attached, policy)
	}
	if _, err := archive.LoadConfig(policy.Path); err != nil {
		t.Fatal(err)
	}
	c := h.contexts[attached.ContextID]
	cleanup := req
	cleanup.Operation, cleanup.InstanceID = "cleanup", h.instanceID
	if eligible := h.handle(ctx, cleanup); eligible.Status != "eligible" || !eligible.HoldHostRetirement {
		t.Fatalf("original explicit cleanup unavailable: %+v", eligible)
	}
	cleanup.Apply = true
	detached := h.handle(ctx, cleanup)
	if detached.Status != "ok" || detached.ContextState != "detached" || !detached.HoldHostRetirement ||
		detached.TerminalCause != loop.TerminalExplicitCleanup || len(h.contexts) != 0 {
		t.Fatalf("held Goal did not finish explicit cleanup: %+v", detached)
	}
	h.rolling = &hostRolling{}
	if h.shouldRetireCompletedGoal(c) {
		t.Fatal("automatic Goal retirement was offered for the held receipt")
	}
	ordinary := *c
	ordinary.receipt.HoldHostRetirement = false
	if h.shouldRetireCompletedGoal(&ordinary) {
		t.Fatal("another context's completion bypassed the original Goal hold")
	}
	h.receipts = []hostReceipt{ordinary.receipt}
	if !h.shouldRetireCompletedGoal(&ordinary) {
		t.Fatal("ordinary completed Goal retirement changed")
	}
}
