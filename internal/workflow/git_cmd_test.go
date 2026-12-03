package workflow

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestGitCommand_ResolvesAbsolutePath(t *testing.T) {
	dir := t.TempDir()
	cmd, err := gitCommand(context.Background(), dir, "--version")
	if err != nil {
		t.Fatalf("gitCommand: %v", err)
	}
	if !filepath.IsAbs(cmd.Path) {
		t.Fatalf("expected absolute git path, got %q", cmd.Path)
	}
	if cmd.Dir != dir {
		t.Fatalf("cmd.Dir = %q, want %q", cmd.Dir, dir)
	}
}

func TestGitCommand_MissingGitOnPATH(t *testing.T) {
	emptyDir := t.TempDir()
	t.Setenv("PATH", emptyDir)
	ctx := context.Background()

	if _, err := gitCommand(ctx, emptyDir, "status"); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("gitCommand err = %v, want exec.ErrNotFound", err)
	}
	if _, err := gitOutput(ctx, emptyDir, "status"); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("gitOutput err = %v, want exec.ErrNotFound", err)
	}

	m := NewGitAnchorMapper(emptyDir)
	if _, _, err := m.revParseCommit(ctx, "HEAD"); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("revParseCommit err = %v, want exec.ErrNotFound", err)
	}
	if _, err := m.runDiff(ctx, "HEAD"); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("runDiff err = %v, want exec.ErrNotFound", err)
	}
}
