package runtime

import (
	"context"
	"testing"
	"time"

	pb "github.com/NVIDIA/OpenShell/sdk/go/proto/openshellv1"
	"google.golang.org/protobuf/proto"
)

func TestOpenShellCredentialWaitCancelsDuringSourceReconciliation(t *testing.T) {
	sourceFixture, _, _, _ := credentialFixture(t)
	pinned := *sourceFixture.spec.CredentialSource
	r, f, worktree := openShellRuntimeFixture(t, func(f *managedFixture) {
		configured := pinned
		f.spec.CredentialSource = &configured
		managedMarker(t, f.root, "provider-ready")
	})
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

	reconciling := make(chan OpenShellCredentialSource, 1)
	f.owner.credentialSourceReconcile = func(ctx context.Context, source OpenShellCredentialSource) []string {
		reconciling <- source
		<-ctx.Done()
		return nil
	}
	handle, err := r.Dispatch(ctx, DispatchRequest{Name: "cancel-source-reconciliation", Provider: "codex", Model: "fixture",
		Prompt: "fixture", SystemPrompt: "fixture", Runtime: "openshell", WorktreePath: worktree, AllowPrimaryCheckout: true})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case source := <-reconciling:
		if source.BindingSHA256 != pinned.BindingSHA256 {
			t.Fatal("credential reconciliation lost the original Source binding")
		}
	case <-handle.Done():
		t.Fatalf("dispatch settled before credential reconciliation: %+v", handle.Outcome())
	case <-ctx.Done():
		t.Fatal("dispatch did not enter credential reconciliation")
	}
	if err := handle.Terminate(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-handle.Done():
	case <-ctx.Done():
		t.Fatal("cancelled dispatch did not settle")
	}
	if workers := len(custody.Snapshot().Records); workers != 0 {
		t.Fatalf("stopping before credential reconciliation finished created %d Workers", workers)
	}
	if outcome := handle.Outcome(); outcome.Status != StatusCancelled {
		t.Fatalf("stopping during credential reconciliation did not cancel the original attempt: %+v", outcome)
	}
}
