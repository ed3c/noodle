package runtime

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/NVIDIA/OpenShell/sdk/go/proto/openshellv1"
	"google.golang.org/protobuf/proto"
)

func TestColdCompletedSetVerifiesAllStoppedVMs(t *testing.T) {
	r, binding, fixture, storage := retirementRuntimeFixture(t, "completed")
	older, _, err := ReadColdCompletedSession(r.config.RuntimeDir, r.config.ContextID, binding)
	if err != nil {
		t.Fatal(err)
	}
	first := fixture.owner.custody.Snapshot().Records[0]
	second := first
	second.Task.SessionID = "second-session"
	second.Task.AttemptID = "second-attempt"
	second.Worker.Identity.SessionID = second.Task.SessionID
	second.Worker.Identity.AttemptID = second.Task.AttemptID
	second.Name = "second-sandbox"
	second.Worker.Identity.SandboxName = second.Name
	var create pb.CreateSandboxRequest
	if err := proto.Unmarshal(second.CreateIntent, &create); err != nil {
		t.Fatal(err)
	}
	create.Name = second.Name
	second.CreateIntent, err = openShellBytes(&create)
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := openShellUUID()
	if err != nil {
		t.Fatal(err)
	}
	second.Worker.Identity.Sandbox.SandboxID = secondID
	newer := ColdCompletedSession{Binding: binding, NativeAttemptID: second.Task.AttemptID, SandboxID: secondID, CandidateHead: older.CandidateHead}
	newer.Binding.SessionID = second.Task.SessionID
	newer.Binding.RetryCount++
	custody := fixture.owner.custody.Snapshot()
	custody.Records = []OpenShellCustodyRecord{second, first}
	sessions := []ColdCompletedSession{older, newer}
	root := filepath.Join(storage.Root, "sandboxes")
	for _, session := range sessions {
		dir := filepath.Join(root, session.SandboxID)
		if err = os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dir, "stopped"), []byte("stopped\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err = VerifyColdCompletedSessions(r.config.Profile, custody, sessions); err != nil {
		t.Fatalf("both original stopped VMs should qualify independent of custody order: %v", err)
	}
	offlineCustody := custody
	offlineCustody.Records = slices.Clone(custody.Records)
	offlineCustody.Records[0].Task.OrderID = "second-order"
	offlineCustody.Records[0].Worker.Identity.OrderID = "second-order"
	offline := slices.Clone(sessions)
	offline[0].OutcomeStatus = StatusCompleted
	offline[1].OutcomeStatus = StatusCompleted
	offline[1].Binding.OrderID = "second-order"
	offline[1].Binding.WorktreePath = filepath.Join(filepath.Dir(binding.WorktreePath), "second-worktree")
	offline[1].Binding.RetryCount = 0
	if err := verifyColdStoppedSet(storage, storage.Root, offlineCustody.Records, offline,
		func(ColdCompletedSession, OpenShellCustodyRecord) error { return nil }); err != nil {
		t.Fatalf("exact stopped sessions from distinct orders must qualify for offline code-only retirement: %v", err)
	}
	if err := VerifyColdCompletedSessions(r.config.Profile, offlineCustody, offline); err == nil {
		t.Fatal("original archived checkout accepted a second order")
	}
	offline[1].OutcomeStatus = "unknown"
	if err := VerifyOfflineCodeOnlySessions(r.config.Profile, offlineCustody, offline); err == nil {
		t.Fatal("offline retirement accepted an unknown original worker outcome")
	}
	for _, invalid := range [][]ColdCompletedSession{
		{older}, {older, older}, {older, {Binding: newer.Binding, NativeAttemptID: newer.NativeAttemptID, SandboxID: older.SandboxID}},
	} {
		if err = VerifyColdCompletedSessions(r.config.Profile, custody, invalid); err == nil {
			t.Fatal("incomplete, duplicate or misbound custody qualified")
		}
	}
	active := custody
	active.Records = append([]OpenShellCustodyRecord(nil), custody.Records...)
	active.Records[0].StopAcknowledged = false
	if err = VerifyColdCompletedSessions(r.config.Profile, active, sessions); err == nil {
		t.Fatal("a still-active original custody row qualified")
	}

	marker := filepath.Join(root, secondID, "stopped")
	if err = os.WriteFile(marker, []byte("running\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = VerifyColdCompletedSessions(r.config.Profile, custody, sessions); err == nil {
		t.Fatal("a running second VM qualified")
	}
	if err = os.WriteFile(marker, []byte("stopped\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(filepath.Join(root, "foreign"), 0700); err != nil {
		t.Fatal(err)
	}
	if err = VerifyColdCompletedSessions(r.config.Profile, custody, sessions); err == nil {
		t.Fatal("foreign VM storage qualified")
	}

	sources := archiveRetirementFixtureSources(t, fixture.root)
	owner := &OpenShellGateway{spec: fixture.owner.spec, custody: &OpenShellCustody{state: custody}}
	offerCount := 0
	beforeStart := func() error { offerCount++; return nil }
	err = owner.AcquireArchivedCheckoutMaintenance(t.Context(), r.config.Profile, "archive-maintenance", sessions, sources, beforeStart)
	if err == nil || !strings.Contains(err.Error(), "VM storage") || offerCount != 0 || owner.attempted {
		t.Fatalf("foreign state reached the maintenance start offer: %v count=%d", err, offerCount)
	}
	if err := os.Remove(filepath.Join(root, "foreign")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Dir(marker)); err != nil {
		t.Fatal(err)
	}
	custody.Version = openShellRetirementCustodyVersion
	custody.Records[0].Retirement = &openShellVMRetirement{
		ExpectedResourceVersion: 1,
		RequestID:               "historical-delete",
		Retired:                 true,
		Storage:                 storage,
		Sources: map[string]SessionReadbackFileRef{
			"canonical_snapshot":      sources["canonical_snapshot"],
			"rejected_review_events":  sources["canonical_snapshot"],
			"rejected_review_release": sources["canonical_snapshot"],
		},
	}
	owner.custody.state = custody
	err = owner.AcquireArchivedCheckoutMaintenance(t.Context(), r.config.Profile, "archive-maintenance", sessions, sources, beforeStart)
	if err == nil || !strings.Contains(err.Error(), "retirement is already recorded") || offerCount != 0 || owner.attempted {
		t.Fatalf("prior retirement reached the maintenance start offer: %v count=%d", err, offerCount)
	}
	staged := filepath.Join(filepath.Dir(storage.Root), ".vm-retiring-"+strings.Repeat("a", 32))
	if err := os.Rename(storage.Root, staged); err != nil {
		t.Fatal(err)
	}
	alreadyVerifiedDispatch := func(ColdCompletedSession, OpenShellCustodyRecord) error { return nil }
	if err := verifyColdStoppedSet(storage, staged, custody.Records, sessions, alreadyVerifiedDispatch); err != nil {
		t.Fatalf("staging changed the original storage binding of a previously archived VM: %v", err)
	}
	custody.Records[0].Retirement.Storage.Root = staged
	if err := verifyColdStoppedSet(storage, staged, custody.Records, sessions, alreadyVerifiedDispatch); err == nil {
		t.Fatal("accepted a staged pathname instead of the original archive storage binding")
	}
}

func TestOfflineCodeOnlyReadbackPreservesPublishedProgressOutcome(t *testing.T) {
	r, binding, fixture, storage := retirementRuntimeFixture(t, "completed")
	offline, ref, err := ReadOfflineCodeOnlySession(t.Context(), r.config.RuntimeDir, r.config.ContextID, binding.WorktreePath, binding)
	if err != nil || offline.OutcomeStatus != StatusCompleted || offline.CandidateHead == "" || ref.Path == "" {
		t.Fatalf("offline readback did not preserve the original completed publication: %v %+v", err, offline)
	}
	disk := filepath.Join(storage.Root, "sandboxes", offline.SandboxID)
	if err := os.MkdirAll(disk, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(disk, "stopped")
	if err := os.WriteFile(marker, []byte("stopped\n"), 0600); err != nil {
		t.Fatal(err)
	}
	custody := fixture.owner.custody.Snapshot()
	if err := VerifyOfflineCodeOnlySessions(r.config.Profile, custody, []ColdCompletedSession{offline}); err != nil {
		t.Fatalf("offline verifier rejected the exact published session: %v", err)
	}
	if err := VerifyOfflineCodeOnlyStoppedSession(r.config.Profile, custody, offline); err != nil {
		t.Fatalf("offline checkout verifier rejected the exact published session: %v", err)
	}
	if err := os.WriteFile(marker, []byte("running\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := VerifyOfflineCodeOnlySessions(r.config.Profile, custody, []ColdCompletedSession{offline}); err == nil || !strings.Contains(err.Error(), "stop marker differs") {
		t.Fatalf("offline repeat readback accepted a changed stop marker: %v", err)
	}
	if err := VerifyOfflineCodeOnlyStoppedSession(r.config.Profile, custody, offline); err == nil || !strings.Contains(err.Error(), "stop marker differs") {
		t.Fatalf("offline checkout verifier accepted a changed stop marker: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := VerifyOfflineCodeOnlySessions(r.config.Profile, custody, []ColdCompletedSession{offline}); !os.IsNotExist(err) {
		t.Fatalf("offline repeat readback accepted a missing stop marker: %v", err)
	}
	if err := VerifyOfflineCodeOnlyStoppedSession(r.config.Profile, custody, offline); !os.IsNotExist(err) {
		t.Fatalf("offline checkout verifier accepted a missing stop marker: %v", err)
	}
	if err := os.WriteFile(marker, []byte("stopped\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var receipt openShellDispatchReceipt
	if _, err := ReadSessionReadbackFile(ref.Path, &receipt); err != nil {
		t.Fatal(err)
	}
	receipt.ProgressHead, receipt.CandidateHead = receipt.CandidateHead, ""
	receipt.Outcome.Status, receipt.Outcome.ExitCode, receipt.Outcome.HasDeliverable = StatusFailed, 1, false
	receipt.Progress.ExitCode = 1
	writeReadbackJSON(t, receipt.ProgressSource.Path, *receipt.Progress)
	savedProgress, err := ReadSessionReadbackFile(receipt.ProgressSource.Path, nil)
	if err != nil {
		t.Fatal(err)
	}
	receipt.ProgressSource = &savedProgress
	writeReadbackJSON(t, ref.Path, receipt)
	progress, _, err := ReadOfflineCodeOnlySession(t.Context(), r.config.RuntimeDir, r.config.ContextID, binding.WorktreePath, binding)
	if err != nil || progress.OutcomeStatus != StatusFailed || progress.CandidateHead != offline.CandidateHead {
		t.Fatalf("offline readback did not preserve the original failed publication: %v %+v", err, progress)
	}
	if err := VerifyOfflineCodeOnlySessions(r.config.Profile, custody, []ColdCompletedSession{progress}); err != nil {
		t.Fatalf("offline verifier rejected original saved progress: %v", err)
	}
	if err := VerifyOfflineCodeOnlySessions(r.config.Profile, custody, []ColdCompletedSession{offline}); err == nil {
		t.Fatal("offline verifier accepted a stale dispatch digest")
	}
	receipt.ProgressSource = nil
	writeReadbackJSON(t, ref.Path, receipt)
	if _, _, err := ReadOfflineCodeOnlySession(t.Context(), r.config.RuntimeDir, r.config.ContextID, binding.WorktreePath, binding); err == nil {
		t.Fatal("offline readback accepted progress with missing source proof")
	}
}

func TestOfflineCodeOnlyResumeReverifiesTheStagedVM(t *testing.T) {
	r, binding, fixture, storage := retirementRuntimeFixture(t, "completed")
	session, _, err := ReadOfflineCodeOnlySession(t.Context(), r.config.RuntimeDir, r.config.ContextID, binding.WorktreePath, binding)
	if err != nil {
		t.Fatal(err)
	}
	custody := fixture.owner.custody.Snapshot()
	sessions := []ColdCompletedSession{session}
	sandbox := filepath.Join("sandboxes", session.SandboxID)
	if err := os.MkdirAll(filepath.Join(storage.Root, sandbox), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storage.Root, sandbox, "stopped"), []byte("stopped\n"), 0600); err != nil {
		t.Fatal(err)
	}
	instance := strings.Repeat("a", 32)
	stage := filepath.Join(filepath.Dir(storage.Root), ".vm-retiring-"+instance)
	if err := os.Rename(storage.Root, stage); err != nil {
		t.Fatal(err)
	}
	verify := func() error {
		return VerifyStagedOfflineCodeOnlySessions(r.config.Profile, custody, sessions, instance)
	}
	if err := verify(); err != nil {
		t.Fatalf("refused original stopped evidence after staging: %v", err)
	}
	if err := VerifyStagedOfflineCodeOnlySessions(r.config.Profile, custody, sessions, strings.Repeat("b", 32)); err == nil {
		t.Fatal("accepted another Host staging directory")
	}
	if err := os.Mkdir(storage.Root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := verify(); err == nil {
		t.Fatal("accepted both canonical and staged VM directories")
	}
	if err := os.Remove(storage.Root); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(stage, sandbox, "stopped")
	if err := os.WriteFile(marker, []byte("running\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := verify(); err == nil || !strings.Contains(err.Error(), "stop marker differs") {
		t.Fatalf("accepted a changed staged VM stop marker: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := verify(); !os.IsNotExist(err) {
		t.Fatalf("accepted a missing staged VM stop marker: %v", err)
	}
}

func TestOfflineCodeOnlyMixedHostPreservesThePriorArchiveProof(t *testing.T) {
	r, binding, fixture, _ := retirementRuntimeFixture(t, "completed")
	session, dispatch, err := ReadOfflineCodeOnlySession(t.Context(), r.config.RuntimeDir, r.config.ContextID, binding.WorktreePath, binding)
	if err != nil {
		t.Fatal(err)
	}
	sources := archiveRetirementFixtureSources(t, fixture.root)
	sources["openshell-dispatch.json"] = dispatch
	custody := fixture.owner.custody.Snapshot()
	outcome := pb.DeletionOutcome_DELETION_OUTCOME_COMPLETED
	custody.Records[0].Retirement = &openShellVMRetirement{
		Acknowledged: true, Retired: true, Outcome: int32(outcome), Sources: sources,
	}
	if err := VerifyOfflineArchivedCheckoutCustody(custody, session, outcome.String()); err != nil {
		t.Fatalf("mixed Host rejected the exact original archived session: %v", err)
	}
	if err := VerifyOfflineArchivedCheckoutCustody(custody, session, pb.DeletionOutcome_DELETION_OUTCOME_ACCEPTED.String()); err == nil {
		t.Fatal("mixed Host accepted a different archived deletion outcome")
	}
	if err := os.WriteFile(sources["canonical_snapshot"].Path, []byte("changed archive source"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := VerifyOfflineArchivedCheckoutCustody(custody, session, outcome.String()); err == nil {
		t.Fatal("mixed Host accepted a changed immutable archive source")
	}
}

func archiveRetirementFixtureSources(t *testing.T, root string) map[string]SessionReadbackFileRef {
	t.Helper()
	sources := make(map[string]SessionReadbackFileRef)
	for _, role := range []string{"canonical_snapshot", "main_ack", "accepted_candidate", "checkout_packet",
		"checkout_removal", "checkout_verification_release", "original_gateway_normal_wait"} {
		path := filepath.Join(root, role+".json")
		writeReadbackJSON(t, path, map[string]string{"source": role})
		ref, err := ReadSessionReadbackFile(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		sources[role] = ref
	}
	return sources
}

func TestArchivedCheckoutRetiresTwoOriginalVMsWithoutReplay(t *testing.T) {
	r, first, fixture, storage := retirementRuntimeFixture(t, "completed-archive")
	ctx := t.Context()
	retry := exec.CommandContext(ctx, "git", "-C", first.WorktreePath, "commit", "--allow-empty", "-m", "Advance retry baseline")
	if output, err := retry.CombinedOutput(); err != nil {
		t.Fatalf("create distinct retry candidate fixture: %v %s", err, output)
	}
	h, err := r.Dispatch(ctx, DispatchRequest{
		Name: "retirement retry", Provider: first.Provider, Model: first.Model, Prompt: "produce result", SystemPrompt: "test",
		Runtime: "openshell", WorktreePath: first.WorktreePath, AllowPrimaryCheckout: true, RetryCount: 1,
		EnvVars: map[string]string{"NOODLE_ORDER_ID": first.OrderID, "NOODLE_STAGE_INDEX": "0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("second native fixture did not settle")
	}
	if h.Outcome().Status != StatusCompleted {
		t.Fatalf("second native fixture did not complete: %+v", h.Outcome())
	}
	second := first
	second.SessionID, second.RetryCount = h.ID(), 1
	writeReadbackJSON(t, filepath.Join(r.config.RuntimeDir, "sessions", second.SessionID, "meta.json"),
		map[string]any{"session_id": second.SessionID, "provider": second.Provider, "model": second.Model, "runtime": "openshell", "status": "exited", "alive": false})
	var sessions []ColdCompletedSession
	sources := archiveRetirementFixtureSources(t, fixture.root)
	for _, binding := range []CompletedSessionBinding{first, second} {
		session, dispatch, err := ReadColdCompletedSession(r.config.RuntimeDir, r.config.ContextID, binding)
		if err != nil {
			t.Fatal(err)
		}
		sources["dispatch/"+binding.SessionID] = dispatch
		sessions = append(sessions, session)
		dir := filepath.Join(storage.Root, "sandboxes", session.SandboxID)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stopped"), []byte("stopped\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	repository := filepath.Join(t.TempDir(), "retained-repository")
	if err := os.Rename(first.WorktreePath, repository); err != nil {
		t.Fatal(err)
	}
	// The native test server retains the real fixture VM rows in memory. Use
	// its existing process under a separate context to exercise Delete over RPC.
	const maintenance = "archive-fixture-maintenance"
	if _, err := fixture.owner.Acquire(ctx, maintenance); err != nil {
		t.Fatal(err)
	}
	fixture.owner.mu.Lock()
	fixture.owner.retirementOnly = true
	fixture.owner.mu.Unlock()
	t.Cleanup(func() {
		if _, err := fixture.owner.Release(maintenance); err != nil {
			t.Error(err)
		}
	})

	if sessions[0].CandidateHead == sessions[1].CandidateHead {
		t.Fatal("archive fixture must retain a distinct candidate for each VM")
	}
	crossed := slices.Clone(sessions)
	crossed[1].CandidateHead = sessions[0].CandidateHead
	if _, err := fixture.owner.RetireArchivedCheckoutSessions(ctx, r.config.Profile, maintenance, r.config.ContextID, r.config.RuntimeDir, repository, crossed, sources); err == nil {
		t.Fatal("wrong second candidate was admitted")
	}
	if _, err := os.Stat(filepath.Join(fixture.root, "vm-deletions")); !os.IsNotExist(err) {
		t.Fatal("second candidate mismatch let the first Delete escape", err)
	}
	got, err := fixture.owner.RetireArchivedCheckoutSessions(ctx, r.config.Profile, maintenance, r.config.ContextID, r.config.RuntimeDir, repository, sessions, sources)
	if err != nil || len(got) != 2 {
		t.Fatalf("archive batch did not retire both original VMs: %+v %v", got, err)
	}
	custody, err := ReadSessionReadbackFile(filepath.Join(fixture.owner.spec.Binding.StateRoot, "owner.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	wantDeletes := []string{sessions[0].SandboxID, sessions[1].SandboxID}
	for round := 0; round < 2; round++ {
		for i, session := range sessions {
			observed, err := ReadArchivedRetirementReadback(custody, session, sources)
			if err != nil || observed != got[i] || observed.State != CleanupSessionRetired ||
				observed.SessionID != session.Binding.SessionID || observed.SandboxID != session.SandboxID {
				t.Fatalf("original archive result differs: got %+v, wanted %+v, error %v", observed, got[i], err)
			}
		}
	}
	originalACK := sources["main_ack"]
	sources["main_ack"] = sources["accepted_candidate"]
	if _, err := ReadArchivedRetirementReadback(custody, sessions[1], sources); err == nil {
		t.Fatal("changed disposition source qualified for original VM retirement readback")
	}
	sources["main_ack"] = originalACK
	if _, err := fixture.owner.RetireArchivedCheckoutSessions(ctx, r.config.Profile, maintenance, r.config.ContextID, r.config.RuntimeDir, repository, sessions, sources); err == nil {
		t.Fatal("already retired archive batch admitted another Delete")
	}
	raw, err := os.ReadFile(filepath.Join(fixture.root, "vm-deletions"))
	if err != nil || !slices.Equal(strings.Fields(string(raw)), wantDeletes) {
		t.Fatalf("native delete calls crossed or replayed: %q %v", raw, err)
	}
}
