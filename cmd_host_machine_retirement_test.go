package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/procx"
	loopruntime "github.com/poteto/noodle/runtime"
)

func TestMachineHostRetirementRetainsUnboundProcessesAndOriginalNext(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	goalPath := filepath.Join(root, "goal.md")
	if err = os.WriteFile(goalPath, []byte("Original Goal\n"), 0600); err != nil {
		t.Fatal(err)
	}
	goal, err := loopruntime.ReadSessionReadbackFile(goalPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	instance := "0123456789abcdef0123456789abcdef"
	historyInstance := strings.Repeat("a", 32)
	hostRoot := filepath.Join(root, "h", "host")
	historyRoot := filepath.Join(root, "h", "history")
	for _, path := range []string{hostRoot, historyRoot} {
		if err = os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.Mkdir(filepath.Join(root, "goals"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path string, value any) {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	binary := filepath.Join(root, "noodle")
	write(goalSelectionPath(root, goal), goalHostSelection{Schema: 2, Root: hostRoot, Goal: goal, Phase: "ready",
		Previous: []goalHostSelection{{Schema: 2, Root: historyRoot, Goal: goal, Phase: "ready"}}})
	write(filepath.Join(hostRoot, "pool.json"), hostPool{
		Schema: 1, Active: instance, Owners: map[string]hostTaskOwner{},
		Generations: map[string]hostGeneration{instance: {
			ID: instance, Binary: binary, Directory: filepath.Join(hostRoot, "g", instance),
			Process: procx.ProcessRecord{PID: 100001, SessionID: instance},
		}},
	})
	write(filepath.Join(historyRoot, "pool.json"), hostPool{
		Schema: 1, Active: historyInstance, Owners: map[string]hostTaskOwner{},
		Generations: map[string]hostGeneration{historyInstance: {
			ID: historyInstance, Binary: binary, Directory: filepath.Join(historyRoot, "g", historyInstance),
			Process: procx.ProcessRecord{PID: 100005, SessionID: historyInstance},
		}},
	})
	uid := os.Getuid()
	foreign := uid + 1
	inventory := func(context.Context) ([]admission.ProcessObservation, error) {
		return []admission.ProcessObservation{
			{PID: 100001, UID: &uid, Executable: binary, RSSKiB: 30},
			{PID: 100002, UID: &foreign, Executable: binary, RSSKiB: 20},
			{PID: 100003, UID: &uid, Executable: "/tmp/noodle-source-upgrade-legacy", RSSKiB: 10},
			{PID: 100004, UID: &uid, Executable: "/tmp/unrelated", RSSKiB: 100},
			{PID: 100005, UID: &uid, Executable: binary, RSSKiB: 40},
		}, nil
	}
	calls := 0
	retire := func(_ context.Context, ownerRoot, goalFile, expected, executable string, apply bool, _ emptyHostRetirementNative) (map[string]any, error) {
		t.Helper()
		calls++
		if ownerRoot != root || goalFile != goalPath || executable != binary || apply {
			t.Fatalf("unexpected original inspection: %s %s %s %s %t", ownerRoot, goalFile, expected, executable, apply)
		}
		switch expected {
		case instance:
			return map[string]any{"status": "eligible", "host_root": hostRoot, "host_instance_id": instance,
				"next": "original continuation"}, nil
		case historyInstance:
			return map[string]any{"status": "unknown", "host_root": historyRoot, "host_instance_id": historyInstance,
				"next": "original historical readback"}, nil
		default:
			t.Fatalf("foreign Host catalog binding: %s", expected)
			return nil, nil
		}
	}
	result, err := readMachineHostRetirement(context.Background(), []string{filepath.Join(root, "missing"), root}, binary, inventory, retire)
	if err != nil {
		t.Fatal(err)
	}
	rows := result["processes"].([]map[string]any)
	if calls != 2 || len(rows) != 4 || result["rss_kib"] != int64(100) || rows[0]["next"] != "original continuation" ||
		rows[1]["status"] != "needs_owner_readback" || rows[1]["next"] != nil ||
		rows[2]["status"] != "needs_owner_readback" || rows[2]["next"] != nil ||
		rows[3]["status"] != "unknown" || rows[3]["host_root"] != historyRoot || rows[3]["host_instance_id"] != historyInstance ||
		rows[3]["next"] != "original historical readback" {
		t.Fatalf("unexpected machine retirement projection: %+v (calls %d)", result, calls)
	}
}

func TestMachineHostRetirementRejectsApply(t *testing.T) {
	cmd := newHostCompletedRetirementCmd()
	cmd.SetArgs([]string{"--machine", "--apply"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	if err := cmd.Execute(); err == nil || err.Error() != "machine readback cannot select a Goal, Host instance or apply retirement" {
		t.Fatalf("machine readback accepted an apply request: %v", err)
	}
}
