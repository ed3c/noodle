package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/filex"
	"github.com/poteto/noodle/internal/lockfile"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
	"github.com/poteto/noodle/worktree/archive"
	"github.com/spf13/cobra"
)

type controlRetirementIntent struct {
	Schema   int                                `json:"schema"`
	Control  loopruntime.SessionReadbackFileRef `json:"control"`
	Goal     loopruntime.SessionReadbackFileRef `json:"goal"`
	Tool     loopruntime.SessionReadbackFileRef `json:"worktrunk"`
	Instance string                             `json:"host_instance_id"`
}

func newHostControlRetirementCmd() *cobra.Command {
	var goal, task, expected, tool, digest string
	var apply bool
	cmd := &cobra.Command{
		Use: "retire-control", Short: "Reclaim one proven unentered task control checkout and preparation",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			result, err := retireTaskControl(cmd.Context(), goal, task, expected, tool, digest, apply)
			if err != nil {
				result["error"] = err.Error()
			}
			if encodeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(result); encodeErr != nil {
				return encodeErr
			}
			return err
		},
	}
	cmd.Flags().StringVar(&goal, "goal-file", "", "Original immutable Goal source")
	cmd.Flags().StringVar(&task, "task-file", "", "Original immutable unentered task source")
	cmd.Flags().StringVar(&expected, "expected-host-instance", "", "Original Host instance from retirement readback")
	cmd.Flags().StringVar(&tool, "worktrunk", "", "Original absolute Worktrunk executable")
	cmd.Flags().StringVar(&digest, "worktrunk-sha256", "", "Expected Worktrunk executable digest")
	cmd.Flags().BoolVar(&apply, "apply", false, "Reclaim only after verifying the original task, branch and lease")
	for _, name := range []string{"goal-file", "task-file", "worktrunk", "worktrunk-sha256"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}

func retireTaskControl(ctx context.Context, goalFile, taskFile, expected, toolPath, digest string, apply bool) (map[string]any, error) {
	result := map[string]any{"schema": 1, "owner": "noodle.swap-manager", "status": "refused"}
	if apply && expected == "" || expected != "" && !validPoolID(expected) {
		return result, errors.New("original Host instance is missing or invalid")
	}
	goal, err := loopruntime.ReadSessionReadbackFile(goalFile, nil)
	if err != nil {
		return result, err
	}
	root, err := goalHostStateRoot(goalFile)
	if err != nil {
		return result, err
	}
	selection := goalSelectionPath(root, goal)
	if apply {
		lock, err := lockfile.Acquire(ctx, selection+".lock")
		if err != nil {
			return result, err
		}
		defer lock.Close()
	}
	selected, historical, err := readRetirementGoalSelection(root, goal, expected)
	if err != nil || (selected.Phase != "ready" && selected.Phase != "retired") {
		return result, errors.Join(errors.New("original task Goal selection differs"), err)
	}
	offline := selected.Phase == "retired" && retiredControlHost(selected.Root, expected)
	terminalOnly := historical && !offline
	if terminalOnly && apply {
		return result, errors.New("original historical task control is read-only until the Host exit is proven")
	}
	openBudget := preparationBudget
	if historical {
		openBudget = existingRetirementBudget
	}
	result, err = retireTaskControlForSelection(ctx, selected, taskFile, expected,
		loopruntime.SessionReadbackFileRef{Path: toolPath, SHA256: digest}, apply, terminalOnly, openBudget)
	if err == nil && terminalOnly && result["status"] != "retired" {
		result["status"], result["next"] = "refused", nil
		return result, errors.New("historical task control does not have a terminal retirement readback")
	}
	return result, err
}

func retiredControlHost(root, instance string) bool {
	if !validPoolID(instance) {
		return false
	}
	pool, err := readHostPool(root)
	generation := pool.Generations[instance]
	if err != nil || pool.Active != "" || generation.ID != instance || generation.State != "exited" || generation.SourceService != nil {
		return false
	}
	absent, err := generation.Process.GroupAbsent()
	if err != nil || !absent {
		return false
	}
	_, err = readResidentExitWitness(root, generation)
	return err == nil
}

func retireTaskControlForSelection(ctx context.Context, selected goalHostSelection, taskFile, expected string,
	tool loopruntime.SessionReadbackFileRef, apply, terminalOnly bool,
	openBudget func(string) (*admission.Budget, error)) (map[string]any, error) {
	result := map[string]any{"schema": 1, "owner": "noodle.swap-manager", "status": "refused"}
	if apply && terminalOnly {
		return result, errors.New("terminal task control proof is read-only")
	}
	currentTool, err := hostReadbackBinaryRef(tool.Path)
	if err != nil || currentTool != tool {
		return result, errors.Join(errors.New("original Worktrunk executable differs"), err)
	}
	goal := selected.Goal
	var task struct {
		GoalSource json.RawMessage `json:"goal_source"`
	}
	taskRef, err := loopruntime.ReadSessionReadbackFile(taskFile, &task)
	if err != nil {
		return result, errors.Join(errors.New("original task Goal differs"), err)
	}
	// Older task preparation used the task itself as its Goal.
	matchesGoal := taskRef == goal
	if task.GoalSource != nil {
		var source string
		err = json.Unmarshal(task.GoalSource, &source)
		matchesGoal = err == nil && source == goal.Path
	}
	if !matchesGoal {
		return result, errors.Join(errors.New("original task Goal differs"), err)
	}
	plan, err := worktree.PlanTaskControl(ctx, selected.Root, taskRef.Path)
	if err != nil {
		return result, err
	}
	directory := filepath.Dir(plan.ControlRoot)
	if filepath.Dir(directory) != filepath.Join(selected.Root, "controls") {
		return result, errors.New("original task control Host root differs")
	}
	if canonical, err := filepath.EvalSymlinks(directory); err != nil || canonical != directory {
		return result, errors.Join(errors.New("original task control directory differs"), err)
	}
	if apply {
		lock, err := lockfile.Acquire(ctx, filepath.Join(directory, "control.lock"))
		if err != nil {
			return result, err
		}
		defer lock.Close()
	}
	var control worktree.TaskControl
	controlRef, err := loopruntime.ReadSessionReadbackFile(filepath.Join(directory, "control.json"), &control)
	planned := plan
	planned.Status, planned.Preparation = "prepared", control.Preparation
	if err != nil || control != planned || !validPoolID(control.Preparation.ID) || control.Task.SHA256 != taskRef.SHA256 {
		return result, errors.Join(errors.New("original prepared task control differs"), err)
	}
	pool, err := readHostPool(selected.Root)
	if err != nil {
		return result, err
	}
	intentPath := admission.TaskPreparationRetirementPath(control.ControlRoot)
	var saved controlRetirementIntent
	_, err = loopruntime.ReadSessionReadbackFile(intentPath, &saved)
	fenced := err == nil
	if err != nil && !os.IsNotExist(err) {
		return result, err
	}
	instance := pool.Active
	offline := selected.Phase == "retired" && retiredControlHost(selected.Root, expected)
	if fenced && (selected.Phase == "retired" || !apply && selected.Phase == "retiring") {
		instance = saved.Instance
	} else if offline {
		instance = expected
	}
	generation, found := pool.Generations[instance]
	if !found || instance == "" || expected != "" && instance != expected ||
		(selected.Phase == "ready" && generation.State != "active") {
		return result, errors.New("original task control Host instance differs")
	}
	intent := controlRetirementIntent{1, controlRef, goal, tool, instance}
	if fenced && saved != intent {
		return result, errors.New("original task control retirement intent differs")
	}
	result["host_root"], result["host_instance_id"], result["preparation"] = selected.Root, instance, control.Preparation
	result["task"], result["branch"], result["commit"] = taskRef, control.Branch, control.Head
	exe, err := os.Executable()
	if err != nil {
		return result, err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return result, err
	}
	argv := []string{exe, "host", "retire-control", "--goal-file", goal.Path, "--task-file", taskRef.Path,
		"--worktrunk", tool.Path, "--worktrunk-sha256", tool.SHA256, "--expected-host-instance", instance}
	if openBudget == nil {
		return result, errors.New("original task control retirement budget unavailable")
	}
	budget, err := openBudget(directory)
	if err != nil {
		return result, err
	}
	bindings := map[string]string{"host_root": selected.Root, "control_root": control.ControlRoot,
		"repository": control.Repository, "head": control.Head, "goal_path": goal.Path, "goal_sha256": goal.SHA256,
		"task_path": taskRef.Path, "task_sha256": taskRef.SHA256, "execution_binary": generation.Binary + "/" + generation.SHA}
	held, err := budget.RetireTaskPreparation(control.Preparation, bindings, apply, func(held bool) error {
		fresh, err := readHostPool(selected.Root)
		if err != nil || fresh.Active != pool.Active || offline && !retiredControlHost(selected.Root, instance) {
			return errors.Join(errors.New("original task control Host preparation changed"), err)
		}
		for _, owner := range fresh.Owners {
			if owner.Original.ProjectDir == control.ControlRoot || owner.Current.ProjectDir == control.ControlRoot ||
				(owner.LastAdmission != nil && owner.LastAdmission.ProjectDir == control.ControlRoot) {
				return errors.New("original task control already has a Host owner")
			}
			for _, previous := range owner.Previous {
				if previous.ProjectDir == control.ControlRoot {
					return errors.New("original task control has prior Host execution")
				}
			}
		}
		if err = loopruntime.VerifySessionReadbackFiles(map[string]loopruntime.SessionReadbackFileRef{
			"task": taskRef, "goal": goal, "control": controlRef,
		}); err != nil {
			return err
		}
		if currentTool, err := hostReadbackBinaryRef(tool.Path); err != nil || currentTool != tool {
			return errors.Join(errors.New("original Worktrunk binary changed"), err)
		}
		if terminalOnly {
			if !fenced || held {
				return errors.New("original control checkout or preparation is still held")
			}
			return verifyRemovedTaskControlCheckout(ctx, control)
		}
		present, err := readRetiringControlCheckout(ctx, control, tool.Path)
		if err != nil {
			return err
		}
		if !held && (present || !fenced) || !present && !fenced || held && selected.Phase != "ready" && !offline {
			return errors.New("original task control lease or removal proof missing")
		}
		if held && present {
			if err = worktree.PreflightWorktrunkRemoval(ctx, archive.FileRef(tool), control.Repository, os.Environ()); err != nil {
				return err
			}
		}
		if !apply || !held {
			return nil
		}
		result["status"] = "unknown"
		result["next"] = map[string]any{"owner": "noodle.swap-manager", "operation": "task_control_retirement_readback", "argv": argv}
		if !present {
			return nil
		}
		if !fenced {
			raw, err := json.Marshal(intent)
			if err != nil {
				return err
			}
			if err = filex.WriteFileAtomicDurable(intentPath, raw); err != nil {
				return err
			}
		}
		if err = worktree.RemoveWithWorktrunk(ctx, tool.Path, control.Repository, control.ControlRoot, os.Environ()); err != nil {
			return err
		}
		if present, err = readRetiringControlCheckout(ctx, control, tool.Path); err != nil || present {
			return errors.Join(errors.New("original Worktrunk removal readback unresolved"), err)
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	if held && !apply {
		result["status"] = "eligible"
		result["next"] = map[string]any{"owner": "noodle.swap-manager", "operation": "task_control_retirement", "argv": append(argv, "--apply")}
		return result, nil
	}
	result["status"], result["lease_returned"], result["checkout_removed"], result["next"] = "retired", true, true, nil
	return result, nil
}

type retiredTaskControlEvidence struct {
	control, intent loopruntime.SessionReadbackFileRef
}

func retirementControlEntries(root string) ([]os.DirEntry, error) {
	directory := filepath.Join(root, "controls")
	physical, err := filepath.EvalSymlinks(directory)
	if os.IsNotExist(err) {
		if _, e := os.Lstat(directory); os.IsNotExist(e) {
			return nil, nil
		}
	}
	if err != nil || physical != directory {
		return nil, errors.Join(errors.New("original control custody directory differs"), err)
	}
	return os.ReadDir(directory)
}

func verifyControlReceiptDirectory(directory string) error {
	physical, err := filepath.EvalSymlinks(directory)
	if err != nil || physical != directory {
		return errors.Join(errors.New("original control receipt directory differs"), err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case "control.json", "control-retirement.json", "control.lock":
			info, err := entry.Info()
			if err == nil && info.Mode().IsRegular() {
				continue
			}
		}
		return fmt.Errorf("unresolved control entry %q", entry.Name())
	}
	return nil
}

func readRetiredTaskControls(ctx context.Context, selected goalHostSelection, pool hostPool, generation hostGeneration,
	native emptyHostRetirementNative) (map[string]retiredTaskControlEvidence, error) {
	if native.settled && len(pool.Owners) != 0 {
		return nil, nil
	}
	fail := func(err error) (map[string]retiredTaskControlEvidence, error) {
		return nil, fmt.Errorf("original empty Host has control or custody evidence: %w", err)
	}
	entries, err := retirementControlEntries(selected.Root)
	if err != nil {
		return fail(err)
	}
	read := make(map[string]retiredTaskControlEvidence, len(entries))
	for _, entry := range entries {
		directory := filepath.Join(selected.Root, "controls", entry.Name())
		if !entry.IsDir() {
			return fail(fmt.Errorf("unresolved control directory %q", entry.Name()))
		}
		if err = verifyControlReceiptDirectory(directory); err != nil {
			return fail(err)
		}
		var control worktree.TaskControl
		controlRef, err := loopruntime.ReadSessionReadbackFile(filepath.Join(directory, "control.json"), &control)
		if err != nil {
			return fail(err)
		}
		var intent controlRetirementIntent
		intentRef, err := loopruntime.ReadSessionReadbackFile(filepath.Join(directory, "control-retirement.json"), &intent)
		if err != nil {
			return fail(err)
		}
		if intent != (controlRetirementIntent{1, controlRef, selected.Goal, intent.Tool, generation.ID}) ||
			control.ControlRoot != filepath.Join(directory, "checkout") {
			return fail(errors.New("original control retirement intent differs"))
		}
		result, err := retireTaskControlForSelection(ctx, selected, control.Task.Path, generation.ID, intent.Tool, false, true, native.controlBudget)
		if err != nil {
			return fail(err)
		}
		if result["status"] != "retired" || result["lease_returned"] != true || result["checkout_removed"] != true || result["next"] != nil {
			return fail(errors.New("original control checkout or preparation is still held"))
		}
		read[directory] = retiredTaskControlEvidence{controlRef, intentRef}
	}
	if err := verifyRetiredTaskControlEvidence(selected.Root, read); err != nil {
		return fail(err)
	}
	return read, nil
}

// The expensive original readback has already run without the pool lock.
// Inside the Host fence, keep the exact control receipts and absent checkout.
func verifyRetiredTaskControlEvidence(root string, verified map[string]retiredTaskControlEvidence) error {
	if verified == nil {
		return nil
	}
	entries, err := retirementControlEntries(root)
	if err != nil {
		return err
	}
	if len(entries) != len(verified) {
		return errors.New("original control custody changed before Host retirement")
	}
	for _, entry := range entries {
		directory := filepath.Join(root, "controls", entry.Name())
		proof, ok := verified[directory]
		if !entry.IsDir() || !ok {
			return errors.New("original control custody changed before Host retirement")
		}
		if err = verifyControlReceiptDirectory(directory); err != nil {
			return err
		}
		if err = loopruntime.VerifySessionReadbackFiles(map[string]loopruntime.SessionReadbackFileRef{
			"control": proof.control, "control retirement": proof.intent,
		}); err != nil {
			return err
		}
	}
	return nil
}

func retirementControlGit(ctx context.Context, root string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = root
	return cmd.Output()
}

func verifyTaskControlCommit(ctx context.Context, control worktree.TaskControl) error {
	head, err := retirementControlGit(ctx, control.Repository, "show-ref", "--verify", "--hash", "refs/heads/"+control.Branch)
	if err != nil || strings.TrimSpace(string(head)) != control.Head {
		return errors.Join(errors.New("original task control branch or commit changed"), err)
	}
	return nil
}

// A historical receipt pins the previous tool bytes. Only a supervised
// retire-control call chooses an executable; terminal proof reads Git custody.
func verifyRemovedTaskControlCheckout(ctx context.Context, control worktree.TaskControl) error {
	if _, err := os.Lstat(control.ControlRoot); !os.IsNotExist(err) {
		return errors.Join(errors.New("original task control checkout is still present or unresolved"), err)
	}
	if err := verifyTaskControlCommit(ctx, control); err != nil {
		return err
	}
	raw, err := retirementControlGit(ctx, control.Repository, "worktree", "list", "--porcelain", "-z")
	if err != nil || !bytes.HasPrefix(raw, []byte("worktree ")) {
		return errors.Join(errors.New("original task control Git worktree inventory unavailable"), err)
	}
	for _, field := range strings.Split(string(raw), "\x00") {
		if field == "worktree "+control.ControlRoot || field == "branch refs/heads/"+control.Branch {
			return errors.New("original task control worktree or branch is still registered")
		}
	}
	return nil
}

func readRetiringControlCheckout(ctx context.Context, control worktree.TaskControl, tool string) (bool, error) {
	git := func(root string, args ...string) (string, error) {
		raw, err := retirementControlGit(ctx, root, args...)
		return strings.TrimSpace(string(raw)), err
	}
	branch := "refs/heads/" + control.Branch
	if err := verifyTaskControlCommit(ctx, control); err != nil {
		return false, err
	}
	_, err := os.Lstat(control.ControlRoot)
	present := err == nil
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if !present {
		return false, verifyRemovedTaskControlCheckout(ctx, control)
	}
	// A single checkout observation avoids Worktrunk's repository-wide
	// merge simulations. Git still supplies the duplicate registration check.
	const template = `{{ {"path":worktree_path,"branch":branch,"primary":primary_worktree_path} | tojson }}`
	var observed struct {
		Name, Template, Result string
	}
	var checkout struct {
		Path, Branch string
		Primary      json.RawMessage
	}
	var primary *string
	cmd := exec.CommandContext(ctx, tool, "-C", control.ControlRoot, "step", "eval", "--format", "json", template)
	if raw, err := cmd.Output(); err != nil || json.Unmarshal(raw, &observed) != nil ||
		observed.Name != "eval" || observed.Template != template || json.Unmarshal([]byte(observed.Result), &checkout) != nil ||
		checkout.Path != control.ControlRoot || checkout.Branch != control.Branch ||
		json.Unmarshal(checkout.Primary, &primary) != nil || primary != nil && (!filepath.IsAbs(*primary) || *primary == checkout.Path) {
		return false, errors.Join(errors.New("original Worktrunk path or branch readback unavailable"), err)
	}
	common, err := git(control.Repository, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return false, err
	}
	raw, err := retirementControlGit(ctx, control.Repository, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return false, err
	}
	rows := strings.Split(string(raw), "\x00\x00")
	if primary == nil {
		// Worktrunk reports no primary checkout when Git's first entry is
		// the bare common repository. Require Git to confirm that layout.
		first := strings.Split(rows[0], "\x00")
		if !filepath.IsAbs(common) || first[0] != "worktree "+common || !slices.Contains(first, "bare") {
			return false, errors.New("original Worktrunk primary checkout is missing without a bare Git common repository")
		}
	}
	matches := 0
	for _, row := range rows {
		fields := strings.Split(row, "\x00")
		hasPath := slices.Contains(fields, "worktree "+control.ControlRoot)
		hasBranch := slices.Contains(fields, "branch "+branch)
		if hasPath != hasBranch {
			return false, errors.New("original checkout path or branch registration changed")
		}
		if hasPath {
			matches++
		}
	}
	if matches != 1 {
		return false, errors.New("original task checkout requires one Git registration")
	}
	if canonical, err := filepath.EvalSymlinks(control.ControlRoot); err != nil || canonical != control.ControlRoot {
		return false, errors.Join(errors.New("original task control worktree path differs"), err)
	}
	for _, read := range []struct {
		args []string
		want string
	}{
		{[]string{"rev-parse", "--show-toplevel"}, control.ControlRoot},
		{[]string{"rev-parse", "HEAD"}, control.Head},
		{[]string{"symbolic-ref", "HEAD"}, branch},
		{[]string{"status", "--porcelain", "--untracked-files=all", "--ignored=matching"}, ""},
	} {
		if got, err := git(control.ControlRoot, read.args...); err != nil || got != read.want {
			return false, errors.Join(errors.New("original task control worktree identity or files changed"), err)
		}
	}
	read, err := git(control.ControlRoot, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || common != read {
		return false, errors.Join(errors.New("original task control Git owner differs"), err)
	}
	return true, nil
}
