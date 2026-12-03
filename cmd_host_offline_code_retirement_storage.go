package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func offlineCodeRuntimeStaged(plan offlineCodePlan) (bool, error) {
	path := filepath.Join(plan.Root, "openshell", ".vm-retiring-"+plan.Instance)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil || !info.IsDir() {
		return false, errors.Join(errors.New("original staged offline VM storage is not a directory"), err)
	}
	return true, nil
}

// A cold code-only disposal owns the stopped sandbox and residual socket
// inventory as well as the reusable images. Unknown entries refuse deletion.
func reclaimOfflineCodeRuntime(plan offlineCodePlan, apply bool) (bool, error) {
	sandboxes := make(map[string]bool, len(plan.Tasks))
	for _, task := range plan.Tasks {
		if !task.NeverCreated {
			sandboxes[task.Session.SandboxID] = true
		}
	}
	return reclaimHostRuntimeWithInventory(plan.Root, plan.Instance, apply, func(root *os.Root, name string) (bool, error) {
		info, err := root.Lstat(name)
		if os.IsNotExist(err) {
			return false, nil
		}
		if err != nil || !info.IsDir() {
			return false, errors.Join(errors.New("original offline VM storage is not a directory"), err)
		}
		tree, err := root.OpenRoot(name)
		if err != nil {
			return false, err
		}
		defer tree.Close()
		return true, fs.WalkDir(tree.FS(), ".", func(path string, item fs.DirEntry, err error) error {
			if err != nil || path == "." {
				return err
			}
			if offlineCodeVMEntry(path, item.Type(), sandboxes) {
				return nil
			}
			return fmt.Errorf("original offline VM storage has unknown content: %s", path)
		})
	})
}

func offlineCodeVMEntry(path string, mode fs.FileMode, sandboxes map[string]bool) bool {
	if path == "run/compute-driver.sock" {
		return mode&fs.ModeSocket != 0
	}
	if (mode.IsDir() || mode.IsRegular()) && completedVMEntry(path, mode.IsDir()) {
		return true
	}
	parts := strings.Split(path, "/")
	if len(parts) < 2 || parts[0] != "sandboxes" || !sandboxes[parts[1]] {
		return false
	}
	switch len(parts) {
	case 2:
		return mode.IsDir()
	case 3:
		if parts[2] == "proxy-tls" {
			return mode.IsDir()
		}
		return mode.IsRegular() && slices.Contains([]string{"image-identity", "image-reference", "overlay.ext4", "rootfs-console.log",
			"sandbox-owner-state", "sandbox.pb", "stopped", "supervisor.err.log", "supervisor.log"}, parts[2])
	case 4:
		return parts[2] == "proxy-tls" && mode.IsRegular() && slices.Contains([]string{"ca-bundle.pem", "openshell-ca.pem"}, parts[3])
	}
	return false
}
