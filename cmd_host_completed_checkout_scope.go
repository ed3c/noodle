package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/poteto/noodle/loop"
)

func verifyCompletedCheckoutScope(pool hostPool, requestID string, inventoryBound bool) error {
	if len(pool.Owners) == 1 {
		return nil
	}
	if !inventoryBound {
		return errors.New("shared Host checkout repair requires the original Test inventory")
	}
	selected := pool.Owners[requestID]
	if selected.ContextInputs == nil {
		return errors.New("selected checkout owner storage is unavailable")
	}
	for _, path := range []string{selected.Current.ProjectDir, selected.ContextInputs.StorageRoot} {
		if err := verifyCompletedCheckoutPath(path, false); err != nil {
			return err
		}
	}
	for id, sibling := range pool.Owners {
		if id == requestID {
			continue
		}
		if err := verifyCompletedCheckoutSibling(selected, sibling, id, pool.Active); err != nil {
			return fmt.Errorf("original shared Host request %s: %w", id, err)
		}
	}
	return nil
}

func verifyCompletedCheckoutSibling(selected, sibling hostTaskOwner, id, instance string) error {
	current := sibling.Current
	detached := sibling.State == "terminal" && current.ContextState == "detached" &&
		(current.TerminalCause == loop.TerminalExplicitCleanup || current.TerminalCause == loop.TerminalAutoCompleted)
	if !detached && (sibling.State != "owned" || current.ContextState != "active") {
		return errors.New("checkout owner state is unresolved")
	}
	if current.RequestID != id || sibling.Original.RequestID != id || current.HostInstanceID != instance ||
		sibling.Original.HostInstanceID != instance || current.HostPID != selected.Current.HostPID ||
		current.HostDir != selected.Current.HostDir || sibling.Original.HostDir != current.HostDir ||
		!validPoolID(current.ContextID) || current.ContextID == selected.Current.ContextID ||
		current.ContextID != sibling.Original.ContextID || current.ProjectDir != sibling.Original.ProjectDir || sibling.ContextInputs == nil {
		return errors.New("checkout owner identity differs")
	}
	for _, path := range []string{current.ProjectDir, sibling.ContextInputs.StorageRoot} {
		if err := verifyCompletedCheckoutPath(path, detached); err != nil {
			return err
		}
		for _, owned := range []string{selected.Current.ProjectDir, selected.ContextInputs.StorageRoot} {
			if err := verifyCompletedCheckoutDisjoint(path, owned); err != nil {
				return err
			}
		}
	}
	if detached {
		return nil
	}
	for _, name := range []string{".noodle", ".worktrees"} {
		path, err := filepath.EvalSymlinks(filepath.Join(current.ProjectDir, name))
		if err != nil || path != filepath.Join(sibling.ContextInputs.StorageRoot, name) {
			return errors.Join(fmt.Errorf("checkout owner %s storage differs", name), err)
		}
	}
	return nil
}

func verifyCompletedCheckoutPath(path string, detached bool) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("checkout owner path is not absolute and clean: %q", path)
	}
	physical, err := filepath.EvalSymlinks(path)
	if detached && errors.Is(err, os.ErrNotExist) {
		// A terminal sibling can have already released its checkout. Its original
		// bound paths still participate in the overlap check.
		return nil
	}
	if err != nil || physical != path {
		return errors.Join(fmt.Errorf("checkout owner path is not canonical: %q", path), err)
	}
	return nil
}

func verifyCompletedCheckoutDisjoint(a, b string) error {
	sep := string(filepath.Separator)
	if a == b || strings.HasPrefix(a, b+sep) || strings.HasPrefix(b, a+sep) {
		return errors.New("checkout owner paths overlap")
	}
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		root, err := os.Stat(pair[0])
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		// Compare directory identities as well as paths on case-insensitive filesystems.
		for path := pair[1]; ; path = filepath.Dir(path) {
			info, err := os.Stat(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err == nil && os.SameFile(root, info) {
				return errors.New("checkout owner paths overlap")
			}
			if path == filepath.Dir(path) {
				break
			}
		}
	}
	return nil
}
