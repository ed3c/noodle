package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/lockfile"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/spf13/cobra"
)

const archivedCheckoutRetirementHold = "archived-checkout-retirement:"
const maxArchivedReleaseOffers = 3

type archivedCheckoutRelease struct {
	Intent  loopruntime.SessionReadbackFileRef `json:"intent"`
	Attempt int                                `json:"attempt"`
}

type archivedCheckoutRetirement struct {
	Schema      int                                           `json:"schema"`
	Request     loopruntime.SessionReadbackFileRef            `json:"request"`
	Generation  hostGeneration                                `json:"generation"`
	OwnerBefore hostTaskOwner                                 `json:"owner_before"`
	Host        hostOperatorActor                             `json:"host"`
	Gateway     hostOperatorActor                             `json:"gateway"`
	Resident    admission.Resident                            `json:"resident"`
	Lease       admission.MachineSessionLease                 `json:"lease"`
	LoopMode    string                                        `json:"loop_mode"`
	Operation   string                                        `json:"checkout_operation"`
	Head        string                                        `json:"archived_head"`
	Attempts    []loop.ArchivedCompletedAttempt               `json:"attempts"`
	Sources     map[string]loopruntime.SessionReadbackFileRef `json:"sources"`
}

func runArchivedCheckoutRetirement(cmd *cobra.Command, project, request, instance string, apply bool) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), 4*time.Minute)
	defer cancel()
	result, err := archivedCheckoutRetirementRun(ctx, project, request, instance, apply)
	if err != nil {
		result["error"] = err.Error()
	}
	return errors.Join(err, json.NewEncoder(cmd.OutOrStdout()).Encode(result))
}

func archivedCheckoutRetirementRun(ctx context.Context, project, request, instance string, apply bool) (map[string]any, error) {
	result := map[string]any{"schema": 1, "owner": "noodle.swap-manager", "status": "refused", "host_instance_id": instance}
	if !validPoolID(instance) || !filepath.IsAbs(request) {
		return result, errors.New("original Host instance and absolute native request are required")
	}
	var binding hostRequestBinding
	requestRef, err := loopruntime.ReadSessionReadbackFile(request, &binding)
	if err != nil || requestRef.Path != request || binding.Schema != 1 || binding.Operation != "attach" || binding.Status != "accepted" ||
		binding.ProjectDir != project || !filepath.IsAbs(binding.HostDir) || binding.RequiredHostInstanceID != instance || binding.RequestID == "" {
		return result, errors.Join(errors.New("original accepted Host request or project differs"), err)
	}
	path := archivedCheckoutRetirementPath(filepath.Join(binding.HostDir, "g", instance), binding.RequestID)
	canonical, err := filepath.EvalSymlinks(binding.HostDir)
	if err != nil || canonical != binding.HostDir {
		return result, errors.Join(errors.New("original archived Host directory differs"), err)
	}

	var plan archivedCheckoutRetirement
	intent, err := loopruntime.ReadSessionReadbackFile(path, &plan)
	hasIntent := err == nil
	if err != nil && !os.IsNotExist(err) {
		return result, err
	}
	hold := ""
	pool, err := readHostPool(binding.HostDir)
	if err != nil {
		return result, err
	}
	nativeOwner, ok := pool.Owners[binding.RequestID]
	if !ok || nativeOwner.Current.HostInstanceID != instance || nativeOwner.Current.ProjectDir != project ||
		nativeOwner.Current.HostDir != binding.HostDir || nativeOwner.Current.RequestID != binding.RequestID ||
		nativeOwner.Original.RequestID != binding.RequestID ||
		nativeOwner.Original.BinarySHA256 != binding.BinarySHA256 || nativeOwner.EnvironmentSHA != binding.EnvironmentSHA256 {
		return result, errors.New("original archived request's native pool owner differs")
	}
	result["host_root"], result["request"] = binding.HostDir, requestRef
	result["retirement_protocol"] = "archived-checkout-v1"
	if !apply {
		result["effects"] = []string{}
	}
	if apply {
		guard, err := lockfile.TryLock(filepath.Join(binding.HostDir, "maintenance.lock"))
		if err != nil {
			return result, err
		}
		defer guard.Close()
		intent, err = loopruntime.ReadSessionReadbackFile(path, &plan)
		hasIntent = err == nil
		if err != nil && !os.IsNotExist(err) {
			return result, err
		}
		pool, err = readHostPool(binding.HostDir)
		if err != nil {
			return result, err
		}
	}

	if err = refuseSupersededArchiveRetirement(binding.HostDir, instance); err != nil {
		return result, err
	}
	if hasIntent {
		if plan.Schema != 1 || plan.Request != requestRef || plan.Generation.ID != instance ||
			plan.OwnerBefore.Current.RequestID != binding.RequestID || plan.OwnerBefore.Current.HostDir != binding.HostDir ||
			plan.OwnerBefore.Current.ProjectDir != project {
			return result, errors.New("original archived retirement intent differs")
		}
		hold = pool.Owners[binding.RequestID].MaintenanceHold
		if hold != "" && hold != archivedCheckoutRetirementHold+intent.SHA256 {
			return result, errors.New("original request is held by another operation")
		}
		if _, err := plan.generation(pool); err != nil {
			return result, err
		}
	}
	source, err := readArchivedCheckoutSource(requestRef, binding, instance, hold)
	if err != nil {
		return result, err
	}
	executable, err := os.Executable()
	if err != nil {
		return result, err
	}
	argv := []string{executable, "--project-dir", project, "host", "cleanup", "--request-file", request, "--instance-id", instance, "--settle-legacy-completed"}
	next := func(action bool) {
		args := append([]string(nil), argv...)
		if action {
			args = append(args, "--apply")
		}
		result["next"] = map[string]any{"owner": "noodle.swap-manager", "argv": args}
	}
	if !hasIntent {
		plan, err = readArchivedRetirementPlan(ctx, source)
		if err != nil {
			return result, err
		}
		if apply {
			intent, err = saveArchivedRetirementRecord(path, plan)
			if err != nil {
				return result, err
			}
		}
	} else if err = plan.verify(source); err != nil {
		return result, err
	}
	result["archived_head"], result["archive"] = plan.Head, source.checkout.Archive
	if hasIntent || apply {
		result["intent"] = intent
	}
	if !hasIntent && !apply {
		result["status"] = "eligible"
		next(true)
		return result, nil
	}
	state := source.pool.Owners[binding.RequestID].State
	if state == "owned" {
		result["status"] = "waiting_original_release"
		attempt, offered, err := readArchivedReleaseAttempts(plan, intent)
		if err != nil {
			return result, err
		}
		next(!offered)
		if !apply || offered {
			return result, nil
		}
		next(false)
		if err = offerArchivedCheckoutRelease(ctx, plan, intent, source, attempt); err != nil {
			return result, err
		}
		return result, nil
	}
	pendingRelease := state == "ready" || state == "terminal"
	if !pendingRelease || hold != archivedCheckoutRetirementHold+intent.SHA256 {
		return result, errors.New("original archived release did not reach its held terminal boundary")
	}
	return finishArchivedCheckoutRetirement(ctx, plan, intent, source, result, apply, next)
}

// A prior cold handoff retains its pinned executor. Even a partial old
// journal prevents this owner from taking a second release or Gateway offer.
func refuseSupersededArchiveRetirement(root, instance string) error {
	if _, err := os.Lstat(filepath.Join(root, "g", instance, "legacy-completed-detach")); err == nil {
		return errors.New("original archived checkout is held by the prior retirement executor")
	} else if !os.IsNotExist(err) {
		return err
	}
	marker, err := readHostBootstrap(root)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil && marker.Phase == "legacy-completed-settlement" {
		return errors.New("original archived checkout is held by the prior retirement executor")
	}
	return nil
}

func saveArchivedRetirementRecord(path string, value any) (loopruntime.SessionReadbackFileRef, error) {
	var ref loopruntime.SessionReadbackFileRef
	raw, err := json.Marshal(value)
	if err != nil {
		return ref, err
	}
	if err = saveHostStorageBytes(path, raw); err != nil {
		return ref, err
	}
	ref, err = loopruntime.ReadSessionReadbackFile(path, nil)
	if err != nil || ref.SHA256 != hostDigest(raw) {
		return ref, errors.Join(errors.New("original archived retirement record changed"), err)
	}
	return ref, nil
}

func offerArchivedCheckoutRelease(ctx context.Context, p archivedCheckoutRetirement, intent loopruntime.SessionReadbackFileRef, source archivedCheckoutSource, attempt int) error {
	if err := verifyArchivedStoppedInventory(source, p.sessions()); err != nil {
		return err
	}
	pause := intent.Path + ".pause"
	paused, err := legacyPauseCheckpoint(ctx, source.runtime, pause)
	if err != nil || !paused {
		return errors.Join(errors.New("original pause requires readback"), err)
	}
	if err := verifyRejectedReviewReleasePause(source.runtime, pause); err != nil {
		return err
	}
	hold := archivedCheckoutRetirementHold + intent.SHA256
	root := p.OwnerBefore.Current.HostDir
	fresh, err := readArchivedCheckoutSource(p.Request, source.request, p.Generation.ID, source.pool.Owners[p.OwnerBefore.Current.RequestID].MaintenanceHold)
	if err != nil {
		return err
	}
	if err = p.verify(fresh); err != nil {
		return err
	}
	if err = verifyArchivedStoppedInventory(fresh, p.sessions()); err != nil {
		return err
	}
	if err = verifyArchivedHostReservations(fresh, []string{p.Lease.ID, p.Generation.Preparation.ID}); err != nil {
		return err
	}
	if err = verifyRejectedReviewReleaseActors(rejectedReviewReleasePlan{Host: p.Host, Gateway: p.Gateway}, true); err != nil {
		return err
	}
	if err = updateHostPool(root, func(pool *hostPool) error {
		if _, err := p.generation(*pool); err != nil || pool.Active != p.Generation.ID {
			return errors.Join(errors.New("original active archived Host route changed"), err)
		}
		current := pool.Owners[p.OwnerBefore.Current.RequestID]
		expected := p.OwnerBefore
		if current.MaintenanceHold == hold {
			expected.ControllerOnly, expected.MaintenanceHold = true, hold
		}
		if !sameArchivedHostState(current, expected) {
			return errors.New("original active archived owner changed")
		}
		current.ControllerOnly, current.MaintenanceHold = true, hold
		pool.Owners[p.OwnerBefore.Current.RequestID] = current
		return nil
	}); err != nil {
		return err
	}
	if err = verifyRejectedReviewReleasePause(source.runtime, pause); err != nil {
		return err
	}
	if err = saveHostStorageBytes(archivedReleaseOfferPath(intent, attempt), []byte(intent.SHA256)); err != nil {
		return err
	}
	r := p.OwnerBefore.Original
	req := hostRequest{Operation: "round_prepare", ProjectDir: r.ProjectDir, RequestID: r.RequestID,
		ConfigPath: r.ConfigPath, ConfigSHA256: r.ConfigSHA256, Mode: r.Mode, CleanupCompleted: r.CleanupCompleted, HoldHostRetirement: r.HoldHostRetirement,
		BinarySHA256: p.Generation.SHA, AdmissionSHA: r.BinarySHA256, AdoptCurrentProfile: true, ArchivedCheckoutRetirement: &archivedCheckoutRelease{Intent: intent, Attempt: attempt}}
	raw, err := nativeHostRPC(ctx, p.Generation.Directory, req)
	if err != nil {
		return fmt.Errorf("original archived release needs readback: %w", err)
	}
	var response hostResponse
	if err = json.Unmarshal(raw, &response); err != nil {
		return err
	}
	if archivedReleaseWasBusy(p, response) {
		_, saveErr := saveArchivedRetirementRecord(archivedReleaseOfferPath(intent, attempt)+".busy", response)
		return errors.Join(fmt.Errorf("original archived Host release is busy: %s", response.Error), saveErr)
	}
	if response.Status != "ok" || !hostReceiptMatches(req, response.hostReceipt) || response.HostInstanceID != p.Generation.ID ||
		response.ContextID != p.OwnerBefore.Current.ContextID || response.ContextState != "detached" || response.TerminalCause != loop.TerminalMigrationDetach {
		return fmt.Errorf("original archived release needs readback: %s %s", response.Status, response.Error)
	}
	return nil
}

func archivedCheckoutRetirementPath(generationDir, requestID string) string {
	return filepath.Join(generationDir, "archived-retirement-"+hostDigest([]byte(requestID))+".json")
}

func verifyArchivedCheckoutReleaseOffer(pool hostPool, owner hostTaskOwner, req hostRequest) error {
	const refusal = "original archived checkout retirement release offer differs"
	offer := req.ArchivedCheckoutRetirement
	if offer == nil || offer.Attempt < 1 || offer.Attempt > maxArchivedReleaseOffers {
		return errors.New(refusal)
	}
	ref := offer.Intent
	generation, ok := pool.Generations[owner.Current.HostInstanceID]
	if !ok || pool.Active != generation.ID || req.BinarySHA256 != generation.SHA ||
		ref.Path != archivedCheckoutRetirementPath(generation.Directory, req.RequestID) ||
		owner.MaintenanceHold != archivedCheckoutRetirementHold+ref.SHA256 || !owner.ControllerOnly {
		return errors.New(refusal)
	}
	var plan archivedCheckoutRetirement
	actual, err := loopruntime.ReadSessionReadbackFile(ref.Path, &plan)
	if err != nil || actual != ref || plan.Schema != 1 || plan.Generation.ID != generation.ID ||
		plan.OwnerBefore.Original != owner.Original {
		return errors.Join(errors.New(refusal), err)
	}
	attempt, offered, err := readArchivedReleaseAttempts(plan, ref)
	if err != nil || !offered || attempt != offer.Attempt {
		return errors.Join(errors.New(refusal), err)
	}
	expected := plan.OwnerBefore
	expected.MaintenanceHold, expected.ControllerOnly = owner.MaintenanceHold, true
	if owner.State == "ready" {
		expected = plan.releasedOwner(owner.MaintenanceHold, "ready")
	}
	if !sameArchivedHostState(owner, expected) {
		return errors.New(refusal)
	}
	return nil
}

func archivedReleaseOfferPath(intent loopruntime.SessionReadbackFileRef, attempt int) string {
	return fmt.Sprintf("%s.release-offer-%d", intent.Path, attempt)
}

func archivedReleaseWasBusy(plan archivedCheckoutRetirement, response hostResponse) bool {
	return response.Status == "busy" && response.hostReceipt == plan.OwnerBefore.Current &&
		strings.HasPrefix(response.Error, loop.ErrReleaseBusy.Error())
}

func readArchivedReleaseAttempts(plan archivedCheckoutRetirement, intent loopruntime.SessionReadbackFileRef) (attempt int, offered bool, err error) {
	for attempt = 1; attempt <= maxArchivedReleaseOffers; attempt++ {
		path := archivedReleaseOfferPath(intent, attempt)
		offered, err = releaseMarker(path, intent.SHA256)
		if err != nil || !offered {
			return attempt, offered, err
		}
		var response hostResponse
		_, err := loopruntime.ReadSessionReadbackFile(path+".busy", &response)
		if os.IsNotExist(err) {
			return attempt, true, nil
		}
		if err != nil || !archivedReleaseWasBusy(plan, response) {
			return attempt, true, errors.Join(errors.New("original archived Host busy receipt differs"), err)
		}
	}
	return attempt, false, errors.New("original archived Host refused three releases before effects; diagnose the live owner before continuing")
}

// Pool metadata can contain opaque JSON carried by earlier binaries. Compare
// the encoded state so indentation and empty, absent extension maps do not
// change the comparison of otherwise identical native records.
func sameArchivedHostState(a, b any) bool {
	left, leftErr := json.Marshal(a)
	right, rightErr := json.Marshal(b)
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}
