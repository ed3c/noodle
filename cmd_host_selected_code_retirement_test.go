package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/state"
	"github.com/poteto/noodle/loop"
	loopruntime "github.com/poteto/noodle/runtime"
)

func TestSelectedCodeRetirementRecordsIntentOnlyAtReclamation(t *testing.T) {
	for _, effectErr := range []error{nil, errors.New("VM retirement requires readback")} {
		name := "ready"
		if effectErr != nil {
			name = "unknown"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			plan := selectedCodeSettlement{Schema: 1, Commit: "0123456789012345678901234567890123456789"}
			finishPath := filepath.Join(dir, "code-only-finish.json")
			var intent loopruntime.SessionReadbackFileRef
			reclaim := func(_ context.Context, ref loopruntime.SessionReadbackFileRef) (map[string]admission.MachineSettlementFile, error) {
				var recorded selectedCodeSettlement
				actual, err := loopruntime.ReadSessionReadbackFile(plan.intentPath(dir), &recorded)
				if err != nil || ref != actual || recorded.Commit != plan.Commit {
					t.Fatalf("reclamation began without the original commit intent: %v", err)
				}
				intent = ref
				return nil, nil
			}
			busy := func(context.Context, loop.CodeOnlyRetirement) error { return loop.ErrReleaseBusy }
			if err := executeSelectedCodeRetirement(t.Context(), dir, plan, dir, busy, reclaim); !errors.Is(err, loop.ErrReleaseBusy) {
				t.Fatalf("original busy refusal was not retained: %v", err)
			}
			for _, path := range []string{plan.intentPath(dir), finishPath} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("busy request recorded %s: %v", path, err)
				}
			}
			quiescent := func(ctx context.Context, request loop.CodeOnlyRetirement) error {
				if _, err := request.Reclaim(ctx); err != nil {
					return err
				}
				return effectErr
			}
			if err := executeSelectedCodeRetirement(t.Context(), dir, plan, dir, quiescent, reclaim); !errors.Is(err, effectErr) {
				t.Fatalf("expected original reclamation result %v, got %v", effectErr, err)
			}
			var finish selectedCodeResult
			if _, err := loopruntime.ReadSessionReadbackFile(finishPath, &finish); err != nil || finish.Intent != intent || finish.Status != name {
				t.Fatalf("original reclamation outcome was not bound to its immutable intent: %+v, %v", finish, err)
			}
		})
	}
}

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
