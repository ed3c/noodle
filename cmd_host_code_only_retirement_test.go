package main

import (
	"path/filepath"
	"testing"

	"github.com/poteto/noodle/internal/admission"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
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

func TestCodeOnlyControlRejectsARepositoryWithTheSameCommit(t *testing.T) {
	ref := admission.PreparationRef{ID: "original", SHA256: "bound"}
	binding := admission.MachineSessionBinding{ContextID: ref.ID, OrderID: "order", Runtime: "openshell", ProjectDir: "/host/checkout"}
	control := worktree.TaskControl{Status: "prepared", Preparation: ref, ControlRoot: binding.ProjectDir, Repository: "/original/repo",
		Head: "same-commit", Task: worktree.ControlSource{Path: "/task", SHA256: "task"}}
	goal := loopruntime.SessionReadbackFileRef{Path: "/goal", SHA256: "goal"}
	generation := hostGeneration{Binary: "/binary", SHA: "binary"}
	preparation := admission.PreparationObservation{
		Reference: ref, Owner: "owner", ContextID: ref.ID, OrderID: binding.OrderID, Runtime: binding.Runtime,
		Promoted: true, SessionBound: true, Source: admission.PreparationSource{
			Purpose: "task-preparation", Bindings: map[string]string{
				"control_root": control.ControlRoot, "repository": control.Repository, "head": control.Head,
				"task_path": control.Task.Path, "task_sha256": control.Task.SHA256, "host_root": "/host",
				"goal_path": goal.Path, "goal_sha256": goal.SHA256, "execution_binary": "/binary/binary",
			},
		},
	}
	if !codeOnlyControlMatches(control, binding, preparation, "owner", "/host", goal, generation) {
		t.Fatal("the original prepared repository did not match")
	}
	control.Repository = "/other/repo"
	if codeOnlyControlMatches(control, binding, preparation, "owner", "/host", goal, generation) {
		t.Fatal("matching commits did not authorize a different repository")
	}
}
