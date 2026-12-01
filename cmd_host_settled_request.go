package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/poteto/noodle/internal/admission"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/spf13/cobra"
)

func newHostSettledStatusCmd(app *App) *cobra.Command {
	var request string
	cmd := &cobra.Command{Use: "settled-status", Short: "Read an original settled request after its Goal Host has retired", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			result, err := readSettledHostRequest(cmd.Context(), app.projectDir, request)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		}}
	cmd.Flags().StringVar(&request, "request-file", "", "Exact original accepted Host request")
	_ = cmd.MarkFlagRequired("request-file")
	return cmd
}

func readSettledHostRequest(ctx context.Context, project, requestFile string) (hostResponse, error) {
	var zero hostResponse
	owner, err := readHostOwnerBinding(requestFile)
	if err != nil {
		return zero, err
	}
	var request hostRequestBinding
	ref, err := loopruntime.ReadSessionReadbackFile(requestFile, &request)
	project, pathErr := filepath.EvalSymlinks(project)
	if err != nil || pathErr != nil || ref != owner.Request || request.Status != "accepted" ||
		project != owner.Current.ProjectDir || owner.Current.ContextState != "detached" {
		return zero, errors.New("original settled request differs from the detached execution")
	}
	var journal emptyHostRetirementJournal
	journalPath := filepath.Join(owner.HostRoot, "empty-retirement.json")
	if _, err = loopruntime.ReadSessionReadbackFile(journalPath, &journal); err != nil || journal.Phase != "retired" {
		return zero, errors.New("original Goal Host retirement is not proven")
	}
	var intent emptyHostRetirementIntent
	intentPath := filepath.Join(owner.HostRoot, "empty-retirement-intent.json")
	ref, err = loopruntime.ReadSessionReadbackFile(intentPath, &intent)
	if err != nil || journal.Schema != 1 || intent.Schema != 1 || ref != journal.Intent ||
		intent.OwnersSHA == "" || intent.Selected.Goal != intent.Goal || intent.Selected.Root != owner.HostRoot ||
		intent.Generation.ID != owner.Current.HostInstanceID {
		return zero, errors.New("original Goal Host retirement intent differs from the request")
	}
	native := nativeEmptyHostRetirement()
	native.settled = true
	pool, generation, err := emptyRetirementPool(owner.HostRoot, intent.Selected, true)
	if err != nil || pool.Active != "" || generation.ID != owner.Current.HostInstanceID {
		return zero, errors.Join(errors.New("original retired process generation changed"), err)
	}
	if _, _, exited, err := observeRetirementResources(ctx, owner.HostRoot, generation, native); err != nil || !exited {
		return zero, errors.Join(errors.New("original process exit is not proven"), err)
	}
	budget, err := native.budget(owner.HostRoot)
	if err != nil {
		return zero, err
	}
	ownerSHA, err := managedOwnersSHA(pool.Owners, "")
	if err != nil || ownerSHA != intent.OwnersSHA {
		return zero, errors.Join(errors.New("original retirement owner history changed"), err)
	}
	fence := admission.EmptyResidentRetirementFence{HostRoot: owner.HostRoot, Generation: generation.ID,
		Intent: admission.MachineSettlementFile(journal.Intent), Inventory: admission.MachineSettlementFile(intent.Inventory)}
	closed, err := budget.ReadSettledResidentRetirement(*generation.Preparation, fence, intent.SettledOwners)
	if err != nil || !closed {
		return zero, errors.Join(errors.New("original resident reservation closure is not proven"), err)
	}
	settled, _, err := readSettledRetirement(ctx, owner.HostRoot, generation, pool.Owners, budget)
	if err != nil || settled[owner.Current.ContextID] != project {
		return zero, errors.Join(errors.New("original worker settlement or commit is not proven"), err)
	}
	if err = loopruntime.VerifySessionReadbackFiles(owner.Sources); err != nil {
		return zero, err
	}
	result := hostReceiptResult(owner.Current)
	result.OwnerBinding = owner
	return result, nil
}
