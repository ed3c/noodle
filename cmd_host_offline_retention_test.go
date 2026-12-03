package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOfflineRetentionRefusesLegacyAndOriginalMaintenanceWriters(t *testing.T) {
	root := t.TempDir()
	valid := hostPool{Owners: map[string]hostTaskOwner{"original": {State: "owned"}}}
	if err := verifyOriginalOfflineRetentionEntry(root, valid); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"residents.json", "receipts.json", "maintenance.lock"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(root, name)
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(path)
			if err := verifyOriginalOfflineRetentionEntry(root, valid); err == nil {
				t.Fatal("an independent original writer entry was accepted")
			}
		})
	}
	for _, row := range []hostTaskOwner{
		{State: "owned", MaintenanceHold: "original-maintenance"},
		{State: "owned", ControllerOnly: true},
		{State: "admitting"},
	} {
		changed := hostPool{Owners: map[string]hostTaskOwner{"original": row}}
		if err := verifyOriginalOfflineRetentionEntry(root, changed); err == nil {
			t.Fatalf("original pending writer was accepted: %+v", row)
		}
	}
}
