package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	loopruntime "github.com/poteto/noodle/runtime"
)

func TestCompletedHostRuntimeReadbackAndReclaim(t *testing.T) {
	host := canonicalRetirementTemp(t)
	openShell := filepath.Join(host, "openshell")
	bootstrap := "sandbox-bootstrap-rootfs-ext4-v6-openshell-0.0.0-guest-" + strings.Repeat("a", 64) + "-" + strings.Repeat("b", 64)
	files := []string{
		"vm/images/" + bootstrap + "/rootfs.ext4",
		"vm/images/overlay-templates/sandbox-overlay-ext4-v1/10737418240.ext4",
		"vm/host-runtime/openshell-supervisor", "vm/images/preparation.lock",
		"gateway.db", "gateway.db-shm", "gateway.db-wal", "custody/owner.json",
	}
	if err := os.MkdirAll(filepath.Join(openShell, "vm", "images", "preparations"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		target := filepath.Join(openShell, file)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for index, apply := range []bool{false, true, true, false} {
		present, err := reclaimCompletedHostRuntime(host, "original-instance", apply)
		if err != nil || present != (index == 0) {
			t.Fatal(present, apply, err)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(openShell, "custody", "owner.json")); err != nil || string(raw) != "original" {
		t.Fatal("original custody changed", err)
	}
	if _, err := os.Stat(filepath.Join(openShell, "vm")); !os.IsNotExist(err) {
		t.Fatal("original runtime VM still present", err)
	}
}

func TestCompletedHostRuntimeRefusesForeignOrRetainedContent(t *testing.T) {
	for _, retained := range []string{"vm/sandboxes/retained", "vm/run/running", "vm/images/foreign.ext4", "vm/images/preparations/unresolved", "gateway.db"} {
		t.Run(retained, func(t *testing.T) {
			host, foreign := canonicalRetirementTemp(t), t.TempDir()
			entry := filepath.Join(host, "openshell", retained)
			if err := os.MkdirAll(filepath.Dir(entry), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(foreign, entry); err != nil {
				t.Fatal(err)
			}
			if _, err := reclaimCompletedHostRuntime(host, "original-instance", true); err == nil {
				t.Fatal("foreign or retained runtime content was accepted")
			}
			if _, err := os.Lstat(entry); err != nil {
				t.Fatal("refused effect changed the original evidence", err)
			}
		})
	}
}

func TestCompletedHostRuntimeResumesOwnStaging(t *testing.T) {
	host := canonicalRetirementTemp(t)
	openShell := filepath.Join(host, "openshell")
	staged := filepath.Join(openShell, ".vm-retiring-original-instance")
	if err := os.MkdirAll(filepath.Join(staged, "run"), 0700); err != nil {
		t.Fatal(err)
	}
	if present, err := reclaimCompletedHostRuntime(host, "original-instance", false); err != nil || !present {
		t.Fatal("stage was lost in readback", present, err)
	}
	if present, err := reclaimCompletedHostRuntime(host, "original-instance", true); err != nil || present {
		t.Fatal("stage did not converge", present, err)
	}
}

func canonicalRetirementTemp(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCompletedHostAdmissionRequiresOriginalRetirementProof(t *testing.T) {
	root := canonicalRetirementTemp(t)
	selected := goalHostSelection{Root: root, Phase: "retired"}
	ctx := context.Background()
	if _, err := requireCompletedHostRuntimeReleased(ctx, root, selected, "noodle"); err != nil {
		t.Fatal("retirement without completed-worker ownership must remain readable", err)
	}
	marker := filepath.Join(root, "empty-retirement.json")
	if err := os.WriteFile(marker, []byte(`{"schema":1,"phase":"retired","intent":{"path":"/missing-original"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := requireCompletedHostRuntimeReleased(ctx, root, selected, "noodle"); err == nil {
		t.Fatal("unproven prior retirement allowed a successor")
	}
}

func TestCompletedHostHistoricalSelectionRequiresUniqueGenerationAndJournal(t *testing.T) {
	root := canonicalRetirementTemp(t)
	goalPath := filepath.Join(root, "goal.json")
	if err := os.WriteFile(goalPath, []byte(`{"goal":"same original Goal"}`), 0600); err != nil {
		t.Fatal(err)
	}
	goal, err := loopruntime.ReadSessionReadbackFile(goalPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	selectionPath := goalSelectionPath(root, goal)
	if err := os.MkdirAll(filepath.Dir(selectionPath), 0700); err != nil {
		t.Fatal(err)
	}
	generation := strings.Repeat("a", 32)
	writePrevious := func(name string) goalHostSelection {
		t.Helper()
		host := filepath.Join(root, "h", name)
		if err := os.MkdirAll(host, 0700); err != nil {
			t.Fatal(err)
		}
		if err := updateHostPool(host, func(pool *hostPool) error {
			pool.Generations[generation] = hostGeneration{ID: generation, Directory: filepath.Join(host, "g", generation)}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return goalHostSelection{Schema: 2, Goal: goal, Root: host, Phase: "retired"}
	}
	previous := writePrevious("previous")
	successor := goalHostSelection{Schema: 2, Goal: goal, Root: filepath.Join(root, "h", "successor"), Phase: "ready",
		Previous: []goalHostSelection{previous}}
	if err := os.MkdirAll(successor.Root, 0700); err != nil {
		t.Fatal(err)
	}
	save := func() {
		t.Helper()
		if err := saveGoalHostSelection(selectionPath, successor); err != nil {
			t.Fatal(err)
		}
	}
	save()
	got, historical, err := readRetirementGoalSelection(root, goal, generation)
	if err != nil || !historical || got.Root != previous.Root {
		t.Fatal("previous generation was not selected", got.Root, historical, err)
	}
	before := previous
	before.Phase = "ready"
	before.Previous = []goalHostSelection{{Root: "/older"}}
	raw, err := json.Marshal(before)
	if err != nil || !matchesRetirementGoalSelection(raw, selectionPath, previous, true) {
		t.Fatal("historical selection lost its exact preimage", err)
	}
	foreign := previous
	foreign.Preparation.ID = strings.Repeat("b", 32)
	if matchesRetirementGoalSelection(raw, selectionPath, foreign, true) {
		t.Fatal("changed historical preparation matched the original preimage")
	}
	native := emptyHostRetirementNative{rpc: func(context.Context, string, hostRequest) (json.RawMessage, error) {
		t.Fatal("unexpected native process operation without a final historical journal")
		return nil, nil
	}}
	result, err := retireCompletedGoalHost(context.Background(), root, goalPath, generation, "noodle", false, native)
	if err == nil || !strings.Contains(err.Error(), "historical Host retirement journal is missing or differs") || result["next"] != nil {
		t.Fatal("missing historical journal was accepted", result, err)
	}
	if actor := result["native_retirement"].(map[string]any); actor["next"] != nil {
		t.Fatal("historical readback exposed a mutating continuation", actor)
	}
	result, err = retireCompletedGoalHost(context.Background(), root, goalPath, generation, "noodle", true, native)
	if err == nil || !strings.Contains(err.Error(), "historical Host retirement journal is missing or differs") || result["next"] != nil {
		t.Fatal("historical generation without a journal was accepted for an effect", result, err)
	}
	successor.Previous = append(successor.Previous, writePrevious("duplicate"))
	save()
	if _, _, err = readRetirementGoalSelection(root, goal, generation); err == nil {
		t.Fatal("ambiguous historical generation was accepted")
	}
}
