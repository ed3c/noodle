package admission

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

// EmptyResidentRetirementFence belongs to the existing resident row. Legacy
// strict readers refuse the new field before writing; they cannot erase it.
type EmptyResidentRetirementFence struct {
	HostRoot   string                `json:"host_root"`
	Generation string                `json:"generation"`
	Intent     MachineSettlementFile `json:"intent"`
	Inventory  MachineSettlementFile `json:"inventory"`
}

func validateEmptyResidentRetirement(lease machineLease) error {
	fence := lease.EmptyRetirement
	if fence == nil {
		return nil
	}
	if lease.Preparation == nil || lease.Preparation.Source.Purpose != "host-resident" || !lease.EffectsPossible || lease.ContextID != "" || lease.PreparationPromoted || fence.HostRoot != lease.Preparation.Source.Bindings["host_root"] || !filepath.IsAbs(fence.HostRoot) || filepath.Clean(fence.HostRoot) != fence.HostRoot {
		return errors.New("empty resident retirement subject differs")
	}
	if !managedSwitchHex(fence.Generation, 16) || fence.Intent.Path != filepath.Join(fence.HostRoot, "empty-retirement-intent.json") ||
		fence.Inventory.Path != filepath.Join(fence.HostRoot, "empty-retirement-machine-before.json") ||
		!managedSwitchHex(fence.Intent.SHA256, sha256.Size) || !managedSwitchHex(fence.Inventory.SHA256, sha256.Size) {
		return errors.New("empty resident retirement source differs")
	}
	// Unrelated admissions can rely on the persisted closure. Its original
	// fence stays in the ledger even after the owner archives local evidence.
	if lease.PreparationClosed != nil {
		return nil
	}
	return verifyEmptyResidentRetirementFiles(*fence)
}

func verifyEmptyResidentRetirementFiles(fence EmptyResidentRetirementFence) error {
	return verifyMachineSettlementFiles(map[string]MachineSettlementFile{"intent": fence.Intent, "inventory": fence.Inventory})
}

func refuseRetiredPreparationHost(state *machineState, source PreparationSource) error {
	if err := offlineGrowthAllowed(state, source.Bindings["host_root"], ""); err != nil {
		return err
	}
	if err := refuseManagedSwitchSource(state, source); err != nil {
		return err
	}
	root := source.Bindings["host_root"]
	if root == "" {
		return nil
	}
	for _, row := range state.Leases {
		if row.EmptyRetirement != nil && row.EmptyRetirement.HostRoot == root {
			return errors.New("original Host preparation is fenced for empty retirement")
		}
	}
	return nil
}

func settledResidentRows(state *machineState, root, residentID string, contexts map[string]string) ([]MachineReclamation, error) {
	var settled []MachineReclamation
	covered := make(map[string]bool, len(contexts))
	for id, row := range state.Leases {
		if id == residentID {
			continue
		}
		if row.Preparation != nil && row.Preparation.Source.Bindings["host_root"] == root || strings.HasPrefix(row.Owner, root+"/") {
			project, selected := contexts[row.ContextID]
			if !selected || row.Settlement == nil || row.Binding == nil || row.Binding.ProjectDir != project {
				return nil, errors.New("original Host has an unaccounted or unsettled machine lifetime")
			}
			if err := validateMachineLeaseSettlement(row); err != nil {
				return nil, err
			}
			if row.Settlement.CheckoutOperation == retainedFailedReviewCheckout ||
				row.Settlement.CheckoutOperation == RetainedRejectedReviewCheckout {
				return nil, errors.New("original retained failed-review checkout has no completed retirement proof")
			}
			covered[row.ContextID] = true
			settled = append(settled, *row.Settlement)
		}
	}
	if len(covered) != len(contexts) {
		return nil, errors.New("original Host context is missing its machine settlement")
	}
	return settled, nil
}

func (b *Budget) SettledHostReclamations(ref PreparationRef, root string, contexts map[string]string) (settled []MachineReclamation, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.machine == nil {
		return nil, errors.New("original resident machine inventory unavailable")
	}
	err = b.machine.access(false, func(state *machineState) (bool, error) {
		row := state.Leases[ref.ID]
		if row.Owner != b.machine.owner || row.Preparation == nil || row.Preparation.SHA256 != ref.SHA256 ||
			row.Preparation.Source.Purpose != "host-resident" || row.Preparation.Source.Bindings["host_root"] != root {
			return false, errors.New("original resident machine identity differs")
		}
		settled, err = settledResidentRows(state, root, ref.ID, contexts)
		return false, err
	})
	return settled, err
}

// FenceEmptyResidentPreparation serializes the empty check and fence with all
// preparation producers. The native Goal/pool owner supplies the readback; an
// arbitrary FileRef or a caller assertion does not establish that authority.
func (b *Budget) FenceEmptyResidentPreparation(ref PreparationRef, fence EmptyResidentRetirementFence, readback func(PreparationSource) error) error {
	return b.FenceSettledResidentPreparation(ref, fence, nil, readback)
}

func (b *Budget) FenceSettledResidentPreparation(ref PreparationRef, fence EmptyResidentRetirementFence, contexts map[string]string, readback func(PreparationSource) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.machine == nil || readback == nil {
		return errors.New("original empty resident owner unavailable")
	}
	return b.machine.access(false, func(state *machineState) (bool, error) {
		row, exists := state.Leases[ref.ID]
		if !exists || row.Owner != b.machine.owner || row.Preparation == nil || row.Preparation.SHA256 != ref.SHA256 || row.Preparation.Source.Purpose != "host-resident" || row.Preparation.Source.Bindings["host_root"] != fence.HostRoot || !row.EffectsPossible || row.ContextID != "" {
			return false, errors.New("original empty resident lifetime differs")
		}
		if _, err := settledResidentRows(state, fence.HostRoot, ref.ID, contexts); err != nil {
			return false, err
		}
		if row.EmptyRetirement != nil {
			if !reflect.DeepEqual(*row.EmptyRetirement, fence) {
				return false, errors.New("original empty resident retirement fence changed")
			}
			return false, verifyEmptyResidentRetirementFiles(fence)
		}
		if row.PreparationClosed != nil {
			return false, errors.New("original resident was closed outside empty retirement")
		}
		row.EmptyRetirement = &fence
		if err := validateEmptyResidentRetirement(row); err != nil {
			return false, err
		}
		// Settled retirement checks every matching lifetime above, under this
		// same lock. Unrelated Goals can settle without invalidating its fence.
		if contexts == nil {
			before, err := os.ReadFile(fence.Inventory.Path)
			if err != nil {
				return false, err
			}
			current, err := os.ReadFile(filepath.Join(b.machine.dir, "capacity.json"))
			if err != nil || !bytes.Equal(before, current) {
				return false, errors.New("original empty retirement machine inventory changed")
			}
		}
		if err := readback(row.Preparation.Source); err != nil {
			return false, err
		}
		state.Leases[ref.ID] = row
		return true, nil
	})
}

// ReadEmptyResidentRetirement returns the original closure after a lost ACK.
func (b *Budget) ReadEmptyResidentRetirement(ref PreparationRef, fence EmptyResidentRetirementFence) (bool, error) {
	return b.ReadSettledResidentRetirement(ref, fence, nil)
}

func (b *Budget) ReadSettledResidentRetirement(ref PreparationRef, fence EmptyResidentRetirementFence, contexts map[string]string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.machine == nil {
		return false, errors.New("original empty resident owner unavailable")
	}
	closed := false
	err := b.machine.access(false, func(state *machineState) (bool, error) {
		row, exists := state.Leases[ref.ID]
		if !exists || row.Owner != b.machine.owner || row.Preparation == nil || row.Preparation.SHA256 != ref.SHA256 || row.EmptyRetirement == nil || !reflect.DeepEqual(*row.EmptyRetirement, fence) {
			return false, errors.New("original empty resident fence is missing or changed")
		}
		if err := verifyEmptyResidentRetirementFiles(fence); err != nil {
			return false, err
		}
		closed = row.PreparationClosed != nil
		_, err := settledResidentRows(state, fence.HostRoot, ref.ID, contexts)
		return false, err
	})
	return closed, err
}
