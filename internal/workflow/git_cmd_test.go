package workflow

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

func TestRequireAbsoluteExecutable_RejectsRelativePath(t *testing.T) {
	if err := requireAbsoluteExecutable(filepath.Join("bin", "git")); !errors.Is(err, exec.ErrDot) {
		t.Fatalf("requireAbsoluteExecutable(bin/git) = %v, want exec.ErrDot", err)
	}
	abs := filepath.Join(t.TempDir(), "git")
	if err := requireAbsoluteExecutable(abs); err != nil {
		t.Fatalf("requireAbsoluteExecutable(%q) = %v, want nil", abs, err)
	}
}

// TestGitCommand_RejectsRelativePATHWithExecErrDotZero verifies that even when
// GODEBUG=execerrdot=0 allows exec.LookPath to return a relative path such as
// "bin/git", gitCommand rejects it with exec.ErrDot instead of letting cmd.Dir
// redirect execution to a checkout's own bin/git.
func TestGitCommand_RejectsRelativePATHWithExecErrDotZero(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable bit test")
	}

	const envFlag = "BB_TEST_EXECERRDOT_SUBPROCESS"
	if os.Getenv(envFlag) == "1" {
		root := t.TempDir()
		hostBin := filepath.Join(root, "bin")
		checkout := filepath.Join(root, "checkout")
		checkoutBin := filepath.Join(checkout, "bin")
		for _, d := range []string{hostBin, checkoutBin} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
			stub := filepath.Join(d, "git")
			if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatalf("write stub %s: %v", stub, err)
			}
		}

		t.Chdir(root)
		t.Setenv("PATH", "bin")

		// Confirm exec.LookPath itself returned a relative path under execerrdot=0.
		looked, err := exec.LookPath("git")
		if err != nil {
			t.Fatalf("exec.LookPath(git) under execerrdot=0 failed: %v", err)
		}
		if filepath.IsAbs(looked) {
			t.Fatalf("expected relative path from LookPath, got %q", looked)
		}

		if _, err := gitCommand(context.Background(), checkout, "status"); !errors.Is(err, exec.ErrDot) {
			t.Fatalf("gitCommand with relative PATH and different Dir: err = %v, want exec.ErrDot", err)
		}
		return
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.CommandContext(context.Background(), self, "-test.run=^TestGitCommand_RejectsRelativePATHWithExecErrDotZero$")
	cmd.Env = append(os.Environ(), "GODEBUG=execerrdot=0", envFlag+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("subprocess failed: %v\n%s", err, out)
	}
}
