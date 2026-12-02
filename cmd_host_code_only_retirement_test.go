package main

import (
	"path/filepath"
	"testing"

	"github.com/poteto/noodle/internal/admission"
)

func TestCodeOnlyRetirementDiscriminatesCreationAndDeliverables(t *testing.T) {
	binding := admission.MachineSessionBinding{
		ContextID: "context", OrderID: "order", AttemptID: "canonical", SessionID: "session", Runtime: "openshell",
		ProjectDir: "/control/checkout", WorktreePath: "/physical/.worktrees/worker",
	}
	const head = "0123456789012345678901234567890123456789"
	for _, phase := range []string{"credential_waiting", "prepared"} {
		receipt := codeOnlyDispatch{
			Version: 1, ContextID: "context", OrderID: "order", AttemptID: "native", SessionID: "session",
			Target: filepath.Join(binding.ProjectDir, ".worktrees", "worker"),
			Phase:  phase,
		}
		receipt.Baseline.Head = head
		receipt.Outcome.Status = "failed"
		if !receipt.unstarted(binding, head) {
			t.Fatalf("pre-creation failure was rejected: %s", phase)
		}
		receipt.Worker = []byte(`{}`)
		if receipt.unstarted(binding, head) {
			t.Fatalf("a published worker was treated as absent: %s", phase)
		}
		receipt.Worker = nil
		target := receipt.Target
		receipt.Target = "/other/.worktrees/worker"
		if receipt.unstarted(binding, head) {
			t.Fatalf("foreign dispatch checkout was accepted: %s", phase)
		}
		receipt.Target = target
		receipt.Outcome.HasDeliverable = true
		if receipt.unstarted(binding, head) {
			t.Fatalf("a deliverable was treated as absent: %s", phase)
		}
	}
}
