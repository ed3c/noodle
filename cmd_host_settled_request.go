package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/spf13/cobra"
)

func newHostSettledStatusCmd(app *App) *cobra.Command {
	var request string
	cmd := &cobra.Command{Use: "settled-status", Short: "Read an original settled request after its fenced Goal Host exits", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			result, err := readSettledHostRequest(cmd.Context(), app.projectDir, request, nativeEmptyHostRetirement())
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		}}
	cmd.Flags().StringVar(&request, "request-file", "", "Exact original accepted Host request")
	_ = cmd.MarkFlagRequired("request-file")
	return cmd
}

func readSettledHostRequest(ctx context.Context, project, requestFile string, native emptyHostRetirementNative) (hostResponse, error) {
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
	if _, err = loopruntime.ReadSessionReadbackFile(journalPath, &journal); err != nil ||
		journal.Phase != "prepared" && journal.Phase != "fenced" && journal.Phase != "retired" {
		return zero, errors.New("original Goal Host retirement journal is unavailable")
	}
	var intent emptyHostRetirementIntent
	intentPath := filepath.Join(owner.HostRoot, "empty-retirement-intent.json")
	ref, err = loopruntime.ReadSessionReadbackFile(intentPath, &intent)
	if err != nil || journal.Schema != 1 || intent.Schema != 1 || ref != journal.Intent ||
		intent.OwnersSHA == "" || intent.Selected.Goal != intent.Goal || intent.Selected.Root != owner.HostRoot ||
		intent.Generation.ID != owner.Current.HostInstanceID {
		return zero, errors.New("original Goal Host retirement intent differs from the request")
	}
	native.settled = true
	pool, generation, err := emptyRetirementPool(owner.HostRoot, intent.Selected, true)
	if err != nil || generation.ID != owner.Current.HostInstanceID {
		return zero, errors.Join(errors.New("original retired process generation changed"), err)
	}
	budget, err := native.budget(owner.HostRoot)
	if err != nil {
		return zero, err
	}
	settled, _, err := readSettledRetirementExit(ctx, owner.HostRoot, pool, generation, budget, native, intent, journal)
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
