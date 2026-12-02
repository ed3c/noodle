package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/procx"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
)

func TestSettledRetirementScopeRequiresOneOwnerForSelectedCommit(t *testing.T) {
	commit := strings.Repeat("a", 40)
	owners := map[string]hostTaskOwner{"original": {}, "other": {}}
	if err := checkSettledRetirementScope(owners, []string{commit}, "", true); err != nil {
		t.Fatalf("ordinary retirement was incorrectly restricted to one owner: %v", err)
	}
	if err := checkSettledRetirementScope(owners, []string{commit}, commit, true); err == nil {
		t.Fatal("explicit commit accepted multiple owners")
	}
}

func TestLegacyCompletedDetachRequiresTheOriginalSettledWorker(t *testing.T) {
	root := canonicalRetirementTemp(t)
	instance, contextID, requestID := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32)
	directory := filepath.Join(root, "g", instance)
	witnessDir := filepath.Join(directory, "legacy-completed-detach")
	if err := os.MkdirAll(witnessDir, 0700); err != nil {
		t.Fatal(err)
	}
	binaryPath := filepath.Join(root, "original-noodle")
	if err := os.WriteFile(binaryPath, []byte("original fixture executable"), 0500); err != nil {
		t.Fatal(err)
	}
	binary, err := hostReadbackBinaryRef(binaryPath)
	if err != nil {
		t.Fatal(err)
	}
	generation := hostGeneration{
		ID: instance, Directory: directory, Binary: binary.Path, SHA: binary.SHA256, State: "active",
		Process: procx.ProcessRecord{PID: 1234, SessionID: instance, StartedAt: time.Unix(1700, 0).UTC()},
	}
	original := hostReceipt{Schema: 1, Protocol: hostProtocol, HostPID: generation.Process.PID, HostInstanceID: instance,
		ContextID: contextID, ProjectDir: root, ContextState: "active", Mode: "supervised", RequestID: requestID,
		ConfigPath: filepath.Join(root, "noodle.toml"), ConfigSHA256: strings.Repeat("d", 64), CleanupCompleted: true,
		BinaryPath: binary.Path, BinarySHA256: binary.SHA256, HostDir: root}
	current := original
	current.ContextState, current.TerminalCause = "detached", loop.TerminalMigrationDetach
	environment := strings.Repeat("e", 64)
	owner := hostTaskOwner{Original: original, Current: current, State: "terminal", EnvironmentSHA: environment}
	if err = updateHostPool(root, func(pool *hostPool) error {
		pool.Active, pool.Generations[instance], pool.Owners[requestID] = instance, generation, owner
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	receipts := filepath.Join(directory, "receipts.json")
	writeOwnerJSON(t, receipts, []hostReceipt{current})
	requestPath := filepath.Join(root, "accepted-request.json")
	request := hostRequestBinding{Schema: 1, Operation: "attach", RequestID: requestID, ProjectDir: root,
		ConfigPath: current.ConfigPath, ConfigSHA256: current.ConfigSHA256, Mode: current.Mode, BinarySHA256: binary.SHA256,
		EnvironmentSHA256: environment, Status: "accepted", HostDir: root, RequiredHostInstanceID: instance, CleanupCompleted: true}
	writeOwnerJSON(t, requestPath, request)
	readRef := func(path string) loopruntime.SessionReadbackFileRef {
		t.Helper()
		ref, err := loopruntime.ReadSessionReadbackFile(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	binding := admission.MachineSessionBinding{ContextID: contextID, ProjectDir: root, OrderID: "original-order",
		StageIndex: 0, RetryCount: 0, AttemptID: "original-order-0-attempt-0", SessionID: "original-session",
		Runtime: "openshell", WorktreePath: filepath.Join(root, "original-worker")}
	proof := admission.MachineReclamation{Binding: binding, CheckoutOperation: "original-checkout-operation", RuntimeState: "retired",
		NativeAttemptID: "original-native-attempt", SandboxID: "original-sandbox", NativeDeletionOutcome: "deleted"}
	witness := legacyCompletedDetachWitness{
		Schema: 1, Request: readRef(requestPath), Receipt: current, Process: generation.Process, Binding: binding,
		CheckoutOperation: proof.CheckoutOperation,
	}
	witnessPath := filepath.Join(witnessDir, requestID+".json")
	supply := func(value legacyCompletedDetachWitness) admission.MachineReclamation {
		t.Helper()
		writeOwnerJSON(t, witnessPath, value)
		proof := proof
		proof.Sources = map[string]admission.MachineSettlementFile{
			legacyCompletedDetachRole: admission.MachineSettlementFile(readRef(witnessPath)),
			"main_ack":                {Path: filepath.Join(root, "original-main-ack.json"), SHA256: strings.Repeat("f", 64)},
		}
		return proof
	}
	pass := func() {
		t.Helper()
		if err := verifyLegacyCompletedDetach(root, generation, owner, supply(witness)); err != nil {
			t.Fatal("exact original native detach and settled Worker did not match", err)
		}
	}
	refuse := func(proof admission.MachineReclamation, reason string) {
		t.Helper()
		if err := verifyLegacyCompletedDetach(root, generation, owner, proof); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("want %q refusal, got %v", reason, err)
		}
	}
	pass()

	t.Run("legacy detach alone", func(t *testing.T) {
		refuse(proof, "missing its completed worker settlement witness")
	})
	t.Run("missing ordinary settlement", func(t *testing.T) {
		p := supply(witness)
		delete(p.Sources, "main_ack")
		refuse(p, "does not have an ordinary completed worker settlement")
	})
	t.Run("VM stopped without retirement", func(t *testing.T) {
		p := supply(witness)
		p.RuntimeState = "stopped"
		refuse(p, "does not have an ordinary completed worker settlement")
	})
	t.Run("witness outside the original generation", func(t *testing.T) {
		p := supply(witness)
		outside := filepath.Join(root, "foreign-witness.json")
		writeOwnerJSON(t, outside, witness)
		p.Sources[legacyCompletedDetachRole] = admission.MachineSettlementFile(readRef(outside))
		refuse(p, "outside its Host generation custody")
	})
	t.Run("foreign worker attempt", func(t *testing.T) {
		foreign := witness
		foreign.Binding.AttemptID = "another-attempt"
		refuse(supply(foreign), "differs from its completed Worker")
	})
	t.Run("foreign checkout operation", func(t *testing.T) {
		foreign := witness
		foreign.CheckoutOperation = "another-operation"
		refuse(supply(foreign), "differs from its completed Worker")
	})
	t.Run("foreign process generation", func(t *testing.T) {
		foreign := witness
		foreign.Process.StartedAt = generation.Process.StartedAt.Add(time.Second)
		refuse(supply(foreign), "differs from its completed Worker")
	})
	t.Run("witness drift after settlement", func(t *testing.T) {
		p := supply(witness)
		writeOwnerJSON(t, witnessPath, struct{}{})
		refuse(p, "differs from its completed Worker")
	})
	t.Run("original native request drift", func(t *testing.T) {
		p := supply(witness)
		foreign := request
		foreign.Status = "pending"
		writeOwnerJSON(t, requestPath, foreign)
		defer writeOwnerJSON(t, requestPath, request)
		refuse(p, "request differs")
	})
	t.Run("original receipt drift", func(t *testing.T) {
		p := supply(witness)
		changed := current
		changed.TerminalCause = loop.TerminalExplicitCleanup
		writeOwnerJSON(t, receipts, []hostReceipt{changed})
		defer writeOwnerJSON(t, receipts, []hostReceipt{current})
		refuse(p, "native migration detach Owner differs")
	})
	pass()
}

// readSettledRetirement cannot promote migration-detach by itself even with
// original Host process custody. Without the admitted resident and worker rows
// it stops before consuming a witness or reading a checkout archive.
func TestLegacyCompletedDetachWithoutMachineSettlementStaysHeld(t *testing.T) {
	root := canonicalRetirementTemp(t)
	instance, contextID := strings.Repeat("a", 32), strings.Repeat("b", 32)
	generation := hostGeneration{
		ID: instance, Binary: filepath.Join(root, "original-noodle"), SHA: strings.Repeat("d", 64),
		Process: procx.ProcessRecord{PID: 1234, SessionID: instance}, Preparation: &admission.PreparationRef{},
	}
	current := hostReceipt{HostPID: generation.Process.PID, HostInstanceID: instance, ContextID: contextID,
		ProjectDir: root, RequestID: "original-request", HostDir: root, BinaryPath: generation.Binary,
		BinarySHA256: generation.SHA, ContextState: "detached", TerminalCause: loop.TerminalMigrationDetach, CleanupCompleted: true}
	contexts, commits, err := readSettledRetirement(context.Background(), root, generation,
		map[string]hostTaskOwner{current.RequestID: {Current: current, State: "terminal"}}, admission.NewBudget(9))
	if err == nil || !strings.Contains(err.Error(), "original resident machine inventory unavailable") || contexts != nil || commits != nil {
		t.Fatalf("migration-detach acquired retirement without the original settlement: %v %v %v", contexts, commits, err)
	}
}
