package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/NVIDIA/OpenShell/sdk/go/proto/openshellv1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestManagedGatewayDispatchRecoversOriginalResident(t *testing.T) {
	f := newManagedFixture(t, true)
	f.spec.ReadinessTimeout = 300 * time.Millisecond
	managedMarker(t, f.root, "stall")
	owner := f.open(t)
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	type acquisition struct {
		custody *OpenShellCustody
		err     error
	}
	acquired := make(chan acquisition, 1)
	go func() {
		custody, err := owner.AcquireForDispatch(ctx, "a")
		acquired <- acquisition{custody, err}
	}()
	eventFile := filepath.Join(f.root, "events")
	waitHealth := func(calls int) {
		t.Helper()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			data, _ := os.ReadFile(eventFile)
			if strings.Count(string(data), "health\n") >= calls {
				return
			}
			select {
			case result := <-acquired:
				t.Fatalf("dispatch returned before original health probe %d: %v", calls, result.err)
			case <-ctx.Done():
				t.Fatalf("original health probe %d not observed", calls)
			case <-ticker.C:
			}
		}
	}
	waitHealth(1)
	before, err := f.residents.Snapshot()
	if err != nil || len(before) != 1 || before[0].PID <= 0 || !slices.Equal(before[0].Contexts, []string{"a"}) {
		t.Fatalf("original resident lease unavailable: %+v %v", before, err)
	}
	waitHealth(2)
	if err := os.Remove(filepath.Join(f.root, "stall")); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-acquired:
		if result.err != nil || result.custody == nil {
			t.Fatalf("original gateway did not become ready: %v", result.err)
		}
		if records := result.custody.Snapshot().Records; len(records) != 0 {
			t.Fatalf("gateway recovery created a VM: %d records", len(records))
		}
	case <-ctx.Done():
		t.Fatal("original dispatch did not recover within its deadline")
	}
	after, err := f.residents.Snapshot()
	if err != nil || len(after) != 1 || after[0].ID != before[0].ID || after[0].PID != before[0].PID ||
		after[0].Started != before[0].Started || !slices.Equal(after[0].Contexts, before[0].Contexts) ||
		f.budget.Snapshot().Allocations != 1 {
		t.Fatalf("gateway recovery changed resident identity or lease: before=%+v after=%+v err=%v", before, after, err)
	}
	f.spawns(t, 1)
	if _, err := owner.Release("a"); err != nil {
		t.Fatal(err)
	}
}

func TestManagedGatewayDispatchRejectsForeignBindingWithoutReadback(t *testing.T) {
	f := newManagedFixture(t, true)
	managedMarker(t, f.root, "wrong-version")
	owner := f.open(t)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	if custody, err := owner.AcquireForDispatch(ctx, "a"); custody != nil || err == nil {
		t.Fatal("foreign gateway binding exposed worker custody")
	}
	data, err := os.ReadFile(filepath.Join(f.root, "events"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), "health\n") != 1 || strings.Contains(string(data), "list\n") {
		t.Fatalf("foreign gateway binding retried or initialized: %s", data)
	}
	f.spawns(t, 1)
}

func TestOpenShellCredentialOperatorRecoveryRequiresExactMissingAuthorization(t *testing.T) {
	for _, test := range []struct {
		name string
		want credentialWaitReason
	}{
		{name: "missing required value", want: credentialReauthorize},
		{name: "missing projected Codex value", want: credentialReauthorize},
		{name: "valid alternate satisfies required group"},
		{name: "foreign refresh owner"},
		{name: "inconsistent refresh status"},
		{name: "original retrieval outcome unknown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			owner, source, target, now := credentialFixture(t)
			if test.name == "missing projected Codex value" {
				useCodexCredentialProfile(source)
			}
			var priorRetrievals int
			if test.name == "original retrieval outcome unknown" {
				source.sourceLost = true
				err := credentialDeliver(t, owner)
				rows := owner.custody.Snapshot().Credentials
				if err == nil || len(rows) != 1 || !rows[0].SourceReadPending {
					t.Fatal("fixture did not record an unresolved original retrieval")
				}
				priorRetrievals = 1
			}
			source.values[codexAccessKey].ExpirationTime = timestamppb.New(now.Add(-time.Minute))
			source.refreshReadback = credentialSettledReadback()
			access := source.refreshReadback.Credentials[0]
			access.Status = "reauthorization_required"
			access.RecoveryAction = pb.ProviderCredentialRefreshRecoveryAction_PROVIDER_CREDENTIAL_REFRESH_RECOVERY_ACTION_REAUTHORIZE
			switch test.name {
			case "valid alternate satisfies required group":
				source.profile.Credentials[0].EnvVars = append(source.profile.Credentials[0].EnvVars, "FIXTURE_STATIC_AUTH")
				source.values["FIXTURE_STATIC_AUTH"] = &pb.ProviderCredentialValue{Value: "synthetic-valid-alternate"}
			case "foreign refresh owner":
				access.ProviderId = "replacement-provider"
			case "inconsistent refresh status":
				access.Status = "refresh_committing"
			}
			priorWrites := [3]int{target.imports, target.creates, target.updates}
			err := credentialDeliver(t, owner)
			if test.name == "valid alternate satisfies required group" {
				if err != nil || source.retrievals != 1 || target.creates != 1 {
					t.Fatalf("usable original alias incorrectly needed authorization: %v", err)
				}
				return
			}
			var waiting *openShellCredentialWaiting
			if !errors.As(err, &waiting) || waiting.reason != test.want {
				t.Fatalf("wrong typed recovery for unavailable credentials: want %q, error %v", test.want, err)
			}
			if source.retrievals != priorRetrievals || [3]int{target.imports, target.creates, target.updates} != priorWrites {
				t.Fatal("unverified authorization or original effect allowed new credential writes")
			}
			if priorRetrievals != 0 {
				rows := owner.custody.Snapshot().Credentials
				if len(rows) != 1 || !rows[0].SourceReadPending {
					t.Fatal("authorization erased an earlier unresolved effect")
				}
			}
		})
	}
}

func TestOpenShellCredentialOperatorRecoveryDistinguishesTransportFromLogin(t *testing.T) {
	const nativeDescription = "synthetic message must not leak"
	unknown, err := status.New(codes.Unavailable, nativeDescription).WithDetails(&errdetails.ErrorInfo{Reason: "REQUEST_OUTCOME_UNCERTAIN"})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, operation string
		native          error
		want            credentialWaitReason
	}{
		{"read-only source unavailable", "source provider", status.Error(codes.Unavailable, nativeDescription), credentialSourceUnavailable},
		{"source transport authentication", "source provider", status.Error(codes.Unauthenticated, nativeDescription), ""},
		{"source authorization policy", "source provider", status.Error(codes.PermissionDenied, nativeDescription), ""},
		{"cancelled source", "source provider", status.Error(codes.Canceled, nativeDescription), ""},
		{"uncertain original source read", "source retrieval", unknown.Err(), ""},
		{"reported uncertain provider read", "source provider", unknown.Err(), ""},
		{"target unavailable", "target mutation", status.Error(codes.Unavailable, nativeDescription), ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := credentialFailure(test.operation, test.native)
			var waiting *openShellCredentialWaiting
			var reason credentialWaitReason
			if errors.As(result, &waiting) {
				reason = waiting.reason
			}
			if reason != test.want || strings.Contains(result.Error(), nativeDescription) {
				t.Fatalf("native failure classified as %q; want %q, redacted error %v", reason, test.want, result)
			}
		})
	}
}

func TestOpenShellCredentialOperatorRecoveryResumesOriginalDispatchAfterAuthorization(t *testing.T) {
	fixture, source, _, now := credentialFixture(t)
	source.values[codexAccessKey].ExpirationTime = timestamppb.New(now.Add(-time.Minute))
	source.refreshReadback = credentialSettledReadback()
	access := source.refreshReadback.Credentials[0]
	access.Status = "reauthorization_required"
	access.RecoveryAction = pb.ProviderCredentialRefreshRecoveryAction_PROVIDER_CREDENTIAL_REFRESH_RECOVERY_ACTION_REAUTHORIZE
	runtime, managed, worktree := openShellRuntimeFixture(t, func(f *managedFixture) {
		f.spec.CredentialSource = fixture.spec.CredentialSource
		managedMarker(t, f.root, "provider-ready")
	})
	custody, err := managed.owner.Acquire(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	custody.mu.Lock()
	custody.client = credentialProviderClient{OpenShellClient: custody.client, provider: fixture.custody.client}
	custody.mu.Unlock()
	route := runtime.config.Profile.Routes["codex"]
	route.Spec = proto.Clone(route.Spec).(*pb.SandboxSpec)
	route.Spec.Providers = []string{"chosen"}
	runtime.config.Profile.Routes["codex"] = route
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	handle, err := runtime.Dispatch(ctx, DispatchRequest{Name: "original-authorized-dispatch", Provider: "codex", Model: "fixture",
		Prompt: "fixture", SystemPrompt: "fixture", Runtime: "openshell", WorktreePath: worktree, AllowPrimaryCheckout: true})
	if err != nil {
		t.Fatal(err)
	}
	receiptFile := filepath.Join(handle.(*openShellSession).dir, "openshell-dispatch.json")
	readReceipt := func() openShellDispatchReceipt {
		t.Helper()
		var receipt openShellDispatchReceipt
		raw, err := os.ReadFile(receiptFile)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &receipt); err != nil {
			t.Fatal(err)
		}
		return receipt
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var initial openShellDispatchReceipt
	for {
		initial = readReceipt()
		if initial.Phase == "credential_waiting" && initial.CredentialWaitReason == credentialReauthorize {
			break
		}
		select {
		case <-handle.Done():
			t.Fatal("missing authorization consumed the original dispatch")
		case <-ctx.Done():
			t.Fatal("original dispatch did not record the authorization requirement")
		case <-ticker.C:
		}
	}
	if len(custody.Snapshot().Records) != 0 || initial.SessionID != handle.ID() || initial.AttemptID == "" {
		t.Fatal("VM was submitted before authorization or the original identity was lost")
	}
	source.mu.Lock()
	source.refreshReadback = credentialSettledReadback()
	source.values[codexAccessKey].ExpirationTime = timestamppb.New(now.Add(time.Hour))
	source.mu.Unlock()
	select {
	case <-handle.Done():
	case <-ctx.Done():
		t.Fatal("original dispatch did not continue after authenticated Source readback")
	}
	final := readReceipt()
	created := custody.Snapshot().Records
	if len(created) != 1 || created[0].Task != (OpenShellTask{initial.OrderID, initial.AttemptID, initial.SessionID}) ||
		created[0].Stopped == nil || final.SessionID != initial.SessionID || final.AttemptID != initial.AttemptID {
		t.Fatal("credential recovery did not create and stop exactly one VM for the original attempt")
	}
	if final.CredentialWaitReason != "" || final.CredentialWaitError != initial.CredentialWaitError {
		t.Fatal("successful authorization did not clear the active reason or retain the waiting history")
	}
}
