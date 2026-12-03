package admission

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"strings"
)

// OfflineRetentionInventory is the exact unchanged held lifetime set. Its
// disk peak is historical; no bytes, preparations, or leases are returned.
type OfflineRetentionInventory struct {
	Leases        map[string]string
	DiskPeakBytes uint64
}

// OfflineRetainedHost binds the native no-writer proof to the same machine
// ledger as the allocations. Legacy strict readers refuse the new journal
// field before accepting a launch or rewriting capacity.
type OfflineRetainedHost struct {
	Root, Generation string
	Resident         PreparationRef
	Inventory        OfflineRetentionInventory
	Evidence         MachineSettlementFile
}

func offlineLeaseClosed(row machineLease) bool {
	return row.Settlement != nil || row.PreparationClosed != nil
}

func offlineLeaseRoot(row machineLease) string {
	if row.Preparation == nil {
		return ""
	}
	return row.Preparation.Source.Bindings["host_root"]
}

func offlineLeaseMatchesRoot(row machineLease, root string) bool {
	return offlineLeaseRoot(row) == root || strings.HasPrefix(row.Owner, root+string(filepath.Separator))
}

func offlineLeaseDigest(row machineLease) (string, error) {
	row.Settlement, row.PreparationClosed = nil, nil
	raw, err := json.Marshal(row)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func offlineRetentionInventory(state *machineState, root string) (OfflineRetentionInventory, error) {
	inventory := OfflineRetentionInventory{Leases: map[string]string{}}
	for id, row := range state.Leases {
		if offlineLeaseClosed(row) || !offlineLeaseMatchesRoot(row, root) {
			continue
		}
		if offlineLeaseRoot(row) != root || !strings.HasPrefix(row.Owner, root+string(filepath.Separator)) {
			return inventory, errors.New("original retained Host has a foreign allocation")
		}
		digest, err := offlineLeaseDigest(row)
		if err != nil {
			return inventory, err
		}
		inventory.Leases[id] = digest
		var peak uint64
		for _, size := range row.Disks {
			peak = max(peak, size)
		}
		if peak > math.MaxUint64-inventory.DiskPeakBytes {
			return inventory, errors.New("original retained Host disk peak overflows")
		}
		inventory.DiskPeakBytes += peak
	}
	return inventory, nil
}

func validateOfflineRetainedHost(state *machineState, root string, proof OfflineRetainedHost) error {
	if proof.Root != root || !filepath.IsAbs(root) || filepath.Clean(root) != root ||
		!managedSwitchHex(proof.Generation, 16) || !managedSwitchHex(proof.Resident.SHA256, sha256.Size) ||
		!managedSwitchHex(proof.Evidence.SHA256, sha256.Size) ||
		proof.Evidence.Path != filepath.Join(root, "g", proof.Generation, "offline-retained-capacity-"+proof.Evidence.SHA256+".json") ||
		proof.Inventory.Leases[proof.Resident.ID] == "" || proof.Inventory.DiskPeakBytes == 0 {
		return errors.New("original offline retained Host proof differs")
	}
	resident, ok := state.Leases[proof.Resident.ID]
	if !ok || resident.Owner != root+"/resident" || offlineLeaseRoot(resident) != root ||
		resident.Preparation.Source.Purpose != "host-resident" || resident.Preparation.SHA256 != proof.Resident.SHA256 ||
		!resident.EffectsPossible {
		return errors.New("original offline retained resident preparation differs")
	}
	current, err := offlineRetentionInventory(state, root)
	if err != nil {
		return err
	}
	for id, digest := range current.Leases {
		if proof.Inventory.Leases[id] != digest {
			return errors.New("original offline retained Host allocation differs")
		}
	}
	return nil
}

func validateOfflineRetainedHosts(state *machineState) error {
	state.offlineRetentionVerified = make(map[string]bool, len(state.OfflineRetainedHosts))
	for root, proof := range state.OfflineRetainedHosts {
		if err := validateOfflineRetainedHost(state, root, proof); err != nil {
			return err
		}
		state.offlineRetentionVerified[root] = verifyMachineSettlementFiles(map[string]MachineSettlementFile{
			"retained_no_writer_plan": proof.Evidence,
		}) == nil
	}
	return nil
}

func offlineGrowthAllowed(state *machineState, root, owner string) error {
	for retained := range state.OfflineRetainedHosts {
		if retained == root || strings.HasPrefix(owner, retained+string(filepath.Separator)) {
			return errors.New("original offline retained Host is fenced from growth")
		}
	}
	return nil
}

func offlineLeaseGrowthAllowed(state *machineState, row machineLease) error {
	return offlineGrowthAllowed(state, offlineLeaseRoot(row), row.Owner)
}

func offlineRetainedLease(state *machineState, id string, row machineLease) bool {
	root := offlineLeaseRoot(row)
	return state.offlineRetentionVerified[root] && state.OfflineRetainedHosts[root].Inventory.Leases[id] != ""
}

// ReadOfflineRetention reports only recorded allocation state; it does not
// establish process, endpoint, or filesystem exclusion.
func (b *Budget) ReadOfflineRetention(root string) (inventory OfflineRetentionInventory, proof *OfflineRetainedHost, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.machine == nil || b.machine.owner != root+"/resident" {
		return inventory, nil, errors.New("original offline retained Host machine owner differs")
	}
	err = b.machine.access(false, func(state *machineState) (bool, error) {
		if existing, ok := state.OfflineRetainedHosts[root]; ok {
			if !state.offlineRetentionVerified[root] {
				return false, errors.New("original offline retained Host proof unavailable")
			}
			proof = &existing
		}
		inventory, err = offlineRetentionInventory(state, root)
		return false, err
	})
	return inventory, proof, err
}

// FenceOfflineRetention is called while the original launch, Host, and
// Gateway custody exclusions remain held. The machine lock compares the
// complete original held set and durably fences future growth before new
// reservations can omit those historical peaks.
func (b *Budget) FenceOfflineRetention(proof OfflineRetainedHost, verifyUnderHostLocks func() error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.machine == nil || b.machine.owner != proof.Root+"/resident" || verifyUnderHostLocks == nil {
		return errors.New("original offline retained Host machine owner differs")
	}
	return b.machine.access(false, func(state *machineState) (bool, error) {
		if existing, ok := state.OfflineRetainedHosts[proof.Root]; ok {
			if !reflect.DeepEqual(existing, proof) || !state.offlineRetentionVerified[proof.Root] {
				return false, errors.New("original offline retained Host machine fence differs")
			}
			return false, nil
		}
		current, err := offlineRetentionInventory(state, proof.Root)
		if err != nil || !reflect.DeepEqual(proof.Inventory, current) {
			return false, errors.Join(errors.New("original offline retained Host machine inventory changed"), err)
		}
		if err := validateOfflineRetainedHost(state, proof.Root, proof); err != nil {
			return false, err
		}
		if err := verifyMachineSettlementFiles(map[string]MachineSettlementFile{
			"retained_no_writer_plan": proof.Evidence,
		}); err != nil {
			return false, err
		}
		if err := verifyUnderHostLocks(); err != nil {
			return false, err
		}
		if state.OfflineRetainedHosts == nil {
			state.OfflineRetainedHosts = map[string]OfflineRetainedHost{}
		}
		state.OfflineRetainedHosts[proof.Root] = proof
		return true, nil
	})
}

// VerifyOfflineGrowthAllowed guards the serving binary before it can consume
// the original resident preparation or touch the original runtime.
func (b *Budget) VerifyOfflineGrowthAllowed(root string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.machine == nil || b.machine.owner != root+"/resident" {
		return errors.New("original offline retained Host machine owner differs")
	}
	return b.machine.access(false, func(state *machineState) (bool, error) {
		return false, offlineGrowthAllowed(state, root, b.machine.owner)
	})
}
