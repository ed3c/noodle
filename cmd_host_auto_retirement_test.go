package main

import (
	"testing"

	"github.com/poteto/noodle/internal/admission"
)

func TestCompletedGoalRetirementReady(t *testing.T) {
	released := []admission.ResidentConsumer{{ID: "original-consumer", State: "released"}}
	stopping := admission.Resident{ID: "gateway", State: "stopping", StopRequested: "2026-12-04T08:00:00Z", ConsumerLeases: released}
	exited := admission.Resident{ID: "gateway", State: "exited", ConsumerLeases: released}
	unknown := admission.Resident{ID: "provider", State: "needs_owner_readback", ConsumerLeases: released}
	for _, test := range []struct {
		name      string
		records   []admission.Resident
		wantReady bool
		wantError bool
	}{
		{name: "no residents", wantReady: true},
		{name: "original stop pending", records: []admission.Resident{stopping}},
		{name: "exited with released consumers", records: []admission.Resident{exited}, wantReady: true},
		{name: "still has a context", records: []admission.Resident{
			{ID: "gateway", State: "exited", Contexts: []string{"original-context"}, ConsumerLeases: released},
		}, wantError: true},
		{name: "has a nonreleased consumer", records: []admission.Resident{
			{ID: "gateway", State: "stopping", StopRequested: stopping.StopRequested,
				ConsumerLeases: []admission.ResidentConsumer{{ID: "original-consumer", State: "active"}}},
		}, wantError: true},
		{name: "unproven stop", records: []admission.Resident{
			{ID: "gateway", State: "stopping", ConsumerLeases: released},
		}, wantError: true},
		{name: "needs owner readback", records: []admission.Resident{unknown}, wantError: true},
		{name: "known stop does not hide unresolved resident", records: []admission.Resident{stopping, unknown}, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ready, err := completedGoalRetirementReady(test.records)
			if ready != test.wantReady || (err != nil) != test.wantError {
				t.Fatalf("completedGoalRetirementReady() = %t, %v; want ready %t, error %t",
					ready, err, test.wantReady, test.wantError)
			}
		})
	}
}
