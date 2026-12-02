package admission

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// OfflineCodeOnlySettlementReceipt is the original Host owner's durable
// post-reclamation proof for one worker. The owner reads actual disk absence
// while excluding every writer of this Host before creating the receipt.
type OfflineCodeOnlySettlementReceipt struct {
	Schema                     int
	HostRoot, Generation       string
	LeaseID                    string
	Binding                    MachineSessionBinding
	NativeAttemptID, SandboxID string
	Intent, Checkout, Custody  MachineSettlementFile
	StorageAbsent              bool
}

// VerifyOfflineCodeOnlyWorkerLease checks the exact resource source before
// reclaiming storage. The Host owner separately verifies its entire quota
// inventory, including any resident allocation that uses a worker context.
func (b *Budget) VerifyOfflineCodeOnlyWorkerLease(original MachineSessionLease) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.machine == nil || original.Binding == nil || original.Binding.Runtime != "openshell" ||
		original.Owner != b.machine.owner || original.ContextID != original.Binding.ContextID {
		return errors.New("original offline code-only worker owner differs")
	}
	for _, permit := range b.machineAllocations {
		if permit.machineID == original.ID && permit.refs > 0 {
			return errors.New("original offline code-only worker permit remains active")
		}
	}
	return b.machine.access(false, func(state *machineState) (bool, error) {
		row, exists := state.Leases[original.ID]
		if !exists || row.Owner != original.Owner || row.Source != original.Source || row.Binding == nil ||
			*row.Binding != *original.Binding || !row.EffectsPossible || row.PreparationClosed != nil {
			return false, errors.New("original offline code-only worker allocation differs")
		}
		if row.Settlement == nil {
			return false, b.verifyMachineSettlementSource(state, row, *original.Binding)
		}
		if row.Settlement.CheckoutOperation != CodeOnlyCheckout || row.Settlement.NativeDeletionOutcome != OfflineHostStorageAbsent {
			return false, errors.New("original offline code-only worker has a different settlement")
		}
		// The caller reads back those exact persisted bytes after an uncertain
		// write. They do not authorize another storage effect.
		return false, nil
	})
}

// ReadOfflineCodeOnlyResidentClosure checks the exact native resident closure
// across a lost acknowledgment. A different closure cannot settle this intent.
func ReadOfflineCodeOnlyResidentClosure(directory, owner string, original PreparationRef, exit MachineSettlementFile) (bool, error) {
	state, err := readArchivedMachineJournal(directory)
	if err != nil {
		return false, err
	}
	lease, exists := state.Leases[original.ID]
	if !exists || lease.Owner != owner || lease.Preparation == nil || lease.Preparation.SHA256 != original.SHA256 ||
		lease.Preparation.Source.Purpose != "host-resident" || !lease.EffectsPossible || lease.ContextID != "" || lease.Settlement != nil {
		return false, errors.New("original offline resident preparation differs")
	}
	if lease.PreparationClosed == nil {
		return false, nil
	}
	if lease.EmptyRetirement != nil || len(lease.PreparationClosed) != 1 || lease.PreparationClosed["resident_exit"] != exit {
		return false, errors.New("original offline resident has a different closure")
	}
	if err := validateMachinePreparation(lease); err != nil {
		return false, err
	}
	return true, verifyMachineSettlementFiles(lease.PreparationClosed)
}

func verifyOfflineCodeOnlySettlementReceipt(original MachineSessionLease, proof MachineReclamation) error {
	if proof.NativeDeletionOutcome != OfflineHostStorageAbsent {
		return nil
	}
	ref := proof.Sources["code_only_task"]
	file, err := os.Open(ref.Path)
	if err != nil {
		return err
	}
	defer file.Close()
	const maxReceipt = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(file, maxReceipt+1))
	if err != nil || len(raw) > maxReceipt {
		return errors.Join(errors.New("original offline code-only settlement receipt is not bounded"), err)
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != ref.SHA256 || uniqueCapacityJSON(json.NewDecoder(bytes.NewReader(raw))) != nil {
		return errors.New("original offline code-only settlement receipt changed")
	}
	var receipt OfflineCodeOnlySettlementReceipt
	reader := json.NewDecoder(bytes.NewReader(raw))
	reader.DisallowUnknownFields()
	if reader.Decode(&receipt) != nil || reader.Decode(new(any)) != io.EOF ||
		receipt.Schema != 1 || !receipt.StorageAbsent || receipt.LeaseID != original.ID || receipt.Binding != proof.Binding ||
		original.ContextID != proof.Binding.ContextID ||
		receipt.NativeAttemptID != proof.NativeAttemptID || receipt.SandboxID != proof.SandboxID ||
		receipt.Checkout != proof.Sources["code_only_checkout"] || receipt.Custody != proof.Sources["native_custody"] ||
		!managedSwitchHex(receipt.Generation, 16) || !filepath.IsAbs(receipt.HostRoot) ||
		filepath.Clean(receipt.HostRoot) != receipt.HostRoot || receipt.HostRoot == string(filepath.Separator) ||
		original.Owner != filepath.Join(receipt.HostRoot, "generation", receipt.Generation) {
		return errors.New("original offline code-only settlement subject differs")
	}
	return verifyMachineSettlementFiles(map[string]MachineSettlementFile{"offline_retirement_intent": receipt.Intent})
}
