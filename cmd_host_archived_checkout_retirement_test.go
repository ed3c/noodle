package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
)

func TestArchivedCheckoutReleaseUnknownOfferAndKnownBusyStayDistinct(t *testing.T) {
	intent := loopruntime.SessionReadbackFileRef{Path: filepath.Join(t.TempDir(), "original-intent.json"), SHA256: strings.Repeat("a", 64)}
	original := hostReceipt{RequestID: "original-request", ContextID: "original-context", HostInstanceID: "original-host", ContextState: "active"}
	plan := archivedCheckoutRetirement{OwnerBefore: hostTaskOwner{Current: original}}
	check := func(wantAttempt int, wantOffered bool) {
		t.Helper()
		attempt, offered, err := readArchivedReleaseAttempts(plan, intent)
		if err != nil || attempt != wantAttempt || offered != wantOffered {
			t.Fatalf("release offer %d, %v, %v; want %d, %v", attempt, offered, err, wantAttempt, wantOffered)
		}
	}
	check(1, false)
	for n := 1; n <= maxArchivedReleaseOffers; n++ {
		path := archivedReleaseOfferPath(intent, n)
		if err := saveHostStorageBytes(path, []byte(intent.SHA256)); err != nil {
			t.Fatal(err)
		}
		check(n, true) // Missing ACK only authorizes reading this attempt.
		if _, err := saveArchivedRetirementRecord(path+".busy", hostResponse{original, "busy", loop.ErrReleaseBusy.Error() + ": merges are pending"}); err != nil {
			t.Fatal(err)
		}
		if n < maxArchivedReleaseOffers {
			check(n+1, false) // Exact known no-effect can select one new offer.
		}
	}
	_, offered, err := readArchivedReleaseAttempts(plan, intent)
	if err == nil || offered {
		t.Fatalf("three refusals authorized another release: %v, %v", offered, err)
	}
	if archivedReleaseWasBusy(plan, hostResponse{hostReceipt: hostReceipt{}, Status: "busy", Error: loop.ErrReleaseBusy.Error()}) {
		t.Fatal("foreign busy response authorized another release")
	}
}

func TestArchivedCheckoutRoundRequiresItsOwnOffer(t *testing.T) {
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	generation := hostGeneration{ID: "original", Directory: directory, SHA: "original-binary"}
	receipt := hostReceipt{ContextID: "old-context", RequestID: "old-request", HostInstanceID: generation.ID}
	owner := hostTaskOwner{Original: receipt, Current: receipt, State: "owned"}
	plan := archivedCheckoutRetirement{Schema: 1, OwnerBefore: owner, Generation: generation}
	intent, err := saveArchivedRetirementRecord(archivedCheckoutRetirementPath(generation.Directory, receipt.RequestID), plan)
	if err != nil {
		t.Fatal(err)
	}
	owner.ControllerOnly = true
	owner.MaintenanceHold = archivedCheckoutRetirementHold + intent.SHA256
	pool := hostPool{Active: generation.ID, Generations: map[string]hostGeneration{generation.ID: generation}}
	req := hostRequest{RequestID: receipt.RequestID, BinarySHA256: generation.SHA}
	if verifyArchivedCheckoutReleaseOffer(pool, owner, req) == nil {
		t.Fatal("an ordinary rebuild could consume the held archive release")
	}
	req.ArchivedCheckoutRetirement = &archivedCheckoutRelease{Intent: intent, Attempt: 1}
	if verifyArchivedCheckoutReleaseOffer(pool, owner, req) == nil {
		t.Fatal("retirement could run before its durable offer")
	}
	if err := saveHostStorageBytes(archivedReleaseOfferPath(intent, 1), []byte(intent.SHA256)); err != nil {
		t.Fatal(err)
	}
	if err := verifyArchivedCheckoutReleaseOffer(pool, owner, req); err != nil {
		t.Fatal(err)
	}
	req.ArchivedCheckoutRetirement.Attempt = 2
	if err := verifyArchivedCheckoutReleaseOffer(pool, owner, req); err == nil {
		t.Fatalf("new attempt borrowed an unresolved offer: %v", err)
	}
}

func TestArchivedCheckoutPreservesPriorColdRetirementOwner(t *testing.T) {
	for _, artifact := range []string{"bootstrap", "partial journal"} {
		t.Run(artifact, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			instance := strings.Repeat("a", 32)
			generation := hostGeneration{ID: instance, Directory: filepath.Join(root, "g", instance)}
			binding := hostRequestBinding{Schema: 1, Operation: "attach", Status: "accepted",
				HostDir: root, ProjectDir: filepath.Join(root, "project"), RequiredHostInstanceID: instance,
				RequestID: "original", BinarySHA256: strings.Repeat("b", 64), EnvironmentSHA256: strings.Repeat("c", 64)}
			request, err := saveArchivedRetirementRecord(filepath.Join(root, "request.json"), binding)
			if err != nil {
				t.Fatal(err)
			}
			receipt := hostReceipt{RequestID: binding.RequestID, ProjectDir: binding.ProjectDir,
				HostInstanceID: instance, BinarySHA256: binding.BinarySHA256, HostDir: root}
			pool := hostPool{Schema: 1, Generations: map[string]hostGeneration{instance: generation},
				Owners: map[string]hostTaskOwner{binding.RequestID: {Original: receipt, Current: receipt, EnvironmentSHA: binding.EnvironmentSHA256}}}
			if _, err := saveArchivedRetirementRecord(filepath.Join(root, "pool.json"), pool); err != nil {
				t.Fatal(err)
			}
			if artifact == "bootstrap" {
				marker := hostBootstrap{Schema: 1, Phase: "legacy-completed-settlement",
					Target: filepath.Join(root, "prior-noodle"), TargetSHA: binding.BinarySHA256,
					ProcessIdentity: "original", Source: generation}
				if err := saveHostBootstrap(root, marker); err != nil {
					t.Fatal(err)
				}
			} else if err := os.MkdirAll(filepath.Join(generation.Directory, "legacy-completed-detach"), 0700); err != nil {
				t.Fatal(err)
			}

			for _, apply := range []bool{false, true} {
				got, err := archivedCheckoutRetirementRun(t.Context(), binding.ProjectDir, request.Path, instance, apply)
				if err == nil || !strings.Contains(err.Error(), "prior retirement executor") ||
					got["status"] != "refused" || got["retirement_protocol"] != "archived-checkout-v1" ||
					got["request"] != request || got["host_root"] != root || got["host_instance_id"] != instance || got["next"] != nil {
					t.Fatalf("prior executor lost its bound refusal: %v %v", got, err)
				}
				effects, present := got["effects"].([]string)
				if (!apply && (!present || effects == nil || len(effects) != 0)) ||
					(apply && got["effects"] != nil) {
					t.Fatalf("incorrect effects claim for apply=%v: %v", apply, got)
				}
			}
			if _, err := os.Lstat(archivedCheckoutRetirementPath(generation.Directory, binding.RequestID)); !os.IsNotExist(err) {
				t.Fatalf("a second retirement record was written: %v", err)
			}
		})
	}
}
