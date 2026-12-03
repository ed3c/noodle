package worktree

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/poteto/noodle/internal/execution"
	"github.com/poteto/noodle/worktree/archive"
)

func completedCheckoutFixture(t *testing.T) (*App, archive.FileRef) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("original lossless archive metadata requires macOS")
	}
	root, err := filepath.EvalSymlinks(setupTestRepo(t))
	if err != nil {
		t.Fatal(err)
	}
	app, err := NewAppWithExecution(execution.Capture(root))
	if err != nil {
		t.Fatal(err)
	}
	app.Quiet = true
	if err = app.Create("retained-candidate"); err != nil {
		t.Fatal(err)
	}
	path := WorktreePath(root, "retained-candidate")
	if err = os.WriteFile(filepath.Join(path, "result.txt"), []byte("accepted branch result\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGitIn(t, path, "add", "result.txt")
	runGitIn(t, path, "commit", "-m", "preserve accepted result on task branch")
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	codec, err := exec.LookPath("zstd")
	if err != nil {
		t.Fatal(err)
	}
	cfg := archive.Config{Roots: []string{filepath.Dir(path)}, ArchiveRoot: filepath.Join(base, "archive"), BlobRoot: filepath.Join(base, "cas"), StateDir: filepath.Join(base, "owner"), Codec: codec, MaxItems: 1, ItemTimeoutSeconds: 30}
	for _, dir := range []string{cfg.ArchiveRoot, cfg.BlobRoot, cfg.StateDir} {
		if err = os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.WriteFile(filepath.Join(cfg.StateDir, "owner.key"), []byte(strings.Repeat("k", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(base, "policy.json")
	if err = os.WriteFile(policy, raw, 0600); err != nil {
		t.Fatal(err)
	}
	hash, err := archive.FileHash(policy)
	if err != nil {
		t.Fatal(err)
	}
	return app, archive.FileRef{Path: policy, SHA256: hash}
}

func completedCheckoutCandidate(t *testing.T, app *App) CheckoutCandidate {
	t.Helper()
	path := WorktreePath(app.Root, "retained-candidate")
	id, err := app.ReadCheckoutIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := app.gitOutput("-C", path, "rev-parse", "HEAD^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	return CheckoutCandidate{Head: id.Head, Branch: id.Ref, Tree: tree}
}

func TestCompletedCheckoutPreservesBranchAndReleasesVerificationCopy(t *testing.T) {
	app, policy := completedCheckoutFixture(t)
	path := WorktreePath(app.Root, "retained-candidate")
	if err := os.WriteFile(filepath.Join(path, ".gitignore"), []byte("artifact\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGitIn(t, path, "add", ".gitignore")
	runGitIn(t, path, "commit", "-m", "declare ignored fixture evidence")
	if err := os.WriteFile(filepath.Join(path, "artifact"), []byte("irreplaceable ignored evidence"), 0600); err != nil {
		t.Fatal(err)
	}
	head, err := app.gitOutput("-C", path, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	expected := completedCheckoutCandidate(t, app)
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := app.ReadCheckoutIdentity(canonical)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.ReclaimArchiveCheckout(ctx, "retained-candidate", "local-archive", expected, policy, identity, true); err == nil ||
		!strings.Contains(err.Error(), "original pinned Worktrunk policy") {
		t.Fatalf("local archive checkout fell back to Git without Worktrunk: %v", err)
	}
	if _, err := archive.ReadCheckoutPacket(policy, "local-archive"); !os.IsNotExist(err) {
		t.Fatal("refusal created preservation effects", err)
	}
	if err := app.CompletedCheckout(ctx, "retained-candidate", "completed-operation", expected, policy, false); err != nil {
		t.Fatal("read-only readiness", err)
	}
	if _, err := archive.ReadCheckoutPacket(policy, "completed-operation"); !os.IsNotExist(err) {
		t.Fatal("inspect created preservation effects", err)
	}
	if err := app.CompletedCheckout(ctx, "retained-candidate", "completed-operation", expected, policy, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("checkout remains", err)
	}
	if after, err := app.gitOutput("rev-parse", "refs/heads/retained-candidate"); err != nil || after != head {
		t.Fatal("cleanup deleted or changed branch", after, head)
	}
	packet, err := archive.ReadCheckoutPacket(policy, "completed-operation")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Dir(packet.Recovery)); !os.IsNotExist(err) {
		t.Fatal("rebuildable verification copy still consumes space", err)
	}
	if _, err = archive.InspectCheckoutRemoval(packet); err != nil {
		t.Fatal("retained evidence cannot read known removal", err)
	}
	restoreRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(restoreRoot, "fresh-restore")
	if err = archive.RestoreCheckoutRecovery(packet, destination); err != nil {
		t.Fatal("retained pool/CAS no longer restores", err)
	}
	data, err := os.ReadFile(filepath.Join(destination, "checkout", "result.txt"))
	if err != nil || string(data) != "accepted branch result\n" {
		t.Fatal("restored accepted result differs", err)
	}
	data, err = os.ReadFile(filepath.Join(destination, "checkout", "artifact"))
	if err != nil || string(data) != "irreplaceable ignored evidence" {
		t.Fatal("ignored evidence was not restored", err)
	}
	if err = app.CompletedCheckout(ctx, "retained-candidate", "completed-operation", expected, policy, true); err != nil {
		t.Fatal("same operation did not read its known result", err)
	}
}

func TestCompletedCheckoutUsesPinnedWorktrunk(t *testing.T) {
	tool := os.Getenv("NOODLE_TEST_WORKTRUNK")
	if tool == "" {
		t.Skip("set NOODLE_TEST_WORKTRUNK to the pinned Worktrunk executable")
	}
	digest, err := archive.FileHash(tool)
	if err != nil {
		t.Fatal(err)
	}
	app, policy := completedCheckoutFixture(t)
	cfg, err := archive.LoadConfig(policy.Path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Worktrunk = &archive.FileRef{Path: tool, SHA256: strings.Repeat("0", 64)}
	setPin := func() {
		t.Helper()
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(policy.Path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if policy.SHA256, err = archive.FileHash(policy.Path); err != nil {
			t.Fatal(err)
		}
	}
	setPin()
	ctx := context.Background()
	const operation = "worktrunk-completed"
	const name = "retained-candidate"
	const link = ".claude/hooks"
	const target = "../.agents/hooks"
	const absentLink = ".claude/agents"
	const absentTarget = "../.agents/agents"
	path := WorktreePath(app.Root, name)
	for _, dir := range []string{".claude", ".agents/hooks"} {
		if err = os.MkdirAll(filepath.Join(path, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.WriteFile(filepath.Join(path, ".agents/hooks/evidence"), []byte("original hook data\n"), 0600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(path, link)
	if err = os.Symlink(target, linkPath); err != nil {
		t.Fatal(err)
	}
	linkMetadata, err := archive.ReadMetadata(linkPath)
	if err != nil {
		t.Fatal(err)
	}
	const attr = "com.noodle.fixture.original-link"
	const attrValue = "b3JpZ2luYWwgbGluayBldmlkZW5jZQ=="
	linkMetadata.Xattrs[attr] = attrValue
	if err = archive.ApplyMetadata(linkPath, linkMetadata, nil); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(absentTarget, filepath.Join(path, absentLink)); err != nil {
		t.Fatal(err)
	}
	runGitIn(t, path, "add", "--", ".agents/hooks/evidence", link, absentLink)
	runGitIn(t, path, "commit", "-m", "retain the original tracked internal links")
	expected := completedCheckoutCandidate(t, app)
	identity, err := app.ReadCheckoutIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = app.CompletedCheckout(ctx, name, operation, expected, policy, true); err == nil || !strings.Contains(err.Error(), "original Worktrunk executable differs") {
		t.Fatal("drift in original executable did not refuse", err)
	}
	if _, err = os.Stat(path); err != nil {
		t.Fatal("drift in original executable fell back to checkout removal", err)
	}
	if _, err = archive.ReadCheckoutPacket(policy, operation); !os.IsNotExist(err) {
		t.Fatal("refused pin began checkout preservation", err)
	}
	cfg.Worktrunk.SHA256 = digest
	setPin()
	if err = app.ReclaimArchiveCheckout(ctx, name, operation, expected, policy, identity, true); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("Worktrunk checkout remains", err)
	}
	if after, err := app.gitOutput("rev-parse", expected.Branch); err != nil || after != expected.Head {
		t.Fatal("Worktrunk cleanup did not retain the original branch", after, expected.Head, err)
	}
	packet, err := archive.ReadCheckoutPacket(policy, operation)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = archive.ReadCheckoutReclamation(packet); err != nil {
		t.Fatal("original Worktrunk removal or archive verification release remains unresolved", err)
	}
	entry := packet.Tree.Entries[link]
	if entry.Kind != "link" || entry.Target != target || entry.Mode != 0 || entry.Metadata.Xattrs[attr] != attrValue {
		t.Fatalf("archive did not preserve the original link tuple: %+v", entry)
	}
	if entry := packet.Tree.Entries[absentLink]; entry.Kind != "link" || entry.Target != absentTarget || entry.Mode != 0 {
		t.Fatalf("archive did not preserve the link to its originally absent leaf: %+v", entry)
	}
	if _, present := packet.Tree.Entries[".agents/agents"]; present {
		t.Fatal("archive materialized an originally absent leaf")
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	var fields []json.RawMessage
	if err = json.Unmarshal(raw, &fields); err != nil || len(fields) != 3 {
		t.Fatalf("archived link no longer fits the original reader's three-field tuple: %s %v", raw, err)
	}
	restoreRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(restoreRoot, "restore-tracked-link")
	if err = archive.RestoreCheckoutRecovery(packet, destination); err != nil {
		t.Fatal("removed checkout could not be restored from its archive", err)
	}
	restoredLink := filepath.Join(destination, "checkout", link)
	actual, err := os.Readlink(restoredLink)
	if err != nil || actual != target {
		t.Fatalf("restored original link text differs: %q %v", actual, err)
	}
	actual, err = os.Readlink(filepath.Join(destination, "checkout", absentLink))
	if err != nil || actual != absentTarget {
		t.Fatalf("restored link to the absent leaf differs: %q %v", actual, err)
	}
	if _, err = os.Lstat(filepath.Join(destination, "checkout", ".agents/agents")); !os.IsNotExist(err) {
		t.Fatalf("restored target changed from originally absent: %v", err)
	}
	restoredMeta, err := archive.ReadMetadata(restoredLink)
	if err != nil || restoredMeta.Xattrs[attr] != attrValue {
		t.Fatalf("restored original link metadata differs: %+v %v", restoredMeta, err)
	}
	if data, err := os.ReadFile(filepath.Join(destination, "checkout", ".agents/hooks/evidence")); err != nil ||
		string(data) != "original hook data\n" {
		t.Fatalf("restored original target data differs: %q %v", data, err)
	}
}

func TestCompletedCheckoutRestoresOriginalTestInventory(t *testing.T) {
	tool := os.Getenv("NOODLE_TEST_WORKTRUNK")
	if tool == "" {
		t.Skip("set NOODLE_TEST_WORKTRUNK to the pinned Worktrunk executable")
	}
	hash, err := archive.FileHash(tool)
	if err != nil {
		t.Fatal(err)
	}
	app, policy := completedCheckoutFixture(t)
	cfg, err := archive.LoadConfig(policy.Path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Worktrunk = &archive.FileRef{Path: tool, SHA256: hash}
	write := func(path string, data []byte) archive.FileRef {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		digest, err := archive.FileHash(path)
		if err != nil {
			t.Fatal(err)
		}
		return archive.FileRef{Path: path, SHA256: digest}
	}
	encode := func(value any) []byte {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	policy = write(policy.Path, encode(cfg))
	const name = "retained-candidate"
	const operation = "completed-with-test-inventory"
	checkout := WorktreePath(app.Root, name)
	identity, err := app.ReadCheckoutIdentity(checkout)
	if err != nil {
		t.Fatal(err)
	}
	expected := completedCheckoutCandidate(t, app)
	ns := filepath.Join(identity.Registration, "soodles-test-requests.noindex")
	request := strings.Repeat("b", 64)
	if err = os.MkdirAll(filepath.Join(ns, request), 0700); err != nil {
		t.Fatal(err)
	}
	receiptBytes := []byte(`{"original":"test result"}`)
	receipt := write(filepath.Join(ns, request, "receipt.json"), receiptBytes)
	inv := archive.TestInventory{Owner: "test-manager", Status: "observed", Namespace: ns,
		NamespaceObservation: "observed_present", Disposition: "PRESERVE", Next: json.RawMessage("null"),
		Files: []archive.FileRef{receipt}, Requests: []archive.TestRequestDisposition{{
			RequestID: request, State: "completed", Disposition: "PRESERVE", Receipt: &receipt,
		}}}
	inv.Origin.Repository, inv.Origin.GitDir, inv.Origin.CommonDir = checkout, identity.Registration, identity.Repo
	for _, path := range []string{filepath.Join(checkout, ".git"), filepath.Join(identity.Registration, "gitdir"), filepath.Join(identity.Registration, "commondir")} {
		digest, err := archive.FileHash(path)
		if err != nil {
			t.Fatal(err)
		}
		inv.Origin.BindingFiles = append(inv.Origin.BindingFiles, archive.FileRef{Path: path, SHA256: digest})
	}
	inventory := write(filepath.Join(filepath.Dir(policy.Path), "inventory.json"), encode(inv))
	ctx := context.Background()
	if err = app.CompletedCheckout(ctx, name, operation, expected, policy, true); err == nil || !strings.Contains(err.Error(), "Test namespace HOLD") {
		t.Fatal("legacy cleanup discarded the unqualified Test namespace", err)
	}
	write(receipt.Path, []byte("unexpected changed receipt"))
	if err = app.CheckCompletedCheckoutInventory(ctx, name, expected, policy, inventory); err == nil {
		t.Fatal("checkout accepted a drifted Test namespace")
	}
	if _, err = archive.ReadCheckoutPacket(policy, operation); !os.IsNotExist(err) {
		t.Fatal("read-only qualification created a preservation packet", err)
	}
	write(receipt.Path, receiptBytes)
	if err = app.CheckCompletedCheckoutInventory(ctx, name, expected, policy, inventory); err != nil {
		t.Fatal("exact current inventory was refused", err)
	}
	changedGuard := errors.New("original VM or lease evidence drifted")
	if err = app.ReclaimCompletedCheckoutWithInventory(ctx, name, operation, expected, policy, inventory, identity, nil, func() error {
		return changedGuard
	}); !errors.Is(err, changedGuard) {
		t.Fatal("checkout removal ignored the original final guard", err)
	}
	if _, err = os.Stat(checkout); err != nil {
		t.Fatal("guard refusal did not retain the original checkout", err)
	}
	var confirmed bool
	if err = app.ReclaimCompletedCheckoutWithInventory(ctx, name, operation, expected, policy, inventory, identity, nil, func() error {
		confirmed = true
		return nil
	}); err != nil || !confirmed {
		t.Fatal("original Worktrunk did not reclaim the archived checkout", err)
	}
	if err = app.CompletedCheckout(ctx, name, operation, expected, policy, false); err != nil {
		t.Fatal("original cleanup could not read the archived successor result", err)
	}
	packet, err := archive.ReadCheckoutPacket(policy, operation)
	if err != nil || packet.Request.Inventory != inventory {
		t.Fatal("archive lost the original inventory identity", err)
	}
	if _, err = archive.ReadCheckoutReclamation(packet); err != nil {
		t.Fatal("archive lacks terminal checkout closure", err)
	}
	restoreRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(restoreRoot, "test-namespace-restore")
	if err = archive.RestoreCheckoutRecovery(packet, destination); err != nil {
		t.Fatal(err)
	}
	restored, err := os.ReadFile(filepath.Join(destination, "registration", filepath.Base(ns), request, "receipt.json"))
	if err != nil || string(restored) != string(receiptBytes) {
		t.Fatalf("original receipt was not restored: %q %v", restored, err)
	}
}

func TestLegacyArchiveCheckoutUsesSuccessorWorktrunkWithoutChangingPolicy(t *testing.T) {
	tool := os.Getenv("NOODLE_TEST_WORKTRUNK")
	if tool == "" {
		t.Skip("set NOODLE_TEST_WORKTRUNK to the pinned Worktrunk executable")
	}
	digest, err := archive.FileHash(tool)
	if err != nil {
		t.Fatal(err)
	}
	app, policy := completedCheckoutFixture(t)
	before, err := os.ReadFile(policy.Path)
	if err != nil {
		t.Fatal(err)
	}
	const name, operation = "retained-candidate", "legacy-local-archive"
	checkout := WorktreePath(app.Root, name)
	identity, err := app.ReadCheckoutIdentity(checkout)
	if err != nil {
		t.Fatal(err)
	}
	expected := completedCheckoutCandidate(t, app)
	ctx := context.Background()
	if err = app.ReclaimLegacyArchiveCheckout(ctx, name, operation, expected, policy, identity,
		archive.FileRef{Path: tool, SHA256: strings.Repeat("0", 64)}); err == nil {
		t.Fatal("wrong tool digest was accepted or fell back to Git")
	}
	if _, err = archive.ReadCheckoutPacket(policy, operation); !os.IsNotExist(err) {
		t.Fatalf("unverified pin changed the archive owner: %v", err)
	}
	ref := archive.FileRef{Path: tool, SHA256: digest}
	if err = app.ReclaimLegacyArchiveCheckout(ctx, name, operation, expected, policy, identity, ref); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Lstat(checkout); !os.IsNotExist(err) {
		t.Fatalf("checkout remains after anchored Worktrunk removal: %v", err)
	}
	retained, err := app.gitOutput("rev-parse", expected.Branch)
	if err != nil || retained != expected.Head {
		t.Fatalf("original branch changed: %s %v", retained, err)
	}
	after, err := os.ReadFile(policy.Path)
	if err != nil || string(after) != string(before) {
		t.Fatalf("original frozen archive policy changed: %v", err)
	}
	packet, err := archive.ReadCheckoutPacket(policy, operation)
	if err != nil || packet.Request.Config != policy {
		t.Fatalf("retained archive changed policy identity: %+v %v", packet.Request.Config, err)
	}
	if _, err = archive.ReadCheckoutReclamation(packet); err != nil {
		t.Fatal("Worktrunk did not close original checkout evidence:", err)
	}
}

func TestCompletedCheckoutHoldsUnresolvedOwnersAndNativeConsumers(t *testing.T) {
	for _, reason := range []string{"consumer", "foreign-test", "dirty", "pinned", "legacy"} {
		t.Run(reason, func(t *testing.T) {
			app, policy := completedCheckoutFixture(t)
			path := WorktreePath(app.Root, "retained-candidate")
			expected := completedCheckoutCandidate(t, app)
			id, err := app.ReadCheckoutIdentity(path)
			if err != nil {
				t.Fatal(err)
			}
			switch reason {
			case "consumer":
				guard, err := app.AcquireCheckoutUse(context.Background(), path)
				if err != nil {
					t.Fatal(err)
				}
				defer guard.Close()
			case "foreign-test":
				err = os.Mkdir(filepath.Join(id.Registration, "soodles-test-requests.noindex"), 0700)
			case "dirty":
				err = os.WriteFile(filepath.Join(path, "result.txt"), []byte("unreviewed bytes"), 0600)
			case "pinned":
				runGitIn(t, app.Root, "worktree", "lock", path)
			case "legacy":
				err = os.Remove(filepath.Join(id.Registration, "noodle-incarnation.json"))
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = app.CompletedCheckout(context.Background(), "retained-candidate", "held-operation", expected, policy, true); err == nil {
				t.Fatal("unsafe checkout was removed")
			}
			if _, err = os.Stat(filepath.Join(path, "result.txt")); err != nil {
				t.Fatal("held data was removed", err)
			}
		})
	}
}

func TestCompletedCheckoutRecoversObservedRemovalWithoutReplayingPendingEffect(t *testing.T) {
	app, policy := completedCheckoutFixture(t)
	expected := completedCheckoutCandidate(t, app)
	path := WorktreePath(app.Root, "retained-candidate")
	id, err := app.ReadCheckoutIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	packet, err := archive.PrepareCheckout(archive.CheckoutRequest{Operation: "interrupted-removal", Identity: id, Config: policy})
	if err != nil {
		t.Fatal(err)
	}
	if err = archive.BeginCheckoutRemoval(packet); err != nil {
		t.Fatal(err)
	}
	if err = app.CompletedCheckout(context.Background(), "retained-candidate", "interrupted-removal", expected, policy, true); err == nil {
		t.Fatal("pending effect was replayed")
	}
	if _, err = os.Stat(path); err != nil {
		t.Fatal("unknown effect removed source", err)
	}
	// The original native command succeeds, but its acknowledgement is lost.
	runGitIn(t, app.Root, "worktree", "remove", "--", path)
	if err = app.CompletedCheckout(context.Background(), "retained-candidate", "interrupted-removal", expected, policy, true); err != nil {
		t.Fatal("known native absence could not reconcile original effect", err)
	}
	if _, err = archive.InspectCheckoutRemoval(packet); err != nil {
		t.Fatal("reconciled effect lost readback", err)
	}
}
