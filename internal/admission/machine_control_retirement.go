package admission

import (
	"errors"
	"os"
	"path/filepath"
)

// TaskPreparationRetirementPath names the original control's durable fence.
func TaskPreparationRetirementPath(controlRoot string) string {
	return filepath.Join(filepath.Dir(controlRoot), "control-retirement.json")
}

func refuseRetiringTaskPreparation(source PreparationSource) error {
	control := source.Bindings["control_root"]
	if source.Purpose != "task-preparation" || !filepath.IsAbs(control) {
		return nil
	}
	if _, err := os.Lstat(TaskPreparationRetirementPath(control)); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return errors.New("original task control preparation retirement is fenced")
	}
	return nil
}

// RetireTaskPreparation holds the machine lock through checkout readback. An
// attach cannot bind the row between the unentered check and removing the
// checkout. The caller supplies the original Goal and Git owner readback.
func (b *Budget) RetireTaskPreparation(ref PreparationRef, expected map[string]string, apply bool, readback func(held bool) error) (held bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.machine == nil || readback == nil || expected["host_root"] == "" || expected["control_root"] == "" {
		return false, errors.New("original task control retirement owner unavailable")
	}
	err = b.machine.access(false, func(state *machineState) (bool, error) {
		for id, candidate := range state.Leases {
			if id != ref.ID && (candidate.Owner == b.machine.owner ||
				candidate.Preparation != nil && candidate.Preparation.Source.Bindings["control_root"] == expected["control_root"] ||
				candidate.Binding != nil && candidate.Binding.ProjectDir == expected["control_root"]) {
				return false, errors.New("original task control has another machine lifetime")
			}
		}
		lease, exists := state.Leases[ref.ID]
		if exists {
			if lease.Owner != b.machine.owner || lease.Preparation == nil || lease.Preparation.SHA256 != ref.SHA256 ||
				lease.Preparation.Source.Purpose != "task-preparation" || lease.ContextID != "" || lease.OrderID != "" ||
				lease.Runtime != "" || lease.Binding != nil || lease.Settlement != nil ||
				lease.PreparationClosed != nil || lease.PreparationPromoted || !lease.EffectsPossible {
				return false, errors.New("original task control has an entered or unresolved machine lifetime")
			}
			for key, value := range expected {
				if value == "" || lease.Preparation.Source.Bindings[key] != value {
					return false, errors.New("original task control machine source differs")
				}
			}
		}
		held = exists
		if err := readback(held); err != nil {
			return false, err
		}
		if apply && held {
			delete(state.Leases, ref.ID)
			return true, nil
		}
		return false, nil
	})
	return held, err
}
