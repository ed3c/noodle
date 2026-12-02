package main

import (
	"testing"

	"github.com/poteto/noodle/internal/admission"
)

func TestCodeOnlyRetirementDiscriminatesCreationAndDeliverables(t *testing.T) {
	binding := admission.MachineSessionBinding{
		ContextID: "context", OrderID: "order", AttemptID: "attempt", SessionID: "session", Runtime: "openshell",
	}
	const head = "0123456789012345678901234567890123456789"
	for _, phase := range []string{"credential_waiting", "prepared"} {
		receipt := codeOnlyDispatch{
			Version: 1, ContextID: "context", OrderID: "order", AttemptID: "attempt", SessionID: "session",
			Phase: phase,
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
		receipt.Outcome.HasDeliverable = true
		if receipt.unstarted(binding, head) {
			t.Fatalf("a deliverable was treated as absent: %s", phase)
		}
	}
}
