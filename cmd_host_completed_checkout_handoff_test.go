package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLegacyCompletedSettlementRequiresOriginalRequestAndInstance(t *testing.T) {
	for _, args := range [][]string{
		{"--settle-legacy-completed", "--apply"},
		{"--settle-legacy-completed", "--request-file", "/fixture/request.json"},
		{"--settle-legacy-completed", "--instance-id", "fixture"},
		{"--settle-legacy-completed", "--request-file", "/fixture/request.json", "--instance-id", "fixture", "--worktrunk", "/fixture/wt"},
	} {
		command := newHostCleanupCmd(&App{projectDir: t.TempDir()})
		command.SilenceErrors, command.SilenceUsage = true, true
		command.SetArgs(args)
		if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "original request and Host instance") {
			t.Fatalf("unbound settlement was not rejected: %v", err)
		}
	}
}

func TestLegacyCompletedSettlementDriverReadbackRejectsAlternatePath(t *testing.T) {
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	driver := filepath.Join(directory, "openshell-driver-vm")
	if err = os.WriteFile(driver, []byte("qualified fixture"), 0500); err != nil {
		t.Fatal(err)
	}
	ref, err := legacyColdDriverRef(driver)
	if err != nil || ref.Path != driver || ref.SHA256 != hostDigest([]byte("qualified fixture")) {
		t.Fatalf("original driver did not bind its exact bytes: %v", err)
	}
	alternative := filepath.Join(directory, "alternate")
	if err = os.Symlink(driver, alternative); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err = legacyColdDriverRef(alternative); err == nil {
		t.Fatal("alternate driver path was accepted")
	}
}
