package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/poteto/noodle/internal/admission"
	"github.com/poteto/noodle/internal/procx"
	loopruntime "github.com/poteto/noodle/runtime"
)

func TestSourceReconnectRequiresBothOriginalProcessGroupsAndEndpointOwnership(t *testing.T) {
	host := hostGeneration{Process: procx.ProcessRecord{PID: 41}}
	resident := admission.Resident{PID: 42, ProcessGroup: 43}
	for _, tc := range []struct {
		name string
		live int
		err  error
	}{
		{"old host", 41, nil},
		{"old gateway", 42, nil},
		{"gateway group", 43, nil},
		{"foreign listener", 0, errors.New("listener remains")},
		{"database writer", 0, errors.New("database handle remains")},
		{"conclusive absence", 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyColdSourceAbsence(host, resident, func(pid int) (bool, error) {
				return pid != tc.live, nil
			}, func() error { return tc.err })
			if (err == nil) != (tc.live == 0 && tc.err == nil) {
				t.Fatalf("cold absence: %v", err)
			}
		})
	}
}

func TestSourceReconnectRequiresAnExplicitOriginalGeneration(t *testing.T) {
	cmd := newHostSourceReconnectCmd()
	cmd.SetArgs([]string{"--plan", "/original/source.json"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("Source scope inferred from the machine without an original generation")
	}
}

func TestSourceReconnectRejectsAmbiguousEffects(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{"mixed owners", []string{"--registered-source", "--plan", "/original/source.json"}, "separate modes"},
		{"implicit start", []string{"--apply"}, "registered credential source mode"},
		{"registration and start", []string{"--register-launch-agent", "/original/source.plist", "--apply"}, "cannot use --apply"},
		{"relative profile", []string{"--registered-source", "--profile", "source.json"}, "profile path must be absolute"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := newHostSourceReconnectCmd()
			cmd.SetOut(new(bytes.Buffer))
			cmd.SetErr(new(bytes.Buffer))
			cmd.SetArgs(test.args)
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}
}

func TestSourceReconnectAcceptsOnlyTheOriginalArchivedConfigWhenLivePathMissing(t *testing.T) {
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	write := func(path string, value string) loopruntime.SessionReadbackFileRef {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		ref, err := loopruntime.ReadSessionReadbackFile(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	p := hostMaintenancePlan{Root: root, PlanSHA: hostDigest([]byte("original epoch"))}
	archive := filepath.Join(root, "maintenance", p.PlanSHA)
	if err := os.MkdirAll(archive, 0700); err != nil {
		t.Fatal(err)
	}
	request := write(filepath.Join(root, "request.json"), "original request")
	profile := write(filepath.Join(root, "profile.json"), "original profile")
	original := write(filepath.Join(root, "original.toml"), "original config")
	op := hostOperatorPlan{Request: request, Profile: profile, Config: original}
	archived := filepath.Join(archive, "original-config.toml")
	write(archived, "different config")
	if err := verifySourceReconnectFiles(p, op); err != nil {
		t.Fatalf("live original must remain authoritative: %v", err)
	}
	if err := os.Remove(original.Path); err != nil {
		t.Fatal(err)
	}
	if err := verifySourceReconnectFiles(p, op); err == nil {
		t.Fatal("archived content did not match original digest")
	}
	write(archived, "original config")
	if err := verifySourceReconnectFiles(p, op); err != nil {
		t.Fatalf("exact archived bytes refused: %v", err)
	}
	if err := verifySourcePolicyHoldFiles(op); err == nil {
		t.Fatal("strict effect validation unexpectedly accepts archived bytes")
	}
	write(original.Path, "drifted live config")
	if err := verifySourceReconnectFiles(p, op); err == nil {
		t.Fatal("archive masked changed live configuration")
	}
}

func TestSourceReconnectDistinguishesAnEmptyCurrentQuotaFromHistoricalBytes(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "quota.json")
	ledger := map[string]any{"schema": 3, "maximum": admission.DefaultWorkerLimit,
		"worker_admission_policy": admission.WorkerAdmissionPolicy, "leases": map[string]any{}}
	raw, err := json.Marshal(ledger)
	if err != nil {
		t.Fatal(err)
	}
	retired := loopruntime.SessionReadbackFileRef{SHA256: hostDigest(raw)}
	for _, row := range []struct {
		data []byte
		want string
	}{{raw, "original_empty_ledger"}, {append([]byte("\n"), raw...), "empty_with_different_digest"}} {
		if err := os.WriteFile(path, row.data, 0600); err != nil {
			t.Fatal(err)
		}
		got, err := observeSourceReconnectQuota(path, retired)
		if err != nil || got != row.want {
			t.Fatalf("current quota = %q, want %q: %v", got, row.want, err)
		}
	}
}
