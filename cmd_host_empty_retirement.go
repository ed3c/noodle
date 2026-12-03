package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/filex"
	"github.com/poteto/noodle/internal/lockfile"
	"github.com/poteto/noodle/internal/procx"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/spf13/cobra"
)

type emptyHostRetirementIntent struct {
	Schema         int                                `json:"schema"`
	Goal           loopruntime.SessionReadbackFileRef `json:"goal"`
	Selection      loopruntime.SessionReadbackFileRef `json:"selection_before"`
	Selected       goalHostSelection                  `json:"selected"`
	Generation     hostGeneration                     `json:"generation"`
	Native         procx.NativeIdentity               `json:"native"`
	Resources      loopruntime.SessionReadbackFileRef `json:"resources_before"`
	Inventory      loopruntime.SessionReadbackFileRef `json:"machine_before"`
	TemplatePolicy string                             `json:"template_policy"`
	SettledOwners  map[string]string                  `json:"settled_owners,omitempty"`
	OwnersSHA      string                             `json:"owners_sha256,omitempty"`
	ExitedBefore   bool                               `json:"exited_before,omitempty"`
}

type emptyHostRetirementJournal struct {
	Schema int                                `json:"schema"`
	Intent loopruntime.SessionReadbackFileRef `json:"intent"`
	Phase  string                             `json:"phase"`
}

type emptyHostRetirementNative struct {
	completedCLI          bool
	pinnedCLI             bool
	settled               bool
	expectedInstance      string
	expectedSettledCommit string
	rpc                   func(context.Context, string, hostRequest) (json.RawMessage, error)
	observe               func(int) (procx.NativeIdentity, error)
	budget                func(string) (*admission.Budget, error)
	controlBudget         func(string) (*admission.Budget, error)
	absent                func(procx.ProcessRecord) (bool, error)
	verify                func(map[string]loopruntime.SessionReadbackFileRef) error
}

func nativeEmptyHostRetirement() emptyHostRetirementNative {
	return emptyHostRetirementNative{
		rpc: nativeHostRPC, observe: procx.ObserveNativeIdentity,
		absent:        func(process procx.ProcessRecord) (bool, error) { return process.GroupAbsent() },
		budget:        func(root string) (*admission.Budget, error) { return existingRetirementBudget(root + "/resident") },
		controlBudget: existingRetirementBudget,
	}
}

func existingRetirementBudget(owner string) (*admission.Budget, error) {
	directory, err := admission.DefaultMachineCapacityDirectory()
	if err != nil {
		return nil, err
	}
	if _, err = loopruntime.ReadSessionReadbackFile(filepath.Join(directory, "capacity.json"), nil); err != nil {
		return nil, err
	}
	return preparationBudget(owner)
}

func newHostEmptyRetirementCmd() *cobra.Command {
	var goal, expected string
	var apply, settled bool
	cmd := &cobra.Command{Use: "retire-empty", Short: "Retire one proven unused Goal Host and return its original resident reservation", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("expected-host-instance") && expected == "" {
				return errors.New("original Host instance is missing")
			}
			root, err := goalHostStateRoot(goal)
			if err != nil {
				return err
			}
			native := nativeEmptyHostRetirement()
			native.settled, native.expectedInstance = settled, expected
			native.pinnedCLI = expected != ""
			result, err := retireEmptyGoalHost(cmd.Context(), root, goal, apply, native)
			if encodeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(result); encodeErr != nil {
				return encodeErr
			}
			return err
		}}
	cmd.Flags().StringVar(&goal, "goal-file", "", "Original immutable Goal source")
	cmd.Flags().StringVar(&expected, "expected-host-instance", "", "Original Host instance returned by readback")
	cmd.Flags().BoolVar(&apply, "apply", false, "Continue this original empty Host retirement; unknown effects are read back")
	cmd.Flags().BoolVar(&settled, "settled", false, "Allow terminal contexts only after their original worker settlements and archived commit refs are verified")
	_ = cmd.MarkFlagRequired("goal-file")
	return cmd
}

func retirementImmutableFile(path string, raw []byte) (loopruntime.SessionReadbackFileRef, error) {
	if before, err := os.ReadFile(path); err == nil {
		if !bytes.Equal(before, raw) {
			return loopruntime.SessionReadbackFileRef{}, errors.New("original empty retirement immutable source changed")
		}
	} else if !os.IsNotExist(err) {
		return loopruntime.SessionReadbackFileRef{}, err
	} else if err = filex.WriteFileAtomicDurable(path, raw); err != nil {
		return loopruntime.SessionReadbackFileRef{}, err
	}
	return loopruntime.ReadSessionReadbackFile(path, nil)
}

func sameEmptyRetirementSelection(before, current []byte) bool {
	decode := func(raw []byte) (map[string]any, error) {
		var value map[string]any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		err := decoder.Decode(&value)
		delete(value, "phase")
		return value, err
	}
	a, err := decode(before)
	if err != nil {
		return false
	}
	b, err := decode(current)
	return err == nil && reflect.DeepEqual(a, b)
}

func retirementGoalHistoryRow(fields map[string]json.RawMessage, root string) ([]json.RawMessage, int, error) {
	var previous []json.RawMessage
	if err := json.Unmarshal(fields["previous"], &previous); err != nil {
		return nil, -1, err
	}
	index := -1
	for i, raw := range previous {
		var row goalHostSelection
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, -1, err
		}
		if row.Root == root {
			if index != -1 {
				return nil, -1, errors.New("historical retirement Goal selection is ambiguous")
			}
			index = i
		}
	}
	if index == -1 {
		return nil, -1, errors.New("historical retirement Goal selection is missing")
	}
	return previous, index, nil
}

// The caller holds the Goal lock. Store and compare only the historical row
// so a retirement cannot replace the successor or change its operation.
func emptyRetirementSelectionPreimage(path, historicalRoot string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil || historicalRoot == "" {
		return raw, err
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	previous, index, err := retirementGoalHistoryRow(fields, historicalRoot)
	if err != nil {
		return nil, err
	}
	return previous[index], nil
}

func saveEmptyRetirementGoalPhase(path string, original []byte, historicalRoot, phase string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	current, row := raw, fields
	var previous []json.RawMessage
	var index int
	if historicalRoot != "" {
		previous, index, err = retirementGoalHistoryRow(fields, historicalRoot)
		if err != nil {
			return err
		}
		current = previous[index]
		row = nil
		if err = json.Unmarshal(current, &row); err != nil {
			return err
		}
		// A previously current preimage can also include older history. The
		// successor retains those rows separately; this retirement owns one row.
		var before map[string]json.RawMessage
		if err = json.Unmarshal(original, &before); err != nil {
			return err
		}
		delete(before, "previous")
		if original, err = json.Marshal(before); err != nil {
			return err
		}
	}
	if !sameEmptyRetirementSelection(original, current) {
		return errors.New("original empty retirement Goal selection changed")
	}
	row["phase"], _ = json.Marshal(phase)
	if historicalRoot != "" {
		if previous[index], err = json.Marshal(row); err != nil {
			return err
		}
		if fields["previous"], err = json.Marshal(previous); err != nil {
			return err
		}
	}
	raw, err = json.Marshal(fields)
	if err != nil {
		return err
	}
	return filex.WriteFileAtomicDurable(path, raw)
}

var errOriginalResidentPreparationMissing = errors.New("original resident preparation is missing")

func emptyRetirementPool(root string, selected goalHostSelection, settled bool) (hostPool, hostGeneration, error) {
	pool, err := readHostPool(root)
	if err != nil {
		return pool, hostGeneration{}, err
	}
	if len(pool.Generations) != 1 || !settled && len(pool.Owners) != 0 || len(pool.Queue) != 0 {
		return pool, hostGeneration{}, errors.New("empty retirement has other generations, requests or version queue")
	}
	for _, generation := range pool.Generations {
		if generation.SourceService != nil || generation.Binary != selected.Noodle.Path || generation.SHA != selected.Noodle.SHA256 ||
			generation.Process.PID <= 1 || generation.Process.SessionID != generation.ID || generation.Process.StartedAt.IsZero() {
			return pool, hostGeneration{}, errors.New("original empty resident identity is missing, foreign or protected")
		}
		if generation.Preparation == nil {
			return pool, generation, errOriginalResidentPreparationMissing
		}
		if *generation.Preparation != selected.Preparation {
			return pool, hostGeneration{}, errors.New("original empty resident preparation differs from the Goal selection")
		}
		if pool.Active != generation.ID && pool.Active != "" {
			return pool, generation, errors.New("original empty resident active identity changed")
		}
		if pool.Active == "" && generation.State != "retiring" && generation.State != "exiting" && generation.State != "exited" || pool.Active == generation.ID && generation.State != "active" {
			return pool, generation, errors.New("original empty resident phase is unknown")
		}
		if !settled || len(pool.Owners) == 0 {
			entries, readErr := os.ReadDir(filepath.Join(root, "openshell", "custody"))
			if readErr != nil && !os.IsNotExist(readErr) || len(entries) != 0 {
				return pool, generation, errors.New("original empty Host has custody evidence; retirement refused")
			}
		}
		return pool, generation, nil
	}
	return pool, hostGeneration{}, errors.New("original empty resident generation missing")
}

func residentRetirementResources(ctx context.Context, root string, generation hostGeneration, native emptyHostRetirementNative, completed bool) (json.RawMessage, procx.NativeIdentity, error) {
	raw, err := native.rpc(ctx, generation.Directory, hostRequest{Operation: "resources"})
	if err != nil {
		return raw, procx.NativeIdentity{}, err
	}
	var observed struct {
		Protocol     string          `json:"protocol"`
		Root         string          `json:"host_root"`
		Dir          string          `json:"host_dir"`
		PID          int             `json:"host_pid"`
		Instance     string          `json:"host_instance_id"`
		Binary       string          `json:"binary_path"`
		SHA          string          `json:"binary_sha256"`
		Contexts     *int            `json:"contexts"`
		Rolling      int             `json:"rolling_host_version"`
		RollingError string          `json:"rolling_error"`
		Source       json.RawMessage `json:"source_service"`
		Shutdown     *struct {
			Requested *bool `json:"requested"`
		} `json:"shutdown"`
		Residents *struct {
			Records []admission.Resident `json:"records"`
			Error   *string              `json:"error"`
		} `json:"residents"`
		Resources *admission.Snapshot `json:"resources"`
	}
	if err = json.Unmarshal(raw, &observed); err != nil {
		return raw, procx.NativeIdentity{}, err
	}
	if observed.Protocol != hostProtocol || observed.Root != root || observed.Dir != generation.Directory || observed.PID != generation.Process.PID || observed.Instance != generation.ID || observed.Binary != generation.Binary || observed.SHA != generation.SHA || observed.Contexts == nil || *observed.Contexts != 0 || observed.Rolling != 1 || observed.RollingError != "" || len(observed.Source) != 0 || observed.Shutdown == nil || observed.Shutdown.Requested == nil || *observed.Shutdown.Requested || observed.Residents == nil || observed.Residents.Error != nil || observed.Residents.Records == nil || !completed && len(observed.Residents.Records) != 0 || observed.Resources == nil {
		return raw, procx.NativeIdentity{}, errors.New("original empty Host resources are foreign, busy or unknown")
	}
	for _, resident := range observed.Residents.Records {
		if resident.State != "exited" || len(resident.Contexts) != 0 {
			return raw, procx.NativeIdentity{}, errors.New("original resident effects or consumers unresolved")
		}
		for _, consumer := range resident.ConsumerLeases {
			if consumer.State != "released" {
				return raw, procx.NativeIdentity{}, errors.New("original resident consumer lease unresolved")
			}
		}
	}
	resources := observed.Resources
	if resources.Allocations != 0 || resources.Active != 0 || resources.Residents != 0 || resources.UnresolvedResidents != 0 || resources.OwnedAllocations != 0 || resources.SharedQuota == nil || resources.SharedQuota.Error != "" || resources.SharedQuota.Allocations != 0 || resources.SharedQuota.Maximum != admission.DefaultWorkerLimit {
		return raw, procx.NativeIdentity{}, errors.New("original empty Host quota or consumers are not positively empty")
	}
	identity, err := native.observe(observed.PID)
	if err != nil || !identity.SameGeneration(identity) || identity.UID != os.Getuid() || identity.Zombie || identity.Stopped {
		return raw, identity, errors.New("original empty Host kernel identity unavailable")
	}
	return raw, identity, nil
}

func retireEmptyGoalHost(ctx context.Context, ownerRoot, goalFile string, apply bool, native emptyHostRetirementNative) (map[string]any, error) {
	result := map[string]any{"schema": 1, "owner": "Noodle.Host", "status": "refused", "effects": []string{}}
	fail := func(err error) (map[string]any, error) { result["error"] = err.Error(); return result, err }
	pinned := native.pinnedCLI
	if pinned {
		result["next"] = nil
	}
	if (pinned || native.expectedInstance != "") && !validPoolID(native.expectedInstance) {
		return fail(errors.New("original Host instance is invalid"))
	}
	goal, err := loopruntime.ReadSessionReadbackFile(goalFile, nil)
	if err != nil {
		return fail(err)
	}
	selectionPath := goalSelectionPath(ownerRoot, goal)
	selected, historical, err := readRetirementGoalSelection(ownerRoot, goal, native.expectedInstance)
	if err != nil {
		return fail(err)
	}
	if selected.Phase != "ready" && selected.Phase != "retiring" && selected.Phase != "retired" {
		return fail(errors.New("original Goal Host has an unresolved preparation"))
	}
	root := selected.Root
	var historicalRoot string
	if historical {
		historicalRoot = root
	}
	readExisting := pinned || historical || native.completedCLI
	if canonical, e := filepath.EvalSymlinks(root); e != nil || canonical != root || !filepath.IsAbs(root) {
		return fail(errors.New("original empty Host root is not canonical"))
	}
	result["goal"], result["host_root"] = goal, root
	executable := os.Args[0]
	if pinned {
		executable, err = os.Executable()
		if err != nil {
			return fail(err)
		}
		executable, err = filepath.EvalSymlinks(executable)
		if err != nil {
			return fail(err)
		}
	}
	args := []string{executable, "host", "retire-empty", "--goal-file", goal.Path}
	if pinned {
		args = append(args, "--expected-host-instance", native.expectedInstance)
	}
	if native.settled {
		result["owner"] = "noodle.swap-manager"
	}
	next := func(mutation bool) map[string]any {
		verb := "empty_host_retirement_readback"
		argv := append([]string{}, args...)
		if mutation {
			verb = "empty_host_retirement"
			argv = append(argv, "--apply")
		}
		if native.settled {
			argv = append(argv, "--settled")
		}
		return map[string]any{"owner": result["owner"], "operation": verb, "argv": argv}
	}
	if !readExisting {
		result["next"] = next(true)
	}
	journalPath, intentPath := filepath.Join(root, "empty-retirement.json"), filepath.Join(root, "empty-retirement-intent.json")
	var journal emptyHostRetirementJournal
	_, journalErr := loopruntime.ReadSessionReadbackFile(journalPath, &journal)
	if historical && (selected.Phase == "retired" && (journalErr != nil || journal.Phase != "retired" &&
		(!native.completedCLI || journal.Phase != "fenced")) ||
		selected.Phase == "retiring" && journalErr != nil) {
		return fail(errors.New("historical Host retirement journal is missing or differs"))
	}
	if journalErr != nil && !os.IsNotExist(journalErr) {
		return fail(journalErr)
	}
	var savedIntent emptyHostRetirementIntent
	if journalErr == nil {
		ref, e := loopruntime.ReadSessionReadbackFile(intentPath, &savedIntent)
		if e != nil || ref != journal.Intent || journal.Schema != 1 || savedIntent.Schema != 1 || savedIntent.Goal != goal ||
			savedIntent.Selected.Root != root || savedIntent.Generation.Preparation == nil ||
			journal.Phase != "prepared" && journal.Phase != "fenced" && journal.Phase != "retired" {
			return fail(errors.New("original empty retirement intent is missing, foreign or changed"))
		}
		if native.expectedInstance != "" && savedIntent.Generation.ID != native.expectedInstance {
			return fail(errors.New("original Host retirement generation changed"))
		}
		if native.settled != (savedIntent.OwnersSHA != "") {
			return fail(errors.New("original retirement mode differs"))
		}
		result["host_pid"], result["host_instance_id"] = savedIntent.Generation.Process.PID, savedIntent.Generation.ID
		original, e := os.ReadFile(savedIntent.Selection.Path)
		if e != nil || hostDigest(original) != savedIntent.Selection.SHA256 ||
			!matchesRetirementGoalSelection(original, selectionPath, selected, historical) {
			return fail(errors.New("original empty retirement Goal history changed"))
		}
		if apply && !readExisting {
			result["status"], result["effects_possible"] = "unknown", true
		}
	}
	resume := native.completedCLI && journalErr == nil && journal.Phase != "retired" &&
		(selected.Phase == "retiring" || selected.Phase == "retired")
	if !apply || readExisting && journalErr == nil && !resume {
		if journalErr == nil {
			if journal.Phase != "prepared" {
				budget, e := native.budget(root)
				if e != nil {
					return fail(e)
				}
				fence := admission.EmptyResidentRetirementFence{HostRoot: root, Generation: savedIntent.Generation.ID, Intent: admission.MachineSettlementFile(journal.Intent), Inventory: admission.MachineSettlementFile(savedIntent.Inventory)}
				closed, e := budget.ReadSettledResidentRetirement(*savedIntent.Generation.Preparation, fence, savedIntent.SettledOwners)
				if e != nil || journal.Phase == "retired" && !closed {
					return fail(errors.New("original empty retirement machine closure unavailable"))
				}
			}
			if pinned && journal.Phase == "retired" {
				witness, e := readPinnedEmptyRetirementExit(ctx, root, selected, savedIntent.Generation, native)
				if e != nil {
					return fail(e)
				}
				result["process_group_absent"], result["lease_returned"], result["resident_exit"] = true, true, witness
			}
			result["status"], result["journal"] = journal.Phase, journal
			if resume {
				pool, generation, e := emptyRetirementPool(root, selected, true)
				if e != nil {
					return fail(e)
				}
				budget, e := native.budget(root)
				if e != nil {
					return fail(e)
				}
				if _, commits, e := readSettledRetirementExit(ctx, root, pool, generation, budget, native, savedIntent, journal); e == nil &&
					checkSettledRetirementScope(pool.Owners, commits, native.expectedSettledCommit, true) == nil {
					result["resume_ready"], result["commits"] = true, commits
				}
			}
			if pinned && journal.Phase != "retired" {
				result["next"] = next(false)
			}
			return result, nil
		}
		pool, generation, e := emptyRetirementPool(root, selected, native.settled)
		if e != nil {
			if native.expectedInstance != "" && generation.ID == native.expectedInstance &&
				pool.Active == generation.ID && generation.State == "active" {
				result["host_pid"], result["host_instance_id"] = generation.Process.PID, generation.ID
			}
			return fail(fmt.Errorf("original empty Host is not an active unused generation: %w", e))
		}
		if pool.Active != generation.ID || generation.State != "active" || native.expectedInstance != "" && generation.ID != native.expectedInstance {
			return fail(errors.New("original empty Host is not an active unused generation"))
		}
		result["host_pid"], result["host_instance_id"] = generation.Process.PID, generation.ID
		if _, e := readRetiredTaskControls(ctx, selected, pool, generation, native); e != nil {
			return fail(e)
		}
		if _, _, _, e = observeRetirementResources(ctx, root, generation, native); e != nil {
			return fail(e)
		}
		if native.settled {
			budget, e := native.budget(root)
			if e != nil {
				return fail(e)
			}
			_, commits, e := readSettledRetirement(ctx, root, generation, pool.Owners, budget)
			if e != nil {
				return fail(e)
			}
			if e = checkSettledRetirementScope(pool.Owners, commits, native.expectedSettledCommit, false); e != nil {
				return fail(e)
			}
			result["commits"] = commits
		}
		result["status"] = "empty_actor_observed"
		if pinned {
			result["next"] = next(true)
		}
		return result, nil
	}
	goalLock, err := lockfile.Acquire(ctx, selectionPath+".lock")
	if err != nil {
		return fail(err)
	}
	defer func() { goalLock.Close() }()
	lockedSelection, lockedHistory, err := readRetirementGoalSelection(ownerRoot, goal, native.expectedInstance)
	if err != nil || lockedHistory != historical || !reflect.DeepEqual(lockedSelection, selected) {
		return fail(errors.New("original empty retirement Goal selection changed before admission"))
	}
	if resume {
		var current emptyHostRetirementJournal
		if _, e := loopruntime.ReadSessionReadbackFile(journalPath, &current); e != nil || current != journal {
			return retireEmptyGoalHost(ctx, ownerRoot, goalFile, false, native)
		}
	} else if readExisting {
		if _, err = os.Lstat(journalPath); err == nil {
			return retireEmptyGoalHost(ctx, ownerRoot, goalFile, false, native)
		} else if !os.IsNotExist(err) {
			return fail(err)
		}
	}
	initialPool, initialGeneration, err := emptyRetirementPool(root, selected, native.settled)
	if err != nil {
		return fail(err)
	}
	if native.expectedInstance != "" && initialGeneration.ID != native.expectedInstance {
		return fail(errors.New("original Host retirement generation changed"))
	}
	verifiedControls, err := readRetiredTaskControls(ctx, selected, initialPool, initialGeneration, native)
	if err != nil {
		return fail(err)
	}
	var initialResources json.RawMessage
	var initialIdentity procx.NativeIdentity
	var initialTemplatePolicy string
	var exitedBefore bool
	if journalErr != nil {
		reservation, e := loopruntime.ReadGoalOpenShellProfile(root)
		if e != nil || reservation.Profile != selected.Profile || reservation.Template != selected.Template {
			return fail(errors.New("original empty Host profile changed"))
		}
		initialTemplatePolicy = reservation.TemplatePolicySHA256
		binary, e := hostReadbackBinaryRef(selected.Noodle.Path)
		if e != nil || binary != selected.Noodle {
			return fail(errors.New("original empty Host binary changed"))
		}
		initialResources, initialIdentity, exitedBefore, e = observeRetirementResources(ctx, root, initialGeneration, native)
		if e != nil {
			return fail(e)
		}
	}
	poolLock, err := lockfile.Acquire(ctx, filepath.Join(root, "pool.lock"))
	if err != nil {
		return fail(err)
	}
	locked := true
	defer func() {
		if locked {
			poolLock.Close()
		}
	}()
	pool, generation, err := emptyRetirementPool(root, selected, native.settled)
	if err != nil {
		return fail(err)
	}
	if native.expectedInstance != "" && generation.ID != native.expectedInstance {
		return fail(errors.New("original Host retirement generation changed"))
	}
	if err = verifyRetiredTaskControlEvidence(root, verifiedControls); err != nil {
		return fail(err)
	}
	result["host_pid"], result["host_instance_id"] = generation.Process.PID, generation.ID
	budget, err := native.budget(root)
	if err != nil {
		return fail(err)
	}
	var contexts map[string]string
	var ownersSHA string
	if native.settled {
		var commits []string
		if resume {
			contexts, commits, err = readSettledRetirementExit(ctx, root, pool, generation, budget, native, savedIntent, journal)
		} else {
			contexts, commits, err = readSettledRetirement(ctx, root, generation, pool.Owners, budget)
		}
		if err != nil {
			return fail(err)
		}
		if err = checkSettledRetirementScope(pool.Owners, commits, native.expectedSettledCommit, true); err != nil {
			return fail(err)
		}
		ownersSHA, err = managedOwnersSHA(pool.Owners, "")
		if err != nil {
			return fail(err)
		}
		result["commits"] = commits
	}
	var intent emptyHostRetirementIntent
	if journalErr == nil {
		ref, e := loopruntime.ReadSessionReadbackFile(intentPath, &intent)
		if e != nil || ref != journal.Intent || journal.Schema != 1 || intent.Schema != 1 || intent.Goal != goal || intent.Selected.Root != root || intent.Generation.ID != generation.ID || intent.Generation.Process != generation.Process || intent.Generation.Binary != generation.Binary || intent.Generation.SHA != generation.SHA {
			return fail(errors.New("original empty retirement intent binding changed"))
		}
	} else {
		if pool.Active != generation.ID || generation.State != "active" || selected.Phase != "ready" {
			return fail(errors.New("original empty resident is not eligible for a new intent"))
		}
		before, e := emptyRetirementSelectionPreimage(selectionPath, historicalRoot)
		if e != nil {
			return fail(e)
		}
		result["status"], result["effects_possible"] = "unknown", true
		if pinned {
			result["next"] = next(false)
		}
		selection, e := retirementImmutableFile(filepath.Join(root, "empty-retirement-goal-before.json"), before)
		if e != nil {
			return fail(e)
		}
		resources, e := retirementImmutableFile(filepath.Join(root, "empty-retirement-resources-before.json"), initialResources)
		if e != nil {
			return fail(e)
		}
		snapshot := budget.Snapshot().MachineCapacity
		if snapshot == nil || snapshot.ReadbackSource == "" {
			return fail(errors.New("original machine inventory unavailable"))
		}
		machine, e := os.ReadFile(snapshot.ReadbackSource)
		if e != nil {
			return fail(e)
		}
		inventory, e := retirementImmutableFile(filepath.Join(root, "empty-retirement-machine-before.json"), machine)
		if e != nil {
			return fail(e)
		}
		intent = emptyHostRetirementIntent{Schema: 1, Goal: goal, Selection: selection, Selected: selected, Generation: generation, Native: initialIdentity, Resources: resources, Inventory: inventory, TemplatePolicy: initialTemplatePolicy, SettledOwners: contexts, OwnersSHA: ownersSHA, ExitedBefore: exitedBefore}
		encoded, e := json.Marshal(intent)
		if e != nil {
			return fail(e)
		}
		ref, e := retirementImmutableFile(intentPath, encoded)
		if e != nil {
			return fail(e)
		}
		journal = emptyHostRetirementJournal{1, ref, "prepared"}
		if err = saveEmptyHostRetirement(journalPath, journal); err != nil {
			return fail(err)
		}
	}
	if ownersSHA != intent.OwnersSHA {
		return fail(errors.New("original retirement owner history changed"))
	}
	if resume {
		result["status"], result["effects_possible"] = "unknown", true
	}
	before, err := os.ReadFile(intent.Selection.Path)
	if err != nil || hostDigest(before) != intent.Selection.SHA256 {
		return fail(errors.New("original empty retirement Goal preimage changed"))
	}
	if !resume && selected.Phase != "retired" {
		if err = verifyRetiredTaskControlEvidence(root, verifiedControls); err != nil {
			return fail(err)
		}
		result["status"], result["effects_possible"] = "unknown", true
		if err = saveEmptyRetirementGoalPhase(selectionPath, before, historicalRoot, "retiring"); err != nil {
			return fail(err)
		}
	}
	result["effects"] = []string{"original_goal_retirement_fence"}
	fence := admission.EmptyResidentRetirementFence{HostRoot: root, Generation: generation.ID, Intent: admission.MachineSettlementFile(journal.Intent), Inventory: admission.MachineSettlementFile(intent.Inventory)}
	verifyFenceSource := func(source admission.PreparationSource) error {
		if source.Bindings["host_root"] != root || source.Bindings["native_root"] != ownerRoot || source.Bindings["binary_path"] != generation.Binary || source.Bindings["binary_sha256"] != generation.SHA || source.Bindings["goal_path"] != goal.Path || source.Bindings["goal_sha256"] != goal.SHA256 || source.Bindings["template_path"] != selected.Template.Path || source.Bindings["template_sha256"] != selected.Template.SHA256 || source.Bindings["template_policy"] != intent.TemplatePolicy {
			return errors.New("original empty resident Goal source differs")
		}
		if selected.Operation != nil && (source.Bindings["operation_path"] != selected.Operation.Path || source.Bindings["operation_sha256"] != selected.Operation.SHA256) {
			return errors.New("original empty resident operation source differs")
		}
		verify := native.verify
		if verify == nil {
			verify = loopruntime.VerifySessionReadbackFiles
		}
		if err := verify(map[string]loopruntime.SessionReadbackFileRef{"goal": goal, "template": selected.Template, "binary": selected.Noodle, "profile": selected.Profile}); err != nil {
			return err
		}
		if intent.ExitedBefore {
			_, _, exited, err := observeRetirementResources(ctx, root, generation, native)
			if err != nil || !exited {
				return errors.New("original resident exit changed before fencing")
			}
			return nil
		}
		identity, e := native.observe(generation.Process.PID)
		if e != nil || !intent.Native.SameGeneration(identity) {
			return errors.New("original empty Host kernel generation changed before fencing")
		}
		return nil
	}
	if !resume {
		if err = budget.FenceSettledResidentPreparation(*generation.Preparation, fence, intent.SettledOwners, verifyFenceSource); err != nil {
			return fail(err)
		}
	}
	result["effects"] = []string{"original_goal_retirement_fence", "original_resident_machine_fence"}
	if pool.Active == generation.ID {
		pool.Active = ""
		generation.State = "retiring"
		if intent.ExitedBefore {
			generation.State = "exited"
		}
		pool.Generations[generation.ID] = generation
		encoded, e := json.MarshalIndent(pool, "", "  ")
		if e != nil {
			return fail(e)
		}
		if err = filex.WriteFileAtomicDurable(filepath.Join(root, "pool.json"), encoded); err != nil {
			return fail(err)
		}
	}
	result["effects"] = []string{"original_goal_retirement_fence", "original_resident_machine_fence", "original_host_routing_fence"}
	// Never wait on the actor while holding its pool lock: its regular socket
	// repair also needs that lock. The machine fence is already durable, so a
	// cached pre-fence attach cannot dispatch. Any owner it records remains
	// unknown and makes the next empty check refuse; it is never deleted.
	poolLock.Close()
	locked = false
	// The completed Host may close its socket before the kernel reports group
	// exit. EOF only permits waiting for the original terminal witness below.
	if !resume {
		if _, identity, e := residentRetirementResources(ctx, root, generation, native, native.settled); e == nil {
			if !intent.Native.SameGeneration(identity) {
				return fail(errors.New("original empty Host kernel generation changed"))
			}
		} else if absent, absenceErr := native.absent(generation.Process); absenceErr != nil ||
			!absent && (!native.completedCLI || !errors.Is(e, io.EOF)) {
			return fail(fmt.Errorf("original empty retirement barrier pending; only readback is legal: %w", e))
		}
	}
	if journal.Phase != "fenced" {
		journal.Phase = "fenced"
		if err = saveEmptyHostRetirement(journalPath, journal); err != nil {
			return fail(err)
		}
	}
	if native.completedCLI {
		// An already-fenced Host owns only its original row while it exits.
		goalLock.Close()
		goalLock = nil
	}
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		current, currentGeneration, e := emptyRetirementPool(root, selected, native.settled)
		if e != nil || current.Active != "" || currentGeneration.Process != generation.Process {
			return fail(errors.New("original empty retirement fenced pool changed"))
		}
		if native.settled {
			if sha, e := managedOwnersSHA(current.Owners, ""); e != nil || sha != intent.OwnersSHA {
				return fail(errors.New("original retirement owner history changed after fencing"))
			}
		}
		absent, absenceErr := native.absent(generation.Process)
		if absenceErr == nil && absent && currentGeneration.ResidentExit != nil {
			if goalLock == nil {
				goalLock, err = lockfile.Acquire(wait, selectionPath+".lock")
				if err != nil {
					return fail(err)
				}
				candidate, moved, e := readRetirementGoalSelection(ownerRoot, goal, generation.ID)
				if e != nil || candidate.Root != root || (candidate.Phase != "retiring" && candidate.Phase != "retired") ||
					!matchesRetirementGoalSelection(before, selectionPath, candidate, moved) {
					return fail(errors.New("original fenced retirement selection changed"))
				}
				var currentJournal emptyHostRetirementJournal
				if _, e = loopruntime.ReadSessionReadbackFile(journalPath, &currentJournal); e != nil || currentJournal != journal {
					observed, err := retireEmptyGoalHost(ctx, ownerRoot, goalFile, false, native)
					observed["effects"], observed["effects_possible"] = result["effects"], true
					return observed, err
				}
				if moved {
					historicalRoot = root
				}
				current, currentGeneration, e = emptyRetirementPool(root, candidate, true)
				if e != nil {
					return fail(e)
				}
				_, commits, e := readSettledRetirementExit(ctx, root, current, currentGeneration, budget, native, intent, journal)
				if e == nil {
					e = checkSettledRetirementScope(current.Owners, commits, native.expectedSettledCommit, true)
				}
				if e != nil {
					return fail(e)
				}
			}
			if err = verifyRetiredTaskControlEvidence(root, verifiedControls); err != nil {
				return fail(err)
			}
			if _, err = budget.ReadSettledResidentRetirement(*currentGeneration.Preparation, fence, intent.SettledOwners); err != nil {
				return fail(err)
			}
			if err = returnHostResidentResourcesWithGroupReadback(root, currentGeneration, budget, native.absent); err != nil {
				return fail(err)
			}
			if err = saveEmptyRetirementGoalPhase(selectionPath, before, historicalRoot, "retired"); err != nil {
				return fail(err)
			}
			journal.Phase = "retired"
			if err = saveEmptyHostRetirement(journalPath, journal); err != nil {
				return fail(err)
			}
			result["status"], result["journal"], result["next"] = "retired", journal, nil
			if pinned {
				result["process_group_absent"], result["lease_returned"], result["resident_exit"] = true, true, *currentGeneration.ResidentExit
			}
			result["effects"] = []string{"original_goal_retirement_fence", "original_resident_machine_fence", "original_host_routing_fence", "original_actor_exit_witness", "original_resident_reservation_returned"}
			return result, nil
		}
		select {
		case <-wait.Done():
			result["status"], result["journal"] = "unknown", journal
			return fail(errors.New("original empty retirement exit or witness pending; reservation retained"))
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func readPinnedEmptyRetirementExit(ctx context.Context, root string, selected goalHostSelection, original hostGeneration, native emptyHostRetirementNative) (loopruntime.SessionReadbackFileRef, error) {
	var empty loopruntime.SessionReadbackFileRef
	pool, generation, err := emptyRetirementPool(root, selected, native.settled)
	if err != nil || pool.Active != "" || selected.Phase != "retired" || generation.ID != original.ID ||
		generation.Process != original.Process || generation.Binary != original.Binary || generation.SHA != original.SHA {
		return empty, errors.New("original empty retirement pool no longer confirms the retired generation")
	}
	if _, err = readRetiredTaskControls(ctx, selected, pool, generation, native); err != nil {
		return empty, err
	}
	witness, err := readResidentExitWitness(root, generation)
	if err != nil {
		return empty, err
	}
	if native.absent == nil {
		return empty, errors.New("original empty Host process group reader is unavailable")
	}
	absent, err := native.absent(generation.Process)
	if err != nil || !absent {
		return empty, errors.New("original empty Host process group exit is unresolved")
	}
	return witness, nil
}

func saveEmptyHostRetirement(path string, journal emptyHostRetirementJournal) error {
	raw, err := json.Marshal(journal)
	if err != nil {
		return err
	}
	return filex.WriteFileAtomicDurable(path, raw)
}
