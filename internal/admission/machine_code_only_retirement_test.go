package admission

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCodeOnlyWorkerReturnRefusesAnAllocationWithoutOriginalPreparation(t *testing.T) {
	budget, _, lease, proof := settlementFixture(t)
	sources := map[string]MachineSettlementFile{
		"unstarted_dispatch": proof.Sources["checkout_packet"],
		"canonical_snapshot": proof.Sources["checkout_removal"],
		"resident_exit":      proof.Sources["main_ack"],
	}
	if err := budget.ReturnUncreatedWorker(lease, sources, func() error {
		t.Fatal("unprepared allocation reached the effect boundary")
		return nil
	}); err == nil {
		t.Fatal("code-only retirement accepted an unprepared allocation")
	}
	if got := budget.Snapshot().MachineCapacity.Leases; got != 1 {
		t.Fatalf("refusal released the original allocation: %d held", got)
	}
	if _, err := os.Stat(filepath.Join(budget.machine.dir, "code-only-"+lease.ID+".json")); !os.IsNotExist(err) {
		t.Fatalf("refusal wrote an audit receipt: %v", err)
	}
}

func TestCodeOnlyAbsentAllocationRequiresAnOriginalAudit(t *testing.T) {
	budget, _, lease, proof := settlementFixture(t)
	if err := budget.SettleMachineSession(lease, proof); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadReturnedUncreatedWorker(budget.machine.dir, lease.Owner, lease.ContextID, lease.Binding.ProjectDir); err == nil {
		t.Fatal("ordinary settlement substituted for a missing code-only audit")
	}
}
