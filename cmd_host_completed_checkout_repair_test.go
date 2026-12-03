package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/poteto/noodle/internal/execution"
	"github.com/poteto/noodle/internal/procx"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
)

func TestHostCompletedCheckoutRepairRequestsOriginalPauseWithoutCleanupQuery(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("legacy Host kernel identity is only supported on macOS")
	}
	ctx := context.Background()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	generation := hostGeneration{Binary: binary, Process: procx.ProcessRecord{PID: os.Getpid()}}
	kernel, err := readCompletedCheckoutKernel(ctx, generation)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"pool.lock":           {},
		"control.lock":        {},
		"status.json":         []byte(`{"effective_mode":"supervised","loop_state":"running"}`),
		"state.snapshot.json": []byte(`{"generated_at":"2026-11-27T06:53:01Z","effect_ledger":[]}`),
	}
	for name, raw := range files {
		if err = os.WriteFile(filepath.Join(dir, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	checkpoint := filepath.Join(dir, "state.snapshot.json")
	ref, err := loopruntime.ReadSessionReadbackFile(checkpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	// No execution binary, request or actor is available to answer a cleanup
	// query. The first apply gate can still send the original canonical pause.
	r := legacyCompletedCheckout{runtime: dir, generation: generation, kernel: kernel,
		owner: &hostOwnerBinding{HostRoot: dir}, sources: map[string]loopruntime.SessionReadbackFileRef{"checkpoint": ref}}
	intent := filepath.Join(dir, "completed-checkout-repair-pause.json")
	pending := filepath.Join(dir, "orders-next.json")
	if err = os.WriteFile(pending, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if held, requested, err := holdCompletedCheckoutDispatch(ctx, r, intent); err == nil || held || requested {
		t.Fatal("pending original orders must refuse before pause", held, requested, err)
	}
	if err = os.Remove(pending); err != nil {
		t.Fatal(err)
	}
	if held, requested, err := holdCompletedCheckoutDispatch(ctx, r, intent); err != nil || held || !requested {
		t.Fatal("first call must request the original native pause once", held, requested, err)
	}
	control := filepath.Join(dir, "control.ndjson")
	before, err := os.ReadFile(control)
	if err != nil {
		t.Fatal(err)
	}
	if held, requested, err := holdCompletedCheckoutDispatch(ctx, r, intent); err != nil || held || requested {
		t.Fatal("unacknowledged pause cannot be replayed", held, requested, err)
	}
	if after, readErr := os.ReadFile(control); readErr != nil || !bytes.Equal(before, after) {
		t.Fatal("pending pause was rewritten", readErr)
	}
	var command loop.ControlCommand
	if err = json.Unmarshal(before, &command); err != nil {
		t.Fatal(err)
	}
	ack, err := json.Marshal(loop.ControlAck{ID: command.ID, Action: "pause", Status: "ok",
		DispatchState: loop.StatePaused, At: command.At.Add(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "control-ack.ndjson"), append(ack, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if held, _, err := holdCompletedCheckoutDispatch(ctx, r, intent); err == nil || held {
		t.Fatal("ACK without actual dispatch hold must refuse", held, err)
	}
	if err = os.WriteFile(filepath.Join(dir, "status.json"), []byte(`{"effective_mode":"supervised","loop_state":"paused"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if held, requested, err := holdCompletedCheckoutDispatch(ctx, r, intent); err != nil || !held || requested {
		t.Fatal("original pause ACK and dispatch hold did not reconcile", held, requested, err)
	}
	if err = os.WriteFile(checkpoint, append(files["state.snapshot.json"], '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if held, _, err := holdCompletedCheckoutDispatch(ctx, r, intent); err == nil || held {
		t.Fatal("drifted canonical checkpoint should refuse repair", held, err)
	}
}

func TestHostCompletedCheckoutRepairConsumesPinnedOriginalReadOnlyCLI(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "original-request.json")
	if err = os.WriteFile(source, []byte(`{"immutable":"request"}`), 0600); err != nil {
		t.Fatal(err)
	}
	request, err := loopruntime.ReadSessionReadbackFile(source, nil)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "old-noodle")
	script := []byte(`#!/bin/sh
printf '%s\n' "$@" > "$0.args"
printf '%s\n' "$NOODLE_HOST_DIR" > "$0.host"
cat "$0.reply"
if [ -f "$0.hold" ]; then exit 1; fi
if [ -f "$0.fail" ]; then exit 17; fi
`)
	if err = os.WriteFile(path, script, 0700); err != nil {
		t.Fatal(err)
	}
	binary, err := hostReadbackBinaryRef(path)
	if err != nil {
		t.Fatal(err)
	}
	receipt := hostReceipt{ProjectDir: dir, HostInstanceID: "original-instance", ContextID: "original-context",
		RequestID: "original-request", BinaryPath: path, CleanupCompleted: true}
	response := hostResponse{hostReceipt: receipt, Status: "eligible"}
	normal, err := boundCleanupResult(response, source, false)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(normal)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path+".reply", data, 0600); err != nil {
		t.Fatal(err)
	}
	repair := legacyCompletedCheckout{
		owner:   &hostOwnerBinding{HostRoot: dir, ExecutionBinary: binary, Request: request, Current: receipt},
		app:     &worktree.App{Execution: execution.Capture(dir)},
		orderID: "original-order",
	}
	result, err := repair.originalCleanup(context.Background(), "")
	if err != nil || result.Status != "eligible" {
		t.Fatal("original CLI eligibility lost", result, err)
	}
	var next []string
	if err = json.Unmarshal(result.Next["argv"], &next); err != nil ||
		len(next) < 2 || next[0] != path {
		t.Fatal("original executable continuation lost", next, err)
	}
	for name, want := range map[string][]string{
		".args": {"--project-dir", dir, "host", "cleanup", "--request-file", source, "--instance-id", receipt.HostInstanceID},
		".host": {dir},
	} {
		raw, err := os.ReadFile(path + name)
		if err != nil || !reflect.DeepEqual(strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n"), want) {
			t.Fatal("original read-only CLI invocation differs", string(raw), err)
		}
	}
	data, err = json.Marshal(hostResponse{hostReceipt: receipt, Status: "unknown_effect", Error: "context deadline exceeded"})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path+".reply", data, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path+".fail", nil, 0600); err != nil {
		t.Fatal(err)
	}
	namespace := filepath.Join(dir, "soodles-test-requests.noindex")
	if unknown, err := repair.originalCleanup(context.Background(), namespace); err == nil || unknown.Status != "unknown_effect" {
		t.Fatal("original actor timeout did not remain unknown", unknown, err)
	}
	hold := "completed checkout original-order remains held: foreign Test namespace HOLD; original owner inventory required: " + namespace + " (<nil>)"
	data, err = json.Marshal(hostResponse{hostReceipt: receipt, Status: "unknown_effect", Error: hold})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path+".reply", data, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path+".hold", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = repair.originalCleanup(context.Background(), namespace); err != nil {
		t.Fatal("matching namespace HOLD should qualify archive repair", err)
	}
	for _, mismatch := range []string{"", namespace + ".foreign"} {
		if _, err = repair.originalCleanup(context.Background(), mismatch); err == nil {
			t.Fatal("missing or mismatched namespace HOLD passed repair")
		}
	}
	if err = os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = repair.originalCleanup(context.Background(), ""); err == nil {
		t.Fatal("changed original controller still qualified cleanup")
	}
}

func TestHostCleanupOnlyAcceptsCompleteTestInventoryReferenceOnRepair(t *testing.T) {
	for _, args := range [][]string{
		{"--test-inventory", "/original/test.json", "--test-inventory-sha256", strings.Repeat("a", 64)},
		{"--repair-completed-checkout", "--test-inventory", "relative.json", "--test-inventory-sha256", strings.Repeat("a", 64)},
		{"--repair-completed-checkout", "--test-inventory", "/original/test.json"},
	} {
		cmd := newHostCleanupCmd(&App{})
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "absolute Test Manager inventory") {
			t.Fatal("unbound inventory was accepted", args, err)
		}
	}
}
