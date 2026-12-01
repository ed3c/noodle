package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree/archive"
)

func TestArchiveRecoveryLocalBranchRequiresOriginalMainAndRetainedCommit(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = root
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	git("init", "-b", "main")
	git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "Original")
	branch := "refs/heads/original-worker"
	git("branch", "original-worker")
	git("branch", "unrelated-same-head")
	head := git("rev-parse", "HEAD")
	tree := git("rev-parse", "HEAD^{tree}")
	checkout := archive.CheckoutIdentity{Repo: filepath.Join(root, ".git"), Ref: branch, Head: head}

	for _, spec := range []struct {
		name    string
		refusal string
	}{
		{name: "same original local branch"},
		{name: "other branch at the same commit", refusal: "selects another branch"},
		{name: "Cloud issue", refusal: "original Main approval to retain the branch"},
		{name: "Cloud proof mixed into local proof", refusal: "mixes delivery scopes"},
		{name: "unbound Main", refusal: "approval is not from the original Main"},
		{name: "moved branch", refusal: "retained branch head differs"},
		{name: "other tree", refusal: "accepted commit tree differs"},
		{name: "other task kind", refusal: "original admitted local task sources"},
		{name: "changed acceptance evidence", refusal: "source changed"},
	} {
		t.Run(spec.name, func(t *testing.T) {
			owner, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			save := func(name string, value any) loopruntime.SessionReadbackFileRef {
				t.Helper()
				path := filepath.Join(owner, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				raw, ok := value.([]byte)
				if !ok {
					var err error
					raw, err = json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
				ref, err := loopruntime.ReadSessionReadbackFile(path, nil)
				if err != nil {
					t.Fatal(err)
				}
				return ref
			}
			identity := archiveRecoveryAppliedIdentity{OrderID: "order", AttemptID: "attempt", SessionID: "session", Head: head, Tree: tree}
			if spec.name == "other tree" {
				identity.Tree = strings.Repeat("a", 40)
			}
			request := save("request.json", map[string]string{"mode": "inner-only"})
			binding := save("worker-return-binding.json", map[string]any{"host_instance_id": "original-host",
				"request": request, "main": map[string]string{"hostId": "local", "threadId": "original-main"}})
			descriptor := save("worker-return-descriptor.json", map[string]any{"host_instance_id": "original-host", "binding": binding})
			cfg := save("noodle.toml", []byte(fmt.Sprintf("[runtime]\nadmitted_orders = [\"order\"]\nreturn_handoff = { path = %q, sha256 = %q }\n", descriptor.Path, descriptor.SHA256)))
			native := save("host-request.json", hostRequestBinding{Schema: 1, Status: "accepted", Operation: "attach",
				ProjectDir: root, HostDir: owner, RequiredHostInstanceID: "original-host", CleanupCompleted: true, ConfigPath: cfg.Path, ConfigSHA256: cfg.SHA256})
			source := save("task-source.md", []byte("Keep the approved result in the isolated branch."))
			kind := "local_task"
			if spec.name == "other task kind" {
				kind = "issue"
			}
			const condition = "Original approved content is retained."
			envelope := save("task-envelope.json", map[string]any{"schema": 2, "kind": kind,
				"order_id": identity.OrderID, "control_root": root, "source_refs": []loopruntime.SessionReadbackFileRef{source},
				"acceptance":     []string{condition},
				"return_handoff": map[string]any{"binding": binding, "descriptor": descriptor}})
			candidate := save("native-candidate.json", identity)
			projected := save("candidates/original.json", struct {
				archiveRecoveryAppliedIdentity
				Kind           string                             `json:"kind"`
				OriginalReturn string                             `json:"original_return"`
				TaskEnvelope   loopruntime.SessionReadbackFileRef `json:"task_envelope"`
				ArchiveReceipt loopruntime.SessionReadbackFileRef `json:"archive_receipt"`
			}{identity, "archive_recovery", "UNKNOWN", envelope, candidate})
			main := "original-main"
			if spec.name == "unbound Main" {
				main = "another-main"
			}
			observation := save("oracle.json", map[string]string{"head": head})
			reviewed := []archiveRecoveryAcceptanceCondition{{Condition: condition, Status: "PASS", Reason: "checked original commit",
				Evidence: []loopruntime.SessionReadbackFileRef{observation}}}
			reviewValue := map[string]any{"schema": 1, "kind": "archive_recovery", "task_envelope": envelope,
				"review": map[string]any{"kind": "archive_recovery", "decision": "approve", "disposition": "retain_branch",
					"request": request, "candidate": projected, "reviewer": map[string]string{"session_id": main},
					"acceptance": map[string]any{"scope": "candidate", "conditions": reviewed}}}
			if spec.name == "Cloud issue" {
				reviewValue["original_issue"] = save("issue.json", map[string]int{"number": 1})
			}
			review := save("review_"+projected.SHA256+"-archive-review.json", reviewValue)
			proof := archiveRecoveryLandingProof{Schema: 1, Kind: loopruntime.ArchiveRecoveryLocalBranchProofKind, OriginalReturn: "UNKNOWN",
				Request: request, NativeRequest: native, TaskEnvelope: envelope, Candidate: candidate, Review: review, Branch: branch}
			switch spec.name {
			case "other branch at the same commit":
				proof.Branch = "refs/heads/unrelated-same-head"
			case "Cloud proof mixed into local proof":
				proof.Publication = review
			case "moved branch":
				git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "Different commit")
				git("branch", "-f", "original-worker", "HEAD")
				t.Cleanup(func() { git("branch", "-f", "original-worker", head) })
			}
			proofRef := save("archive-landing-proof.json", proof)
			if spec.name == "changed acceptance evidence" {
				save("oracle.json", map[string]string{"head": "replacement"})
			}
			save("task-owner.json", map[string]any{"archive_landing": proofRef, "archive_recovery_adoption": struct {
				archiveRecoveryAppliedIdentity
				Schema         int                                `json:"schema"`
				Request        loopruntime.SessionReadbackFileRef `json:"request"`
				TaskEnvelope   loopruntime.SessionReadbackFileRef `json:"task_envelope"`
				Candidate      loopruntime.SessionReadbackFileRef `json:"candidate"`
				MainSessionID  string                             `json:"main_session_id"`
				OriginalReturn string                             `json:"original_return"`
			}{identity, 1, request, envelope, projected, main, "UNKNOWN"}})
			plan := archiveRecoveryCleanupPlan{OrderID: identity.OrderID, AttemptID: identity.AttemptID, SessionID: identity.SessionID,
				Head: identity.Head, Tree: identity.Tree, Request: native, Candidate: candidate,
				LandingProof: proofRef, OriginalReturn: "UNKNOWN"}
			err = verifyArchiveRecoveryLanding(t.Context(), plan, checkout)
			if spec.refusal == "" && err != nil || spec.refusal != "" && (err == nil || !strings.Contains(err.Error(), spec.refusal)) {
				t.Fatalf("expected %q, got %v", spec.refusal, err)
			}
		})
	}
}
