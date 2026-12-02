package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/NVIDIA/OpenShell/sdk/go/proto/openshellv1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type credentialSourceWaitInterruptedTransport struct{ *credentialNative }

func (s credentialSourceWaitInterruptedTransport) GetProviderCredentials(ctx context.Context, request *pb.GetProviderCredentialsRequest) (*pb.GetProviderCredentialsResponse, error) {
	response, err := s.credentialNative.GetProviderCredentials(ctx, request)
	if status.Code(err) == codes.Aborted {
		s.mu.Lock()
		s.unavailable = true
		s.mu.Unlock()
	}
	return response, err
}

func TestOpenShellCredentialWaitRecovery(t *testing.T) {
	for _, mode := range []string{"transport outage", "launch lock contention", "reauthorization", "interrupted retrieval"} {
		t.Run(mode, func(t *testing.T) {
			sourceFixture, source, _, now := credentialFixture(t)
			pinned := *sourceFixture.spec.CredentialSource
			switch mode {
			case "transport outage", "launch lock contention":
				source.unavailable = true
			case "reauthorization":
				source.values[codexAccessKey].ExpirationTime = timestamppb.New(now.Add(-time.Minute))
				source.refreshReadback = credentialSettledReadback()
				access := source.refreshReadback.Credentials[0]
				access.Status = "reauthorization_required"
				access.RecoveryAction = pb.ProviderCredentialRefreshRecoveryAction_PROVIDER_CREDENTIAL_REFRESH_RECOVERY_ACTION_REAUTHORIZE
			case "interrupted retrieval":
				source.abortRetrievalOnce = true
				pinned.Gateway, pinned.TLS = credentialRPC(t, credentialSourceWaitInterruptedTransport{source})
			}
			r, f, worktree := openShellRuntimeFixture(t, func(f *managedFixture) {
				configured := pinned
				f.spec.CredentialSource = &configured
				managedMarker(t, f.root, "provider-ready")
			})
			var recoveryCalls atomic.Int32
			var expectedChecks int32 = 1
			if mode == "launch lock contention" {
				expectedChecks++
			}
			type recoveryObservation struct {
				source  OpenShellCredentialSource
				timeout time.Duration
			}
			atRecovery := make(chan recoveryObservation, 1)
			finishRecovery := make(chan struct{})
			f.owner.credentialSourceRecovery = func(ctx context.Context, bound OpenShellCredentialSource) (OpenShellSourceLaunchResult, error) {
				check := recoveryCalls.Add(1)
				if check < expectedChecks {
					return OpenShellSourceLaunchResult{Status: "blocked", Requires: "source_launch_lock"}, nil
				}
				if check == expectedChecks {
					deadline, _ := ctx.Deadline()
					atRecovery <- recoveryObservation{source: bound, timeout: time.Until(deadline)}
					select {
					case <-finishRecovery:
					case <-ctx.Done():
						return OpenShellSourceLaunchResult{}, ctx.Err()
					}
				}
				return OpenShellSourceLaunchResult{Status: "started"}, nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			custody, err := f.owner.Acquire(ctx, "a")
			if err != nil {
				t.Fatal(err)
			}
			custody.mu.Lock()
			custody.client = credentialProviderClient{OpenShellClient: custody.client, provider: sourceFixture.custody.client}
			custody.mu.Unlock()
			route := r.config.Profile.Routes["codex"]
			route.Spec = proto.Clone(route.Spec).(*pb.SandboxSpec)
			route.Spec.Providers = []string{"chosen"}
			r.config.Profile.Routes["codex"] = route
			handle, err := r.Dispatch(ctx, DispatchRequest{Name: "original-source-wait", Provider: "codex", Model: "fixture",
				Prompt: "fixture", SystemPrompt: "fixture", Runtime: "openshell", WorktreePath: worktree, AllowPrimaryCheckout: true})
			if err != nil {
				t.Fatal(err)
			}

			var original openShellDispatchReceipt
			readReceipt := func() openShellDispatchReceipt {
				t.Helper()
				var receipt openShellDispatchReceipt
				data, err := os.ReadFile(filepath.Join(handle.(*openShellSession).dir, "openshell-dispatch.json"))
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(data, &receipt); err != nil {
					t.Fatal(err)
				}
				return receipt
			}
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			poll := func(observed func() bool) {
				t.Helper()
				for !observed() {
					select {
					case <-handle.Done():
						t.Fatalf("dispatch settled before observing the required wait state: %+v", handle.Outcome())
					case <-ctx.Done():
						t.Fatal("dispatch wait observation timed out")
					case <-ticker.C:
					}
				}
			}
			switch mode {
			case "transport outage", "launch lock contention":
				select {
				case observed := <-atRecovery:
					bound := observed.source
					if bound.Gateway != pinned.Gateway || bound.Workspace != pinned.Workspace || bound.BindingSHA256 != pinned.BindingSHA256 ||
						bound.TLS.ServerName != pinned.TLS.ServerName || !bound.TLS.RootCAs.Equal(pinned.TLS.RootCAs) ||
						!slices.EqualFunc(bound.TLS.Certificate.Certificate, pinned.TLS.Certificate.Certificate, bytes.Equal) {
						t.Fatal("automatic recovery did not retain the pinned Source and certificate identity")
					}
					if observed.timeout <= 0 || observed.timeout > 5*time.Second {
						t.Fatalf("automatic recovery is not bounded by the expected deadline: %s", observed.timeout)
					}
				case <-ctx.Done():
					t.Fatal("typed Source outage did not trigger recovery")
				}
				original = readReceipt()
				if original.Phase != "credential_waiting" || original.CredentialWaitReason != credentialSourceUnavailable ||
					original.SessionID != handle.ID() || original.OrderID == "" || original.AttemptID == "" {
					t.Fatalf("recovery started before the original wait identity was persisted: %+v", original)
				}
				close(finishRecovery)
				poll(func() bool {
					source.mu.Lock()
					defer source.mu.Unlock()
					return source.gets > int(expectedChecks)
				})
				if len(custody.Snapshot().Records) != 0 || recoveryCalls.Load() != expectedChecks {
					t.Fatal("successful launch bypassed authenticated Source readback or triggered again during the same wait")
				}
				source.mu.Lock()
				source.unavailable = false
				source.mu.Unlock()
			case "reauthorization":
				poll(func() bool {
					original = readReceipt()
					return original.Phase == "credential_waiting" && original.CredentialWaitReason == credentialReauthorize
				})
				if err := handle.Terminate(); err != nil {
					t.Fatal(err)
				}
			case "interrupted retrieval":
				poll(func() bool {
					original = readReceipt()
					return original.Phase == "credential_waiting" && strings.Contains(original.Error, "source provider unavailable: Unavailable")
				})
				pending := custody.Snapshot()
				if original.CredentialWaitReason != "" || len(pending.Records) != 0 ||
					len(pending.Credentials) != 1 || !pending.Credentials[0].SourceReadPending {
					t.Fatal("a Source outage reclassified or discarded an unresolved credential retrieval")
				}
				source.mu.Lock()
				source.unavailable = false
				source.mu.Unlock()
			}

			select {
			case <-handle.Done():
			case <-ctx.Done():
				t.Fatal("original dispatch did not settle")
			}
			final, workers := readReceipt(), custody.Snapshot().Records
			switch mode {
			case "transport outage", "launch lock contention":
				if recoveryCalls.Load() != expectedChecks || final.CredentialSourceRecovery == nil || final.CredentialSourceRecovery.Status != "started" {
					t.Fatal("original dispatch did not retain its single Source launch observation")
				}
				task := OpenShellTask{original.OrderID, original.AttemptID, original.SessionID}
				if len(workers) != 1 || workers[0].Task != task || workers[0].Stopped == nil ||
					final.SessionID != original.SessionID || final.AttemptID != original.AttemptID {
					t.Fatal("Source recovery did not create and stop exactly one Worker for the original attempt")
				}
				if final.CredentialWaitReason != "" || final.CredentialWaitError != original.CredentialWaitError {
					t.Fatal("real Source readback did not clear the active wait and retain its history")
				}
			case "reauthorization":
				if recoveryCalls.Load() != 0 || final.CredentialSourceRecovery != nil || len(workers) != 0 || handle.Outcome().Status != StatusCancelled {
					t.Fatal("reauthorization or cancellation triggered Source launch or Worker creation")
				}
			case "interrupted retrieval":
				source.mu.Lock()
				events := slices.Clone(source.retrievalEvents)
				source.mu.Unlock()
				first := slices.Index(events, "retrieve")
				if first < 0 || len(events) < first+3 || events[first+1] != "readback" || events[first+2] != "retrieve" ||
					recoveryCalls.Load() != 0 || final.CredentialSourceRecovery != nil ||
					len(workers) != 1 || workers[0].Task.SessionID != handle.ID() {
					t.Fatalf("interrupted retrieval did not use its original native readback and one Worker without Source launch: %v", events)
				}
			}
		})
	}
}
