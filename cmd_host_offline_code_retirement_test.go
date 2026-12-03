package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/poteto/noodle/internal/admission"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree"
	"github.com/poteto/noodle/worktree/archive"
)

func TestOfflineCodeOnlyExternalRequestFlagsRequireExactFileRef(t *testing.T) {
	const path = "/fixture/owner/admission/host-request.json"
	prefix := []string{"--goal-file", "/fixture/goal", "--expected-host-instance", strings.Repeat("a", 32), "--code-only", "--offline"}
	hash := strings.Repeat("b", 64)
	for _, args := range [][]string{
		append(slices.Clone(prefix), "--offline-request-file", path),
		append(slices.Clone(prefix), "--offline-request-sha256", hash),
		append(slices.Clone(prefix), "--offline-request-file", "request.json", "--offline-request-sha256", hash),
		append(slices.Clone(prefix), "--offline-request-file", "/fixture/./request.json", "--offline-request-sha256", hash),
		append(slices.Clone(prefix[:len(prefix)-1]), "--offline-request-file", path, "--offline-request-sha256", hash),
	} {
		cmd := newHostCompletedRetirementCmd()
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "original native request requires an exact absolute FileRef") {
			t.Fatalf("args %v: %v", args, err)
		}
	}
}

func TestOfflineCodeOnlyTestInventoryFlagsAndSavedPlan(t *testing.T) {
	const path = "/fixture/test-preservation.json"
	digest := strings.Repeat("a", 64)
	prefix := []string{"--goal-file", "/fixture/goal", "--expected-host-instance", strings.Repeat("b", 32), "--code-only", "--offline"}
	for _, args := range [][]string{
		append(slices.Clone(prefix), "--test-inventory", path),
		append(slices.Clone(prefix), "--test-inventory-sha256", digest),
		append(slices.Clone(prefix), "--test-inventory", "relative.json", "--test-inventory-sha256", digest),
		append(slices.Clone(prefix[:len(prefix)-1]), "--test-inventory", path, "--test-inventory-sha256", digest),
	} {
		cmd := newHostCompletedRetirementCmd()
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "offline code-only Test Manager inventory") {
			t.Fatalf("args %v: %v", args, err)
		}
	}
	first := archive.FileRef{Path: path, SHA256: digest}
	second := archive.FileRef{Path: "/fixture/another-test-preservation.json", SHA256: strings.Repeat("c", 64)}
	plan := offlineCodePlan{Tasks: []offlineCodeTask{
		{CheckoutArchive: &offlineCodeCheckoutArchive{Inventory: first}},
		{CheckoutArchive: &offlineCodeCheckoutArchive{Inventory: second}},
		{},
	}}
	if !sameOfflineInventoryRefs(plan, []archive.FileRef{second, first}) {
		t.Fatal("saved plan does not recognize its original inventories")
	}
	for _, refs := range [][]archive.FileRef{{first}, {first, first}, {first, {Path: second.Path, SHA256: first.SHA256}}} {
		if sameOfflineInventoryRefs(plan, refs) {
			t.Fatalf("saved plan accepted changed Test inventory refs: %v", refs)
		}
	}
}

func TestOfflineCodeOnlyReclaimsAndResumesSignedTestNamespaceArchive(t *testing.T) {
	tool := os.Getenv("NOODLE_TEST_WORKTRUNK")
	if runtime.GOOS != "darwin" || tool == "" {
		t.Skip("original archive metadata and pinned Worktrunk are required")
	}
	dir := canonicalRetirementTemp(t)
	repo := filepath.Join(dir, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := codeOnlyGit(t.Context(), repo, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "preserve original code")
	checkout := worktree.WorktreePath(repo, "worker")
	task := offlineCodeTask{SavedHead: git("rev-parse", "HEAD"), Control: worktree.TaskControl{Repository: repo, ControlRoot: repo},
		Lease: admission.MachineSessionLease{ContextID: strings.Repeat("a", 32),
			Binding: &admission.MachineSessionBinding{ProjectDir: repo, WorktreePath: checkout}}}
	app, err := offlineCheckoutArchiveOwner(task)
	if err != nil {
		t.Fatal(err)
	}
	app.Quiet = true
	if err = app.Create("worker"); err != nil {
		t.Fatal(err)
	}
	identity, err := app.ReadCheckoutIdentity(checkout)
	if err != nil {
		t.Fatal(err)
	}
	namespace := filepath.Join(identity.Registration, "soodles-test-requests.noindex")
	if err = os.Mkdir(namespace, 0700); err != nil {
		t.Fatal(err)
	}
	var hold *offlineCodeTestNamespaceHold
	if _, err = readCodeOnlyCheckoutStatus(t.Context(), *task.Lease.Binding, task.Control, task.SavedHead, true); !errors.As(err, &hold) ||
		hold.Repository != checkout || hold.Namespace != namespace {
		t.Fatalf("original checkout did not report its exact Test namespace HOLD: %+v %v", hold, err)
	}

	fileRef := func(path string) archive.FileRef {
		t.Helper()
		ref, err := loopruntime.ReadSessionReadbackFile(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		return archive.FileRef(ref)
	}
	codecPath, err := exec.LookPath("zstd")
	if err != nil {
		t.Fatal(err)
	}
	codecPath, err = filepath.EvalSymlinks(codecPath)
	if err != nil {
		t.Fatal(err)
	}
	toolDigest, err := archive.FileHash(tool)
	if err != nil {
		t.Fatal(err)
	}
	toolRef, codec := archive.FileRef{Path: tool, SHA256: toolDigest}, fileRef(codecPath)
	config := archive.Config{Roots: []string{filepath.Dir(checkout)}, ArchiveRoot: filepath.Join(dir, "archive"),
		BlobRoot: filepath.Join(dir, "blobs"), StateDir: filepath.Join(dir, "owner"), Codec: codec.Path, Worktrunk: &toolRef,
		MaxItems: 1, ItemTimeoutSeconds: 30}
	for _, path := range []string{config.ArchiveRoot, config.BlobRoot, config.StateDir} {
		if err = os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.WriteFile(filepath.Join(config.StateDir, "owner.key"), []byte(strings.Repeat("k", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	policy, err := writeSelectedCodeFile(filepath.Join(dir, "policy.json"), config)
	if err != nil {
		t.Fatal(err)
	}
	inventory := archive.TestInventory{Owner: "test-manager", Status: "observed", Namespace: namespace,
		NamespaceObservation: "observed_empty", Disposition: "PRESERVE", Next: json.RawMessage("null")}
	inventory.Origin.Repository, inventory.Origin.GitDir, inventory.Origin.CommonDir = checkout, identity.Registration, identity.Repo
	for _, path := range []string{filepath.Join(checkout, ".git"), filepath.Join(identity.Registration, "gitdir"), filepath.Join(identity.Registration, "commondir")} {
		inventory.Origin.BindingFiles = append(inventory.Origin.BindingFiles, fileRef(path))
	}
	inv, err := writeSelectedCodeFile(filepath.Join(dir, "test-inventory.json"), inventory)
	if err != nil {
		t.Fatal(err)
	}
	prep := admission.PreparationSource{Bindings: map[string]string{"archive": policy.Path + "/" + policy.SHA256,
		"codec": codec.Path + "/" + codec.SHA256, "planned_roots": "[]"}}
	task.CheckoutArchive, err = readOfflineCheckoutArchive(t.Context(), task, toolRef, archive.FileRef(inv), prep, "original-host", namespace)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := writeSelectedCodeFile(filepath.Join(dir, "offline-code-only-intent.json"), map[string]string{"plan": "original"})
	if err != nil {
		t.Fatal(err)
	}
	var confirmations int
	first, err := reclaimOfflineCodeCheckout(t.Context(), intent, toolRef, dir, task, offlineCodeStoragePending, func() error {
		confirmations++
		return nil
	})
	if err != nil || confirmations != 2 {
		t.Fatalf("original archive reclamation did not recheck the offline guard: %d %v", confirmations, err)
	}
	readback, err := reclaimOfflineCodeCheckout(t.Context(), intent, toolRef, dir, task, offlineCodeStorageAbsent, nil)
	if err != nil || readback != first {
		t.Fatalf("signed Test namespace checkout did not resume without another effect: %+v %v", readback, err)
	}
	if head := git("rev-parse", "refs/heads/worker"); head != task.SavedHead {
		t.Fatalf("original branch changed: %s", head)
	}
}

func TestOfflineCodeOnlyExternalRequestMatchesSavedOwnerAndBytes(t *testing.T) {
	ref := loopruntime.SessionReadbackFileRef{Path: "/original/native/request.json", SHA256: strings.Repeat("a", 64)}
	plan := offlineCodePlan{Tasks: []offlineCodeTask{{
		Lease:   admission.MachineSessionLease{ContextID: "bound-context"},
		Sources: map[string]loopruntime.SessionReadbackFileRef{"original_request": ref},
	}}}
	exact := hostOwnerBinding{Request: ref, Current: hostReceipt{ContextID: "bound-context"}}
	if !offlineCodePlanContainsRequest(plan, exact) {
		t.Fatal("verified native request missing from its own saved plan")
	}
	moved := exact
	moved.Request.Path = "/different/native/request.json"
	drifted := exact
	drifted.Request.SHA256 = strings.Repeat("b", 64)
	foreign := exact
	foreign.Current.ContextID = "foreign-context"
	for _, binding := range []hostOwnerBinding{moved, drifted, foreign} {
		if offlineCodePlanContainsRequest(plan, binding) {
			t.Fatalf("foreign request FileRef was accepted: %+v", binding.Request)
		}
	}
}

func TestOfflineCodeOnlyReturnedQuotaRequiresExactExitedResident(t *testing.T) {
	plan := offlineCodePlan{
		Resident: admission.Resident{State: "exited", PID: 10, ProcessGroup: 10, Started: "original-start", Released: []string{"second", "first"}},
		Tasks: []offlineCodeTask{
			{Lease: admission.MachineSessionLease{ContextID: "first"}},
			{Lease: admission.MachineSessionLease{ContextID: "second"}},
		},
	}
	raw, err := json.Marshal(map[string]any{"schema": 3, "maximum": admission.DefaultWorkerLimit,
		"worker_admission_policy": admission.WorkerAdmissionPolicy, "leases": map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyOfflineCodeReturnedQuota(plan, raw); err != nil {
		t.Fatalf("original already-returned quota did not verify: %v", err)
	}
	for _, mutate := range []func(*offlineCodePlan){
		func(p *offlineCodePlan) { p.Resident.State = "running" },
		func(p *offlineCodePlan) { p.Resident.Contexts = []string{"first"} },
		func(p *offlineCodePlan) { p.Resident.Released = []string{"first"} },
		func(p *offlineCodePlan) { p.Resident.Released = []string{"first", "foreign"} },
		func(p *offlineCodePlan) { p.Resident.Released = []string{"first", "second", "second"} },
		func(p *offlineCodePlan) { p.Resident.ConsumerLeases = []admission.ResidentConsumer{{State: "active"}} },
	} {
		foreign := plan
		mutate(&foreign)
		if err := verifyOfflineCodeReturnedQuota(foreign, raw); err == nil {
			t.Fatalf("missing original exit or foreign residency matched: %+v", foreign.Resident)
		}
	}
	for _, malformed := range [][]byte{
		[]byte(strings.Replace(string(raw), `"leases":{}`, `"leases":{"foreign":{}}`, 1)),
		[]byte(strings.Replace(string(raw), `"leases":{}`, `"leases":null`, 1)),
		[]byte(strings.Replace(string(raw), `"leases":{}`, `"leases":{"foreign":{}},"leases":{}`, 1)),
	} {
		if err := verifyOfflineCodeReturnedQuota(plan, malformed); err == nil {
			t.Fatalf("unknown or allocated quota matched: %s", malformed)
		}
	}
}

func TestOfflineCodeOnlyOwnsOnlyTheStoppedSandboxInventory(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "openshell")
	owned := filepath.Join(dir, "vm", "sandboxes", "selected")
	if err := os.MkdirAll(owned, 0700); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{filepath.Join(owned, "stopped"): "stopped\n", filepath.Join(owned, "overlay.ext4"): "fixture", filepath.Join(dir, "gateway.db"): "fixture"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	plan := offlineCodePlan{Root: root, Instance: "fixture", Tasks: []offlineCodeTask{{Session: loopruntime.ColdCompletedSession{SandboxID: "selected"}}}}
	foreign := filepath.Join(dir, "vm", "sandboxes", "foreign")
	if err := os.Mkdir(foreign, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := reclaimOfflineCodeRuntime(plan, true); err == nil {
		t.Fatal("foreign sandbox was eligible for deletion")
	}
	if _, err := os.Stat(filepath.Join(owned, "overlay.ext4")); err != nil {
		t.Fatal("known storage was changed by refused plan", err)
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	unexpected := filepath.Join(owned, "archive.tar")
	if err := os.WriteFile(unexpected, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := reclaimOfflineCodeRuntime(plan, true); err == nil {
		t.Fatal("unverified data was eligible for deletion")
	}
	if err := os.Remove(unexpected); err != nil {
		t.Fatal(err)
	}
	if present, err := reclaimOfflineCodeRuntime(plan, false); err != nil || !present {
		t.Fatalf("stopped storage preview: %v %v", present, err)
	}
	if present, err := reclaimOfflineCodeRuntime(plan, true); err != nil || present {
		t.Fatalf("stopped storage retirement: %v %v", present, err)
	}
	if present, err := reclaimOfflineCodeRuntime(plan, true); err != nil || present {
		t.Fatalf("original retirement replay: %v %v", present, err)
	}
}

func TestOfflineCodeOnlyPathTypes(t *testing.T) {
	ids := map[string]bool{"selected": true}
	for _, test := range []struct {
		path string
		mode fs.FileMode
		want bool
	}{
		{"run/compute-driver.sock", fs.ModeSocket, true},
		{"run/arbitrary.sock", fs.ModeSocket, false},
		{"sandboxes/selected/overlay.ext4", fs.ModeSymlink, false},
		{"sandboxes/selected/proxy-tls/ca-bundle.pem", 0, true},
		{"sandboxes/selected/proxy-tls/another.pem", 0, false},
	} {
		if got := offlineCodeVMEntry(test.path, test.mode, ids); got != test.want {
			t.Errorf("%s of type %s: got %v", test.path, test.mode, got)
		}
	}
}

func TestOfflineCodeOnlyAcceptsOnlyOwnCustodyLock(t *testing.T) {
	const lock = "/native/openshell/custody/owner.lock"
	for _, test := range []struct {
		report string
		want   bool
	}{
		{"", true},
		{"p42\nf7\nn" + lock + "\n", true},
		{"p43\nf7\nn" + lock + "\n", false},
		{"p42\nf7\nn/native/openshell/gateway.db\n", false},
		{"p42\nf7\nn" + lock + "\nlsof: incomplete scan\n", false},
	} {
		if got := offlineCodeHandleScan(test.report, 42, lock); got != test.want {
			t.Errorf("unexpected open-file decision %v for %q", got, test.report)
		}
	}
}

func TestOfflineCodeResumeRequiresSameStorageOffer(t *testing.T) {
	for _, test := range []struct {
		name                   string
		offer, done            string
		storagePresent, staged bool
		wantPhase              offlineCodeStoragePhase
		wantError              bool
	}{
		{name: "first pass with storage", storagePresent: true, wantPhase: offlineCodeStoragePending},
		{name: "interrupted before removal", offer: "original", storagePresent: true, wantPhase: offlineCodeStoragePending},
		{name: "interrupted after staging", offer: "original", storagePresent: true, staged: true, wantPhase: offlineCodeStorageStaged},
		{name: "staged tree without an offer", storagePresent: true, staged: true, wantError: true},
		{name: "staged tree after removal checkpoint", offer: "original", done: "original", storagePresent: true, staged: true, wantError: true},
		{name: "removal completed before checkpoint", offer: "original", wantPhase: offlineCodeStorageAbsent},
		{name: "removal checkpoint saved before lease return", offer: "original", done: "original", wantPhase: offlineCodeStorageAbsent},
		{name: "absent storage without offer", wantError: true},
		{name: "stored completion without offer", done: "original", wantError: true},
		{name: "storage returned after checkpoint", offer: "original", done: "original", storagePresent: true, wantError: true},
		{name: "offer from another intent", offer: "different", wantError: true},
		{name: "completion from another intent", offer: "original", done: "different", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := canonicalRetirementTemp(t)
			intent, err := writeSelectedCodeFile(filepath.Join(dir, "offline-code-only-intent.json"), map[string]string{"plan": "original"})
			if err != nil {
				t.Fatal(err)
			}
			for _, checkpoint := range []struct{ kind, path string }{
				{test.offer, offlineCodeStorageOfferFile},
				{test.done, offlineCodeStorageDoneFile},
			} {
				if checkpoint.kind == "" {
					continue
				}
				source := intent
				if checkpoint.kind == "different" {
					source.SHA256 = strings.Repeat("c", 64)
				}
				if _, err := writeSelectedCodeFile(filepath.Join(dir, checkpoint.path), source); err != nil {
					t.Fatal(err)
				}
			}
			phase, err := offlineCodeStorageState(dir, intent, test.storagePresent, test.staged)
			if test.wantError {
				if err == nil {
					t.Fatalf("unverified storage state authorized continuation, phase %v", phase)
				}
			} else if err != nil || phase != test.wantPhase {
				t.Fatalf("storage continuation state = %v, %v; want %v", phase, err, test.wantPhase)
			}
		})
	}
}

func TestOfflineCodeResumeKeepsReappearedCheckoutAndRequiresExactBranch(t *testing.T) {
	dir := canonicalRetirementTemp(t)
	repo := filepath.Join(dir, "repo")
	project := filepath.Join(dir, "control")
	physical := filepath.Join(dir, "physical")
	for _, path := range []string{repo, project, physical} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(physical, filepath.Join(project, ".worktrees")); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...)
		cmd.Env = retirementGitEnvironment()
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	git("init", "-q", "-b", "main")
	commit := func(message string) string {
		t.Helper()
		git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", message)
		return git("rev-parse", "HEAD")
	}
	old := commit("original code")
	next := commit("advance main")
	checkout := filepath.Join(physical, "worker")
	git("worktree", "add", "-qb", "worker", checkout, old)
	task := offlineCodeTask{SavedHead: old, Control: worktree.TaskControl{Repository: repo, ControlRoot: project},
		Lease: admission.MachineSessionLease{ContextID: strings.Repeat("a", 32),
			Binding: &admission.MachineSessionBinding{ProjectDir: project, WorktreePath: checkout}}}
	if err := verifyOfflineCodeBranch(t.Context(), task); err != nil {
		t.Fatalf("exact original branch before checkout removal: %v", err)
	}
	const reappeared = "original offline checkout is present after VM removal"
	for _, phase := range []offlineCodeStoragePhase{offlineCodeStorageStaged, offlineCodeStorageAbsent} {
		if _, err := reclaimOfflineCodeCheckout(t.Context(), loopruntime.SessionReadbackFileRef{}, archive.FileRef{}, dir,
			task, phase, func() error { t.Fatal("resume attempted to prepare another Worktrunk effect"); return nil }); err == nil || err.Error() != reappeared {
			t.Fatalf("resuming phase %v should preserve a reappeared checkout: %v", phase, err)
		}
	}
	if _, err := os.Stat(checkout); err != nil {
		t.Fatalf("reappeared checkout should stay on disk: %v", err)
	}
	git("worktree", "remove", checkout)
	intent, err := writeSelectedCodeFile(filepath.Join(dir, "offline-code-only-intent.json"), map[string]string{"plan": "original"})
	if err != nil {
		t.Fatal(err)
	}
	readCheckout := func(phase offlineCodeStoragePhase) (loopruntime.SessionReadbackFileRef, error) {
		return reclaimOfflineCodeCheckout(t.Context(), intent, archive.FileRef{}, dir, task, phase, func() error {
			return errors.New("absent checkout reached the Worktrunk effect")
		})
	}
	if _, err := readCheckout(offlineCodeStorageAbsent); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("post-storage removal must require the existing checkout receipt: %v", err)
	}
	saved, err := readCheckout(offlineCodeStoragePending)
	if err != nil {
		t.Fatalf("lost checkout removal acknowledgment could not be independently read back: %v", err)
	}
	recovered, err := readCheckout(offlineCodeStorageAbsent)
	if err != nil || recovered != saved {
		t.Fatalf("exact original checkout receipt after storage removal: %+v, %v", recovered, err)
	}
	if err := verifyOfflineCodeBranch(t.Context(), task); err != nil {
		t.Fatalf("exact original branch after checkout removal: %v", err)
	}
	git("update-ref", "refs/heads/worker", next, old)
	if err := verifyOfflineCodeBranch(t.Context(), task); err == nil {
		t.Fatal("a branch advanced after the original removal was accepted")
	}
	git("update-ref", "-d", "refs/heads/worker", next)
	if err := verifyOfflineCodeBranch(t.Context(), task); err == nil {
		t.Fatal("a branch deleted after the original removal was accepted")
	}
}

func TestOfflineCodeResumeBindsOriginalWorkerResourceRoots(t *testing.T) {
	dir := canonicalRetirementTemp(t)
	host := filepath.Join(dir, "host")
	project := filepath.Join(host, "project")
	repo := filepath.Join(dir, "repo")
	storage := filepath.Join(dir, "storage")
	for _, path := range []string{project, repo, filepath.Join(storage, ".noodle")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(storage, ".noodle"), filepath.Join(project, ".noodle")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "git", "-C", repo, "init", "-q", "-b", "main")
	cmd.Env = retirementGitEnvironment()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	profile := loopruntime.OpenShellProfile{SourceSHA256: strings.Repeat("a", 64)}
	task := offlineCodeTask{Control: worktree.TaskControl{ControlRoot: project, Repository: repo}}
	roots := []string{host, project, filepath.Join(repo, ".git"), storage, dir}
	for _, check := range []struct {
		name, source string
		replaceIndex int
		replacement  string
		valid        bool
	}{
		{name: "original", source: profile.SourceSHA256, valid: true},
		{name: "different profile", source: strings.Repeat("b", 64)},
		{name: "different host", source: profile.SourceSHA256, replaceIndex: 0, replacement: dir},
		{name: "different Git root", source: profile.SourceSHA256, replaceIndex: 2, replacement: dir},
		{name: "different storage root", source: profile.SourceSHA256, replaceIndex: 3, replacement: dir},
		{name: "unclean root", source: profile.SourceSHA256, replaceIndex: 4, replacement: dir + "/../" + filepath.Base(dir)},
	} {
		t.Run(check.name, func(t *testing.T) {
			observed := slices.Clone(roots)
			if check.replacement != "" {
				observed[check.replaceIndex] = check.replacement
			}
			raw, err := json.Marshal(observed)
			if err != nil {
				t.Fatal(err)
			}
			preparation := admission.PreparationObservation{Source: admission.PreparationSource{Bindings: map[string]string{
				"profile": check.source, "planned_roots": string(raw),
			}}}
			bound, err := offlineCodeWorkerResourceRoots(t.Context(), host, profile, task, preparation)
			if check.valid && (err != nil || !slices.Equal(bound, roots)) || !check.valid && err == nil {
				t.Fatalf("original resource roots = %v, %v; valid=%t", bound, err, check.valid)
			}
		})
	}
}
