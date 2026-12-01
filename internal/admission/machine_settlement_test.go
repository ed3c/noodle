package admission

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/poteto/noodle/internal/filex"
)

func TestReadMachineSessionLeasesDoesNotInitializeOrRebind(t *testing.T) {
	b, _, lease, proof := settlementFixture(t)
	path := filepath.Join(b.machine.dir, "capacity.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, owner := range []string{lease.Owner, "different-generation"} {
		rows, err := ReadMachineSessionLeases(b.machine.dir, owner, proof.Binding.ContextID, proof.Binding.ProjectDir)
		if err != nil {
			t.Fatal(err)
		}
		if owner == lease.Owner && !reflect.DeepEqual(rows, []MachineSessionLease{lease}) || owner != lease.Owner && len(rows) != 0 {
			t.Fatalf("original lease selection differs: %v", rows)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("readback changed original machine ledger", err)
	}
	absent := filepath.Join(t.TempDir(), "uninitialized-machine")
	if _, err := ReadMachineSessionLeases(absent, lease.Owner, proof.Binding.ContextID, proof.Binding.ProjectDir); err == nil {
		t.Fatal("readback accepted an uninitialized ledger")
	}
	if _, err := os.Lstat(absent); !os.IsNotExist(err) {
		t.Fatal("readback initialized the machine directory", err)
	}
}

func settlementFixture(t *testing.T) (*Budget, *Permit, MachineSessionLease, MachineReclamation) {
	t.Helper()
	root := capacityFixtureRoot(t)
	b, _ := capacityFixtureBudget(t, filepath.Join(root, "machine"), filepath.Join(root, "quota"), "original-generation", capacityFixtureClaim(root))
	p, err := b.TryAcquireTask("original-generation", "original-order", "openshell")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.StartResourceEffects(); err != nil {
		t.Fatal(err)
	}
	binding := MachineSessionBinding{ContextID: "original-generation", ProjectDir: root,
		OrderID: "original-order", AttemptID: "canonical-attempt", SessionID: "native-session", Runtime: "openshell",
		WorktreePath: filepath.Join(root, ".worktrees", "original-worker")}
	if err := p.BindSession(binding); err != nil {
		t.Fatal(err)
	}
	leases, err := b.MachineSessionLeases(binding.ContextID, root)
	if err != nil || len(leases) != 1 || leases[0].Binding == nil {
		t.Fatal(leases, err)
	}
	proof := MachineReclamation{Binding: binding, CheckoutOperation: "original-reclamation",
		Sources: map[string]MachineSettlementFile{}, RuntimeState: "retired", NativeAttemptID: "original-native-attempt",
		SandboxID: "original-native-uuid", NativeDeletionOutcome: "DELETION_OUTCOME_COMPLETED"}
	for _, name := range []string{"main_ack", "checkout_packet", "checkout_removal", "checkout_verification_release"} {
		path := filepath.Join(root, name+".json")
		raw := []byte("original verified " + name)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		proof.Sources[name] = MachineSettlementFile{Path: path, SHA256: hex.EncodeToString(sum[:])}
	}
	p.Release() // Native completion and cleanup proof are independent of quota.
	return b, p, leases[0], proof
}

func TestMachineSettlementSameOriginalLeaseReturnsExactlyOnce(t *testing.T) {
	b, _, lease, proof := settlementFixture(t)
	if s := b.Snapshot(); s.Active != 0 || s.MachineCapacity.Leases != 1 {
		t.Fatal("worker exit returned physical resources", s)
	}
	writes := 0
	b.machine.write = func(path string, data []byte) error {
		writes++
		return filex.WriteFileAtomicDurable(path, data)
	}
	for range 2 {
		if err := b.SettleMachineSession(lease, proof); err != nil {
			t.Fatal(err)
		}
	}
	if writes != 1 || b.Snapshot().MachineCapacity.Leases != 0 {
		t.Fatal("settlement replayed or kept capacity", writes)
	}
	if rows, err := b.MachineSessionLeases(proof.Binding.ContextID, proof.Binding.ProjectDir); err != nil || len(rows) != 0 {
		t.Fatal("settled original lease remained actionable", rows, err)
	}
}

func TestMachineLedgerReadsRetainedFailedReviewAlongsideOrdinaryLease(t *testing.T) {
	for _, kind := range []string{"live", "transferred", "missing-source", "foreign-source", "malformed-transfer"} {
		t.Run(kind, func(t *testing.T) {
			b, _, original, ordinary := settlementFixture(t)
			root := ordinary.Binding.ProjectDir
			retained := ordinary
			retained.Binding.ContextID = "failed-review-context"
			retained.Binding.ProjectDir = filepath.Join(root, "failed-review-project")
			retained.Binding.OrderID = "failed-review-order"
			retained.Binding.AttemptID = "failed-review-attempt"
			retained.Binding.SessionID = "failed-review-session"
			retained.Binding.WorktreePath = filepath.Join(retained.Binding.ProjectDir, ".worktrees", "retained")
			retained.NativeAttemptID = "failed-review-native-attempt"
			retained.SandboxID = "failed-review-vm"
			retained.CheckoutOperation = retainedFailedReviewCheckout
			retained.Sources = map[string]MachineSettlementFile{}
			for _, role := range []string{"failed_review_disposition", "canonical_snapshot", "rejected_review_events", "rejected_candidate", "successor_candidate", "successor_acceptance", "native_custody"} {
				retained.Sources[role] = MachineSettlementFile{Path: filepath.Join(root, role), SHA256: strings.Repeat("a", 64)}
			}
			switch kind {
			case "transferred":
				retained.Sources["transfer_executor"] = MachineSettlementFile{Path: filepath.Join(root, "successor-noodle"), SHA256: strings.Repeat("b", 64)}
			case "missing-source":
				delete(retained.Sources, "successor_acceptance")
			case "foreign-source":
				retained.Sources["archive_recovery_disposition"] = retained.Sources["failed_review_disposition"]
			case "malformed-transfer":
				retained.Sources["transfer_executor"] = MachineSettlementFile{Path: "relative-noodle", SHA256: strings.Repeat("b", 64)}
			}
			host := filepath.Join(root, "failed-review-host")
			failed := MachineSessionLease{ID: "failed-review-lease", Owner: host + "/generation", Source: original.Source,
				ContextID: retained.Binding.ContextID, Binding: &retained.Binding}
			// Load the persisted row produced by the other owner without using this package's writer.
			if err := b.machine.access(false, func(state *machineState) (bool, error) {
				row := state.Leases[original.ID]
				row.Owner, row.ContextID, row.OrderID = failed.Owner, failed.ContextID, retained.Binding.OrderID
				row.Binding, row.Settlement = &retained.Binding, &retained
				state.Leases[failed.ID] = row
				return true, nil
			}); err != nil {
				t.Fatal(err)
			}
			leases, err := b.MachineSessionLeases(original.ContextID, ordinary.Binding.ProjectDir)
			if kind != "live" && kind != "transferred" {
				if err == nil {
					t.Fatal("malformed retained checkout settlement passed the ledger reader")
				}
				return
			}
			if err != nil || len(leases) != 1 || leases[0].ID != original.ID || b.Snapshot().MachineCapacity.Leases != 1 {
				t.Fatal("retained checkout settlement blocked or changed the ordinary held lease", leases, err)
			}
			if err := b.machine.access(false, func(state *machineState) (bool, error) {
				_, _, archiveErr := archiveRecoverySettlementIn(state, failed, retained.Sources["failed_review_disposition"])
				_, retirementErr := settledResidentRows(state, host, "resident", map[string]string{failed.ContextID: failed.Binding.ProjectDir})
				if archiveErr == nil || retirementErr == nil {
					t.Fatal("retained checkout became archive reclamation or completed retirement proof")
				}
				return false, nil
			}); err != nil {
				t.Fatal(err)
			}
			foreign := retained
			foreign.Binding, foreign.Sources = ordinary.Binding, ordinary.Sources
			if err := b.SettleMachineSession(original, foreign); err == nil || !strings.Contains(err.Error(), "failed-review owner") {
				t.Fatal("ordinary settlement could persist a failed-review receipt", err)
			}
			peer, _ := capacityFixtureBudget(t, b.machine.dir, filepath.Join(root, "failed-review-quota"), failed.Owner, capacityFixtureClaim(root))
			replayed := ordinary
			replayed.Binding = retained.Binding
			if err := peer.SettleMachineSession(failed, replayed); err == nil || !strings.Contains(err.Error(), "settled by the failed-review owner") {
				t.Fatal("ordinary settlement used the failed-review receipt as its ACK", err)
			}
			if err := b.SettleMachineSession(original, ordinary); err != nil {
				t.Fatal("normal settlement could not proceed alongside retained checkout", err)
			}
		})
	}
}

func TestMachineSettlementPolicyChangeRequiresAllResourcesReturned(t *testing.T) {
	for _, kind := range []string{"unstarted-returned", "held", "settled"} {
		t.Run(kind, func(t *testing.T) {
			var b *Budget
			var root string
			var originalID string
			var tombstone machineLease
			if kind == "settled" {
				var lease MachineSessionLease
				var proof MachineReclamation
				b, _, lease, proof = settlementFixture(t)
				root, originalID = proof.Binding.ProjectDir, lease.ID
				if err := b.SettleMachineSession(lease, proof); err != nil {
					t.Fatal(err)
				}
				if err := b.machine.access(false, func(state *machineState) (bool, error) {
					tombstone = state.Leases[originalID]
					return false, nil
				}); err != nil || tombstone.Settlement == nil {
					t.Fatal("original settlement tombstone missing", err)
				}
			} else {
				root = capacityFixtureRoot(t)
				b, _ = capacityFixtureBudget(t, filepath.Join(root, "machine"), filepath.Join(root, "original-quota"), "original", capacityFixtureClaim(root))
				permit, err := b.TryAcquireTask("original", "old-task", "openshell")
				if err != nil {
					t.Fatal(err)
				}
				if kind == "held" {
					if err := permit.StartResourceEffects(); err != nil {
						t.Fatal(err)
					}
				}
				permit.Release()
			}
			claim := capacityFixtureClaim(root)
			claim.Source, claim.Policy.DiskSafetyBytes = "new-unfrozen-profile", 40
			next, _ := capacityFixtureBudget(t, b.machine.dir, filepath.Join(root, "next-quota"), "next-host", claim)
			permit, err := next.TryAcquireTask("next-host", "new-task", "openshell")
			if kind == "held" {
				if permit != nil || !errors.Is(err, ErrDeferred) || !strings.Contains(err.Error(), "machine_operator_policy_differs_with_held_leases") {
					t.Fatal("policy update bypassed original held resources", err)
				}
				return
			}
			if err != nil {
				t.Fatal("returned resources still block fresh policy", err)
			}
			permit.Release()
			if kind == "settled" {
				if err := b.machine.access(false, func(state *machineState) (bool, error) {
					if !reflect.DeepEqual(state.Leases[originalID], tombstone) || state.Capacity == nil || *state.Capacity != claim.Policy {
						t.Fatal("policy update changed settlement history or failed to adopt policy")
					}
					return false, nil
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestMachineSettlementLostACKReadsSameNonceAndKeepsSealedProof(t *testing.T) {
	for _, persisted := range []bool{false, true} {
		t.Run(map[bool]string{false: "before-write", true: "after-write"}[persisted], func(t *testing.T) {
			b, _, lease, proof := settlementFixture(t)
			original := b.machine.write
			b.machine.write = func(path string, data []byte) error {
				if persisted {
					if err := original(path, data); err != nil {
						return err
					}
				}
				return errors.New("lost original settlement write acknowledgement")
			}
			if err := b.SettleMachineSession(lease, proof); err == nil {
				t.Fatal("lost ACK claimed synchronous completion")
			}
			b.machine.write = original
			if err := b.SettleMachineSession(lease, proof); err != nil {
				t.Fatal("original nonce did not reconcile", err)
			}
			if b.Snapshot().MachineCapacity.Leases != 0 {
				t.Fatal("original settlement did not return capacity")
			}
		})
	}
}

func TestMachineSettlementStartupReadsOnlyOwnBoundIdentity(t *testing.T) {
	b, _, lease, proof := settlementFixture(t)
	recovered := NewBudget(9)
	if err := recovered.BindMachineCapacity(b.machine.dir, b.machine.owner); err != nil {
		t.Fatal(err)
	}
	recovered.BindResourceSource(proof.Binding.ContextID, proof.Binding.Runtime, b.resourceSources[proof.Binding.ContextID].read)
	rows, err := recovered.MachineSessionLeases(proof.Binding.ContextID, proof.Binding.ProjectDir)
	if err != nil || len(rows) != 1 || !reflect.DeepEqual(rows[0], lease) {
		t.Fatal("startup guessed a new nonce or identity", rows, err)
	}
	if err := recovered.SettleMachineSession(rows[0], proof); err != nil {
		t.Fatal(err)
	}
	foreign := NewBudget(9)
	if err := foreign.BindMachineCapacity(b.machine.dir, "foreign-generation"); err != nil {
		t.Fatal(err)
	}
	if err := foreign.SettleMachineSession(lease, proof); err == nil {
		t.Fatal("foreign generation released original resources")
	}
}

func TestMachineSettlementMissingBindingAndIncompleteProofKeepNamedHold(t *testing.T) {
	b, _, lease, proof := settlementFixture(t)
	for _, kind := range []string{"session", "attempt", "owner", "source", "runtime", "retirement", "native-id", "missing-restore", "changed-source"} {
		t.Run(kind, func(t *testing.T) {
			original, candidate := lease, proof
			candidate.Sources = make(map[string]MachineSettlementFile)
			for key, value := range proof.Sources {
				candidate.Sources[key] = value
			}
			switch kind {
			case "session":
				candidate.Binding.SessionID = "foreign-session"
			case "attempt":
				candidate.Binding.AttemptID = "foreign-attempt"
			case "owner":
				original.Owner = "foreign-generation"
			case "source":
				original.Source = "foreign-profile"
			case "runtime":
				candidate.Binding.Runtime = "process"
			case "retirement":
				candidate.RuntimeState = "pending"
			case "native-id":
				candidate.SandboxID = ""
			case "missing-restore":
				delete(candidate.Sources, "checkout_verification_release")
			case "changed-source":
				ref := candidate.Sources["checkout_packet"]
				ref.SHA256 = "00"
				candidate.Sources["checkout_packet"] = ref
			}
			if err := b.SettleMachineSession(original, candidate); err == nil {
				t.Fatal("incomplete or foreign proof returned original resources")
			}
			if b.Snapshot().MachineCapacity.Leases != 1 {
				t.Fatal("refusal changed original lease")
			}
		})
	}
	if err := b.machine.access(false, func(state *machineState) (bool, error) {
		row := state.Leases[lease.ID]
		row.Binding = nil
		state.Leases[lease.ID] = row
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := b.MachineSessionLeases(proof.Binding.ContextID, proof.Binding.ProjectDir)
	if err != nil || len(rows) != 1 || rows[0].Binding != nil || rows[0].HoldReason != "original_machine_session_binding_missing" {
		t.Fatal("old unbound lease was expired or adopted", rows, err)
	}
	if err := b.SettleMachineSession(lease, proof); err == nil {
		t.Fatal("missing original binding allowed settlement")
	}
}

func TestMachineSettlementChangedOriginalProfileKeepsResources(t *testing.T) {
	b, _, lease, proof := settlementFixture(t)
	original := b.resourceSources[proof.Binding.ContextID].read
	b.resourceSources[proof.Binding.ContextID].read = func(runtime string) (ResourceClaim, error) {
		claim, err := original(runtime)
		claim.Source = "changed-original-profile"
		return claim, err
	}
	if err := b.SettleMachineSession(lease, proof); err == nil || b.Snapshot().MachineCapacity.Leases != 1 {
		t.Fatal("changed original profile released resources", err)
	}
}

func TestMachineSettlementRetiredReadbackKeepsLostNativeACKHistory(t *testing.T) {
	b, _, lease, proof := settlementFixture(t)
	proof.NativeDeletionOutcome = "unknown"
	if err := b.SettleMachineSession(lease, proof); err != nil {
		t.Fatal("verified native absence was confused with missing deletion acknowledgement", err)
	}
	if err := b.machine.access(false, func(state *machineState) (bool, error) {
		if state.Leases[lease.ID].Settlement.NativeDeletionOutcome != "unknown" {
			t.Fatal("lost native ACK history changed")
		}
		return false, nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMachineSessionBindingLostACKReadsSameOriginalPermit(t *testing.T) {
	for _, persisted := range []bool{false, true} {
		t.Run(map[bool]string{false: "before-write", true: "after-write"}[persisted], func(t *testing.T) {
			b, _, _, proof := settlementFixture(t)
			p, err := b.TryAcquireTask(proof.Binding.ContextID, "next-original-order", proof.Binding.Runtime)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Release()
			if err := p.StartResourceEffects(); err != nil {
				t.Fatal(err)
			}
			binding := proof.Binding
			binding.OrderID, binding.AttemptID, binding.SessionID = "next-original-order", "next-canonical-attempt", "next-native-session"
			nonce := p.allocation.machineID
			write := b.machine.write
			b.machine.write = func(path string, data []byte) error {
				if persisted {
					if err := write(path, data); err != nil {
						return err
					}
				}
				return errors.New("lost original session binding acknowledgement")
			}
			if err := p.BindSession(binding); err == nil {
				t.Fatal("lost binding ACK claimed completion")
			}
			b.machine.write = write
			if err := p.BindSession(binding); err != nil || p.allocation.machineID != nonce {
				t.Fatal("binding readback changed original permit", err)
			}
		})
	}
}

func TestArchiveRecoveryMachineLeaseSettlesOnlyExactRetainedDisposition(t *testing.T) {
	b, _, lease, proof := settlementFixture(t)
	delete(proof.Sources, "main_ack")
	source := func(role string) MachineSettlementFile {
		t.Helper()
		path := filepath.Join(proof.Binding.ProjectDir, role+".json")
		raw := []byte("original verified " + role)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(raw)
		return MachineSettlementFile{Path: path, SHA256: hex.EncodeToString(digest[:])}
	}
	for _, role := range []string{"archive_recovery_disposition", "archive_recovery_landing", "archive_recovery_stop"} {
		proof.Sources[role] = source(role)
	}
	disposition := proof.Sources["archive_recovery_disposition"]
	if archived, err := ReadArchivedArchiveRecoverySettlement(b.machine.dir, lease, disposition); err != nil || archived != nil {
		t.Fatalf("offline readback promoted a held lease: %+v %v", archived, err)
	}
	if settled, err := b.VerifyArchiveRecoveryMachineLease(lease, disposition); err != nil || settled {
		t.Fatalf("held lease was not observed: %v %v", settled, err)
	}
	foreign := lease
	foreign.ID = "foreign-nonce"
	if _, err := b.VerifyArchiveRecoveryMachineLease(foreign, disposition); err == nil {
		t.Fatal("missing original worker lease was accepted")
	}
	if err := b.SettleMachineSession(lease, proof); err == nil || b.Snapshot().MachineCapacity.Leases != 1 {
		t.Fatal("lease settled without native retirement custody", err)
	}
	proof.Sources["native_custody"] = source("native_custody")
	proof.NativeDeletionOutcome = "unknown"
	writes := 0
	b.machine.write = func(path string, data []byte) error {
		writes++
		return filex.WriteFileAtomicDurable(path, data)
	}
	for range 2 {
		if err := b.SettleMachineSession(lease, proof); err != nil {
			t.Fatal(err)
		}
		if settled, err := b.VerifyArchiveRecoveryMachineLease(lease, disposition); err != nil || !settled {
			t.Fatalf("exact original settlement did not read back: %v %v", settled, err)
		}
	}
	readback, err := b.ReadArchiveRecoverySettlement(lease, disposition)
	if err != nil || !reflect.DeepEqual(readback, &proof) {
		t.Fatalf("lost settlement result cannot read back exact durable evidence: %+v %v", readback, err)
	}
	delete(readback.Sources, "native_custody")
	again, err := b.ReadArchiveRecoverySettlement(lease, disposition)
	if err != nil || !reflect.DeepEqual(again, &proof) {
		t.Fatalf("caller changed the original settlement evidence: %+v %v", again, err)
	}
	readExisting := func(name string) []byte {
		t.Helper()
		bytes, err := os.ReadFile(filepath.Join(b.machine.dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return bytes
	}
	ledgerBefore, lockBefore := readExisting("capacity.json"), readExisting("capacity.lock")
	archived, err := ReadArchivedArchiveRecoverySettlement(b.machine.dir, lease, disposition)
	if err != nil || !reflect.DeepEqual(archived, &proof) {
		t.Fatalf("offline original settlement did not read back exact evidence: %+v %v", archived, err)
	}
	if !reflect.DeepEqual(ledgerBefore, readExisting("capacity.json")) || !reflect.DeepEqual(lockBefore, readExisting("capacity.lock")) {
		t.Fatal("offline settlement readback rewrote original ledger or lock")
	}
	if _, err := ReadArchivedArchiveRecoverySettlement(b.machine.dir, lease, source("offline-foreign-disposition")); err == nil {
		t.Fatal("offline readback promoted a foreign cleanup disposition")
	}
	if writes != 1 || b.Snapshot().MachineCapacity.Leases != 0 {
		t.Fatalf("archive recovery released wrong number of leases or replayed: %d", writes)
	}
	if _, err := b.VerifyArchiveRecoveryMachineLease(lease, source("foreign-disposition")); err == nil {
		t.Fatal("another disposition inherited a known settlement")
	}
}

func TestExitedArchiveWorkerQuotaRequiresUniqueOriginalAndKeepsMachineLease(t *testing.T) {
	b, _, lease, proof := settlementFixture(t)
	disposition := proof.Sources["main_ack"]
	generation := b.shared.owner
	original := quotaLease{Owner: generation, Context: lease.ContextID}
	resident := quotaLease{Owner: generation, Context: lease.ContextID, Resident: true, ResidentKey: "original-gateway"}
	foreign := quotaLease{Owner: "other-generation", Context: lease.ContextID}
	if err := b.shared.update(0, func(s *quotaState) error {
		s.Leases["original-worker"], s.Leases["original-resident"], s.Leases["ambiguous-worker"] = original, resident, foreign
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.ReconcileExitedArchiveWorkerQuota(lease, disposition, generation, true); err == nil {
		t.Fatal("ambiguous native quota permitted original release")
	}
	if err := b.shared.update(0, func(s *quotaState) error {
		if s.Leases["original-worker"] != original || s.Leases["original-resident"] != resident || s.Leases["ambiguous-worker"] != foreign {
			t.Fatal("refusal changed original quota")
		}
		delete(s.Leases, "ambiguous-worker")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.ReconcileExitedArchiveWorkerQuota(lease, disposition, generation, false); err != nil {
		t.Fatal(err)
	}
	if err := b.shared.access(0, false, func(s *quotaState) error {
		if s.Leases["original-worker"] != original || s.Leases["original-resident"] != resident {
			t.Fatal("qualification released native quota")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := b.ReconcileExitedArchiveWorkerQuota(lease, disposition, generation, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.shared.access(0, false, func(s *quotaState) error {
		if len(s.Leases) != 1 || s.Leases["original-resident"] != resident {
			t.Fatalf("original worker replay changed other capacity: %+v", s.Leases)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if settled, err := b.VerifyArchiveRecoveryMachineLease(lease, disposition); err != nil || settled {
		t.Fatalf("quota return consumed the machine lease: %t %v", settled, err)
	}
}
