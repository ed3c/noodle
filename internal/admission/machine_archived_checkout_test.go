package admission

import (
	"maps"
	"strings"
	"testing"
)

func TestArchivedCheckoutSettlementReadbackRejectsDifferentEvidence(t *testing.T) {
	budget, _, lease, proof := settlementFixture(t)
	dir := budget.machine.dir
	if settled, err := ReadArchivedCheckoutMachineSettlement(dir, lease, proof); err != nil || settled {
		t.Fatalf("held original lease reported settled: %v, %v", settled, err)
	}
	if err := budget.SettleMachineSession(lease, proof); err != nil {
		t.Fatal(err)
	}
	if settled, err := ReadArchivedCheckoutMachineSettlement(dir, lease, proof); err != nil || !settled {
		t.Fatalf("original settlement could not be read back: %v, %v", settled, err)
	}
	different := proof
	different.Sources = maps.Clone(proof.Sources)
	different.Sources["main_ack"] = proof.Sources["checkout_removal"]
	// The ordinary update succeeds for a settled nonce. Readback must still
	// detect that this evidence was never committed to that nonce.
	if err := budget.SettleMachineSession(lease, different); err != nil {
		t.Fatal(err)
	}
	if settled, err := ReadArchivedCheckoutMachineSettlement(dir, lease, different); err == nil || settled ||
		!strings.Contains(err.Error(), "different settlement") {
		t.Fatalf("changed evidence inherited a prior settlement: %v, %v", settled, err)
	}
	lease.ID = "unrecorded-retry"
	if settled, err := ReadArchivedCheckoutMachineSettlement(dir, lease, proof); err == nil || settled {
		t.Fatalf("unrecorded retry inherited another lease: %v, %v", settled, err)
	}
}
