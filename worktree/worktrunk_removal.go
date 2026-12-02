package worktree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/poteto/noodle/worktree/archive"
)

// PreflightWorktrunkRemoval verifies the fixed executable and refuses project
// removal hooks that would need separate approval from the checkout owner.
func PreflightWorktrunkRemoval(ctx context.Context, tool archive.FileRef, repository string, environ []string) error {
	resolved, err := filepath.EvalSymlinks(tool.Path)
	if err != nil || !filepath.IsAbs(tool.Path) || resolved != tool.Path {
		return errors.Join(errors.New("original Worktrunk executable path differs"), err)
	}
	info, err := os.Lstat(tool.Path)
	if err != nil || !info.Mode().IsRegular() || runtime.GOOS != "windows" && info.Mode().Perm()&0111 == 0 {
		return errors.Join(errors.New("original Worktrunk executable unavailable"), err)
	}
	if digest, err := archive.FileHash(tool.Path); err != nil || digest != tool.SHA256 {
		return errors.Join(errors.New("original Worktrunk executable differs"), err)
	}
	for _, name := range []string{"pre-remove", "post-remove"} {
		cmd := worktrunkRemovalCommand(ctx, tool.Path, repository, environ, "hook", "show", name, "--format", "json")
		raw, err := cmd.Output()
		var hooks []json.RawMessage
		if err != nil || json.Unmarshal(raw, &hooks) != nil || hooks == nil {
			return errors.Join(errors.New("original Worktrunk removal hook readback unavailable"), err)
		}
		if len(hooks) != 0 {
			return fmt.Errorf("original Worktrunk %s hooks require separate checkout owner approval", name)
		}
	}
	return nil
}

// The extra legacy pin is a fixed installed executable on every re-entry.
func PreflightLegacyWorktrunkRemoval(ctx context.Context, tool archive.FileRef, repository string, environ []string) error {
	info, err := os.Lstat(tool.Path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0222 != 0 {
		return errors.Join(errors.New("legacy Worktrunk must be an immutable regular executable"), err)
	}
	if err = PreflightWorktrunkRemoval(ctx, tool, repository, environ); err != nil {
		return err
	}
	current, err := os.Lstat(tool.Path)
	if err != nil || !os.SameFile(info, current) || info.Mode() != current.Mode() || info.Size() != current.Size() || info.ModTime() != current.ModTime() {
		return errors.Join(errors.New("legacy Worktrunk executable changed during verification"), err)
	}
	return nil
}

// RemoveWithWorktrunk sends one preflighted native removal without branch deletion.
func RemoveWithWorktrunk(ctx context.Context, tool, repository, checkout string, environ []string) error {
	cmd := worktrunkRemovalCommand(ctx, tool, repository, environ, "remove", "--foreground", "--no-delete-branch", "--no-hooks", "--", checkout)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("original Worktrunk removal unresolved: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func worktrunkRemovalCommand(ctx context.Context, tool, repository string, environ []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, tool, append([]string{"-C", repository}, args...)...)
	cmd.Dir = repository
	cmd.Env = []string{}
	// Native checkout custody, rather than inherited Git overrides, selects the repository.
	for _, entry := range environ {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(strings.ToUpper(key), "GIT_") && !strings.EqualFold(key, "PWD") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "PWD="+repository)
	return cmd
}
