package main

import (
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
