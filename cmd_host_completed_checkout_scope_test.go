package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/poteto/noodle/loop"
)

func TestVerifyCompletedCheckoutScope(t *testing.T) {
	selectedID := strings.Repeat("a", 32)
	siblingID := strings.Repeat("b", 32)
	instance := strings.Repeat("c", 32)
	for _, test := range []struct {
		name           string
		inventoryBound bool
		wantError      bool
		change         func(*testing.T, *hostPool)
	}{
		{name: "dedicated legacy", change: func(_ *testing.T, pool *hostPool) { delete(pool.Owners, siblingID) }},
		{name: "shared inventory bound", inventoryBound: true},
		{name: "shared without inventory", wantError: true},
		{name: "shared context alias", inventoryBound: true, wantError: true, change: func(_ *testing.T, pool *hostPool) {
			sibling := pool.Owners[siblingID]
			sibling.Current.ContextID = pool.Owners[selectedID].Current.ContextID
			sibling.Original.ContextID = sibling.Current.ContextID
			pool.Owners[siblingID] = sibling
		}},
		{name: "shared project alias", inventoryBound: true, wantError: true, change: func(_ *testing.T, pool *hostPool) {
			sibling := pool.Owners[siblingID]
			sibling.Current.ProjectDir = pool.Owners[selectedID].Current.ProjectDir
			sibling.Original.ProjectDir = sibling.Current.ProjectDir
			pool.Owners[siblingID] = sibling
		}},
		{name: "shared storage alias", inventoryBound: true, wantError: true, change: func(_ *testing.T, pool *hostPool) {
			sibling := pool.Owners[siblingID]
			sibling.ContextInputs.StorageRoot = pool.Owners[selectedID].ContextInputs.StorageRoot
		}},
		{name: "shared storage case alias", inventoryBound: true, wantError: true, change: func(t *testing.T, pool *hostPool) {
			storage := pool.Owners[selectedID].ContextInputs.StorageRoot
			alias := completedCheckoutCaseAlias(t, storage)
			bindCompletedCheckoutScopeStorage(t, pool.Owners[siblingID], alias)
		}},
		{name: "shared storage case alias ancestor", inventoryBound: true, wantError: true, change: func(t *testing.T, pool *hostPool) {
			storage := pool.Owners[selectedID].ContextInputs.StorageRoot
			alias := completedCheckoutCaseAlias(t, storage)
			nested := filepath.Join(alias, "sibling")
			for _, name := range []string{".noodle", ".worktrees"} {
				if err := os.MkdirAll(filepath.Join(nested, name), 0700); err != nil {
					t.Fatal(err)
				}
			}
			bindCompletedCheckoutScopeStorage(t, pool.Owners[siblingID], nested)
		}},
		{name: "shared project symlink alias", inventoryBound: true, wantError: true, change: func(t *testing.T, pool *hostPool) {
			project := pool.Owners[siblingID].Current.ProjectDir
			if err := os.RemoveAll(project); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(pool.Owners[selectedID].Current.ProjectDir, project); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "terminal sibling with removed roots", inventoryBound: true, change: func(t *testing.T, pool *hostPool) {
			sibling := pool.Owners[siblingID]
			sibling.State = "terminal"
			sibling.Current.ContextState = "detached"
			sibling.Current.TerminalCause = loop.TerminalExplicitCleanup
			pool.Owners[siblingID] = sibling
			for _, path := range []string{filepath.Dir(sibling.Current.ProjectDir), sibling.ContextInputs.StorageRoot} {
				if err := os.RemoveAll(path); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{name: "unobservable sibling", inventoryBound: true, wantError: true, change: func(_ *testing.T, pool *hostPool) {
			sibling := pool.Owners[siblingID]
			sibling.ContextInputs = nil
			pool.Owners[siblingID] = sibling
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			host := filepath.Join(root, "host")
			pool := hostPool{Active: instance, Owners: map[string]hostTaskOwner{
				selectedID: completedCheckoutScopeOwner(t, root, host, instance, selectedID, strings.Repeat("d", 32)),
				siblingID:  completedCheckoutScopeOwner(t, root, host, instance, siblingID, strings.Repeat("e", 32)),
			}}
			if test.change != nil {
				test.change(t, &pool)
			}
			err = verifyCompletedCheckoutScope(pool, selectedID, test.inventoryBound)
			if (err != nil) != test.wantError {
				t.Fatalf("verifyCompletedCheckoutScope() = %v, want error %t", err, test.wantError)
			}
		})
	}
}

func completedCheckoutScopeOwner(t *testing.T, root, host, instance, request, contextID string) hostTaskOwner {
	t.Helper()
	project := filepath.Join(host, "controls", request, "checkout")
	storage := filepath.Join(root, "contexts", contextID)
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".noodle", ".worktrees"} {
		path := filepath.Join(storage, name)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(project, name)); err != nil {
			t.Fatal(err)
		}
	}
	receipt := hostReceipt{HostPID: os.Getpid(), HostInstanceID: instance, ContextID: contextID, ProjectDir: project,
		ContextState: "active", RequestID: request, HostDir: host, CleanupCompleted: true}
	return hostTaskOwner{State: "owned", Current: receipt, Original: receipt, ContextInputs: &hostContextInputs{StorageRoot: storage}}
}

func completedCheckoutCaseAlias(t *testing.T, storage string) string {
	t.Helper()
	alias := filepath.Join(filepath.Dir(storage), strings.ToUpper(filepath.Base(storage)))
	aliased, err := os.Stat(alias)
	if os.IsNotExist(err) {
		t.Skip("test filesystem is case sensitive")
	}
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(storage)
	if err != nil || !os.SameFile(original, aliased) {
		t.Fatalf("fixture does not identify the same storage directory: %v", err)
	}
	return alias
}

func bindCompletedCheckoutScopeStorage(t *testing.T, owner hostTaskOwner, storage string) {
	t.Helper()
	owner.ContextInputs.StorageRoot = storage
	for _, name := range []string{".noodle", ".worktrees"} {
		link := filepath.Join(owner.Current.ProjectDir, name)
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(storage, name), link); err != nil {
			t.Fatal(err)
		}
	}
}
