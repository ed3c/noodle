package admission

import (
	"errors"
	"reflect"
)

// ReadArchivedCheckoutMachineSettlement reads back the original settlement
// exactly. A successful SettleMachineSession call alone can also describe an
// already-settled row, so it is insufficient to verify this disposition.
func ReadArchivedCheckoutMachineSettlement(directory string, original MachineSessionLease, want MachineReclamation) (bool, error) {
	if original.Binding == nil || *original.Binding != want.Binding || want.CheckoutOperation == RetainedRejectedReviewCheckout {
		return false, errors.New("original archived worker lease binding differs")
	}
	if err := validateMachineReclamation(want); err != nil {
		return false, err
	}
	state, err := readArchivedMachineJournal(directory)
	if err != nil {
		return false, err
	}
	lease, exists := state.Leases[original.ID]
	if !exists || lease.Owner != original.Owner || lease.Source != original.Source || lease.Binding == nil ||
		*lease.Binding != *original.Binding || !lease.EffectsPossible {
		return false, errors.New("original archived worker lease differs or is missing")
	}
	for id, row := range state.Leases {
		if id != original.ID && row.Owner == original.Owner && row.Binding != nil && *row.Binding == *original.Binding {
			return false, errors.New("original archived worker lease is ambiguous")
		}
	}
	if err := validateMachineLeaseSettlement(lease); err != nil || lease.Settlement == nil {
		return false, err
	}
	if !reflect.DeepEqual(*lease.Settlement, want) {
		return false, errors.New("original archived worker lease has a different settlement")
	}
	if want.NativeDeletionOutcome != OfflineHostStorageAbsent {
		return true, verifyMachineSettlementFiles(want.Sources)
	}
	if err := verifyMachineSettlementFiles(want.Sources); err != nil {
		return false, err
	}
	if err := verifyOfflineCodeOnlySettlementReceipt(original, want); err != nil {
		return false, err
	}
	return true, nil
}
