package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/procx"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree/archive"
)

func observeRetirementResources(ctx context.Context, root string, generation hostGeneration, native emptyHostRetirementNative) (json.RawMessage, procx.NativeIdentity, bool, error) {
	if native.settled && generation.ResidentExit != nil {
		absent, err := native.absent(generation.Process)
		if err == nil && absent {
			ref, err := readResidentExitWitness(root, generation)
			if err != nil {
				return nil, procx.NativeIdentity{}, false, err
			}
			raw, err := os.ReadFile(ref.Path)
			if err != nil || hostDigest(raw) != ref.SHA256 {
				return nil, procx.NativeIdentity{}, false, errors.New("original resident exit bytes changed")
			}
			return raw, procx.NativeIdentity{}, true, nil
		}
	}
	raw, identity, err := residentRetirementResources(ctx, root, generation, native, native.settled)
	return raw, identity, false, err
}

func checkSettledRetirementScope(owners map[string]hostTaskOwner, commits []string, expected string, apply bool) error {
	if expected != "" && (len(owners) != 1 || !slices.Equal(commits, []string{expected})) {
		return errors.New("original retirement scope is not one settlement with the expected commit")
	}
	if apply && expected == "" {
		for _, owner := range owners {
			if owner.Original.HoldHostRetirement || owner.Current.HoldHostRetirement {
				return errors.New("original owner holds retirement pending commit verification")
			}
		}
	}
	return nil
}

func sameRetirementGeneration(current, original hostGeneration) bool {
	return current.ID == original.ID && current.Directory == original.Directory && current.Process == original.Process &&
		current.Binary == original.Binary && current.SHA == original.SHA && current.Preparation != nil &&
		original.Preparation != nil && *current.Preparation == *original.Preparation
}

// An interrupted controller can finish only the already-fenced lifetime.
// This readback never calls the original Host.
func readSettledRetirementExit(ctx context.Context, root string, pool hostPool, generation hostGeneration,
	budget *admission.Budget, native emptyHostRetirementNative, intent emptyHostRetirementIntent,
	journal emptyHostRetirementJournal) (map[string]string, []string, error) {
	if pool.Active != "" || !sameRetirementGeneration(generation, intent.Generation) {
		return nil, nil, errors.New("original fenced Host generation changed")
	}
	if _, err := readResidentExitWitness(root, generation); err != nil {
		return nil, nil, err
	}
	absent, err := native.absent(generation.Process)
	if err != nil || !absent {
		return nil, nil, errors.Join(errors.New("original process group exit is unresolved"), err)
	}
	ownersSHA, err := managedOwnersSHA(pool.Owners, "")
	if err != nil || ownersSHA != intent.OwnersSHA {
		return nil, nil, errors.Join(errors.New("original retirement owner history changed"), err)
	}
	fence := admission.EmptyResidentRetirementFence{HostRoot: root, Generation: generation.ID,
		Intent: admission.MachineSettlementFile(journal.Intent), Inventory: admission.MachineSettlementFile(intent.Inventory)}
	closed, err := budget.ReadSettledResidentRetirement(*generation.Preparation, fence, intent.SettledOwners)
	if err != nil || journal.Phase == "retired" && !closed {
		return nil, nil, errors.Join(errors.New("original resident reservation fence or closure is not proven"), err)
	}
	return readSettledRetirement(ctx, root, generation, pool.Owners, budget)
}

const legacyCompletedDetachRole = "legacy_completed_detach"

type legacyCompletedDetachWitness struct {
	Schema            int                                `json:"schema"`
	Request           loopruntime.SessionReadbackFileRef `json:"request"`
	Receipt           hostReceipt                        `json:"receipt"`
	Process           procx.ProcessRecord                `json:"process"`
	Binding           admission.MachineSessionBinding    `json:"binding"`
	CheckoutOperation string                             `json:"checkout_operation"`
}

func verifyLegacyCompletedDetach(root string, generation hostGeneration, owner hostTaskOwner, proof admission.MachineReclamation) error {
	current := owner.Current
	source, found := proof.Sources[legacyCompletedDetachRole]
	if !found {
		return errors.New("original migration detach is missing its completed worker settlement witness")
	}
	if _, archiveRecovery := proof.Sources["archive_recovery_disposition"]; archiveRecovery ||
		proof.Sources["main_ack"].Path == "" || proof.Binding.Runtime != "openshell" || proof.RuntimeState != "retired" ||
		proof.Binding.ContextID != current.ContextID || proof.Binding.ProjectDir != current.ProjectDir || proof.CheckoutOperation == "" {
		return errors.New("original migration detach does not have an ordinary completed worker settlement")
	}
	directory := filepath.Join(generation.Directory, "legacy-completed-detach")
	if generation.Directory != filepath.Join(root, "g", generation.ID) ||
		filepath.Dir(source.Path) != directory || filepath.Ext(source.Path) != ".json" {
		return errors.New("original migration detach witness is outside its Host generation custody")
	}
	var witness legacyCompletedDetachWitness
	ref, err := loopruntime.ReadSessionReadbackFile(source.Path, &witness)
	if err != nil || ref != loopruntime.SessionReadbackFileRef(source) || witness.Schema != 1 ||
		!reflect.DeepEqual(witness.Receipt, current) || current.TerminalCause != loop.TerminalMigrationDetach || !current.CleanupCompleted ||
		witness.Process != generation.Process || witness.Binding != proof.Binding || witness.CheckoutOperation != proof.CheckoutOperation {
		return errors.Join(errors.New("original migration detach witness differs from its completed Worker"), err)
	}
	var request hostRequestBinding
	ref, err = loopruntime.ReadSessionReadbackFile(witness.Request.Path, &request)
	if err != nil || ref != witness.Request || request.Status != "accepted" || request.RequiredHostInstanceID != generation.ID {
		return errors.Join(errors.New("original migration detach request differs"), err)
	}
	native, err := readHostOwnerBinding(witness.Request.Path)
	if err != nil || native.Request != witness.Request || native.HostRoot != root || native.GenerationDir != generation.Directory ||
		!reflect.DeepEqual(native.Original, owner.Original) || !reflect.DeepEqual(native.Current, current) {
		return errors.Join(errors.New("original native migration detach Owner differs"), err)
	}
	return nil
}

// Only the original pool and settled machine rows can identify releasable
// contexts. The archive's pinned Git ref proves the exact commit survives GC.
func readSettledRetirement(ctx context.Context, root string, generation hostGeneration, owners map[string]hostTaskOwner, budget *admission.Budget) (map[string]string, []string, error) {
	if len(owners) == 0 {
		return nil, nil, errors.New("original Host has no completed worker history")
	}
	contexts := make(map[string]string, len(owners))
	legacy := make(map[string]hostTaskOwner)
	for requestID, owner := range owners {
		current := owner.Current
		if owner.State != "terminal" || owner.MaintenanceHold != "" || current.HostInstanceID != generation.ID ||
			current.BinarySHA256 != generation.SHA || current.BinaryPath != generation.Binary ||
			current.HostPID != generation.Process.PID || current.HostDir != root ||
			current.RequestID != requestID || current.ContextState != "detached" ||
			current.TerminalCause != loop.TerminalAutoCompleted && current.TerminalCause != loop.TerminalExplicitCleanup &&
				current.TerminalCause != loop.TerminalMigrationDetach || !validPoolID(current.ContextID) ||
			!filepath.IsAbs(current.ProjectDir) || contexts[current.ContextID] != "" {
			return nil, nil, fmt.Errorf("original request %s has unresolved or foreign execution", requestID)
		}
		contexts[current.ContextID] = current.ProjectDir
		if current.TerminalCause == loop.TerminalMigrationDetach {
			legacy[current.ContextID] = owner
		}
	}
	settled, err := budget.SettledHostReclamations(*generation.Preparation, root, contexts)
	if err != nil {
		return nil, nil, err
	}
	var commits []string
	for _, proof := range settled {
		if owner, legacyDetach := legacy[proof.Binding.ContextID]; legacyDetach {
			if err := verifyLegacyCompletedDetach(root, generation, owner, proof); err != nil {
				return nil, nil, fmt.Errorf("original context %s: %w", proof.Binding.ContextID, err)
			}
		}
		head, err := readSettledCommit(ctx, proof)
		if err != nil {
			return nil, nil, fmt.Errorf("original context %s: %w", proof.Binding.ContextID, err)
		}
		commits = append(commits, head)
	}
	slices.Sort(commits)
	return contexts, commits, nil
}

func readSettledCommit(ctx context.Context, proof admission.MachineReclamation) (string, error) {
	// The settlement already sealed the attempt-time runtime observations.
	// The shared custody index keeps changing as later contexts settle.
	refs := make(map[string]loopruntime.SessionReadbackFileRef)
	for _, role := range []string{"checkout_packet", "checkout_removal", "checkout_verification_release", "main_ack", "archive_recovery_disposition", "archive_recovery_landing"} {
		ref, found := proof.Sources[role]
		if !found {
			continue
		}
		refs[role] = loopruntime.SessionReadbackFileRef{Path: ref.Path, SHA256: ref.SHA256}
	}
	if err := loopruntime.VerifySessionReadbackFiles(refs); err != nil {
		return "", err
	}
	var packet archive.CheckoutPacket
	ref, err := loopruntime.ReadSessionReadbackFile(refs["checkout_packet"].Path, &packet)
	if err != nil || ref != refs["checkout_packet"] || packet.Phase != "verified" ||
		packet.Request.Operation != proof.CheckoutOperation || packet.Source.Path != proof.Binding.WorktreePath ||
		packet.Request.Identity.Head != packet.Source.Head || !strings.HasPrefix(packet.Source.Branch, "refs/heads/") ||
		!filepath.IsAbs(packet.Pool) || !strings.HasPrefix(packet.CandidateRef, "refs/archive/") {
		return "", errors.New("original checkout commit archive differs")
	}
	raw, err := retirementGit(ctx, packet.Pool, "rev-parse", "--verify", "--end-of-options", packet.CandidateRef+"^{commit}").Output()
	if err != nil || strings.TrimSpace(string(raw)) != packet.Source.Head {
		return "", errors.New("original archived commit ref is missing or changed")
	}
	if !filepath.IsAbs(packet.Source.Common) || filepath.Clean(packet.Source.Common) != packet.Source.Common {
		return "", errors.New("original branch repository is missing")
	}
	if ref := refs["archive_recovery_landing"]; ref.Path != "" {
		var proof archiveRecoveryLandingProof
		if err = readArchiveCleanupRef(ref, &proof); err != nil {
			return "", err
		}
		if proof.Kind == loopruntime.ArchiveRecoveryLocalBranchProofKind {
			actual, err := retirementGit(ctx, packet.Source.Common, "show-ref", "--verify", "--hash", packet.Source.Branch).Output()
			if err != nil || proof.Branch != packet.Source.Branch || strings.TrimSpace(string(actual)) != packet.Source.Head {
				return "", errors.New("original accepted local archive branch is missing or changed")
			}
			return packet.Source.Head, nil
		}
	}
	if err = retirementGit(ctx, packet.Source.Common, "merge-base", "--is-ancestor", packet.Source.Head, packet.Source.Branch).Run(); err != nil {
		if err = retirementGit(ctx, packet.Source.Common, "merge-base", "--is-ancestor", packet.Source.Head, "refs/heads/main").Run(); err != nil {
			return "", errors.New("original commit is unreachable from the task branch or main")
		}
	}
	return packet.Source.Head, nil
}

func retirementGit(ctx context.Context, repository string, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, "git", append([]string{"--git-dir=" + repository}, args...)...)
	command.Env = retirementGitEnvironment()
	return command
}

func retirementGitEnvironment() []string {
	var env []string
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			env = append(env, entry)
		}
	}
	return append(env, "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1")
}
