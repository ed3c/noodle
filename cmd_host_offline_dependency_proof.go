package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/poteto/noodle/internal/rebuildable"
	"gopkg.in/yaml.v3"
)

var offlinePNPMVersion = regexp.MustCompile(`^pnpm@[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z._+-]+)?$`)

// A checkout may leave only lockfile-backed package installations behind.
// Check its native open files again while the caller owns the checkout guard.
func verifyOfflineIgnoredDependencies(ctx context.Context, checkout string, index, status []byte) error {
	if err := proveOfflineIgnoredDependencies(checkout, index, status); err != nil {
		return err
	}
	check, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(check, "/usr/sbin/lsof", "-nP", "-Fpn", "+D", checkout)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	raw, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if check.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 1 || len(raw) != 0 {
		return errors.New("original dependency checkout has open files or its native scan is incomplete")
	}
	return nil
}

func proveOfflineIgnoredDependencies(checkout string, index, status []byte) error {
	if !bytes.HasSuffix(index, []byte{0}) || !bytes.HasSuffix(status, []byte{0}) {
		return errors.New("original dependency Git readback is incomplete")
	}
	tracked := map[string]bool{}
	for _, record := range bytes.Split(index[:len(index)-1], []byte{0}) {
		source, ok := strings.CutPrefix(string(record), "H ")
		if !ok || tracked[source] {
			return errors.New("original dependency Git index has hidden, duplicate or unknown entries")
		}
		tracked[source] = true
	}
	proofs, err := rebuildable.Dependencies(tracked)
	if err != nil {
		return err
	}
	owned := make(map[string]rebuildable.Dependency, len(proofs))
	for _, dependency := range proofs {
		owned[dependency.Directory] = dependency
	}
	workspaces := map[string]offlineDependencyPNPMWorkspace{}
	for _, record := range bytes.Split(status[:len(status)-1], []byte{0}) {
		directory, ignored := strings.CutPrefix(string(record), "!! ")
		directory, isDirectory := strings.CutSuffix(directory, "/")
		dependency, found := owned[directory]
		if !ignored || !isDirectory || !found || path.Base(dependency.Lockfile) != "pnpm-lock.yaml" {
			return fmt.Errorf("original checkout entry has no verified dependency source: %q", record)
		}
		delete(owned, directory)
		fullPath := filepath.Join(checkout, filepath.FromSlash(directory))
		info, dirErr := os.Lstat(fullPath)
		resolved, resolveErr := filepath.EvalSymlinks(fullPath)
		if dirErr != nil || resolveErr != nil || !info.IsDir() || resolved != fullPath {
			return errors.Join(fmt.Errorf("original dependency directory differs: %s", directory), dirErr, resolveErr)
		}
		workspace, read := workspaces[dependency.Lockfile]
		if !read {
			workspace, err = readOfflineDependencyPNPMWorkspace(checkout, dependency.Lockfile, tracked)
			if err != nil {
				return err
			}
			workspaces[dependency.Lockfile] = workspace
		}
		if err := workspace.owns(checkout, dependency); err != nil {
			return err
		}
	}
	return nil
}

type offlineDependencyPNPMWorkspace struct {
	root      string
	importers map[string]yaml.Node
	packages  []string
}

func readOfflineDependencyPNPMWorkspace(checkout, lockfile string, tracked map[string]bool) (offlineDependencyPNPMWorkspace, error) {
	workspace := offlineDependencyPNPMWorkspace{root: path.Dir(lockfile)}
	lockBytes, err := readOfflineDependencySource(checkout, lockfile)
	if err != nil {
		return workspace, err
	}
	var lock struct {
		Importers map[string]yaml.Node
	}
	if err := yaml.Unmarshal(lockBytes, &lock); err != nil || len(lock.Importers) == 0 {
		return workspace, errors.Join(errors.New("original pnpm lock importers are unavailable"), err)
	}
	workspace.importers = lock.Importers
	manifest := path.Join(workspace.root, "package.json")
	if !tracked[manifest] {
		return workspace, errors.New("original pnpm package manager manifest is not tracked")
	}
	packageBytes, err := readOfflineDependencySource(checkout, manifest)
	if err != nil {
		return workspace, err
	}
	var pkg struct{ PackageManager string }
	if err := json.Unmarshal(packageBytes, &pkg); err != nil || !offlinePNPMVersion.MatchString(pkg.PackageManager) {
		return workspace, errors.Join(errors.New("original pnpm package manager version is not pinned"), err)
	}
	workspaceFile := path.Join(workspace.root, "pnpm-workspace.yaml")
	if tracked[workspaceFile] {
		raw, err := readOfflineDependencySource(checkout, workspaceFile)
		if err != nil {
			return workspace, err
		}
		var config struct{ Packages []string }
		if err := yaml.Unmarshal(raw, &config); err != nil {
			return workspace, err
		}
		workspace.packages = config.Packages
	}
	return workspace, nil
}

func (ws offlineDependencyPNPMWorkspace) owns(checkout string, dependency rebuildable.Dependency) error {
	project, err := filepath.Rel(filepath.FromSlash(ws.root), filepath.FromSlash(path.Dir(dependency.Manifest)))
	if err != nil {
		return err
	}
	project = filepath.ToSlash(project)
	if _, ok := ws.importers[project]; !ok || project != "." && !slices.Contains(ws.packages, project) {
		return fmt.Errorf("original pnpm workspace does not own dependency directory: %s", dependency.Directory)
	}
	_, err = readOfflineDependencySource(checkout, dependency.Manifest)
	return err
}

func readOfflineDependencySource(checkout, source string) ([]byte, error) {
	fullPath := filepath.Join(checkout, filepath.FromSlash(source))
	resolved, err := filepath.EvalSymlinks(fullPath)
	if err != nil || resolved != fullPath {
		return nil, errors.Join(fmt.Errorf("original dependency source path differs: %s", source), err)
	}
	info, err := os.Lstat(fullPath)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.Join(fmt.Errorf("original dependency source is not a regular file: %s", source), err)
	}
	file, err := os.Open(fullPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	const maxBytes = 64 << 20
	raw, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil || len(raw) > maxBytes {
		return nil, errors.Join(fmt.Errorf("original dependency source could not be read: %s", source), err)
	}
	return raw, nil
}
