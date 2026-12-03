package admission

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/poteto/noodle/internal/filex"
)

func offlineRetentionFixture(t *testing.T) (*Budget, *Budget, ResourceClaim, PreparationRef, OfflineRetainedHost) {
	t.Helper()
	root := capacityFixtureRoot(t)
	host := filepath.Join(root, "old-host")
	generation := strings.Repeat("a", 32)
	dir := filepath.Join(host, "g", generation)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	claim := capacityFixtureClaim(root)
	machine := filepath.Join(root, "machine")
	resident := preparationFixture(t, machine, claim)
	resident.machine.owner = host + "/resident"
	source := PreparationSource{Purpose: "host-resident", Bindings: map[string]string{"host_root": host}}
	ref, err := resident.reservePreparation(source, claim)
	if err != nil {
		t.Fatal(err)
	}
	if err := resident.StartPreparationEffects(ref); err != nil {
		t.Fatal(err)
	}
	worker := preparationFixture(t, machine, claim)
	worker.machine.owner = filepath.Join(host, "generation", generation)
	task := preparationFixtureSource(root)
	task.Bindings["host_root"] = host
	attempt, err := worker.reservePreparation(task, claim)
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.StartPreparationEffects(attempt); err != nil {
		t.Fatal(err)
	}
	if err := worker.BindPreparation(attempt, "context", "order", "openshell"); err != nil {
		t.Fatal(err)
	}
	inventory, recorded, err := resident.ReadOfflineRetention(host)
	if err != nil || recorded != nil || len(inventory.Leases) != 2 || inventory.DiskPeakBytes != 40 {
		t.Fatalf("original inventory mismatch: %+v %+v %v", inventory, recorded, err)
	}
	evidence := []byte("original offline no-writer proof")
	file := fmt.Sprintf("offline-retained-capacity-%x.json", sha256.Sum256(evidence))
	proof := OfflineRetainedHost{Root: host, Generation: generation, Resident: ref, Inventory: inventory,
		Evidence: emptyRetirementFile(t, filepath.Join(dir, file), evidence)}
	return resident, worker, claim, attempt, proof
}

func reserveWithOfflineFixture(m *machineCapacity, id string, claim ResourceClaim, free uint64) error {
	m.probe = func(string) (diskCapacity, error) {
		return diskCapacity{Volume: "fixture-volume", Available: free}, nil
	}
	now := time.Now()
	return m.acquire(id, "fresh-context", "fresh-order", "openshell", claim, Sample{At: now, Pressure: Normal}, 0, true, 2, now)
}

func TestOfflineRetentionPreservesRowsAndStillAppliesPhysicalAndActiveGuards(t *testing.T) {
	resident, worker, claim, preparation, proof := offlineRetentionFixture(t)
	fresh, _ := capacityFixtureBudget(t, resident.machine.dir, filepath.Join(capacityFixtureRoot(t), "new-quota"), "fresh-owner", claim)
	if err := reserveWithOfflineFixture(fresh.machine, "new-worker", claim, 35); err == nil || !strings.Contains(err.Error(), "disk_reservation_capacity_insufficient") {
		t.Fatalf("original choices were not charged before fencing: %v", err)
	}
	if err := resident.FenceOfflineRetention(proof, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	inventory, recorded, err := resident.ReadOfflineRetention(proof.Root)
	if err != nil || recorded == nil || !reflect.DeepEqual(proof, *recorded) || !reflect.DeepEqual(inventory, proof.Inventory) {
		t.Fatalf("retention failed to preserve original accounting: %+v %+v %v", inventory, recorded, err)
	}
	if got := worker.Snapshot().MachineCapacity; got.Leases != 2 || got.DiskBytes != 40 || got.OfflineRetainedDiskBytes != 40 {
		t.Fatalf("historical rows or readback count changed: %+v", got)
	}
	if err := resident.VerifyOfflineGrowthAllowed(proof.Root); err == nil {
		t.Fatal("the original Host can start")
	}
	if err := worker.machine.start(preparation.ID); err == nil {
		t.Fatal("retained worker can start resource effects")
	}
	now := time.Now()
	if err := worker.machine.promotePreparation(preparation, "context", "order", "openshell", claim, Sample{At: now, Pressure: Normal}, 0, true, 2, now, false); err == nil || !strings.Contains(err.Error(), "fenced") {
		t.Fatalf("retained worker can promote: %v", err)
	}
	if err := reserveWithOfflineFixture(worker.machine, "new-attempt", claim, 10000); err == nil || !strings.Contains(err.Error(), "fenced") {
		t.Fatalf("retained Host can bypass original preparation with another reservation: %v", err)
	}
	if err := reserveWithOfflineFixture(fresh.machine, "new-worker", claim, 9); err == nil || !strings.Contains(err.Error(), "disk_safety_margin") {
		t.Fatalf("a historical fence bypassed the physical disk floor: %v", err)
	}
	if err := reserveWithOfflineFixture(fresh.machine, "new-worker", claim, 35); err != nil {
		t.Fatalf("fresh reservation was charged the historical peak: %v", err)
	}
	if err := reserveWithOfflineFixture(fresh.machine, "second-new-worker", claim, 35); err == nil || !strings.Contains(err.Error(), "disk_reservation_capacity_insufficient") {
		t.Fatalf("the first active reservation was not still charged: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(resident.machine.dir, "capacity.json"))
	if err != nil {
		t.Fatal(err)
	}
	legacy := struct {
		Schema           int
		Identity, Policy string
		Capacity         *CapacityPolicy
		Leases           map[string]machineLease
	}{}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&legacy); err == nil || !strings.Contains(err.Error(), "offline_retained_hosts") {
		t.Fatalf("legacy readers accepted changed write authority: %v", err)
	}
	if err := os.Remove(proof.Evidence.Path); err != nil {
		t.Fatal(err)
	}
	if err := reserveWithOfflineFixture(fresh.machine, "after-missing-witness", claim, 65); err == nil || !strings.Contains(err.Error(), "disk_reservation_capacity_insufficient") {
		t.Fatalf("missing proof did not preserve the original disk charge: %v", err)
	}
	if err := resident.VerifyOfflineGrowthAllowed(proof.Root); err == nil {
		t.Fatal("loss of proof reopened the old Host")
	}
	if err := reserveWithOfflineFixture(fresh.machine, "with-physical-headroom", claim, 95); err != nil {
		t.Fatalf("missing historical proof blocked an unrelated reservation with enough disk for all original peaks: %v", err)
	}
}

func TestOfflineRetentionRefusesRacesAndMissingWriterEvidence(t *testing.T) {
	t.Run("machine inventory changed after preview", func(t *testing.T) {
		resident, worker, claim, _, proof := offlineRetentionFixture(t)
		late := preparationFixtureSource(proof.Root)
		late.Bindings["host_root"] = proof.Root
		if _, err := worker.reservePreparation(late, claim); err != nil {
			t.Fatal(err)
		}
		if err := resident.FenceOfflineRetention(proof, func() error { t.Fatal("raced allocation passed"); return nil }); err == nil {
			t.Fatal("machine inventory drift ignored")
		}
		if _, recorded, err := resident.ReadOfflineRetention(proof.Root); err != nil || recorded != nil {
			t.Fatalf("refused attempt wrote a machine fence: %+v %v", recorded, err)
		}
	})
	t.Run("reacquired native writer refuses fence", func(t *testing.T) {
		resident, _, _, _, proof := offlineRetentionFixture(t)
		refusal := errors.New("original native writer still owns the scope")
		if err := resident.FenceOfflineRetention(proof, func() error { return refusal }); !errors.Is(err, refusal) {
			t.Fatal(err)
		}
		if err := resident.VerifyOfflineGrowthAllowed(proof.Root); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("lost immutable proof stops quota effects", func(t *testing.T) {
		resident, _, _, _, proof := offlineRetentionFixture(t)
		if err := os.Remove(proof.Evidence.Path); err != nil {
			t.Fatal(err)
		}
		if err := resident.FenceOfflineRetention(proof, func() error { return nil }); err == nil {
			t.Fatal("missing proof was allowed to fence accounting")
		}
	})
	t.Run("lost acknowledgement reads exact original retained fence", func(t *testing.T) {
		resident, _, _, _, proof := offlineRetentionFixture(t)
		lost := errors.New("fixture lost original commit acknowledgement")
		resident.machine.write = func(path string, data []byte) error {
			if err := filex.WriteFileAtomicDurable(path, data); err != nil {
				return err
			}
			return lost
		}
		var unknown *machineWriteUncertain
		if err := resident.FenceOfflineRetention(proof, func() error { return nil }); !errors.As(err, &unknown) {
			t.Fatalf("lost original write acknowledgement was not retained: %v", err)
		}
		inventory, recorded, err := resident.ReadOfflineRetention(proof.Root)
		if err != nil || recorded == nil || !reflect.DeepEqual(proof, *recorded) || !reflect.DeepEqual(inventory, proof.Inventory) {
			t.Fatalf("lost ACK did not read the original unchanged leases: %+v %+v %v", inventory, recorded, err)
		}
		if err := resident.FenceOfflineRetention(proof, func() error { t.Fatal("completed original fence replayed"); return nil }); err != nil {
			t.Fatal(err)
		}
	})
}
