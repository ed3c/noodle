package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestOfflineDependencyProofUsesTheTrackedPNPMWorkspace(t *testing.T) {
	for _, control := range []struct {
		name         string
		status       string
		removeIndex  string
		withoutOwner bool
		tracked      bool
		alias        bool
		accept       bool
	}{
		{name: "original dependencies", status: "!! docs/node_modules/\x00!! node_modules/\x00", accept: true},
		{name: "foreign ignored directory", status: "!! docs/node_modules/\x00!! retained/\x00"},
		{name: "untracked directory", status: "?? docs/node_modules/\x00"},
		{name: "changed source", status: " M pnpm-lock.yaml\x00!! docs/node_modules/\x00"},
		{name: "directory without owned manifest", status: "!! docs/node_modules/\x00", removeIndex: "docs/package.json"},
		{name: "directory without lock importer", status: "!! docs/node_modules/\x00", withoutOwner: true},
		{name: "workspace source absent", status: "!! docs/node_modules/\x00", removeIndex: "pnpm-workspace.yaml"},
		{name: "tracked dependency", status: "!! docs/node_modules/\x00", tracked: true},
		{name: "dependency is an alias", status: "!! docs/node_modules/\x00", alias: true},
	} {
		t.Run(control.name, func(t *testing.T) {
			root := canonicalRetirementTemp(t)
			offlineDependencyFixture(t, root, control.withoutOwner)
			if control.alias {
				dir := filepath.Join(root, "docs", "node_modules")
				if err := os.Remove(dir); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(root, "node_modules"), dir); err != nil {
					t.Fatal(err)
				}
			}
			var index strings.Builder
			for _, subject := range []string{"package.json", "pnpm-lock.yaml", "pnpm-workspace.yaml", "docs/package.json"} {
				if subject != control.removeIndex {
					index.WriteString("H " + subject + "\x00")
				}
			}
			if control.tracked {
				index.WriteString("H docs/node_modules/keep.js\x00")
			}
			err := proveOfflineIgnoredDependencies(root, []byte(index.String()), []byte(control.status))
			if (err == nil) != control.accept {
				t.Fatalf("original dependency proof accepted=%t, expected=%t: %v", err == nil, control.accept, err)
			}
		})
	}
}

func TestOfflineDependencyProofChecksNativeOpenFiles(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("native macOS open-file observation")
	}
	root := canonicalRetirementTemp(t)
	offlineDependencyFixture(t, root, false)
	index := []byte("H package.json\x00H pnpm-lock.yaml\x00H pnpm-workspace.yaml\x00H docs/package.json\x00")
	status := []byte("!! docs/node_modules/\x00")
	if err := verifyOfflineIgnoredDependencies(t.Context(), root, index, status); err != nil {
		t.Fatal("unused original dependency was refused", err)
	}
	open, err := os.Create(filepath.Join(root, "docs", "node_modules", "dependency"))
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	if err := verifyOfflineIgnoredDependencies(t.Context(), root, index, status); err == nil {
		t.Fatal("a process still using the original dependency was accepted")
	}
}

func offlineDependencyFixture(t *testing.T, root string, withoutOwner bool) {
	t.Helper()
	for _, path := range []string{"node_modules", "docs/node_modules", "retained"} {
		if err := os.MkdirAll(filepath.Join(root, path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	lock := "lockfileVersion: '9.0'\nimporters:\n  .: {}\n"
	if !withoutOwner {
		lock += "  docs: {}\n"
	}
	for path, value := range map[string]string{
		"package.json": `{"packageManager": "pnpm@10.30.3"}`, "pnpm-lock.yaml": lock,
		"pnpm-workspace.yaml": "packages:\n  - docs\n", "docs/package.json": `{"name": "docs"}`,
	} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
