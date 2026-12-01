package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/poteto/noodle/internal/procx"
	loopruntime "github.com/poteto/noodle/runtime"
	"github.com/poteto/noodle/worktree/archive"
)

func TestArchiveRecoveryLegacyWorktrunkBindingDoesNotFenceOrControlHost(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pool.lock", "control.lock", "session.lock"} {
		if err = os.WriteFile(filepath.Join(root, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	const host = 2147410001
	start := time.Unix(1_700_000_000, 0)
	actor := func(pid, parent, group int) hostOperatorActor {
		return hostOperatorActor{Process: procx.NativeIdentity{
			PID: pid, UID: os.Getuid(), ParentPID: parent, Group: group, StartSec: uint64(start.Unix()), Version: 1, Token: []byte("fixture native identity"),
		}}
	}
	scope := hostOperatorNativeScope{Schema: 1, Host: actor(host, 1, host),
		Gateway: actor(host+1, host, host+1), Driver: actor(host+2, host+1, host+1)}
	original := errors.New("original checkout not qualified")
	qualifyErr := original
	activation := archiveRecoveryActivation{
		root: root, session: root, bindOnly: true, locks: []string{filepath.Join(root, "control.lock"), filepath.Join(root, "session.lock")},
		plan:          archiveRecoveryActivationPlan{Schema: 1, Scope: scope, Worktrunk: &archive.FileRef{Path: "/fixture/wt", SHA256: "fixed"}},
		generation:    hostGeneration{Process: procx.ProcessRecord{PID: host, StartedAt: start}},
		validateOwner: func() error { return nil },
		qualify:       func(_ context.Context) error { return qualifyErr },
	}
	planPath := filepath.Join(root, archiveRecoveryActivationFile)
	if _, effects, err := activation.run(t.Context(), false, false); !errors.Is(err, original) || len(effects) != 0 {
		t.Fatalf("unqualified binding planned work: %v %v", effects, err)
	}
	if _, err = os.Lstat(planPath); !os.IsNotExist(err) {
		t.Fatalf("unqualified binding was persisted: %v", err)
	}
	qualifyErr = nil
	if status, effects, err := activation.run(t.Context(), false, false); status != "archive_recovery_worktrunk_bound" || err != nil ||
		!reflect.DeepEqual(effects, []string{"archive_recovery_worktrunk_binding_recorded"}) {
		t.Fatalf("qualified binding was not recorded once: %s %v %v", status, effects, err)
	}
	var saved archiveRecoveryActivationPlan
	if _, err = loopruntime.ReadSessionReadbackFile(planPath, &saved); err != nil || !reflect.DeepEqual(saved, activation.plan) {
		t.Fatalf("saved binding differs from approved plan: %+v %v", saved, err)
	}
	if status, effects, err := activation.run(t.Context(), false, false); status != "archive_recovery_worktrunk_bound" || err != nil || len(effects) != 0 {
		t.Fatalf("binding re-entry replayed an effect: %s %v %v", status, effects, err)
	}
	control := activation
	control.bindOnly = false
	for _, retire := range []bool{false, true} {
		if _, effects, err := control.run(t.Context(), retire, false); err == nil || len(effects) != 0 {
			t.Fatalf("Worktrunk binding allowed process control: retire=%v %v %v", retire, effects, err)
		}
	}
	activation.plan.Worktrunk = &archive.FileRef{Path: "/different/wt", SHA256: "different"}
	if _, effects, err := activation.run(t.Context(), false, false); err == nil || len(effects) != 0 {
		t.Fatalf("alternate Worktrunk replaced original binding: %v %v", effects, err)
	}
	for _, path := range []string{filepath.Join(root, "bootstrap.json"), activation.controlPath("suspend"), activation.controlPath("retire"), activation.controlPath("resume")} {
		if _, err = os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("pin unexpectedly fenced or controlled the original Host: %s %v", path, err)
		}
	}
}

func TestArchiveRecoveryActivationAuthenticatesLargeBinary(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "openshell-gateway")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_EXCL, 0700)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err = file.Truncate((64 << 20) + 1); err != nil {
		t.Fatal(err)
	}
	digest, err := archive.FileHash(path)
	if err != nil {
		t.Fatal(err)
	}
	ref := loopruntime.SessionReadbackFileRef{Path: path, SHA256: digest}
	if err = verifyArchiveRecoveryActivationBinary(ref); err != nil {
		t.Fatalf("original large executable refused: %v", err)
	}
	if _, err = file.WriteAt([]byte{'N'}, 64<<20); err != nil {
		t.Fatal(err)
	}
	if err = verifyArchiveRecoveryActivationBinary(ref); err == nil {
		t.Fatal("changed executable accepted")
	}
}
