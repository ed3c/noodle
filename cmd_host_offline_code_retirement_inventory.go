package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/execution"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
	"github.com/poteto/noodle/worktree/archive"
)

type offlineCodeTestNamespaceHold struct {
	Repository      string                             `json:"repository"`
	Namespace       string                             `json:"namespace"`
	ContextID       string                             `json:"context_id"`
	OriginalRequest loopruntime.SessionReadbackFileRef `json:"original_request"`
}

func (h *offlineCodeTestNamespaceHold) Error() string {
	return "foreign Test namespace HOLD; original archive preservation required: " + h.Namespace
}

type offlineCodeCheckoutArchive struct {
	Inventory archive.FileRef
	Policy    archive.FileRef
	Identity  archive.CheckoutIdentity
	Expected  worktree.CheckoutCandidate
	Operation string
}

func readOfflineInventoryRefs(refs []archive.FileRef) (map[string]archive.FileRef, error) {
	inventories := make(map[string]archive.FileRef, len(refs))
	for _, ref := range refs {
		var inventory archive.TestInventory
		observed, err := loopruntime.ReadSessionReadbackFile(ref.Path, &inventory)
		root := inventory.Origin.Repository
		if err != nil || archive.FileRef(observed) != ref || !filepath.IsAbs(root) || filepath.Clean(root) != root {
			return nil, errors.Join(errors.New("original offline Test Manager inventory FileRef differs"), err)
		}
		if _, seen := inventories[root]; seen {
			return nil, errors.New("duplicate offline Test Manager inventory for one checkout")
		}
		inventories[root] = ref
	}
	return inventories, nil
}

func sameOfflineInventoryRefs(plan offlineCodePlan, refs []archive.FileRef) bool {
	count := 0
	for _, task := range plan.Tasks {
		if task.CheckoutArchive == nil {
			continue
		}
		if !slices.Contains(refs, task.CheckoutArchive.Inventory) {
			return false
		}
		count++
	}
	return len(refs) == count
}

func readOfflineCheckoutArchive(ctx context.Context, task offlineCodeTask, tool, inventory archive.FileRef,
	preparation admission.PreparationSource, generation, namespace string) (*offlineCodeCheckoutArchive, error) {
	var roots []string
	if err := json.Unmarshal([]byte(preparation.Bindings["planned_roots"]), &roots); err != nil {
		return nil, errors.New("original offline checkout archive roots are unavailable")
	}
	policy, err := exitedArchivePolicyWithWorktrunk(preparation.Bindings, roots, &tool)
	if err != nil {
		return nil, err
	}
	app, err := offlineCheckoutArchiveOwner(task)
	if err != nil {
		return nil, err
	}
	path := task.Lease.Binding.WorktreePath
	name := filepath.Base(path)
	tree, err := codeOnlyGit(ctx, path, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return nil, err
	}
	row := &offlineCodeCheckoutArchive{Inventory: inventory, Policy: policy,
		Expected:  worktree.CheckoutCandidate{Head: task.SavedHead, Tree: strings.TrimSpace(string(tree)), Branch: "refs/heads/" + name},
		Operation: "offline-code-only-checkout/" + generation + "/" + task.Lease.ContextID}
	row.Identity, err = app.ReadCheckoutIdentity(path)
	if err != nil || row.Identity.Repo != app.CommonDir || row.Identity.Path != path ||
		filepath.Join(row.Identity.Registration, "soodles-test-requests.noindex") != namespace {
		return nil, errors.Join(errors.New("original offline checkout Test namespace identity differs"), err)
	}
	if err = app.CheckCompletedCheckoutInventory(ctx, name, row.Expected, row.Policy, row.Inventory); err != nil {
		return nil, err
	}
	return row, nil
}

func offlineCheckoutArchiveOwner(task offlineCodeTask) (*worktree.App, error) {
	project := task.Lease.Binding.ProjectDir
	e, err := execution.New(project, retirementGitEnvironment())
	if err != nil {
		return nil, err
	}
	app, err := worktree.NewAppWithExecution(e)
	if err != nil || app.Root != project || task.Control.ControlRoot != project {
		return nil, errors.Join(errors.New("original offline checkout archive Owner differs"), err)
	}
	return app, nil
}

func reclaimOfflineCheckoutArchive(ctx context.Context, task offlineCodeTask, tool archive.FileRef, present bool,
	storagePhase offlineCodeStoragePhase, verify func() error) (*archive.CheckoutReclamationEvidence, error) {
	preservation := task.CheckoutArchive
	if storagePhase == offlineCodeStoragePending {
		if verify == nil {
			return nil, errors.New("original offline checkout reclamation guard unavailable")
		}
		config, err := archive.LoadConfig(preservation.Policy.Path)
		if err != nil {
			return nil, err
		}
		var legacyTool *archive.FileRef
		if config.Worktrunk == nil {
			legacyTool = &tool
		} else if *config.Worktrunk != tool {
			return nil, errors.New("original offline checkout archive Worktrunk pin differs")
		}
		app, err := offlineCheckoutArchiveOwner(task)
		if err != nil {
			return nil, err
		}
		if err = verify(); err != nil {
			return nil, err
		}
		confirm := verify
		if !present {
			// An interrupted original removal can only finish from verified absence.
			confirm = nil
		}
		if err := app.ReclaimCompletedCheckoutWithInventory(ctx, filepath.Base(preservation.Identity.Path), preservation.Operation,
			preservation.Expected, preservation.Policy, preservation.Inventory, preservation.Identity, legacyTool, confirm); err != nil {
			return nil, err
		}
	}
	packet, err := archive.ReadCheckoutPacket(preservation.Policy, preservation.Operation)
	if err != nil || packet.Request.Identity != preservation.Identity || packet.Request.Inventory != preservation.Inventory {
		return nil, errors.Join(errors.New("original offline Test namespace archive differs"), err)
	}
	evidence, err := archive.ReadCheckoutReclamation(packet)
	return &evidence, err
}
