package main

import (
	"strings"
	"testing"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/state"
)

func TestSelectedCodeRetirementRoutingKeepsOriginalTaskState(t *testing.T) {
	for _, row := range []struct {
		name    string
		stage   state.StageLifecycleStatus
		attempt state.AttemptStatus
		review  bool
		want    string
	}{
		{"credential wait", state.StageRunning, state.AttemptRunning, false, "requires_stop"},
		{"starting", state.StageDispatching, state.AttemptLaunching, false, "pending"},
		{"active worker", state.StageRunning, state.AttemptRunning, false, "requires_stop"},
		{"parked candidate", state.StageReview, state.AttemptCompleted, true, "parked_review"},
		{"stopped progress", state.StageReview, state.AttemptCancelled, true, "stopped_progress"},
		{"stopped failure", state.StageFailed, state.AttemptFailed, false, "stopped_progress"},
		{"unbound review", state.StageReview, state.AttemptCompleted, false, "unknown"},
		{"merge in progress", state.StageMerging, state.AttemptCompleted, false, "unknown"},
		{"completed task", state.StageCompleted, state.AttemptCompleted, false, "unknown"},
	} {
		t.Run(row.name, func(t *testing.T) {
			if got := selectedCodePhase(row.stage, row.attempt, row.review); got != row.want {
				t.Fatalf("select %s from %s/%s, want %s", got, row.stage, row.attempt, row.want)
			}
		})
	}
}

func TestSelectedCodeRetirementUsesPublishedProgressWithoutChangingReview(t *testing.T) {
	binding := admission.MachineSessionBinding{ContextID: "ctx", ProjectDir: "/original/control", OrderID: "order",
		AttemptID: "original-attempt", SessionID: "session", WorktreePath: "/physical/workers/worker"}
	const head = "0123456789012345678901234567890123456789"
	dispatch := codeOnlyDispatch{Version: 1, ContextID: "ctx", OrderID: "order", AttemptID: "native-attempt",
		SessionID: "session", Target: "/original/control/.worktrees/worker", Phase: "settled", CandidateHead: head}
	dispatch.Outcome.Status = "completed"
	if !dispatch.matchesSavedCode(binding, head, state.AttemptCompleted) {
		t.Fatal("the original parked published candidate is not a code-only checkpoint")
	}
	if dispatch.matchesSavedCode(binding, head, state.AttemptCancelled) {
		t.Fatal("a completed candidate was relabeled as interrupted progress")
	}
	dispatch.CandidateHead, dispatch.ProgressHead = "", head
	dispatch.Outcome.Status = "cancelled"
	if !dispatch.matchesSavedCode(binding, head, state.AttemptCancelled) {
		t.Fatal("the exact interrupted progress checkpoint was rejected")
	}
	dispatch.Phase = "delivery-unknown"
	if dispatch.matchesSavedCode(binding, head, state.AttemptCancelled) {
		t.Fatal("an unresolved write was treated as settled progress")
	}
}

func TestSelectedCodeRetirementRequiresAttemptAndSessionPinsForApply(t *testing.T) {
	for _, args := range [][]string{
		{"--request-file", "/request"},
		{"--request-file", "/request", "--expected-attempt", "attempt"},
		{"--request-file", "/request", "--expected-session", "session"},
		{"--expected-attempt", "attempt", "--expected-session", "session"},
	} {
		command := newHostCompletedRetirementCmd()
		command.SetArgs(append([]string{"--goal-file", "/goal", "--code-only", "--apply"}, args...))
		if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "exact original attempt and session") {
			t.Fatalf("selected apply used partial pins %v: %v", args, err)
		}
	}
}
