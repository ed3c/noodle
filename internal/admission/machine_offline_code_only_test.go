package admission

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func offlineCodeOnlyFixture(t *testing.T) (*Budget, MachineSessionLease, MachineReclamation, OfflineCodeOnlySettlementReceipt) {
	t.Helper()
	budget, _, lease, proof := settlementFixture(t)
	host := filepath.Dir(budget.machine.dir)
	generation := strings.Repeat("b", 32)
	owner := filepath.Join(host, "generation", generation)
	if err := budget.machine.access(false, func(state *machineState) (bool, error) {
		row := state.Leases[lease.ID]
		row.Owner = owner
		state.Leases[lease.ID] = row
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	budget.machine.owner = owner
	lease.Owner = owner
	receipt := OfflineCodeOnlySettlementReceipt{
		Schema: 1, HostRoot: host, Generation: generation, LeaseID: lease.ID, Binding: proof.Binding,
		NativeAttemptID: proof.NativeAttemptID, SandboxID: proof.SandboxID,
		Intent: proof.Sources["main_ack"], Checkout: proof.Sources["checkout_removal"],
		Custody: proof.Sources["checkout_verification_release"], StorageAbsent: true,
	}
	proof.CheckoutOperation = CodeOnlyCheckout
	proof.NativeDeletionOutcome = OfflineHostStorageAbsent
	proof.Sources = map[string]MachineSettlementFile{"code_only_checkout": receipt.Checkout, "native_custody": receipt.Custody}
	return budget, lease, proof, receipt
}

func offlineCodeOnlyProof(t *testing.T, proof MachineReclamation, receipt OfflineCodeOnlySettlementReceipt) MachineReclamation {
	t.Helper()
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(capacityFixtureRoot(t), "offline-receipt.json")
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(raw)
	proof.Sources["code_only_task"] = MachineSettlementFile{Path: path, SHA256: hex.EncodeToString(digest[:])}
	return proof
}

func TestOfflineCodeOnlySettlementReadsBackTheSameOriginalLease(t *testing.T) {
	previous, lease, proof, receipt := offlineCodeOnlyFixture(t)
	proof = offlineCodeOnlyProof(t, proof, receipt)
	budget := NewBudget(9)
	if err := budget.BindMachineCapacity(previous.machine.dir, previous.machine.owner); err != nil {
		t.Fatal(err)
	}
	if err := budget.BindSharedQuota(previous.shared.dir, previous.shared.owner); err != nil {
		t.Fatal(err)
	}
	if err := budget.VerifyOfflineCodeOnlyWorkerLease(lease); err == nil || !strings.Contains(err.Error(), "original machine profile source unavailable") {
		t.Fatalf("reopened ledger accepted a lease without its original profile: %v", err)
	}
	budget.BindResourceSource(lease.ContextID, lease.Binding.Runtime, previous.resourceSources[lease.ContextID].read)
	if err := budget.VerifyOfflineCodeOnlyWorkerLease(lease); err != nil {
		t.Fatal(err)
	}
	if settled, err := ReadArchivedCheckoutMachineSettlement(budget.machine.dir, lease, proof); err != nil || settled {
		t.Fatalf("held worker reported settled: %v, %v", settled, err)
	}
	for range 2 {
		if err := budget.SettleMachineSession(lease, proof); err != nil {
			t.Fatal(err)
		}
		if settled, err := ReadArchivedCheckoutMachineSettlement(budget.machine.dir, lease, proof); err != nil || !settled {
			t.Fatalf("same original offline settlement not read: %v, %v", settled, err)
		}
	}
	if held := budget.Snapshot().MachineCapacity.Leases; held != 0 {
		t.Fatalf("expected lease to return, found %d held", held)
	}
	if err := os.Remove(receipt.Intent.Path); err != nil {
		t.Fatal(err)
	}
	if settled, err := ReadArchivedCheckoutMachineSettlement(budget.machine.dir, lease, proof); err == nil || settled {
		t.Fatalf("missing original offline intent supplied readback: %v, %v", settled, err)
	}
}

func TestOfflineCodeOnlyPreflightRefusesChangedSourceOrForeignSettlement(t *testing.T) {
	budget, lease, _, _ := offlineCodeOnlyFixture(t)
	changed := lease
	changed.Source += "-different"
	if err := budget.VerifyOfflineCodeOnlyWorkerLease(changed); err == nil {
		t.Fatal("changed original source passed offline preflight")
	}
	if err := budget.machine.access(false, func(state *machineState) (bool, error) {
		row := state.Leases[lease.ID]
		row.Settlement = &MachineReclamation{Binding: *row.Binding, CheckoutOperation: CodeOnlyCheckout,
			Sources: map[string]MachineSettlementFile{"code_only_task": {Path: row.Binding.ProjectDir, SHA256: strings.Repeat("a", 64)},
				"code_only_checkout": {Path: row.Binding.ProjectDir, SHA256: strings.Repeat("a", 64)},
				"native_custody":     {Path: row.Binding.ProjectDir, SHA256: strings.Repeat("a", 64)}},
			RuntimeState: "retired", NativeDeletionOutcome: "DELETION_OUTCOME_COMPLETED", NativeAttemptID: "test-native", SandboxID: "test-sandbox"}
		state.Leases[lease.ID] = row
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := budget.VerifyOfflineCodeOnlyWorkerLease(lease); err == nil {
		t.Fatal("a different original settlement passed offline preflight")
	}
}

func TestOfflineCodeOnlyResumeDoesNotSubstituteReplacementLease(t *testing.T) {
	budget, original, proof, receipt := offlineCodeOnlyFixture(t)
	if err := budget.VerifyOfflineCodeOnlyWorkerLease(original); err != nil {
		t.Fatal(err)
	}
	proof = offlineCodeOnlyProof(t, proof, receipt)
	if err := budget.machine.access(false, func(state *machineState) (bool, error) {
		worker := state.Leases[original.ID]
		delete(state.Leases, original.ID)
		state.Leases[strings.Repeat("d", 32)] = worker
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := budget.VerifyOfflineCodeOnlyWorkerLease(original); err == nil {
		t.Fatal("a replacement lease passed repeated original preflight")
	}
	if err := budget.SettleMachineSession(original, proof); err == nil {
		t.Fatal("replayed original ID settled the replacement worker")
	}
	if settled, err := ReadArchivedCheckoutMachineSettlement(budget.machine.dir, original, proof); err == nil || settled {
		t.Fatalf("missing original lease passed exact settlement readback: %v, %v", settled, err)
	}
	if held := budget.Snapshot().MachineCapacity.Leases; held != 1 {
		t.Fatalf("expected replacement lease to stay held, found %d held", held)
	}
}

func TestOfflineCodeOnlyResumeReadsExactResidentClosure(t *testing.T) {
	root := capacityFixtureRoot(t)
	claim := capacityFixtureClaim(root)
	budget := preparationFixture(t, filepath.Join(root, "machine"), claim)
	source := preparationFixtureSource(root)
	source.Purpose = "host-resident"
	original, err := budget.reservePreparation(source, claim)
	if err != nil {
		t.Fatal(err)
	}
	if err := budget.StartPreparationEffects(original); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"original":"offline exit"}`)
	exit := emptyRetirementFile(t, filepath.Join(root, "offline-exit.json"), raw)
	foreign := emptyRetirementFile(t, filepath.Join(root, "different-exit.json"), raw)
	readClosure := func(expected MachineSettlementFile) (bool, error) {
		return ReadOfflineCodeOnlyResidentClosure(budget.machine.dir, budget.machine.owner, original, expected)
	}
	if closed, err := readClosure(exit); err != nil || closed {
		t.Fatalf("an open original resident was reported closed: %t %v", closed, err)
	}
	if err := budget.CloseResidentPreparation(original, func(PreparationSource) (map[string]MachineSettlementFile, error) {
		return map[string]MachineSettlementFile{"resident_exit": exit}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if closed, err := readClosure(exit); err != nil || !closed {
		t.Fatalf("exact original exit after a lost acknowledgment: %t %v", closed, err)
	}
	if closed, err := readClosure(foreign); err == nil || closed {
		t.Fatalf("replaced original exit with an identical foreign file: %t %v", closed, err)
	}
	if err := os.Remove(exit.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := readClosure(exit); err == nil {
		t.Fatal("resident closure accepted a missing original exit record")
	}
}

func TestOfflineCodeOnlySettlementKeepsLeaseForUnprovedStorageOrForeignEvidence(t *testing.T) {
	for _, control := range []struct {
		name   string
		change func(*MachineReclamation, *OfflineCodeOnlySettlementReceipt)
	}{
		{"ordinary checkout", func(p *MachineReclamation, r *OfflineCodeOnlySettlementReceipt) { p.CheckoutOperation = "archive" }},
		{"storage present", func(p *MachineReclamation, r *OfflineCodeOnlySettlementReceipt) { r.StorageAbsent = false }},
		{"foreign nonce", func(p *MachineReclamation, r *OfflineCodeOnlySettlementReceipt) { r.LeaseID = "different" }},
		{"foreign generation", func(p *MachineReclamation, r *OfflineCodeOnlySettlementReceipt) {
			r.Generation = strings.Repeat("c", 32)
		}},
		{"foreign sandbox", func(p *MachineReclamation, r *OfflineCodeOnlySettlementReceipt) { r.SandboxID = "different" }},
		{"foreign custody", func(p *MachineReclamation, r *OfflineCodeOnlySettlementReceipt) { r.Custody = r.Checkout }},
		{"changed intent", func(p *MachineReclamation, r *OfflineCodeOnlySettlementReceipt) {
			r.Intent.SHA256 = strings.Repeat("a", 64)
		}},
	} {
		t.Run(control.name, func(t *testing.T) {
			budget, lease, proof, receipt := offlineCodeOnlyFixture(t)
			control.change(&proof, &receipt)
			proof = offlineCodeOnlyProof(t, proof, receipt)
			if err := budget.SettleMachineSession(lease, proof); err == nil {
				t.Fatal("unproved storage outcome settled the original worker")
			}
			if held := budget.Snapshot().MachineCapacity.Leases; held != 1 {
				t.Fatalf("original lease did not stay held: %d", held)
			}
		})
	}
}
