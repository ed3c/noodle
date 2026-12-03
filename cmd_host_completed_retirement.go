package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/filex"
	"github.com/poteto/noodle/internal/lockfile"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree/archive"
	"github.com/spf13/cobra"
)

func goalSelectionPath(root string, goal loopruntime.SessionReadbackFileRef) string {
	return filepath.Join(root, "goals", hostDigest([]byte(goal.Path+"\x00"+goal.SHA256))+".json")
}

func isRetirementHistory(root string, current, previous goalHostSelection) bool {
	if (previous.Schema != 1 && previous.Schema != 2) || previous.Goal != current.Goal || previous.Root == current.Root ||
		filepath.Dir(previous.Root) != filepath.Join(root, "h") || len(previous.Previous) != 0 {
		return false
	}
	canonical, err := filepath.EvalSymlinks(previous.Root)
	return err == nil && canonical == previous.Root
}

func readRetirementGoalSelection(root string, goal loopruntime.SessionReadbackFileRef, historicalInstance string) (goalHostSelection, bool, error) {
	var current goalHostSelection
	if _, err := loopruntime.ReadSessionReadbackFile(goalSelectionPath(root, goal), &current); err != nil || current.Goal != goal ||
		(current.Schema != 1 && current.Schema != 2) {
		return current, false, errors.New("original empty retirement Goal selection unavailable")
	}
	if historicalInstance == "" {
		return current, false, nil
	}
	var selected goalHostSelection
	for _, previous := range current.Previous {
		if !isRetirementHistory(root, current, previous) {
			continue
		}
		pool, err := readHostPool(previous.Root)
		if err != nil || pool.Generations[historicalInstance].ID != historicalInstance {
			continue
		}
		if selected.Root != "" {
			return current, false, errors.New("historical Host retirement generation is ambiguous")
		}
		selected = previous
	}
	if selected.Root == "" {
		return current, false, nil
	}
	if pool, err := readHostPool(current.Root); err == nil && pool.Generations[historicalInstance].ID == historicalInstance {
		return current, false, errors.New("historical Host retirement generation is also current")
	}
	return selected, true, nil
}

func matchesRetirementGoalSelection(original []byte, selectionPath string, selected goalHostSelection, historical bool) bool {
	if !historical {
		current, err := os.ReadFile(selectionPath)
		return err == nil && sameEmptyRetirementSelection(original, current)
	}
	// Goal replacement keeps the original selection, omitting its nested history.
	var before goalHostSelection
	if err := json.Unmarshal(original, &before); err != nil || before.Phase != "ready" {
		return false
	}
	before.Phase, before.Previous = selected.Phase, nil
	return reflect.DeepEqual(before, selected)
}

func retiringGoalHandoff(ownerRoot string, selected goalHostSelection) error {
	root := selected.Root
	if canonical, err := filepath.EvalSymlinks(root); err != nil || canonical != root || filepath.Dir(root) != filepath.Join(ownerRoot, "h") {
		return errors.New("original retiring Host root differs")
	}
	var journal emptyHostRetirementJournal
	if _, err := loopruntime.ReadSessionReadbackFile(filepath.Join(root, "empty-retirement.json"), &journal); err != nil ||
		journal.Schema != 1 || (journal.Phase != "prepared" && journal.Phase != "fenced") {
		return errors.New("original retiring Host journal is missing or differs")
	}
	var intent emptyHostRetirementIntent
	ref, err := loopruntime.ReadSessionReadbackFile(filepath.Join(root, "empty-retirement-intent.json"), &intent)
	if err != nil || ref != journal.Intent || intent.Schema != 1 || intent.Goal != selected.Goal {
		return errors.New("original retiring Host intent differs")
	}
	var before goalHostSelection
	ref, err = loopruntime.ReadSessionReadbackFile(filepath.Join(root, "empty-retirement-goal-before.json"), &before)
	if err != nil || ref != intent.Selection || before.Phase != "ready" || !reflect.DeepEqual(before, intent.Selected) {
		return errors.New("original retiring Goal preimage differs")
	}
	before.Phase = selected.Phase
	before.Previous, selected.Previous = nil, nil
	if !reflect.DeepEqual(before, selected) {
		return errors.New("original retiring Goal selection changed")
	}
	pool, generation, err := emptyRetirementPool(root, selected, intent.OwnersSHA != "")
	if err != nil || !sameRetirementGeneration(generation, intent.Generation) || journal.Phase == "fenced" && pool.Active != "" {
		return errors.Join(errors.New("original retiring Host generation differs"), err)
	}
	return nil
}

func newHostCompletedRetirementCmd() *cobra.Command {
	var goal, expected, expectedCommit, request, expectedAttempt, expectedSession string
	var worktrunkPath, worktrunkSHA, offlineRequestPath, offlineRequestSHA string
	var inventoryPaths, inventoryDigests []string
	var apply, machine, codeOnly, offline bool
	var expectedPlan string
	cmd := &cobra.Command{
		Use: "retire-completed", Short: "Retire one settled original Goal Host and reclaim its runtime storage", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var tool *archive.FileRef
			if cmd.Flags().Changed("worktrunk") || cmd.Flags().Changed("worktrunk-sha256") {
				if _, err := hex.DecodeString(worktrunkSHA); !codeOnly || machine || !filepath.IsAbs(worktrunkPath) ||
					len(worktrunkSHA) != 64 || err != nil || worktrunkSHA != strings.ToLower(worktrunkSHA) {
					return errors.New("code-only Worktrunk requires an absolute executable and exact SHA-256")
				}
				tool = &archive.FileRef{Path: worktrunkPath, SHA256: worktrunkSHA}
			}
			if cmd.Flags().Changed("request-file") && (!codeOnly || machine || !filepath.IsAbs(request)) {
				return errors.New("original code-only request requires an absolute native --request-file")
			}
			if (cmd.Flags().Changed("expected-attempt") || cmd.Flags().Changed("expected-session") || apply && request != "") &&
				(request == "" || !validCodeOnlyName(expectedAttempt) || !validCodeOnlyName(expectedSession)) {
				return errors.New("selected code-only apply requires the exact original attempt and session")
			}
			if machine && (goal != "" || expected != "" || apply || codeOnly) {
				return errors.New("machine readback cannot select a Goal, Host instance or apply retirement")
			}
			if offline && (!codeOnly || machine || request != "" || !validPoolID(expected)) ||
				(offline && apply || cmd.Flags().Changed("expected-plan-sha256")) && (!offline || !validOfflineRetirementDigest(expectedPlan)) {
				return errors.New("offline code-only retirement requires the original Host and an exact plan digest to apply")
			}
			var offlineRequest *loopruntime.SessionReadbackFileRef
			if cmd.Flags().Changed("offline-request-file") || cmd.Flags().Changed("offline-request-sha256") {
				if !offline || !filepath.IsAbs(offlineRequestPath) || filepath.Clean(offlineRequestPath) != offlineRequestPath ||
					!validOfflineRetirementDigest(offlineRequestSHA) {
					return errors.New("offline code-only original native request requires an exact absolute FileRef")
				}
				offlineRequest = &loopruntime.SessionReadbackFileRef{Path: offlineRequestPath, SHA256: offlineRequestSHA}
			}
			if len(inventoryPaths) != len(inventoryDigests) || len(inventoryPaths) != 0 && !offline {
				return errors.New("offline code-only Test Manager inventory requires paired paths and SHA-256 digests")
			}
			var inventories []archive.FileRef
			for i, path := range inventoryPaths {
				if !filepath.IsAbs(path) || filepath.Clean(path) != path || !validOfflineRetirementDigest(inventoryDigests[i]) {
					return errors.New("offline code-only Test Manager inventory requires an exact absolute FileRef")
				}
				inventories = append(inventories, archive.FileRef{Path: path, SHA256: inventoryDigests[i]})
			}
			if cmd.Flags().Changed("expected-settled-commit") &&
				(machine || codeOnly || !codeOnlyCommit.MatchString(expectedCommit)) {
				return errors.New("completed Host retirement requires an exact original settled commit")
			}
			if !machine && goal == "" {
				return errors.New("original --goal-file required for single Host retirement")
			}
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			exe, err = filepath.EvalSymlinks(exe)
			if err != nil {
				return err
			}
			if machine {
				roots, err := goalHostStateRoots()
				if err != nil {
					return err
				}
				result, err := readMachineHostRetirement(cmd.Context(), roots, exe, admission.ObserveVisibleProcesses, retireCompletedGoalHost)
				if err != nil {
					return err
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
			}
			root, err := goalHostStateRoot(goal)
			if err != nil {
				return err
			}
			var result map[string]any
			if codeOnly {
				if offline {
					result, err = retireOfflineCodeOnlyHost(cmd.Context(), root, goal, expected, exe, tool, offlineRequest, inventories, apply, expectedPlan)
				} else if request != "" {
					result, err = retireSelectedCodeOnlyHost(cmd.Context(), root, goal, expected, exe, request, expectedAttempt, expectedSession, tool, apply)
				} else {
					result, err = retireCodeOnlyHost(cmd.Context(), root, goal, expected, exe, tool, apply)
				}
				if err != nil {
					result["error"] = err.Error()
				}
			} else {
				native := nativeEmptyHostRetirement()
				native.expectedSettledCommit = expectedCommit
				result, err = retireCompletedGoalHost(cmd.Context(), root, goal, expected, exe, apply, native)
			}
			if encodeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(result); encodeErr != nil {
				return encodeErr
			}
			return err
		},
	}
	cmd.Flags().StringVar(&goal, "goal-file", "", "Original immutable Goal source")
	cmd.Flags().StringVar(&expected, "expected-host-instance", "", "Original Host instance returned by readback")
	cmd.Flags().StringVar(&expectedCommit, "expected-settled-commit", "", "Require a single original settlement with this commit")
	cmd.Flags().BoolVar(&apply, "apply", false, "Reclaim only after original worker and resident settlement is proven")
	cmd.Flags().BoolVar(&codeOnly, "code-only", false, "Retire the exact original local Host while preserving its branch")
	cmd.Flags().BoolVar(&offline, "offline", false, "Retire an original stopped Host from independently verified code and VM custody")
	cmd.Flags().StringVar(&offlineRequestPath, "offline-request-file", "", "Original native admission request for an external semantic source")
	cmd.Flags().StringVar(&offlineRequestSHA, "offline-request-sha256", "", "Exact SHA-256 of the original external native admission request")
	cmd.Flags().StringArrayVar(&inventoryPaths, "test-inventory", nil, "Exact original Test Manager inventory for a held offline checkout")
	cmd.Flags().StringArrayVar(&inventoryDigests, "test-inventory-sha256", nil, "Expected SHA-256 of each original Test Manager inventory")
	cmd.Flags().StringVar(&expectedPlan, "expected-plan-sha256", "", "Exact offline preview digest required for apply")
	cmd.Flags().StringVar(&request, "request-file", "", "Exact original native local task selection for code-only retirement")
	cmd.Flags().StringVar(&expectedAttempt, "expected-attempt", "", "Exact original code-only attempt from readback")
	cmd.Flags().StringVar(&expectedSession, "expected-session", "", "Exact original code-only session from readback")
	cmd.Flags().StringVar(&worktrunkPath, "worktrunk", "", "Exact Worktrunk executable for an original, clean code-only checkout")
	cmd.Flags().StringVar(&worktrunkSHA, "worktrunk-sha256", "", "Expected SHA-256 of the code-only Worktrunk executable")
	cmd.Flags().BoolVar(&machine, "machine", false, "Read visible Noodle memory and original owner retirement eligibility without applying effects")
	return cmd
}

func retireCompletedGoalHost(ctx context.Context, root, goalFile, expected, executable string, apply bool, native emptyHostRetirementNative) (map[string]any, error) {
	result := map[string]any{"schema": 1, "owner": "noodle.swap-manager", "status": "refused"}
	fail := func(err error) (map[string]any, error) {
		result["error"] = err.Error()
		if result["status"] == "refused" {
			delete(result, "next")
		}
		return result, err
	}
	if apply && expected == "" || expected != "" && !validPoolID(expected) {
		return fail(errors.New("original Host instance is missing or invalid"))
	}
	if native.expectedSettledCommit != "" && !codeOnlyCommit.MatchString(native.expectedSettledCommit) {
		return fail(errors.New("original settled commit is invalid"))
	}
	native.completedCLI, native.settled, native.expectedInstance = true, true, expected
	actor, err := retireEmptyGoalHost(ctx, root, goalFile, false, native)
	result["native_retirement"] = actor
	if err != nil {
		return fail(err)
	}
	hostRoot, rootOK := actor["host_root"].(string)
	instance, instanceOK := actor["host_instance_id"].(string)
	goal, goalOK := actor["goal"].(loopruntime.SessionReadbackFileRef)
	if !rootOK || !instanceOK || !goalOK || !validPoolID(instance) || expected != "" && expected != instance {
		return fail(errors.New("original completed Host identity changed"))
	}
	result["host_root"], result["host_instance_id"] = hostRoot, instance
	processes, err := admission.ObserveVisibleProcesses(ctx)
	if err != nil {
		return fail(err)
	}
	pid, _ := actor["host_pid"].(int)
	noodleProcesses := make([]admission.ProcessObservation, 0)
	for _, row := range processes {
		if row.PID != os.Getpid() && (row.PID == pid || isVisibleNoodle(row.Executable)) {
			noodleProcesses = append(noodleProcesses, row)
		}
	}
	result["process_inventory"] = map[string]any{"scope": "visible_noodle_processes", "processes": noodleProcesses}
	next := []string{executable, "host", "retire-completed", "--goal-file", goal.Path, "--expected-host-instance", instance}
	if native.expectedSettledCommit != "" {
		next = append(next, "--expected-settled-commit", native.expectedSettledCommit)
	}
	result["next"] = map[string]any{"owner": "noodle.swap-manager", "operation": "completed_host_retirement", "argv": append(slices.Clone(next), "--apply")}
	native.expectedInstance = instance

	phase := actor["status"]
	pending := phase == "prepared" || phase == "fenced"
	if pending && actor["resume_ready"] != true {
		result["status"] = "unknown"
		result["next"] = map[string]any{"owner": "noodle.swap-manager", "operation": "completed_host_retirement_readback", "argv": next}
		return result, nil
	}
	if phase == "empty_actor_observed" || pending {
		if !apply {
			result["status"], result["commits"] = "eligible", actor["commits"]
			return result, nil
		}
		result["status"] = "unknown"
		result["next"] = map[string]any{"owner": "noodle.swap-manager", "operation": "completed_host_retirement_readback", "argv": next}
		actor, err = retireEmptyGoalHost(ctx, root, goal.Path, true, native)
		result["native_retirement"] = actor
		if err != nil || actor["status"] != "retired" {
			return fail(errors.Join(errors.New("original Host retirement has an unresolved effect"), err))
		}
		phase = actor["status"]
	}
	if phase != "retired" {
		return fail(errors.New("original Host retirement has an unresolved phase"))
	}

	selectionPath := goalSelectionPath(root, goal)
	var goalLock *lockfile.Lock
	if apply {
		goalLock, err = lockfile.Acquire(ctx, selectionPath+".lock")
		if err != nil {
			return fail(err)
		}
		defer goalLock.Close()
		actor, err = retireEmptyGoalHost(ctx, root, goal.Path, false, native)
		if err != nil || actor["status"] != "retired" || actor["host_root"] != hostRoot {
			return fail(errors.Join(errors.New("original resident retirement readback differs"), err))
		}
	}
	selected, _, err := readRetirementGoalSelection(root, goal, instance)
	if err != nil || selected.Root != hostRoot || selected.Phase != "retired" {
		return fail(errors.Join(errors.New("original retired Goal selection changed"), err))
	}
	pool, generation, err := emptyRetirementPool(hostRoot, selected, true)
	if err != nil || pool.Active != "" || generation.ID != instance || generation.Process.PID != pid || generation.ResidentExit == nil {
		return fail(errors.Join(errors.New("original retired pool still has a producer or lacks an exit witness"), err))
	}
	if _, _, exited, err := observeRetirementResources(ctx, hostRoot, generation, native); err != nil || !exited {
		return fail(errors.Join(errors.New("original process group exit is unresolved"), err))
	}
	budget, err := native.budget(hostRoot)
	if err != nil {
		return fail(err)
	}
	_, commits, err := readSettledRetirement(ctx, hostRoot, generation, pool.Owners, budget)
	if err != nil {
		return fail(err)
	}
	if err = loopruntime.VerifyRetiredGoalVMStorage(hostRoot, selected.Profile, selected.Template); err != nil {
		return fail(err)
	}
	if err = checkSettledRetirementScope(pool.Owners, commits, native.expectedSettledCommit, apply); err != nil {
		return fail(err)
	}
	result["lease_returned"], result["process_group_absent"], result["commits"] = true, true, commits
	if apply {
		result["status"] = "unknown"
		result["next"] = map[string]any{"owner": "noodle.swap-manager", "operation": "completed_host_retirement_readback", "argv": next}
	}
	present, err := reclaimCompletedHostRuntime(hostRoot, instance, apply)
	if err != nil {
		return fail(err)
	}
	if present {
		result["status"] = "eligible"
		return result, nil
	}
	result["status"], result["runtime_disk_bytes"], result["next"] = "retired", 0, nil
	return result, nil
}

var bootstrapImage = regexp.MustCompile(`^sandbox-bootstrap-rootfs-ext4-v[0-9]+-openshell-[a-z0-9.-]+-guest-[a-f0-9]{64}-[a-f0-9]{64}$`)
var overlayVersion = regexp.MustCompile(`^sandbox-overlay-ext4-v[0-9]+$`)
var overlayImage = regexp.MustCompile(`^[1-9][0-9]*\.ext4$`)

// The only permitted contents are generated VM images, the bundled supervisor
// and empty driver directories. An old sandbox, staging file or unknown data is
// evidence to inspect, even after the resident lease has been returned.
func completedVMEntry(path string, directory bool) bool {
	parts := strings.Split(filepath.ToSlash(path), "/")
	switch len(parts) {
	case 1:
		return directory && slices.Contains([]string{"images", "host-runtime", "rootfs-tar-staging", "run", "sandboxes"}, parts[0])
	case 2:
		switch parts[0] {
		case "host-runtime":
			return !directory && parts[1] == "openshell-supervisor"
		case "images":
			if directory {
				return parts[1] == "overlay-templates" || parts[1] == "preparations" || bootstrapImage.MatchString(parts[1])
			}
			return parts[1] == "preparation.lock"
		}
	case 3:
		return parts[0] == "images" && (parts[1] == "overlay-templates" && directory && overlayVersion.MatchString(parts[2]) ||
			bootstrapImage.MatchString(parts[1]) && !directory && parts[2] == "rootfs.ext4")
	case 4:
		return parts[0] == "images" && parts[1] == "overlay-templates" && overlayVersion.MatchString(parts[2]) &&
			!directory && overlayImage.MatchString(parts[3])
	}
	return false
}

func checkCompletedVMTree(root *os.Root, name string) (bool, error) {
	info, err := root.Lstat(name)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil || !info.IsDir() {
		return false, errors.Join(fmt.Errorf("original VM storage is not a directory: %s", name), err)
	}
	tree, err := root.OpenRoot(name)
	if err != nil {
		return false, err
	}
	defer tree.Close()
	return true, fs.WalkDir(tree.FS(), ".", func(path string, item fs.DirEntry, err error) error {
		if err != nil || path == "." {
			return err
		}
		if !item.IsDir() && !item.Type().IsRegular() || !completedVMEntry(path, item.IsDir()) {
			return fmt.Errorf("original VM storage has unknown or retained content: %s", path)
		}
		return nil
	})
}

func reclaimCompletedHostRuntime(hostRoot, instance string, apply bool) (bool, error) {
	return reclaimHostRuntimeWithInventory(hostRoot, instance, apply, checkCompletedVMTree)
}

func reclaimHostRuntimeWithInventory(hostRoot, instance string, apply bool, check func(*os.Root, string) (bool, error)) (bool, error) {
	dir := filepath.Join(hostRoot, "openshell")
	if canonical, err := filepath.EvalSymlinks(dir); err != nil || canonical != dir {
		return false, errors.Join(errors.New("original OpenShell runtime root changed"), err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false, err
	}
	defer root.Close()
	staged := ".vm-retiring-" + instance
	vm, err := check(root, "vm")
	if err != nil {
		return false, err
	}
	quarantine, err := check(root, staged)
	if err != nil {
		return false, err
	}
	if vm && quarantine {
		return false, errors.New("original VM runtime and its retirement staging both exist")
	}
	var gatewayFiles []string
	for _, name := range []string{"gateway.db-shm", "gateway.db-wal", "gateway.db"} {
		info, err := root.Lstat(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return false, errors.Join(fmt.Errorf("original OpenShell runtime database differs: %s", name), err)
		}
		gatewayFiles = append(gatewayFiles, name)
	}
	if !apply || !vm && !quarantine && len(gatewayFiles) == 0 {
		return vm || quarantine || len(gatewayFiles) != 0, nil
	}
	if vm {
		if err = root.Rename("vm", staged); err != nil {
			return false, err
		}
		if err = filex.SyncDir(dir); err != nil {
			return false, err
		}
		quarantine = true
	}
	if quarantine {
		if _, err = check(root, staged); err != nil {
			return false, err
		}
		if err = root.RemoveAll(staged); err != nil {
			return false, err
		}
	}
	for _, name := range gatewayFiles {
		if err = root.Remove(name); err != nil {
			return false, err
		}
	}
	if err = filex.SyncDir(dir); err != nil {
		return false, err
	}
	return reclaimHostRuntimeWithInventory(hostRoot, instance, false, check)
}
