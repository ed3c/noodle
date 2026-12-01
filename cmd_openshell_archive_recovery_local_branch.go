package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/poteto/noodle/config"
	"github.com/poteto/noodle/internal/execution"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree/archive"
)

func isArchiveRecoveryLocalBranch(ref loopruntime.SessionReadbackFileRef) (bool, error) {
	var proof struct {
		Kind string `json:"kind"`
	}
	err := readArchiveCleanupRef(ref, &proof)
	return proof.Kind == loopruntime.ArchiveRecoveryLocalBranchProofKind, err
}

func verifyArchiveRecoveryLocalBranch(ctx context.Context, proof archiveRecoveryLandingProof, identity archiveRecoveryAppliedIdentity, main string, checkout archive.CheckoutIdentity, conditions []archiveRecoveryAcceptanceCondition, sources map[string]loopruntime.SessionReadbackFileRef) error {
	empty := loopruntime.SessionReadbackFileRef{}
	if proof.Publication != empty || proof.LandingCheckpoint != empty || proof.ProviderSnapshot != empty ||
		!strings.HasPrefix(proof.Branch, "refs/heads/") || proof.Branch != checkout.Ref ||
		checkout.Head != identity.Head || !filepath.IsAbs(checkout.Repo) {
		return fmt.Errorf("archive recovery local cleanup proof mixes delivery scopes or selects another branch")
	}
	var original hostRequestBinding
	if err := readArchiveCleanupRef(proof.NativeRequest, &original); err != nil {
		return err
	}
	var task struct {
		Schema      int                                  `json:"schema"`
		Kind        string                               `json:"kind"`
		OrderID     string                               `json:"order_id"`
		ControlRoot string                               `json:"control_root"`
		SourceRefs  []loopruntime.SessionReadbackFileRef `json:"source_refs"`
		Acceptance  []string                             `json:"acceptance"`

		ReturnHandoff struct {
			Binding    loopruntime.SessionReadbackFileRef `json:"binding"`
			Descriptor loopruntime.SessionReadbackFileRef `json:"descriptor"`
		} `json:"return_handoff"`
	}
	if err := readArchiveCleanupRef(proof.TaskEnvelope, &task); err != nil {
		return err
	}
	if original.Schema != 1 || original.Status != "accepted" || original.Operation != "attach" || !original.CleanupCompleted ||
		!filepath.IsAbs(original.ProjectDir) || original.RequiredHostInstanceID == "" ||
		task.Schema != 2 || task.Kind != "local_task" || task.OrderID != identity.OrderID ||
		task.ControlRoot != original.ProjectDir || len(task.SourceRefs) == 0 {
		return fmt.Errorf("archive recovery local cleanup requires the original admitted local task sources")
	}
	data, err := readWorkspaceCaptureConfig(original)
	if err != nil {
		return err
	}
	cfg, err := config.Parse(data)
	if err != nil {
		return err
	}
	if loopruntime.SessionReadbackFileRef(cfg.Runtime.ReturnHandoff) != task.ReturnHandoff.Descriptor ||
		len(cfg.Runtime.AdmittedOrders) != 1 || cfg.Runtime.AdmittedOrders[0] != identity.OrderID {
		return fmt.Errorf("archive recovery local cleanup original admitted return descriptor differs")
	}
	var descriptor struct {
		Binding loopruntime.SessionReadbackFileRef `json:"binding"`
		Host    string                             `json:"host_instance_id"`
	}
	if err = readArchiveCleanupRef(task.ReturnHandoff.Descriptor, &descriptor); err != nil {
		return err
	}
	var binding struct {
		Request loopruntime.SessionReadbackFileRef `json:"request"`
		Host    string                             `json:"host_instance_id"`
		Main    struct {
			Host   string `json:"hostId"`
			Thread string `json:"threadId"`
		} `json:"main"`
	}
	if err = readArchiveCleanupRef(task.ReturnHandoff.Binding, &binding); err != nil {
		return err
	}
	if descriptor.Binding != task.ReturnHandoff.Binding || descriptor.Host != original.RequiredHostInstanceID ||
		binding.Host != original.RequiredHostInstanceID || binding.Request != proof.Request ||
		binding.Main.Host != "local" || binding.Main.Thread != main {
		return fmt.Errorf("archive recovery local cleanup approval is not from the original Main")
	}
	sources["original_return_descriptor"] = task.ReturnHandoff.Descriptor
	sources["original_return_binding"] = task.ReturnHandoff.Binding
	if len(conditions) != len(task.Acceptance) {
		return fmt.Errorf("archive recovery local cleanup requires each original acceptance condition")
	}
	for i, condition := range conditions {
		if condition.Condition != task.Acceptance[i] || strings.TrimSpace(condition.Reason) == "" || len(condition.Evidence) == 0 {
			return fmt.Errorf("archive recovery local cleanup acceptance condition or evidence differs")
		}
		for j, evidence := range condition.Evidence {
			sources[fmt.Sprintf("local_cleanup_acceptance_%d_%d", i, j)] = evidence
		}
	}
	for i, source := range task.SourceRefs {
		sources[fmt.Sprintf("original_local_task_source_%d", i)] = source
	}

	e, err := execution.New(original.ProjectDir, hostBaselineEnvironment(original.HostDir))
	if err != nil {
		return err
	}
	git := func(args ...string) (string, error) {
		command := e.Command(ctx, original.ProjectDir, "git", append([]string{"--no-replace-objects"}, args...)...)
		command.Env = append(command.Env, "GIT_NO_LAZY_FETCH=1")
		out, err := command.Output()
		return strings.TrimSpace(string(out)), err
	}
	repo, err := git("rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || repo != checkout.Repo {
		return fmt.Errorf("archive recovery local cleanup original Git owner differs: %v", err)
	}
	head, err := git("show-ref", "--verify", "--hash", proof.Branch)
	if err != nil || head != identity.Head {
		return fmt.Errorf("archive recovery local cleanup retained branch head differs: %v", err)
	}
	tree, err := git("rev-parse", "--verify", "--end-of-options", head+"^{tree}")
	if err != nil || tree != identity.Tree {
		return fmt.Errorf("archive recovery local cleanup accepted commit tree differs: %v", err)
	}
	return nil
}
