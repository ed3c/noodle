//go:build darwin || linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
)

// Workers, explicit introspection and bound maintenance retain their version.
// New external CLI invocations use the native selected version before parsing.
func selectNativeFrontend() error {
	if os.Getenv("NOODLE_SESSION_ID") != "" {
		return nil
	}
	// Goal admission and retirement verify their own original generation.
	args := os.Args[1:]
	if slices.Contains(args, "ensure") || slices.Contains(args, "retire-empty") || slices.Contains(args, "retire-completed") {
		command, _, err := NewRootCmd().Find(args)
		if err == nil {
			switch command.CommandPath() {
			case "noodle host ensure", "noodle host retire-empty", "noodle host retire-completed":
				return nil
			}
		}
	}
	for i := 1; i+1 < len(os.Args); i++ {
		if os.Args[i] == "host" && (os.Args[i+1] == "serve" || os.Args[i+1] == "capabilities" || os.Args[i+1] == "switch" || os.Args[i+1] == "maintenance") {
			return nil
		}
		if i+2 < len(os.Args) && os.Args[i] == "host" && os.Args[i+1] == "task" && (os.Args[i+2] == "capabilities" || os.Args[i+2] == "review-capabilities" || os.Args[i+2] == "session-readback" || os.Args[i+2] == "source-auth-plan" || os.Args[i+2] == "settled-status") {
			return nil
		}
	}
	root, err := hostDirectory()
	if err != nil {
		return err
	}
	p, err := readHostPool(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	target, ok := p.Generations[p.Active]
	if !ok || target.State != "active" {
		return errors.New("selected Host version is unresolved")
	}
	current, err := os.Executable()
	if err != nil {
		return err
	}
	current, err = filepath.EvalSymlinks(current)
	if err != nil {
		return err
	}
	if current == target.Binary {
		return nil
	}
	known := false
	for _, g := range p.Generations {
		if g.Binary == current {
			data, err := os.ReadFile(current)
			if err != nil {
				return err
			}
			if hostDigest(data) != g.SHA {
				return errors.New("original CLI binary changed")
			}
			known = true
			break
		}
	}
	if !known {
		return nil
	}
	data, err := os.ReadFile(target.Binary)
	if err != nil {
		return err
	}
	if hostDigest(data) != target.SHA {
		return errors.New("selected CLI binary changed")
	}
	return syscall.Exec(target.Binary, append([]string{target.Binary}, os.Args[1:]...), os.Environ())
}
