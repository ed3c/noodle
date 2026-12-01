package main

import (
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
