//go:build darwin || linux

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree/archive"
	"golang.org/x/sys/unix"
)

type shutdownArchiveHolderFixture struct {
	*sessionReadbackHostRuntime
	snapshot func() loopruntime.SessionReadbackFileRef
	confirm  func()
}

func (r shutdownArchiveHolderFixture) HoldArchiveRecoveryShutdown(context.Context) (loopruntime.SessionReadbackFileRef, func(), error) {
	return r.snapshot(), r.confirm, nil
}

func TestHostShutdownKeepsOnlyPreapprovedOriginalArchive(t *testing.T) {
	for _, variant := range []string{"approved", "late disposition", "late landing", "foreign request"} {
		t.Run(variant, func(t *testing.T) {
			h, req, runtime, requestPath := hostSessionReadbackFixture(t)
			owner := h.contexts[req.ContextID]
			owner.receipt.CleanupCompleted = true
			h.receipts[0] = owner.receipt
			if err := h.save(); err != nil {
				t.Fatal(err)
			}
			var original hostRequestBinding
			if _, err := loopruntime.ReadSessionReadbackFile(requestPath, &original); err != nil {
				t.Fatal(err)
			}
			original.CleanupCompleted = true
			original.RequiredHostInstanceID = req.InstanceID
			runtimeDir := filepath.Join(req.ProjectDir, ".noodle")
			session := filepath.Join(runtimeDir, "sessions", req.ReadbackSessionID)
			if err := os.MkdirAll(session, 0700); err != nil {
				t.Fatal(err)
			}
			write := func(path string, value any) loopruntime.SessionReadbackFileRef {
				t.Helper()
				raw, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
					t.Fatal(err)
				}
				ref, err := loopruntime.ReadSessionReadbackFile(path, nil)
				if err != nil {
					t.Fatal(err)
				}
				return ref
			}
			write(filepath.Join(runtimeDir, "status.json"), map[string]string{"loop_state": "paused"})
			write(filepath.Join(runtimeDir, "control-ack.ndjson"), loop.ControlAck{
				ID: "retained-pause", At: time.Now(), Action: "pause", Status: "ok", DispatchState: loop.StatePaused,
			})
			hold, err := archiveRecoveryPaused(runtimeDir)
			if err != nil {
				t.Fatal(err)
			}
			landing := filepath.Join(session, "accepted-archive.json")
			accepted := map[string]string{"kind": loopruntime.ArchiveRecoveryLocalBranchProofKind}
			target := filepath.Join(session, "original-checkout")
			d := archiveRecoveryCleanupDisposition{
				archiveRecoveryAppliedIdentity: archiveRecoveryAppliedIdentity{OrderID: req.ReadbackOrderID, SessionID: req.ReadbackSessionID, AttemptID: "original-attempt"},
				Schema:                         1, Kind: "archive_recovery_cleanup_disposition", OriginalReturn: "UNKNOWN",
				HostInstanceID: req.InstanceID, ContextID: req.ContextID, Hold: hold,
				Request: write(requestPath, original), LandingProof: write(landing, accepted),
				Checkout: archive.CheckoutIdentity{Path: target},
				Lease: admission.MachineSessionLease{Owner: hostMachineGenerationOwner(h.dir, h.instanceID), ContextID: req.ContextID,
					Binding: &admission.MachineSessionBinding{ContextID: req.ContextID, OrderID: req.ReadbackOrderID,
						SessionID: req.ReadbackSessionID, AttemptID: "original-attempt", WorktreePath: target}},
			}
			if variant == "foreign request" {
				original.RequestID = "other-owner"
				d.Request = write(filepath.Join(session, "foreign-request.json"), original)
			}
			disposition := filepath.Join(session, archiveRecoveryCleanupDispositionFile)
			chosen := write(disposition, d)
			awaitArchiveApprovalBeforeShutdown(t, disposition, landing)
			confirmed := false
			owner.runtime = shutdownArchiveHolderFixture{runtime, func() loopruntime.SessionReadbackFileRef {
				if variant == "late disposition" || variant == "late landing" {
					path := disposition
					if variant == "late landing" {
						path = landing
					}
					// Even a backdated mtime cannot make a post-shutdown change eligible.
					if err := os.Chtimes(path, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)); err != nil {
						t.Fatal(err)
					}
				}
				return chosen
			}, func() { confirmed = true }}
			runCtx, cancelRun := context.WithCancel(t.Context())
			defer cancelRun()
			owner.cancel = cancelRun
			h.beginShutdown(t.Context())
			if variant != "approved" {
				if runCtx.Err() == nil || confirmed || len(h.shutdown.archives) != 0 {
					t.Fatal("unqualified original actor was retained after TERM")
				}
				return
			}
			held, ok := h.shutdown.archives[req.ContextID]
			if !ok || !confirmed || runCtx.Err() != nil || *held.ArchiveRecoveryDisposition != chosen {
				t.Fatal("exact preapproved actor was not retained during TERM")
			}
			reply := make(chan any, 1)
			otherDisposition := chosen
			otherDisposition.SHA256 = "different-attempt"
			foreign := held
			foreign.ArchiveRecoveryDisposition = &otherDisposition
			wrongSession := held
			wrongSession.ReadbackSessionID = "another-attempt"
			for _, blocked := range []hostRequest{foreign, wrongSession, {Operation: "attach"}} {
				if !h.handleShutdownCall(blocked, reply) {
					t.Fatal("foreign or ordinary mutation passed the shutdown guard")
				}
				<-reply
			}
			if h.handleShutdownCall(held, reply) {
				t.Fatal("original pre-approved reclaim did not reach its original handler")
			}
			if !h.handleShutdownCall(held, reply) {
				t.Fatal("a lost ACK allowed the shutdown reclaim to replay")
			}
			observed := (<-reply).(hostArchiveRecoveryReclamation)
			if observed.OriginalReturn != "UNKNOWN" || observed.Status != "archive_recovery_reclamation_waiting" ||
				observed.Next != nil || len(observed.Effects) != 0 {
				t.Fatalf("replay did not preserve unknown readback: %+v", observed)
			}
		})
	}
}

func awaitArchiveApprovalBeforeShutdown(t *testing.T, paths ...string) {
	t.Helper()
	var latest time.Time
	for _, path := range paths {
		var state unix.Stat_t
		if err := unix.Lstat(path, &state); err != nil {
			t.Fatal(err)
		}
		if changed := time.Unix(state.Ctim.Unix()); changed.After(latest) {
			latest = changed
		}
	}
	// Wait for the observed files to predate the cutoff. Linux can publish
	// either approval in the same tick that would otherwise start shutdown.
	expires := time.Now().Add(time.Second)
	for !latest.Before(archiveShutdownCutoff()) {
		if time.Now().After(expires) {
			t.Fatal("archive approvals did not predate the shutdown cutoff")
		}
		runtime.Gosched()
	}
}
