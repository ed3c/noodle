package admission

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/poteto/noodle/internal/filex"
)

type codeOnlyWorkerAudit struct {
	Schema  int                              `json:"schema"`
	ID      string                           `json:"lease_id"`
	Lease   machineLease                     `json:"original_allocation"`
	Sources map[string]MachineSettlementFile `json:"sources"`
}

// ReadReturnedUncreatedWorker proves that an absent first-attempt allocation
// was removed by code-only retirement rather than missing from inventory.
func ReadReturnedUncreatedWorker(dir, owner, contextID, project string) (codeOnlyWorkerAudit, error) {
	var audit codeOnlyWorkerAudit
	if !managedSwitchHex(contextID, 16) {
		return audit, errors.New("original code-only worker context differs")
	}
	path := filepath.Join(dir, "code-only-"+contextID+".json")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return audit, errors.Join(errors.New("original code-only allocation audit missing"), err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return audit, err
	}
	if err := json.Unmarshal(raw, &audit); err != nil {
		return audit, err
	}
	lease := audit.Lease
	if audit.Schema != 1 || audit.ID != contextID || lease.Owner != owner || lease.ContextID != contextID ||
		lease.Binding == nil || lease.Binding.ContextID != contextID || lease.Binding.ProjectDir != project ||
		lease.Preparation == nil || !lease.PreparationPromoted || lease.Settlement != nil || !lease.EffectsPossible {
		return audit, errors.New("original code-only allocation audit differs")
	}
	if err := errors.Join(validateMachinePreparation(lease), validateMachineLeaseSettlement(lease),
		verifyMachineSettlementFiles(audit.Sources)); err != nil {
		return audit, err
	}
	state, err := readArchivedMachineJournal(dir)
	if err != nil {
		return audit, err
	}
	if _, held := state.Leases[contextID]; held {
		return audit, errors.New("original code-only allocation has not returned")
	}
	return audit, nil
}

func (a codeOnlyWorkerAudit) Binding() MachineSessionBinding {
	return *a.Lease.Binding
}

func (a codeOnlyWorkerAudit) Preparation() PreparationObservation {
	return PreparationObservation{
		Reference: PreparationRef{ID: a.ID, SHA256: a.Lease.Preparation.SHA256},
		Source:    a.Lease.Preparation.Source, Owner: a.Lease.Owner,
		ContextID: a.Lease.ContextID, OrderID: a.Lease.OrderID, Runtime: a.Lease.Runtime,
		Closed: true, Promoted: true, SessionBound: true,
	}
}

// ReturnUncreatedWorker keeps a durable copy of the exact abandoned allocation
// before removing it from the capacity ledger. The ledger format stays readable
// by older installations. The native owner supplies a fresh, offline readback.
func (b *Budget) ReturnUncreatedWorker(original MachineSessionLease, sources map[string]MachineSettlementFile, readback func() error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.machine == nil || b.shared == nil || readback == nil || original.Binding == nil ||
		original.Owner != b.machine.owner || !managedSwitchHex(original.ID, 16) || original.ID != original.ContextID ||
		original.ContextID != original.Binding.ContextID || original.Binding.Runtime != "openshell" {
		return errors.New("original code-only worker authority differs")
	}
	if len(sources) != 3 || sources["resident_exit"].Path == "" ||
		sources["canonical_snapshot"].Path == "" || sources["unstarted_dispatch"].Path == "" {
		return errors.New("original code-only worker sources are incomplete")
	}
	for _, permit := range b.machineAllocations {
		if permit.machineID == original.ID && permit.refs > 0 {
			return errors.New("original code-only worker permit remains active")
		}
	}
	if err := b.shared.access(0, false, func(state *quotaState) error {
		for _, row := range state.Leases {
			if row.Context == original.ContextID {
				return errors.New("original code-only worker still holds its shared quota")
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return b.machine.access(false, func(state *machineState) (bool, error) {
		lease, ok := state.Leases[original.ID]
		if !ok || lease.Owner != original.Owner || lease.Source != original.Source || lease.Binding == nil ||
			*lease.Binding != *original.Binding || !lease.EffectsPossible || lease.Settlement != nil ||
			lease.Preparation == nil || !lease.PreparationPromoted ||
			lease.Preparation.Source.Bindings["control_root"] != original.Binding.ProjectDir {
			return false, errors.New("original code-only machine allocation changed")
		}
		if err := errors.Join(validateMachinePreparation(lease), validateMachineLeaseSettlement(lease),
			verifyMachineSettlementFiles(sources)); err != nil {
			return false, err
		}
		if err := readback(); err != nil {
			return false, err
		}
		audit, err := json.Marshal(codeOnlyWorkerAudit{1, original.ID, lease, sources})
		if err != nil {
			return false, err
		}
		path := filepath.Join(b.machine.dir, "code-only-"+original.ID+".json")
		prior, err := os.ReadFile(path)
		switch {
		case os.IsNotExist(err):
			if err := filex.WriteFileAtomicDurable(path, audit); err != nil {
				return false, err
			}
		case err != nil || !bytes.Equal(audit, prior):
			return false, errors.Join(errors.New("original code-only allocation audit changed"), err)
		}
		delete(state.Leases, original.ID)
		return true, nil
	})
}
