package main

import (
	"context"
	"encoding/json"
	"errors"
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

func TestControlRetirementWorktrunkReadback(t *testing.T) {
	tool := os.Getenv("NOODLE_TEST_WORKTRUNK")
	if tool == "" {
		t.Skip("set NOODLE_TEST_WORKTRUNK to the pinned Worktrunk executable")
	}
	ctx := context.Background()
	root := canonicalRetirementTemp(t)
	repository, checkout := filepath.Join(root, "repository"), filepath.Join(root, "checkout")
	if err := os.Mkdir(repository, 0700); err != nil {
		t.Fatal(err)
	}
	run := func(dir, binary string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir = dir
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %q: %v: %s", binary, args, err, raw)
		}
		return strings.TrimSpace(string(raw))
	}
	run(repository, "git", "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repository, ".gitignore"), []byte("ignored-evidence\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run(repository, "git", "add", ".gitignore")
	run(repository, "git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Preserve fixture base")
	head := run(repository, "git", "rev-parse", "HEAD")
	control := worktree.TaskControl{Repository: repository, ControlRoot: checkout, Branch: "noodle-control-test", Head: head}
	run(repository, tool, "switch", "--create", "--base", head, "--path", checkout, "--no-cd", "--no-hooks", control.Branch)
	if present, err := readRetiringControlCheckout(ctx, control, tool); !present || err != nil {
		t.Fatal("clean original checkout was not observed", present, err)
	}
	ignored := filepath.Join(checkout, "ignored-evidence")
	if err := os.WriteFile(ignored, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	if present, err := readRetiringControlCheckout(ctx, control, tool); present || err == nil {
		t.Fatal("untracked ignored evidence accepted", present, err)
	}
	if err := os.Remove(ignored); err != nil {
		t.Fatal(err)
	}
	binary, err := hostReadbackBinaryRef(tool)
	if err != nil {
		t.Fatal(err)
	}
	if err := worktree.PreflightWorktrunkRemoval(ctx, archive.FileRef(binary), repository, os.Environ()); err != nil {
		t.Fatal("fixture removal hooks were not empty", err)
	}
	if err := os.Mkdir(filepath.Join(repository, ".config"), 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(repository, ".config", "wt.toml")
	if err := os.WriteFile(config, []byte("pre-remove = \"exit 1\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := worktree.PreflightWorktrunkRemoval(ctx, archive.FileRef(binary), repository, os.Environ()); err == nil {
		t.Fatal("configured removal hook accepted under the machine lock")
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	run(repository, tool, "remove", "--foreground", "--no-delete-branch", "--", checkout)
	if present, err := readRetiringControlCheckout(ctx, control, tool); present || err != nil {
		t.Fatal("worktree removal or original branch not verified", present, err)
	}
}

func TestControlRetirementWithABareCommonRepository(t *testing.T) {
	tool := os.Getenv("NOODLE_TEST_WORKTRUNK")
	if tool == "" {
		t.Skip("set NOODLE_TEST_WORKTRUNK to the pinned Worktrunk executable")
	}
	ctx := t.Context()
	root := canonicalRetirementTemp(t)
	source, common := filepath.Join(root, "source"), filepath.Join(root, "common.git")
	repository, checkout := filepath.Join(root, "repository"), filepath.Join(root, "checkout")
	run := func(dir, binary string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir = dir
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %q: %v: %s", binary, args, err, raw)
		}
		return strings.TrimSpace(string(raw))
	}
	run(root, "git", "init", "-q", "-b", "main", source)
	run(source, "git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Preserve fixture base", "--allow-empty")
	run(root, "git", "clone", "--bare", source, common)
	run(common, "git", "worktree", "add", "-b", "source-carrier", repository, "main")
	run(common, "git", "worktree", "add", "-b", "noodle-control-test", checkout, "main")
	control := worktree.TaskControl{
		Repository: repository, ControlRoot: checkout, Branch: "noodle-control-test",
		Head: run(source, "git", "rev-parse", "HEAD"),
	}
	const template = `{{ {"path":worktree_path,"branch":branch,"primary":primary_worktree_path} | tojson }}`
	var observed struct{ Result string }
	var layout struct{ Primary json.RawMessage }
	raw := run(checkout, tool, "step", "eval", "--format", "json", template)
	if json.Unmarshal([]byte(raw), &observed) != nil || json.Unmarshal([]byte(observed.Result), &layout) != nil || string(layout.Primary) != "null" {
		t.Fatalf("expected no primary checkout from Worktrunk: %s", raw)
	}
	t.Run("exact clean linked checkout", func(t *testing.T) {
		if present, err := readRetiringControlCheckout(ctx, control, tool); !present || err != nil {
			t.Fatal("linked checkout in bare common repository was not observed", present, err)
		}
	})
	t.Run("untracked work stays protected", func(t *testing.T) {
		progress := filepath.Join(checkout, "work-in-progress")
		if err := os.WriteFile(progress, []byte("preserve"), 0600); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(progress)
		if present, err := readRetiringControlCheckout(ctx, control, tool); present || err == nil {
			t.Fatal("untracked work was accepted", present, err)
		}
	})
	t.Run("checkout from another repository is refused", func(t *testing.T) {
		run(source, "git", "branch", control.Branch, control.Head)
		foreign := control
		foreign.Repository = source
		if present, err := readRetiringControlCheckout(ctx, foreign, tool); present || err == nil {
			t.Fatal("foreign common repository was accepted", present, err)
		}
	})
}

func TestHistoricalEmptyHostRetiresWithOnlyItsSettledControlReceipt(t *testing.T) {
	testHostRetirementWithSettledControl(t, false)
}

func TestLegacySelfGoalRetiresOnlyItsExactOriginalTaskControl(t *testing.T) {
	testHostRetirementWithSettledControl(t, true)
}

func testHostRetirementWithSettledControl(t *testing.T, legacySelfGoal bool) {
	t.Helper()
	toolPath := os.Getenv("NOODLE_TEST_WORKTRUNK")
	if toolPath == "" {
		t.Skip("set NOODLE_TEST_WORKTRUNK to the pinned Worktrunk executable")
	}
	tool, err := hostReadbackBinaryRef(toolPath)
	if err != nil {
		t.Fatal(err)
	}
	root, goalPath, template, binary := goalHostFixture(t)
	repository := filepath.Join(root, "repository")
	if err = os.Mkdir(repository, 0700); err != nil {
		t.Fatal(err)
	}
	run := func(binary string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), binary, args...)
		cmd.Dir = repository
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %q: %v: %s", binary, args, err, raw)
		}
		return strings.TrimSpace(string(raw))
	}
	save := func(path string, value any) {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	run("git", "init", "-q", "-b", "main")
	run("git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Preserve fixture base", "--allow-empty")
	head := run("git", "rev-parse", "HEAD")
	taskFile := filepath.Join(root, "task.json")
	sourceTask := map[string]string{"repository": repository, "base_ref": head}
	if legacySelfGoal {
		taskFile = goalPath
	} else {
		sourceTask["goal_source"] = goalPath
	}
	save(taskFile, sourceTask)
	owner, _, residentBudget, h, native := emptyRetirementControllerFixtureAt(t, "none", root, goalPath, template, binary, "")
	native.pinnedCLI, native.expectedInstance = true, h.instanceID
	goal, err := loopruntime.ReadSessionReadbackFile(goalPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	selected, _, err := readRetirementGoalSelection(owner, goal, h.instanceID)
	if err != nil {
		t.Fatal(err)
	}
	control, err := worktree.PlanTaskControl(t.Context(), selected.Root, taskFile)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Dir(control.ControlRoot)
	if err = os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	controlBudget := admission.NewBudget(9)
	if err = controlBudget.BindMachineCapacity(filepath.Join(root, "machine"), directory); err != nil {
		t.Fatal(err)
	}
	native.controlBudget = func(owner string) (*admission.Budget, error) {
		if owner != directory {
			return nil, errors.New("foreign control budget")
		}
		return controlBudget, nil
	}
	claim := admission.ResourceClaim{Source: "original-owner-control-retirement-fixture", MemoryBytes: 10, CPUs: 1, DiskBytes: 20,
		DiskPaths: []string{root}, Policy: admission.CapacityPolicy{MemoryBytes: 1000, CPUs: 8, DiskSafetyBytes: 10, RecoverySamples: 2}}
	source := admission.PreparationSource{Purpose: "task-preparation", Bindings: map[string]string{
		"host_root": selected.Root, "control_root": control.ControlRoot, "repository": control.Repository, "head": control.Head,
		"goal_path": goal.Path, "goal_sha256": goal.SHA256, "task_path": control.Task.Path, "task_sha256": control.Task.SHA256,
		"execution_binary": h.binaryPath + "/" + h.binarySHA,
	}}
	control.Preparation, err = controlBudget.PrepareMachineResources(t.Context(), source, claim, hostShutdownTestSampler{})
	if err != nil {
		t.Fatal(err)
	}
	if err = controlBudget.StartPreparationEffects(control.Preparation); err != nil {
		t.Fatal(err)
	}
	run(tool.Path, "switch", "--create", "--base", head, "--path", control.ControlRoot, "--no-cd", "--no-hooks", control.Branch)
	control.Status = "prepared"
	controlPath := filepath.Join(directory, "control.json")
	save(controlPath, control)

	refuse := func(reason string, leases int) {
		t.Helper()
		for _, apply := range []bool{false, true} {
			result, err := retireEmptyGoalHost(t.Context(), owner, goalPath, apply, native)
			if err == nil || !strings.Contains(err.Error(), reason) || result["next"] != nil || len(result["effects"].([]string)) != 0 ||
				residentBudget.Snapshot().MachineCapacity.Leases != leases {
				t.Fatalf("unexpected refusal with apply=%v: %+v %v", apply, result, err)
			}
		}
	}
	t.Run("checkout still present", func(t *testing.T) {
		refuse("unresolved control entry", 2)
	})
	controlRef, err := loopruntime.ReadSessionReadbackFile(controlPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	intentPath := admission.TaskPreparationRetirementPath(control.ControlRoot)
	intent := controlRetirementIntent{1, controlRef, goal, tool, h.instanceID}
	if legacySelfGoal {
		t.Run("same bytes at another path and explicit foreign, empty, or null Goal are refused", func(t *testing.T) {
			negative := filepath.Join(root, "foreign-task.json")
			for _, doc := range []any{
				sourceTask,
				map[string]any{"repository": repository, "base_ref": head, "goal_source": negative},
				map[string]any{"repository": repository, "base_ref": head, "goal_source": ""},
				map[string]any{"repository": repository, "base_ref": head, "goal_source": nil},
			} {
				save(negative, doc)
				for _, apply := range []bool{false, true} {
					result, err := retireTaskControlForSelection(t.Context(), selected, negative, h.instanceID, tool, apply, false, native.controlBudget)
					if err == nil || !strings.Contains(err.Error(), "original task Goal differs") || result["next"] != nil ||
						residentBudget.Snapshot().MachineCapacity.Leases != 2 {
						t.Fatalf("a different Goal was admitted for apply=%v: %+v %v", apply, result, err)
					}
				}
			}
		})
		t.Run("original Task path with different bytes is refused", func(t *testing.T) {
			save(taskFile, map[string]any{"repository": repository, "base_ref": head, "changed": true})
			defer save(taskFile, sourceTask)
			result, err := retireTaskControlForSelection(t.Context(), selected, taskFile, h.instanceID, tool, true, false, native.controlBudget)
			if err == nil || !strings.Contains(err.Error(), "original task Goal differs") || result["next"] != nil ||
				residentBudget.Snapshot().MachineCapacity.Leases != 2 {
				t.Fatalf("changed original Task admitted: %+v %v", result, err)
			}
		})
		plan, err := retireTaskControlForSelection(t.Context(), selected, taskFile, h.instanceID, tool, false, false, native.controlBudget)
		if err != nil || plan["status"] != "eligible" || plan["next"] == nil ||
			residentBudget.Snapshot().MachineCapacity.Leases != 2 {
			t.Fatal("legacy self-Goal did not offer its eligible original control", plan, err)
		}
	} else {
		save(intentPath, intent)
		run(tool.Path, "remove", "--foreground", "--no-delete-branch", "--", control.ControlRoot)
		t.Run("checkout absent but original lease still held", func(t *testing.T) {
			refuse("original control checkout or preparation is still held", 2)
		})
	}
	result, err := retireTaskControlForSelection(t.Context(), selected, taskFile, h.instanceID, tool, true, false, native.controlBudget)
	if err != nil || result["status"] != "retired" || result["checkout_removed"] != true ||
		result["lease_returned"] != true || residentBudget.Snapshot().MachineCapacity.Leases != 1 {
		t.Fatal("fixture did not settle its original task control", result, err)
	}
	replaceEmptyRetirementFixtureGoal(t, owner, goalPath, h.controlRoot())
	t.Run("foreign control intent", func(t *testing.T) {
		foreign := intent
		foreign.Instance = strings.Repeat("f", 32)
		save(intentPath, foreign)
		defer save(intentPath, intent)
		refuse("original control retirement intent differs", 1)
	})
	t.Run("retirement receipt cannot choose an executable", func(t *testing.T) {
		marker := filepath.Join(root, "receipt-executable-ran")
		script := filepath.Join(root, "candidate-receipt-tool")
		if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
		untrusted := intent
		untrusted.Tool, err = hostReadbackBinaryRef(script)
		if err != nil {
			t.Fatal(err)
		}
		save(intentPath, untrusted)
		defer save(intentPath, intent)
		plan, err := retireEmptyGoalHost(t.Context(), owner, goalPath, false, native)
		if err != nil || plan["status"] != "empty_actor_observed" {
			t.Fatal("current Git proof was not used for the original control", plan, err)
		}
		if _, err = os.Lstat(marker); !os.IsNotExist(err) {
			t.Fatal("historical receipt chose a command to execute", err)
		}
	})
	t.Run("stale original worktree registration", func(t *testing.T) {
		run(tool.Path, "switch", "--path", control.ControlRoot, "--no-cd", "--no-hooks", control.Branch)
		moved := filepath.Join(root, "temporarily-moved-control")
		if err := os.Rename(control.ControlRoot, moved); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.Rename(moved, control.ControlRoot); err != nil {
				t.Fatal(err)
			}
			run(tool.Path, "remove", "--foreground", "--no-delete-branch", "--", control.ControlRoot)
		}()
		refuse("original task control worktree or branch is still registered", 1)
	})
	t.Run("original branch moved", func(t *testing.T) {
		run("git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Alternate fixture commit", "--allow-empty")
		branch := "refs/heads/" + control.Branch
		run("git", "update-ref", branch, run("git", "rev-parse", "HEAD"))
		defer run("git", "update-ref", branch, head)
		refuse("original task control branch or commit changed", 1)
	})
	t.Run("unrelated control directory", func(t *testing.T) {
		unknown := filepath.Join(selected.Root, "controls", "unresolved")
		if err := os.Mkdir(unknown, 0700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Remove(unknown); err != nil {
				t.Error(err)
			}
		})
		refuse("control.json", 1)
	})
	t.Run("unrelated resident custody", func(t *testing.T) {
		custody := filepath.Join(selected.Root, "openshell", "custody", "unresolved")
		if err := os.MkdirAll(custody, 0700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Remove(custody); err != nil {
				t.Error(err)
			}
		})
		refuse("original empty Host has custody evidence", 1)
	})
	plan, err := retireEmptyGoalHost(t.Context(), owner, goalPath, false, native)
	if err != nil || plan["status"] != "empty_actor_observed" || plan["next"] == nil {
		t.Fatal("original retired control receipt blocked the untouched Host plan", plan, err)
	}
	result, err = retireEmptyGoalHost(t.Context(), owner, goalPath, true, native)
	if err != nil || result["status"] != "retired" || result["process_group_absent"] != true ||
		result["lease_returned"] != true || residentBudget.Snapshot().MachineCapacity.Leases != 0 {
		t.Fatal("original Host did not retire after its control was proven settled", result, err)
	}
	result, err = retireEmptyGoalHost(t.Context(), owner, goalPath, false, native)
	if err != nil || result["status"] != "retired" || result["next"] != nil || len(result["effects"].([]string)) != 0 {
		t.Fatal("original Host did not retain its terminal readback", result, err)
	}
	preserved, err := loopruntime.ReadSessionReadbackFile(controlPath, nil)
	if err != nil || preserved != controlRef || run("git", "show-ref", "--verify", "--hash", "refs/heads/"+control.Branch) != head {
		t.Fatal("Host retirement changed original control evidence or the retained branch", err)
	}
}
