package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockLogger implements Logger interface for testing.
type mockLogger struct {
	logs []string
}

func (m *mockLogger) Printf(format string, args ...any) (int, error) {
	m.logs = append(m.logs, fmt.Sprintf(format, args...))
	return 0, nil
}

// noopLogger returns a no-op logger.
func noopServiceLogger() Logger {
	return &mockLogger{}
}

func TestNewService(t *testing.T) {
	t.Run("opens valid repo", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		assert.NotNil(t, svc)

		// resolve symlinks for consistent path comparison (macOS /var -> /private/var)
		expected, err := filepath.EvalSymlinks(dir)
		require.NoError(t, err)
		assert.Equal(t, expected, svc.Root())
	})

	t.Run("fails on non-repo", func(t *testing.T) {
		dir := t.TempDir()
		_, err := NewService(dir, noopServiceLogger())
		assert.Error(t, err)
	})

	t.Run("accepts custom vcs command", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger(), "git")
		require.NoError(t, err)
		assert.NotNil(t, svc)

		// verify it works normally with explicit "git"
		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.NotEmpty(t, branch)
	})

	t.Run("defaults to git when vcs command is empty", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger(), "")
		require.NoError(t, err)
		assert.NotNil(t, svc)
	})

	t.Run("defaults to git when no vcs command provided", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		assert.NotNil(t, svc)
	})

	t.Run("fails with invalid vcs command", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		_, err := NewService(dir, noopServiceLogger(), "nonexistent-vcs")
		require.Error(t, err)
	})
}

func TestService_IsDefaultBranch(t *testing.T) {
	t.Run("returns true for master with empty default", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		isDefault, err := svc.IsDefaultBranch("")
		require.NoError(t, err)
		assert.True(t, isDefault)
	})

	t.Run("returns true for main with empty default", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		err = svc.CreateBranch("main")
		require.NoError(t, err)

		isDefault, err := svc.IsDefaultBranch("")
		require.NoError(t, err)
		assert.True(t, isDefault)
	})

	t.Run("returns true for master with explicit default", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		isDefault, err := svc.IsDefaultBranch("master")
		require.NoError(t, err)
		assert.True(t, isDefault)
	})

	t.Run("returns true for develop branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		err = svc.CreateBranch("develop")
		require.NoError(t, err)

		isDefault, err := svc.IsDefaultBranch("develop")
		require.NoError(t, err)
		assert.True(t, isDefault)
	})

	t.Run("returns true for trunk branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		err = svc.CreateBranch("trunk")
		require.NoError(t, err)

		isDefault, err := svc.IsDefaultBranch("trunk")
		require.NoError(t, err)
		assert.True(t, isDefault)
	})

	t.Run("strips origin prefix from default branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// on master, default branch "origin/master" should match after stripping prefix
		isDefault, err := svc.IsDefaultBranch("origin/master")
		require.NoError(t, err)
		assert.True(t, isDefault)
	})

	t.Run("returns false for feature branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		err = svc.CreateBranch("feature-test")
		require.NoError(t, err)

		isDefault, err := svc.IsDefaultBranch("master")
		require.NoError(t, err)
		assert.False(t, isDefault)
	})

	t.Run("returns false for detached HEAD", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		hash, err := svc.HeadHash()
		require.NoError(t, err)

		// checkout commit directly via git CLI to create detached HEAD
		runGit(t, dir, "checkout", hash)

		// re-open service to pick up detached HEAD state
		svc, err = NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		isDefault, err := svc.IsDefaultBranch("")
		require.NoError(t, err)
		assert.False(t, isDefault)
	})
}

func TestService_ResolveBaseBranch(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T, dir string)
		explicit string
		want     string
		errText  string
	}{
		{name: "explicit existing branch", explicit: "release", setup: func(t *testing.T, dir string) {
			runGit(t, dir, "branch", "release")
		}, want: "release"},
		{name: "explicit missing branch", explicit: "release", errText: `base branch "release" does not exist`},
		{name: "prefers main", setup: func(t *testing.T, dir string) {
			runGit(t, dir, "branch", "main")
		}, want: "main"},
		{name: "falls back to master", want: "master"},
		{name: "neither conventional branch exists", setup: func(t *testing.T, dir string) {
			runGit(t, dir, "branch", "-m", "unusual")
		}, errText: "base branch not found: neither main nor master exists"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := setupExternalTestRepo(t)
			if tt.setup != nil {
				tt.setup(t, dir)
			}
			svc, err := NewService(dir, noopServiceLogger())
			require.NoError(t, err)

			got, err := svc.ResolveBaseBranch(tt.explicit)
			if tt.errText != "" {
				require.EqualError(t, err, tt.errText)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestService_MergeBranch(t *testing.T) {
	t.Run("clean merge", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
		runGit(t, dir, "add", "feature.txt")
		runGit(t, dir, "commit", "-m", "feature")
		featureHash := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
		runGit(t, dir, "checkout", "master")

		require.NoError(t, svc.MergeBranch("feature"))
		assert.FileExists(t, filepath.Join(dir, "feature.txt"))
		assert.Equal(t, featureHash, strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD")))
	})

	t.Run("ignores base branch merge options", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
		runGit(t, dir, "add", "feature.txt")
		runGit(t, dir, "commit", "-m", "feature")

		runGit(t, dir, "checkout", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o600))
		runGit(t, dir, "add", "base.txt")
		runGit(t, dir, "commit", "-m", "advance base")
		runGit(t, dir, "config", "branch.master.mergeOptions", "-s ours")

		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		require.NoError(t, svc.MergeBranch("feature"))
		assert.FileExists(t, filepath.Join(dir, "feature.txt"),
			"configured branch merge options must not discard feature content")
	})

	t.Run("uses Git 2.30 compatible config override", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
		runGit(t, dir, "add", "feature.txt")
		runGit(t, dir, "commit", "-m", "feature")
		runGit(t, dir, "checkout", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o600))
		runGit(t, dir, "add", "base.txt")
		runGit(t, dir, "commit", "-m", "advance base")
		runGit(t, dir, "config", "branch.master.mergeOptions", "-s ours")
		t.Setenv("GIT_CONFIG_PARAMETERS", "")

		command := filepath.Join(t.TempDir(), "old-git")
		script := "#!/bin/sh\nif [ -n \"$GIT_CONFIG_PARAMETERS\" ]; then echo 'error: bogus format in GIT_CONFIG_PARAMETERS' >&2; exit 1; fi\nexec git \"$@\"\n"
		require.NoError(t, os.WriteFile(command, []byte(script), 0o755)) //nolint:gosec // executable test fixture
		svc, err := NewService(dir, noopServiceLogger(), command)
		require.NoError(t, err)

		require.NoError(t, svc.MergeBranch("feature"))
		assert.FileExists(t, filepath.Join(dir, "feature.txt"),
			"the compatibility-safe override must still neutralize configured merge options")
	})

	t.Run("branch wins over a same-named tag", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		runGit(t, dir, "tag", "feature")
		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
		runGit(t, dir, "add", "feature.txt")
		runGit(t, dir, "commit", "-m", "feature")
		featureHash := strings.TrimSpace(runGit(t, dir, "rev-parse", "refs/heads/feature"))
		runGit(t, dir, "checkout", "master")
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		require.NoError(t, svc.MergeBranch("feature"))
		assert.Equal(t, featureHash, strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD")))
	})

	t.Run("conflict aborts and preserves branches", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("feature\n"), 0o600))
		runGit(t, dir, "commit", "-am", "feature change")
		featureHash := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))

		runGit(t, dir, "checkout", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("master\n"), 0o600))
		runGit(t, dir, "commit", "-am", "master change")
		masterHash := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))

		err = svc.MergeBranch("feature")
		require.Error(t, err)
		require.ErrorIs(t, err, ErrMergeConflict)
		assert.Equal(t, masterHash, strings.TrimSpace(runGit(t, dir, "rev-parse", "master")))
		assert.Equal(t, featureHash, strings.TrimSpace(runGit(t, dir, "rev-parse", "feature")))
		assert.Equal(t, "master", strings.TrimSpace(runGit(t, dir, "branch", "--show-current")))
		content, readErr := os.ReadFile(filepath.Join(dir, "README.md")) //nolint:gosec // test repo path
		require.NoError(t, readErr)
		assert.Equal(t, "master\n", string(content))
		assert.Empty(t, strings.TrimSpace(runGit(t, dir, "status", "--porcelain")))
	})

	t.Run("non-conflict commit failure is not reported as a conflict", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
		runGit(t, dir, "add", "feature.txt")
		runGit(t, dir, "commit", "-m", "feature")

		runGit(t, dir, "checkout", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o600))
		runGit(t, dir, "add", "base.txt")
		runGit(t, dir, "commit", "-m", "advance base")
		masterHash := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))

		hook := filepath.Join(dir, ".git", "hooks", "prepare-commit-msg")
		require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\necho hook rejected merge >&2\nexit 1\n"), 0o755)) //nolint:gosec // executable hook fixture

		err = svc.MergeBranch("feature")
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrMergeConflict)
		assert.Contains(t, err.Error(), "hook rejected merge")
		assert.Equal(t, masterHash, strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD")))
		assert.Empty(t, strings.TrimSpace(runGit(t, dir, "status", "--porcelain")))
	})

	t.Run("failed incorporation check restores pre-merge state", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		masterHash := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))

		runGit(t, dir, "checkout", "-b", "expected")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "expected.txt"), []byte("expected\n"), 0o600))
		runGit(t, dir, "add", "expected.txt")
		runGit(t, dir, "commit", "-m", "unrelated expected commit")
		expectedHash := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))

		runGit(t, dir, "checkout", "master")
		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
		runGit(t, dir, "add", "feature.txt")
		runGit(t, dir, "commit", "-m", "feature")
		runGit(t, dir, "checkout", "master")

		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		err = svc.MergeBranchCommitContext(t.Context(), "feature", expectedHash)
		require.ErrorContains(t, err, "without incorporating expected commit")
		assert.Equal(t, masterHash, strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD")))
		assert.Empty(t, strings.TrimSpace(runGit(t, dir, "status", "--porcelain")))
		assert.True(t, svc.BranchExists("feature"))
	})
}

func TestService_MergeBranchTipContext(t *testing.T) {
	for _, diverged := range []bool{false, true} {
		t.Run(fmt.Sprintf("diverged=%v", diverged), func(t *testing.T) {
			dir := setupExternalTestRepo(t)
			runGit(t, dir, "checkout", "-b", "feature")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
			runGit(t, dir, "add", "feature.txt")
			runGit(t, dir, "commit", "-m", "feature")
			tip := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
			// a commit added after the caller read the tip must not be merged with it
			require.NoError(t, os.WriteFile(filepath.Join(dir, "later.txt"), []byte("later\n"), 0o600))
			runGit(t, dir, "add", "later.txt")
			runGit(t, dir, "commit", "-m", "later")
			runGit(t, dir, "checkout", "master")
			if diverged {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o600))
				runGit(t, dir, "add", "base.txt")
				runGit(t, dir, "commit", "-m", "base")
			}

			svc, err := NewService(dir, noopServiceLogger())
			require.NoError(t, err)
			require.NoError(t, svc.MergeBranchTipContext(t.Context(), "feature", tip))

			assert.FileExists(t, filepath.Join(dir, "feature.txt"))
			assert.NoFileExists(t, filepath.Join(dir, "later.txt"))
			if !diverged {
				assert.Equal(t, tip, strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD")))
				return
			}
			assert.Equal(t, tip, strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD^2")))
			assert.Equal(t, "Merge branch 'feature'", strings.TrimSpace(runGit(t, dir, "log", "-1", "--format=%s")))
		})
	}
}

func TestService_DeleteBranch(t *testing.T) {
	tests := []struct {
		name   string
		merged bool
	}{
		{name: "deletes merged branch", merged: true},
		{name: "refuses unmerged branch", merged: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := setupExternalTestRepo(t)
			svc, err := NewService(dir, noopServiceLogger())
			require.NoError(t, err)
			runGit(t, dir, "checkout", "-b", "feature")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
			runGit(t, dir, "add", "feature.txt")
			runGit(t, dir, "commit", "-m", "feature")
			runGit(t, dir, "checkout", "master")
			if tt.merged {
				runGit(t, dir, "merge", "feature")
			}

			err = svc.DeleteBranch("feature")
			if tt.merged {
				require.NoError(t, err)
				assert.False(t, svc.BranchExists("feature"))
				return
			}
			require.Error(t, err)
			assert.True(t, svc.BranchExists("feature"))
		})
	}
}

func TestService_DeleteBranchWhoseNameStartsWithDash(t *testing.T) {
	dir := setupExternalTestRepo(t)
	runGit(t, dir, "update-ref", "refs/heads/-feature", "HEAD")
	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)

	require.NoError(t, svc.DeleteBranch("-feature"))
	assert.False(t, svc.BranchExists("-feature"))
}

func TestService_Push(t *testing.T) {
	t.Run("pushes ordinary branch and records upstream", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		remote := t.TempDir()
		runGit(t, remote, "init", "--bare")
		runGit(t, dir, "remote", "add", "origin", remote)
		runGit(t, dir, "checkout", "-b", "feature")

		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		require.NoError(t, svc.Push("feature"))

		assert.Equal(t, strings.TrimSpace(runGit(t, dir, "rev-parse", "feature")),
			strings.TrimSpace(runGit(t, remote, "rev-parse", "refs/heads/feature")))
		assert.Equal(t, "origin/feature", strings.TrimSpace(runGit(t, dir, "rev-parse", "--abbrev-ref", "feature@{upstream}")))
	})

	t.Run("leading plus remains part of branch name", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		remote := t.TempDir()
		runGit(t, remote, "init", "--bare")
		runGit(t, dir, "remote", "add", "origin", remote)
		runGit(t, dir, "update-ref", "refs/heads/+feature", "HEAD")

		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		require.NoError(t, svc.Push("+feature"))

		assert.Equal(t, strings.TrimSpace(runGit(t, dir, "rev-parse", "refs/heads/+feature")),
			strings.TrimSpace(runGit(t, remote, "rev-parse", "refs/heads/+feature")))
		wrongRef := exec.Command("git", "rev-parse", "--verify", "refs/heads/feature")
		wrongRef.Dir = remote
		require.Error(t, wrongRef.Run(), "the leading plus must not become force-refspec syntax")
	})
}

func TestService_UntrackedFiles(t *testing.T) {
	dir := setupExternalTestRepo(t)
	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)

	files, err := svc.UntrackedFiles()
	require.NoError(t, err)
	assert.Empty(t, files)

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub", "deep"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "deep", "a b.txt"), []byte("x\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "top.txt"), []byte("x\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored.txt\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ignored.txt"), []byte("x\n"), 0o600))

	files, err = svc.UntrackedFiles()
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{".gitignore", "sub/deep/a b.txt", "top.txt"}, files)
}

func TestService_WorkTreeContains(t *testing.T) {
	dir := setupExternalTestRepo(t)
	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(dir, link))

	tests := []struct {
		name string
		path string
		want bool
	}{
		{name: "root", path: dir, want: true},
		{name: "existing file", path: filepath.Join(dir, "README.md"), want: true},
		{name: "missing nested directory", path: filepath.Join(dir, "a", "b"), want: true},
		{name: "through a symlink", path: filepath.Join(link, "missing"), want: true},
		{name: "dot-dot named directory inside", path: filepath.Join(dir, "..journal"), want: true},
		{name: "outside", path: filepath.Join(t.TempDir(), "journal"), want: false},
		{name: "parent", path: filepath.Dir(dir), want: false},
		{name: "relative path", path: "journal", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, svc.WorkTreeContains(tc.path))
		})
	}
}

func TestService_PathIgnored(t *testing.T) {
	dir := setupExternalTestRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("journal/\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked.md"), []byte("x\n"), 0o600))
	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)

	tests := []struct {
		name string
		path string
		want bool
	}{
		{name: "ignored path", path: filepath.Join(dir, "journal", "events.jsonl"), want: true},
		{name: "tracked path", path: filepath.Join(dir, "README.md"), want: false},
		{name: "untracked non-ignored path", path: filepath.Join(dir, "untracked.md"), want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ignored, ignoreErr := svc.PathIgnored(tc.path)
			require.NoError(t, ignoreErr)
			assert.Equal(t, tc.want, ignored)
		})
	}

	_, err = svc.PathIgnored(filepath.Join(t.TempDir(), "outside"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "check ignored path")
}

func TestService_WorktreeInspectionAndSafeRemoval(t *testing.T) {
	dir := setupExternalTestRepo(t)
	worktreePath := filepath.Join(dir, ".loopai", "worktrees", "feature")
	rootSvc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	require.NoError(t, rootSvc.EnsureLocalGitignore())
	runGit(t, dir, "worktree", "add", worktreePath, "-b", "feature")
	svc, err := NewService(worktreePath, noopServiceLogger())
	require.NoError(t, err)
	resolvedDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	resolvedWorktreePath, err := filepath.EvalSymlinks(worktreePath)
	require.NoError(t, err)

	worktrees, err := svc.Worktrees()
	require.NoError(t, err)
	require.Len(t, worktrees, 2)
	assert.Equal(t, resolvedDir, worktrees[0].Path)
	assert.Equal(t, "master", worktrees[0].Branch)
	assert.Equal(t, resolvedWorktreePath, worktrees[1].Path)
	assert.Equal(t, "feature", worktrees[1].Branch)

	require.NoError(t, os.WriteFile(filepath.Join(worktreePath, "untracked.txt"), []byte("keep\n"), 0o600))
	dirty, err := svc.IsDirtyAll()
	require.NoError(t, err)
	assert.True(t, dirty)
	err = svc.RemoveWorktreeSafe(worktreePath)
	require.Error(t, err)
	assert.DirExists(t, worktreePath)

	require.NoError(t, os.Remove(filepath.Join(worktreePath, "untracked.txt")))
	mainSvc, err := svc.OpenWorktree(dir)
	require.NoError(t, err)
	require.NoError(t, mainSvc.RemoveWorktreeSafe(worktreePath))
	assert.NoDirExists(t, worktreePath)
}

func TestServiceOpenWorktreeRejectsForeignRepository(t *testing.T) {
	sourceDir := setupExternalTestRepo(t)
	foreignDir := setupExternalTestRepo(t)
	svc, err := NewService(sourceDir, noopServiceLogger())
	require.NoError(t, err)

	opened, err := svc.OpenWorktree(foreignDir)
	require.ErrorIs(t, err, ErrNotSameRepository)
	assert.Nil(t, opened)
}

func TestServiceWorktreePreparationMarkerLifecycle(t *testing.T) {
	dir := setupExternalTestRepo(t)
	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	target := filepath.Join(dir, ".loopai", "worktrees", "marker-test")

	marked, err := svc.HasWorktreePreparationMarker(target)
	require.NoError(t, err)
	assert.False(t, marked)
	require.NoError(t, svc.MarkWorktreePreparation(target))
	marked, err = svc.HasWorktreePreparationMarker(target)
	require.NoError(t, err)
	assert.True(t, marked)
	require.Error(t, svc.MarkWorktreePreparation(target), "an active marker must not be overwritten")
	require.NoError(t, svc.ClearWorktreePreparation(target))
	require.NoError(t, svc.ClearWorktreePreparation(target), "clearing an absent marker is idempotent")
	marked, err = svc.HasWorktreePreparationMarker(target)
	require.NoError(t, err)
	assert.False(t, marked)
}

func TestServiceWorktreePreparationMarkerSyncsDirectoryEntries(t *testing.T) {
	dir := setupExternalTestRepo(t)
	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	target := filepath.Join(dir, ".loopai", "worktrees", "durable-marker")
	markerPath, err := svc.worktreePreparationMarkerPath(target)
	require.NoError(t, err)

	var synced []string
	syncDir := func(path string) error {
		synced = append(synced, path)
		return nil
	}
	require.NoError(t, svc.markWorktreePreparation(target, syncDir))
	assert.Equal(t, []string{filepath.Dir(markerPath)}, synced)

	synced = nil
	require.NoError(t, svc.clearWorktreePreparation(target, syncDir))
	assert.Equal(t, []string{filepath.Dir(markerPath)}, synced)
}

func TestServiceWorktreePreparationMarkerDirectorySyncErrors(t *testing.T) {
	dir := setupExternalTestRepo(t)
	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	target := filepath.Join(dir, ".loopai", "worktrees", "marker-sync-error")
	injected := errors.New("injected directory sync failure")

	err = svc.markWorktreePreparation(target, func(string) error { return injected })
	require.ErrorIs(t, err, injected)
	marked, inspectErr := svc.HasWorktreePreparationMarker(target)
	require.NoError(t, inspectErr)
	assert.False(t, marked, "a marker whose directory entry was not synced must be rolled back")

	require.NoError(t, svc.MarkWorktreePreparation(target))
	err = svc.clearWorktreePreparation(target, func(string) error { return injected })
	require.ErrorIs(t, err, injected)
	marked, inspectErr = svc.HasWorktreePreparationMarker(target)
	require.NoError(t, inspectErr)
	assert.False(t, marked, "the namespace deletion occurred even when its durability sync failed")
}

func TestService_RemoveWorktreeSafeAllowsIgnoredFiles(t *testing.T) {
	dir := setupExternalTestRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "feature")
	runGit(t, dir, "worktree", "add", worktreePath, "-b", "feature")
	require.NoError(t, os.WriteFile(filepath.Join(worktreePath, ".gitignore"), []byte("secret.env\n"), 0o600))
	runGit(t, worktreePath, "add", ".gitignore")
	runGit(t, worktreePath, "commit", "-m", "ignore local secret")
	require.NoError(t, os.WriteFile(filepath.Join(worktreePath, "secret.env"), []byte("keep me\n"), 0o600))

	mainSvc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	require.NoError(t, mainSvc.RemoveWorktreeSafe(worktreePath))
	assert.NoDirExists(t, worktreePath)
}

func TestService_CreateBranchForPlan(t *testing.T) {
	t.Run("returns nil on feature branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create and switch to feature branch
		err = svc.CreateBranch("feature-test")
		require.NoError(t, err)

		log := &mockLogger{}
		svc.log = log

		err = svc.CreateBranchForPlan(filepath.Join(dir, "docs", "plans", "feature.md"), "master", "")
		require.NoError(t, err)

		// should not have logged anything (no branch created)
		assert.Empty(t, log.logs)

		// should still be on feature-test
		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "feature-test", branch)
	})

	t.Run("creates branch from plan file name", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "add-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		err = svc.CreateBranchForPlan(planFile, "master", "")
		require.NoError(t, err)

		// should have created branch
		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "add-feature", branch)

		// should have logged creation
		assert.Len(t, log.logs, 2) // creating branch + committing plan
	})

	t.Run("switches to existing branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create the branch first but stay on master
		err = svc.CreateBranch("existing-feature")
		require.NoError(t, err)
		err = svc.repo.checkoutBranch("master")
		require.NoError(t, err)

		log := &mockLogger{}
		svc.log = log

		// create plan file with matching name
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "existing-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		err = svc.CreateBranchForPlan(planFile, "master", "")
		require.NoError(t, err)

		// should have switched to existing branch
		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "existing-feature", branch)

		// first log should mention "switching"
		assert.Contains(t, log.logs[0], "switching")
	})

	t.Run("fails with other uncommitted changes", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		// create another uncommitted file
		otherFile := filepath.Join(dir, "other.txt")
		require.NoError(t, os.WriteFile(otherFile, []byte("other content"), 0o600))

		err = svc.CreateBranchForPlan(planFile, "master", "")
		require.Error(t, err)
		assert.Equal(t, fmt.Sprintf(
			"cannot create branch \"feature\": worktree has uncommitted changes\n\n"+
				"uncommitted files:\n  other.txt\n\n"+
				"loopai needs to create a feature branch from master to isolate plan work.\n\n"+
				"options:\n"+
				"  git stash && loopai %s && git stash pop   # stash changes temporarily\n"+
				"  git commit -am \"wip\"                       # commit changes first\n"+
				"  loopai --review                            # skip branch creation (review-only mode)",
			planFile), err.Error())
	})

	t.Run("auto-commits plan file if only dirty file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create untracked plan file (the only dirty file)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "new-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# New Feature Plan"), 0o600))

		err = svc.CreateBranchForPlan(planFile, "master", "")
		require.NoError(t, err)

		// should have created branch and committed plan
		assert.Len(t, log.logs, 2)
		assert.Contains(t, log.logs[1], "committing plan file")

		// verify plan was committed
		hasChanges, err := svc.repo.fileHasChanges(planFile)
		require.NoError(t, err)
		assert.False(t, hasChanges, "plan file should be committed")
	})

	t.Run("does not commit if plan already committed", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create and commit plan file while on master
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "committed-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		log := &mockLogger{}
		svc.log = log

		err = svc.CreateBranchForPlan(planFile, "master", "")
		require.NoError(t, err)

		// should only have one log (creating branch, no committing)
		assert.Len(t, log.logs, 1)
		assert.Contains(t, log.logs[0], "creating branch")
	})

	t.Run("strips date prefix from branch name", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create plan file with date prefix
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "2024-01-15-add-auth.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		err = svc.CreateBranchForPlan(planFile, "master", "")
		require.NoError(t, err)

		// branch name should not have date prefix
		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "add-auth", branch)
	})

	t.Run("creates branch from develop as default branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// switch to develop branch (simulating gitflow default)
		require.NoError(t, svc.CreateBranch("develop"))

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "gitflow-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		log := &mockLogger{}
		svc.log = log

		err = svc.CreateBranchForPlan(planFile, "develop", "")
		require.NoError(t, err)

		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "gitflow-feature", branch)
		assert.Len(t, log.logs, 2) // creating branch + committing plan
	})

	t.Run("skips branch creation with origin prefix default", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// switch to feature branch
		require.NoError(t, svc.CreateBranch("feature-x"))

		log := &mockLogger{}
		svc.log = log

		// default branch is "origin/master" but we're on feature-x, should skip
		err = svc.CreateBranchForPlan(filepath.Join(dir, "docs", "plans", "feature.md"), "origin/master", "")
		require.NoError(t, err)
		assert.Empty(t, log.logs) // no branch created
	})

	t.Run("commits plan file with case-mismatched path", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create plan file with specific case
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "Branch-Case.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Branch Case Plan"), 0o600))

		// call CreateBranchForPlan with lowercase path (different case)
		lowercasePlan := filepath.Join(plansDir, "branch-case.md")
		err = svc.CreateBranchForPlan(lowercasePlan, "master", "")
		require.NoError(t, err, "should succeed despite case mismatch in plan file path")

		// verify branch created (name derived from resolved on-disk case)
		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "Branch-Case", branch)

		// verify plan was committed (no uncommitted changes)
		hasChanges, err := svc.repo.fileHasChanges(planFile)
		require.NoError(t, err)
		assert.False(t, hasChanges, "plan file should be committed")
	})

	t.Run("branch override used instead of plan filename", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, &mockLogger{})
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "2026-04-30-some-long-generated-name.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		err = svc.CreateBranchForPlan(planFile, "master", "my-custom-branch")
		require.NoError(t, err)

		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "my-custom-branch", branch)
	})
}

func TestService_MovePlanToCompleted(t *testing.T) {
	t.Run("moves tracked file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create and commit plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		log := &mockLogger{}
		svc.log = log

		err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		// original file should not exist
		_, err = os.Stat(planFile)
		assert.True(t, os.IsNotExist(err))

		// completed file should exist
		completedPath := filepath.Join(plansDir, "completed", "feature.md")
		_, err = os.Stat(completedPath)
		require.NoError(t, err)

		// should have logged the move
		assert.Len(t, log.logs, 1)
		assert.Contains(t, log.logs[0], "moved plan")
	})

	t.Run("moves untracked file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create untracked plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "untracked-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		// original file should not exist
		_, err = os.Stat(planFile)
		assert.True(t, os.IsNotExist(err))

		// completed file should exist
		completedPath := filepath.Join(plansDir, "completed", "untracked-feature.md")
		_, err = os.Stat(completedPath)
		require.NoError(t, err)
	})

	t.Run("leaves unrelated staged changes out of the commit", func(t *testing.T) {
		// pins #435: the archive commit swept unrelated work staged in the main checkout
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		unrelated := filepath.Join(dir, "unrelated.txt")
		require.NoError(t, os.WriteFile(unrelated, []byte("wip"), 0o600))
		require.NoError(t, svc.repo.add(unrelated))

		err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		files := runGit(t, dir, "show", "--name-status", "--format=", "HEAD")
		assert.NotContains(t, files, "unrelated.txt", "unrelated staged file must stay out of the archive commit")
		assert.Contains(t, files, filepath.Join("docs", "plans", "completed", "feature.md"))
		assert.Contains(t, files, filepath.Join("docs", "plans", "feature.md"),
			"git mv stages the source deletion, so the source must be committed too or the rename is half recorded")

		tree := runGit(t, dir, "ls-tree", "-r", "--name-only", "HEAD", "docs/")
		assert.NotContains(t, tree, filepath.Join("docs", "plans", "feature.md")+"\n",
			"plan must not survive at its original path in HEAD")

		assert.Equal(t, "A  unrelated.txt\n", runGit(t, dir, "status", "--porcelain", "--", unrelated),
			"unrelated file must remain staged, not unstaged or discarded")
	})

	t.Run("leaves unrelated staged changes out of the commit for untracked plan", func(t *testing.T) {
		// untracked plan takes the os.Rename fallback, which stages only the destination
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "untracked.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		unrelated := filepath.Join(dir, "unrelated.txt")
		require.NoError(t, os.WriteFile(unrelated, []byte("wip"), 0o600))
		require.NoError(t, svc.repo.add(unrelated))

		err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		files := runGit(t, dir, "show", "--name-status", "--format=", "HEAD")
		assert.NotContains(t, files, "unrelated.txt", "unrelated staged file must stay out of the archive commit")
		assert.Contains(t, files, filepath.Join("docs", "plans", "completed", "untracked.md"))

		assert.Equal(t, "A  unrelated.txt\n", runGit(t, dir, "status", "--porcelain", "--", unrelated),
			"unrelated file must remain staged, not unstaged or discarded")
	})

	t.Run("creates completed directory", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		// verify completed dir doesn't exist
		completedDir := filepath.Join(plansDir, "completed")
		_, err = os.Stat(completedDir)
		require.True(t, os.IsNotExist(err))

		err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		// completed dir should now exist
		info, err := os.Stat(completedDir)
		require.NoError(t, err)
		assert.True(t, info.IsDir())
	})

	t.Run("returns nil if already moved to completed", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create completed directory with plan file already there (simulating prior move)
		plansDir := filepath.Join(dir, "docs", "plans")
		completedDir := filepath.Join(plansDir, "completed")
		require.NoError(t, os.MkdirAll(completedDir, 0o750))
		completedPath := filepath.Join(completedDir, "already-moved.md")
		require.NoError(t, os.WriteFile(completedPath, []byte("# Plan"), 0o600))

		// source file does not exist
		planFile := filepath.Join(plansDir, "already-moved.md")
		_, err = os.Stat(planFile)
		require.True(t, os.IsNotExist(err))

		// should return nil (not error)
		err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		// should have logged skip message
		require.Len(t, log.logs, 1)
		assert.Contains(t, log.logs[0], "already in completed")
	})

	t.Run("returns nil if renamed to compact date in completed", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// simulate prior move that also renamed dashed → compact date prefix
		plansDir := filepath.Join(dir, "docs", "plans")
		completedDir := filepath.Join(plansDir, "completed")
		require.NoError(t, os.MkdirAll(completedDir, 0o750))
		completedPath := filepath.Join(completedDir, "20260512-foo.md")
		require.NoError(t, os.WriteFile(completedPath, []byte("# Plan"), 0o600))

		// caller still references the original dashed-format path
		planFile := filepath.Join(plansDir, "2026-05-12-foo.md")
		_, err = os.Stat(planFile)
		require.True(t, os.IsNotExist(err))

		err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		require.Len(t, log.logs, 1)
		assert.Contains(t, log.logs[0], "already in completed")
		assert.Contains(t, log.logs[0], "renamed")
		assert.Contains(t, log.logs[0], "20260512-foo.md")
	})

	t.Run("returns nil if renamed to dashed date in completed", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// simulate prior move that also renamed compact → dashed date prefix
		plansDir := filepath.Join(dir, "docs", "plans")
		completedDir := filepath.Join(plansDir, "completed")
		require.NoError(t, os.MkdirAll(completedDir, 0o750))
		completedPath := filepath.Join(completedDir, "2026-05-12-foo.md")
		require.NoError(t, os.WriteFile(completedPath, []byte("# Plan"), 0o600))

		// caller still references the original compact-format path
		planFile := filepath.Join(plansDir, "20260512-foo.md")
		_, err = os.Stat(planFile)
		require.True(t, os.IsNotExist(err))

		err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		require.Len(t, log.logs, 1)
		assert.Contains(t, log.logs[0], "already in completed")
		assert.Contains(t, log.logs[0], "renamed")
		assert.Contains(t, log.logs[0], "2026-05-12-foo.md")
	})

	t.Run("moves file renamed in place to compact date", func(t *testing.T) {
		// caller references original dashed path, file was renamed in place to compact
		// e.g. git mv docs/plans/2026-05-12-foo.md docs/plans/20260512-foo.md
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		renamedPath := filepath.Join(plansDir, "20260512-foo.md")
		require.NoError(t, os.WriteFile(renamedPath, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(renamedPath))
		require.NoError(t, svc.repo.commit("add plan with renamed basename"))

		// caller still passes the original dashed path
		planFile := filepath.Join(plansDir, "2026-05-12-foo.md")
		_, err = os.Stat(planFile)
		require.True(t, os.IsNotExist(err))

		err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		// renamed source should be gone
		_, err = os.Stat(renamedPath)
		assert.True(t, os.IsNotExist(err))

		// destination uses the renamed basename
		completedPath := filepath.Join(plansDir, "completed", "20260512-foo.md")
		_, err = os.Stat(completedPath)
		require.NoError(t, err)
	})

	t.Run("moves file renamed in place to dashed date", func(t *testing.T) {
		// mirror: caller references compact, file renamed in place to dashed
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		renamedPath := filepath.Join(plansDir, "2026-05-12-foo.md")
		require.NoError(t, os.WriteFile(renamedPath, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(renamedPath))
		require.NoError(t, svc.repo.commit("add plan with renamed basename"))

		planFile := filepath.Join(plansDir, "20260512-foo.md")
		_, err = os.Stat(planFile)
		require.True(t, os.IsNotExist(err))

		err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		_, err = os.Stat(renamedPath)
		assert.True(t, os.IsNotExist(err))

		completedPath := filepath.Join(plansDir, "completed", "2026-05-12-foo.md")
		_, err = os.Stat(completedPath)
		require.NoError(t, err)
	})

	t.Run("in-place rename wins over stale completed copy", func(t *testing.T) {
		// caller passes original dashed path. file was renamed in place to compact AND a stale
		// completed/<original-basename> exists from a prior run. the in-place rename is the
		// active plan and must be moved; the stale completed/ copy must not short-circuit.
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))

		// active plan at compact basename (renamed in place)
		renamedPath := filepath.Join(plansDir, "20260512-foo.md")
		require.NoError(t, os.WriteFile(renamedPath, []byte("# Plan (current)"), 0o600))
		require.NoError(t, svc.repo.add(renamedPath))
		require.NoError(t, svc.repo.commit("add plan with renamed basename"))

		// stale completed copy at original (dashed) basename from a prior run
		completedDir := filepath.Join(plansDir, "completed")
		require.NoError(t, os.MkdirAll(completedDir, 0o750))
		stalePath := filepath.Join(completedDir, "2026-05-12-foo.md")
		require.NoError(t, os.WriteFile(stalePath, []byte("# Plan (stale)"), 0o600))

		// caller still references the original dashed path
		planFile := filepath.Join(plansDir, "2026-05-12-foo.md")
		_, err = os.Stat(planFile)
		require.True(t, os.IsNotExist(err))

		err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		// renamed source should be gone (was moved, not abandoned)
		_, err = os.Stat(renamedPath)
		assert.True(t, os.IsNotExist(err), "active in-place renamed file should have been moved")

		// destination uses the renamed basename
		movedPath := filepath.Join(completedDir, "20260512-foo.md")
		movedContent, err := os.ReadFile(movedPath) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, "# Plan (current)", string(movedContent), "moved file should contain current content")

		// stale completed copy is left in place (not our responsibility to clean up)
		staleContent, err := os.ReadFile(stalePath) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, "# Plan (stale)", string(staleContent))
	})

	t.Run("collision between in-place rename and stale completed/<altBase> is left untouched", func(t *testing.T) {
		// caller passes original dashed path. file was renamed in place to compact AND a stale
		// completed/<altBase> copy already exists with the same basename (e.g. same slug ran
		// twice on the same day). git mv would refuse, os.Rename fallback would clobber the
		// stale copy and leave the source's deletion unstaged. verify we surface this as
		// already-completed and preserve both files for manual resolution.
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))

		// active plan at compact basename (renamed in place, tracked)
		renamedPath := filepath.Join(plansDir, "20260512-foo.md")
		require.NoError(t, os.WriteFile(renamedPath, []byte("# Plan (current)"), 0o600))
		require.NoError(t, svc.repo.add(renamedPath))
		require.NoError(t, svc.repo.commit("add plan with renamed basename"))

		// stale completed copy at compact basename from a prior run with same slug+date
		completedDir := filepath.Join(plansDir, "completed")
		require.NoError(t, os.MkdirAll(completedDir, 0o750))
		stalePath := filepath.Join(completedDir, "20260512-foo.md")
		require.NoError(t, os.WriteFile(stalePath, []byte("# Plan (stale)"), 0o600))

		// caller references the original dashed path
		planFile := filepath.Join(plansDir, "2026-05-12-foo.md")
		_, err = os.Stat(planFile)
		require.True(t, os.IsNotExist(err))

		// a collision is not an archived plan: it must surface as an error rather than pass for
		// success, and git mv refusing the existing destination must not fall through to a
		// clobbering os.Rename
		err = svc.MovePlanToCompleted(planFile)
		require.ErrorContains(t, err, "refusing to overwrite")

		// active source must be preserved (NOT clobbered, NOT moved)
		activeContent, err := os.ReadFile(renamedPath) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, "# Plan (current)", string(activeContent), "active in-place renamed file must be preserved")

		// stale completed copy must also be preserved (not overwritten)
		staleContent, err := os.ReadFile(stalePath) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, "# Plan (stale)", string(staleContent), "stale completed copy must be preserved")

		// repo must be clean — no dangling deletion of the active source
		dirty, err := svc.repo.isDirty()
		require.NoError(t, err)
		assert.False(t, dirty, "repo must be clean after the refused move")
	})

	t.Run("refuses to overwrite an uncommitted completed copy", func(t *testing.T) {
		// git mv declines the existing destination; the os.Rename fallback used to replace it,
		// and an uncommitted completed/ copy has no other copy anywhere
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		completedDir := filepath.Join(plansDir, "completed")
		require.NoError(t, os.MkdirAll(completedDir, 0o750))
		planFile := filepath.Join(plansDir, "feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan (active)"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))
		existing := filepath.Join(completedDir, "feature.md")
		require.NoError(t, os.WriteFile(existing, []byte("# Plan (uncommitted archive)"), 0o600))

		err = svc.MovePlanToCompleted(planFile)
		require.ErrorContains(t, err, "refusing to overwrite")

		content, err := os.ReadFile(existing) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, "# Plan (uncommitted archive)", string(content))
		assert.FileExists(t, planFile)
	})
}

func TestService_MovePlanToCompletedWithReport(t *testing.T) {
	newPlan := func(t *testing.T, name string) (string, *Service, string) {
		t.Helper()
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, name)
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))
		return dir, svc, planFile
	}

	t.Run("commits plan and sidecar together", func(t *testing.T) {
		dir, svc, planFile := newPlan(t, "feature.md")
		before := strings.TrimSpace(runGit(t, dir, "rev-list", "--count", "HEAD"))

		require.NoError(t, svc.MovePlanToCompletedWithReport(planFile, []byte("# Report: Feature\n")))

		after := strings.TrimSpace(runGit(t, dir, "rev-list", "--count", "HEAD"))
		assert.Equal(t, "2", before)
		assert.Equal(t, "3", after)
		assert.Equal(t, "move completed plan: feature.md (+ report)",
			strings.TrimSpace(runGit(t, dir, "log", "-1", "--format=%s")))
		completedDir := filepath.Join(dir, "docs", "plans", "completed")
		assert.FileExists(t, filepath.Join(completedDir, "feature.md"))
		reportPath := filepath.Join(completedDir, "feature.report.md")
		report, err := os.ReadFile(reportPath) //nolint:gosec // test-owned path
		require.NoError(t, err)
		assert.Equal(t, "# Report: Feature\n", string(report))
		info, err := os.Stat(reportPath)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
		changed := runGit(t, dir, "show", "--format=", "--name-status", "HEAD")
		assert.Contains(t, changed, "docs/plans/completed/feature.md")
		assert.Contains(t, changed, "docs/plans/completed/feature.report.md")
	})

	t.Run("empty report preserves legacy commit", func(t *testing.T) {
		dir, svc, planFile := newPlan(t, "legacy.md")

		require.NoError(t, svc.MovePlanToCompletedWithReport(planFile, nil))

		assert.Equal(t, "move completed plan: legacy.md",
			strings.TrimSpace(runGit(t, dir, "log", "-1", "--format=%s")))
		assert.NoFileExists(t, filepath.Join(dir, "docs", "plans", "completed", "legacy.report.md"))
	})

	for _, sourceState := range []string{"tracked", "untracked", "newly staged"} {
		for _, reportFails := range []bool{false, true} {
			t.Run(fmt.Sprintf("isolates archive of %s plan with report failure %t", sourceState, reportFails), func(t *testing.T) {
				dir, svc, planFile := newPlan(t, "isolated.md")
				if sourceState != "tracked" {
					runGit(t, dir, "rm", "--cached", "docs/plans/isolated.md")
					runGit(t, dir, "commit", "-m", "leave plan untracked")
					if sourceState == "newly staged" {
						runGit(t, dir, "add", "docs/plans/isolated.md")
					}
				}
				require.NoError(t, os.WriteFile(filepath.Join(dir, "unrelated.txt"), []byte("user work\n"), 0o600))
				runGit(t, dir, "add", "unrelated.txt")
				reportPath := filepath.Join(dir, "docs", "plans", "completed", "isolated.report.md")
				if reportFails {
					require.NoError(t, os.MkdirAll(reportPath, 0o750))
				}

				err := svc.MovePlanToCompletedWithReport(planFile, []byte("# Report: Isolated\n"))
				if reportFails {
					require.ErrorIs(t, err, ErrCompletionReportWrite)
				} else {
					require.NoError(t, err)
				}

				changed := strings.Fields(runGit(t, dir, "show", "--format=", "--name-only", "--no-renames", "HEAD"))
				want := []string{"docs/plans/completed/isolated.md"}
				if sourceState == "tracked" {
					want = append(want, "docs/plans/isolated.md")
				}
				if !reportFails {
					want = append(want, "docs/plans/completed/isolated.report.md")
				}
				assert.ElementsMatch(t, want, changed)
				assert.Equal(t, "A  unrelated.txt", strings.TrimSpace(runGit(t, dir, "status", "--porcelain")))
			})
		}
	}

	t.Run("report write failure still commits the plan move", func(t *testing.T) {
		dir, svc, planFile := newPlan(t, "report-failure.md")
		reportPath := filepath.Join(dir, "docs", "plans", "completed", "report-failure.report.md")
		require.NoError(t, os.MkdirAll(reportPath, 0o750))

		err := svc.MovePlanToCompletedWithReport(planFile, []byte("# Report: unavailable\n"))

		require.ErrorIs(t, err, ErrCompletionReportWrite)
		assert.Equal(t, "move completed plan: report-failure.md",
			strings.TrimSpace(runGit(t, dir, "log", "-1", "--format=%s")))
		assert.FileExists(t, filepath.Join(dir, "docs", "plans", "completed", "report-failure.md"))
		assert.DirExists(t, reportPath)
	})

	t.Run("untracked plan uses the rename fallback", func(t *testing.T) {
		dir, svc, planFile := newPlan(t, "untracked.md")
		runGit(t, dir, "rm", "--cached", "docs/plans/untracked.md")
		runGit(t, dir, "commit", "-m", "leave plan untracked")

		require.NoError(t, svc.MovePlanToCompletedWithReport(planFile, []byte("# Report: Untracked\n")))

		assert.NoFileExists(t, planFile)
		assert.FileExists(t, filepath.Join(dir, "docs", "plans", "completed", "untracked.md"))
		assert.FileExists(t, filepath.Join(dir, "docs", "plans", "completed", "untracked.report.md"))
	})

	t.Run("completed directory creation failure is returned", func(t *testing.T) {
		dir, svc, planFile := newPlan(t, "blocked-dir.md")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "docs", "plans", "completed"), []byte("blocked\n"), 0o600))

		err := svc.MovePlanToCompletedWithReport(planFile, []byte("# Report: Blocked\n"))

		require.ErrorContains(t, err, "create completed dir")
		assert.FileExists(t, planFile)
	})

	t.Run("adds missing report to an already archived plan once", func(t *testing.T) {
		dir, svc, planFile := newPlan(t, "archived.md")
		require.NoError(t, svc.MovePlanToCompleted(planFile))
		before := strings.TrimSpace(runGit(t, dir, "rev-list", "--count", "HEAD"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "unrelated.txt"), []byte("user work\n"), 0o600))
		runGit(t, dir, "add", "unrelated.txt")

		require.NoError(t, svc.MovePlanToCompletedWithReport(planFile, []byte("# Report: Archived\n")))
		afterFirst := strings.TrimSpace(runGit(t, dir, "rev-list", "--count", "HEAD"))
		require.NoError(t, svc.MovePlanToCompletedWithReport(planFile, []byte("replacement")))
		afterSecond := strings.TrimSpace(runGit(t, dir, "rev-list", "--count", "HEAD"))

		assert.Equal(t, "3", before)
		assert.Equal(t, "4", afterFirst)
		assert.Equal(t, afterFirst, afterSecond)
		assert.Equal(t, "add completion report: archived.md",
			strings.TrimSpace(runGit(t, dir, "log", "-1", "--format=%s")))
		report, err := os.ReadFile(filepath.Join(dir, "docs", "plans", "completed", "archived.report.md")) //nolint:gosec // test-owned path
		require.NoError(t, err)
		assert.Equal(t, "# Report: Archived\n", string(report))
		assert.Equal(t, "docs/plans/completed/archived.report.md",
			strings.TrimSpace(runGit(t, dir, "show", "--format=", "--name-only", "HEAD")))
		assert.Equal(t, "A  unrelated.txt", strings.TrimSpace(runGit(t, dir, "status", "--porcelain")))
	})

	t.Run("archived sidecar inspection failure is returned", func(t *testing.T) {
		dir, svc, planFile := newPlan(t, "inspect-failure.md")
		require.NoError(t, svc.MovePlanToCompleted(planFile))
		reportPath := filepath.Join(dir, "docs", "plans", "completed", "inspect-failure.report.md")
		require.NoError(t, os.Symlink(reportPath, reportPath))

		err := svc.MovePlanToCompletedWithReport(planFile, []byte("# Report: Inspect failure\n"))

		require.ErrorIs(t, err, ErrCompletionReportWrite)
		require.ErrorContains(t, err, "inspect sidecar")
	})

	t.Run("archived sidecar write failure is returned", func(t *testing.T) {
		dir, svc, planFile := newPlan(t, "archived-write-failure.md")
		require.NoError(t, svc.MovePlanToCompleted(planFile))
		reportPath := filepath.Join(dir, "docs", "plans", "completed", "archived-write-failure.report.md")
		require.NoError(t, os.Symlink(filepath.Join(dir, "missing", "report.md"), reportPath))

		err := svc.MovePlanToCompletedWithReport(planFile, []byte("# Report: Write failure\n"))

		require.ErrorIs(t, err, ErrCompletionReportWrite)
	})

	t.Run("archived sidecar commit failure is returned", func(t *testing.T) {
		dir, svc, planFile := newPlan(t, "archived-commit-failure.md")
		require.NoError(t, svc.MovePlanToCompleted(planFile))
		hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
		require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755)) //nolint:gosec // executable test fixture

		err := svc.MovePlanToCompletedWithReport(planFile, []byte("# Report: Commit failure\n"))

		require.ErrorContains(t, err, "commit completion report")
		require.NoError(t, svc.ValidateFinalizingPlanWorktreeRemoval(planFile), "report-only staged addition is recoverable")
		reportPath := filepath.Join(dir, "docs", "plans", "completed", "archived-commit-failure.report.md")
		require.NoError(t, os.WriteFile(reportPath, []byte("user edit\n"), 0o600))
		require.ErrorContains(t, svc.ValidateFinalizingPlanWorktreeRemoval(planFile), "report changes")
		runGit(t, dir, "checkout", "--", reportPath)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "unrelated.txt"), []byte("user work\n"), 0o600))
		require.ErrorContains(t, svc.ValidateFinalizingPlanWorktreeRemoval(planFile), "unrelated changes")
	})
}

func TestService_EnsureHasCommits(t *testing.T) {
	t.Run("returns nil when repo has commits", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		promptCalled := false
		promptFn := func() bool {
			promptCalled = true
			return true
		}

		err = svc.EnsureHasCommits(promptFn)
		require.NoError(t, err)

		// prompt should not have been called
		assert.False(t, promptCalled)
	})

	t.Run("creates initial commit when user accepts", func(t *testing.T) {
		// create empty repo (no commits)
		dir := t.TempDir()
		runGit(t, dir, "init")
		runGit(t, dir, "config", "user.email", "test@test.com")
		runGit(t, dir, "config", "user.name", "test")
		runGit(t, dir, "config", "commit.gpgsign", "false")

		// create a file to commit
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test"), 0o600))

		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		promptCalled := false
		promptFn := func() bool {
			promptCalled = true
			return true
		}

		err = svc.EnsureHasCommits(promptFn)
		require.NoError(t, err)

		// prompt should have been called
		assert.True(t, promptCalled)

		// repo should now have commits
		hasCommits, err := svc.HasCommits()
		require.NoError(t, err)
		assert.True(t, hasCommits)
	})

	t.Run("creates initial commit with trailer when configured", func(t *testing.T) {
		dir := t.TempDir()
		runGit(t, dir, "init")
		runGit(t, dir, "config", "user.email", "test@test.com")
		runGit(t, dir, "config", "user.name", "test")
		runGit(t, dir, "config", "commit.gpgsign", "false")

		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test"), 0o600))

		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		svc.SetCommitTrailer("Co-authored-by: ralphex <noreply@ralphex.com>")

		err = svc.EnsureHasCommits(func() bool { return true })
		require.NoError(t, err)

		// verify trailer in commit message
		out := runGit(t, dir, "log", "-1", "--format=%B")
		assert.Contains(t, out, "Co-authored-by: ralphex <noreply@ralphex.com>")
	})

	t.Run("returns error when user declines", func(t *testing.T) {
		// create empty repo (no commits)
		dir := t.TempDir()
		runGit(t, dir, "init")
		runGit(t, dir, "config", "user.email", "test@test.com")
		runGit(t, dir, "config", "user.name", "test")
		runGit(t, dir, "config", "commit.gpgsign", "false")

		// create a file so we're not completely empty
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test"), 0o600))

		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		promptFn := func() bool { return false }

		err = svc.EnsureHasCommits(promptFn)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrInitialCommitDeclined)
		assert.Contains(t, err.Error(), "no commits")
	})

	t.Run("returns error when no files to commit", func(t *testing.T) {
		// create empty repo with no files
		dir := t.TempDir()
		runGit(t, dir, "init")
		runGit(t, dir, "config", "user.email", "test@test.com")
		runGit(t, dir, "config", "user.name", "test")
		runGit(t, dir, "config", "commit.gpgsign", "false")

		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		promptFn := func() bool { return true }

		err = svc.EnsureHasCommits(promptFn)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no files to commit")
	})
}

func TestService_EnsureLocalGitignore(t *testing.T) {
	t.Run("rejects symlinked .loopai directory", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(dir, ".loopai")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		err = svc.EnsureLocalGitignore()
		require.ErrorContains(t, err, "symbolic link")
		assert.NoFileExists(t, filepath.Join(outside, ".gitignore"))
		assert.NoDirExists(t, filepath.Join(outside, "progress"))
		assert.NoDirExists(t, filepath.Join(outside, "worktrees"))
	})

	t.Run("creates .loopai/.gitignore", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		err = svc.EnsureLocalGitignore()
		require.NoError(t, err)
		assert.Len(t, log.logs, 1)
		assert.Contains(t, log.logs[0], ".loopai/.gitignore")

		gitignorePath := filepath.Join(dir, ".loopai", ".gitignore")
		content, err := os.ReadFile(gitignorePath) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, ".gitignore\nprogress/\nworktrees/\nacp/\n", string(content))
	})

	t.Run("idempotent when content matches", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai"), 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, ".loopai", ".gitignore"),
			[]byte(".gitignore\nprogress/\nworktrees/\nacp/\n"), 0o600))

		err = svc.EnsureLocalGitignore()
		require.NoError(t, err)
		assert.Empty(t, log.logs, "should not log when content already matches")
	})

	t.Run("upgrades an untracked file generated by an earlier version", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai"), 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, ".loopai", ".gitignore"),
			[]byte(".gitignore\nprogress/\nworktrees/\n"), 0o600))

		require.NoError(t, svc.EnsureLocalGitignore())
		require.Len(t, log.logs, 1)
		assert.Contains(t, log.logs[0], "updated .loopai/.gitignore")
		content, err := os.ReadFile(filepath.Join(dir, ".loopai", ".gitignore")) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, ".gitignore\nprogress/\nworktrees/\nacp/\n", string(content))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai", "acp"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", "acp", "session.json"), []byte("{}"), 0o600))
		assert.Empty(t, runGit(t, dir, "status", "--porcelain"))
		_, statErr := os.Stat(filepath.Join(dir, ".loopai", "acp", ".gitignore"))
		assert.True(t, os.IsNotExist(statErr), "an upgraded file needs no per-directory fallback")
	})

	t.Run("leaves a tracked file with the earlier generated content alone", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		legacy := ".gitignore\nprogress/\nworktrees/\n"
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", ".gitignore"), []byte(legacy), 0o600))
		runGit(t, dir, "add", "-f", ".loopai/.gitignore")
		runGit(t, dir, "commit", "-m", "track loopai ignore")

		require.NoError(t, svc.EnsureLocalGitignore())
		require.Len(t, log.logs, 1)
		assert.Contains(t, log.logs[0], "preserved custom")
		content, err := os.ReadFile(filepath.Join(dir, ".loopai", ".gitignore")) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, legacy, string(content))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", "acp", "session.json"), []byte("{}"), 0o600))
		assert.Empty(t, runGit(t, dir, "status", "--porcelain"))
	})

	t.Run("preserves custom tracked content and installs local excludes", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai"), 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, ".loopai", ".gitignore"),
			[]byte("custom-rule\n"), 0o600))
		runGit(t, dir, "add", ".loopai/.gitignore")
		runGit(t, dir, "commit", "-m", "add custom loopai ignore")

		err = svc.EnsureLocalGitignore()
		require.NoError(t, err)
		assert.Len(t, log.logs, 1)
		assert.Contains(t, log.logs[0], "preserved custom")

		content, err := os.ReadFile(filepath.Join(dir, ".loopai", ".gitignore")) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, "custom-rule\n", string(content))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai", "progress"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", "progress", "run.log"), []byte("log"), 0o600))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai", "worktrees", "feature"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", "worktrees", "feature", "file"), []byte("data"), 0o600))
		assert.Empty(t, runGit(t, dir, "status", "--porcelain"))
	})

	t.Run("custom negations cannot expose runtime artifacts", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai"), 0o750))
		custom := ".gitignore\n!progress/\n!progress/**\n!worktrees/\n!worktrees/**\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", ".gitignore"), []byte(custom), 0o600))
		runGit(t, dir, "add", "-f", ".loopai/.gitignore")
		runGit(t, dir, "commit", "-m", "add custom loopai ignore")

		require.NoError(t, svc.EnsureLocalGitignore())
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", "progress", "run.log"), []byte("secret\n"), 0o600))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai", "worktrees", "feature"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", "worktrees", "feature", "file"), []byte("artifact\n"), 0o600))

		assert.Empty(t, runGit(t, dir, "status", "--porcelain"))
		content, readErr := os.ReadFile(filepath.Join(dir, ".loopai", ".gitignore")) //nolint:gosec // test file
		require.NoError(t, readErr)
		assert.Equal(t, custom, string(content))
	})

	t.Run("preserves tracked runtime directory ignore files", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai", "progress"), 0o750))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai", "worktrees"), 0o750))
		customRoot := ".gitignore\n!progress/\n!progress/**\n!worktrees/\n!worktrees/**\n"
		progressRules := "*.keep\n"
		worktreeRules := "# project-owned\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", ".gitignore"), []byte(customRoot), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", "progress", ".gitignore"), []byte(progressRules), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", "worktrees", ".gitignore"), []byte(worktreeRules), 0o600))
		runGit(t, dir, "add", "-f", ".loopai/.gitignore", ".loopai/progress/.gitignore", ".loopai/worktrees/.gitignore")
		runGit(t, dir, "commit", "-m", "add project runtime ignore rules")

		require.NoError(t, svc.EnsureLocalGitignore())
		progressContent, err := os.ReadFile(filepath.Join(dir, ".loopai", "progress", ".gitignore")) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, progressRules, string(progressContent))
		worktreeContent, err := os.ReadFile(filepath.Join(dir, ".loopai", "worktrees", ".gitignore")) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, worktreeRules, string(worktreeContent))
		assert.Empty(t, runGit(t, dir, "status", "--porcelain"))
	})

	t.Run("creates .loopai dir if missing", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		_, err = os.Stat(filepath.Join(dir, ".loopai"))
		assert.True(t, os.IsNotExist(err))

		err = svc.EnsureLocalGitignore()
		require.NoError(t, err)

		info, err := os.Stat(filepath.Join(dir, ".loopai"))
		require.NoError(t, err)
		assert.True(t, info.IsDir())
	})

	t.Run("does not modify root .gitignore", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		rootGitignore := filepath.Join(dir, ".gitignore")
		_, err = os.Stat(rootGitignore)
		rootExistedBefore := !os.IsNotExist(err)

		err = svc.EnsureLocalGitignore()
		require.NoError(t, err)

		if !rootExistedBefore {
			_, err = os.Stat(rootGitignore)
			assert.True(t, os.IsNotExist(err), "root .gitignore should not be created")
		}
	})
}

func TestEnsureRuntimeDirectoryIgnored(t *testing.T) {
	t.Run("creates the directory and an ignore file that hides it from status", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		runtimeDir := filepath.Join(dir, ".loopai", "acp")
		require.NoError(t, EnsureRuntimeDirectoryIgnored(runtimeDir))

		content, err := os.ReadFile(filepath.Join(runtimeDir, ".gitignore")) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, "*\n", string(content))
		require.NoError(t, os.WriteFile(filepath.Join(runtimeDir, "binding.json"), []byte("{}"), 0o600))
		assert.Empty(t, runGit(t, dir, "status", "--porcelain", "--untracked-files=all"))
		require.NoError(t, EnsureRuntimeDirectoryIgnored(runtimeDir), "a second call is a no-op")
	})

	t.Run("keeps an existing ignore file", func(t *testing.T) {
		runtimeDir := filepath.Join(t.TempDir(), "acp")
		require.NoError(t, os.MkdirAll(runtimeDir, 0o750))
		const owned = "# project-owned\n"
		require.NoError(t, os.WriteFile(filepath.Join(runtimeDir, ".gitignore"), []byte(owned), 0o600))

		require.NoError(t, EnsureRuntimeDirectoryIgnored(runtimeDir))
		content, err := os.ReadFile(filepath.Join(runtimeDir, ".gitignore")) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, owned, string(content))
	})

	t.Run("refuses a symlinked ignore file", func(t *testing.T) {
		runtimeDir := filepath.Join(t.TempDir(), "acp")
		require.NoError(t, os.MkdirAll(runtimeDir, 0o750))
		target := filepath.Join(t.TempDir(), "elsewhere")
		if err := os.Symlink(target, filepath.Join(runtimeDir, ".gitignore")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		require.ErrorContains(t, EnsureRuntimeDirectoryIgnored(runtimeDir), "symbolic link")
		assert.NoFileExists(t, target)
	})

	t.Run("refuses a path that is not a directory", func(t *testing.T) {
		runtimeDir := filepath.Join(t.TempDir(), "acp")
		require.NoError(t, os.WriteFile(runtimeDir, []byte("file"), 0o600))

		require.ErrorContains(t, EnsureRuntimeDirectoryIgnored(runtimeDir), "not a directory")
	})
}

func TestService_GetDefaultBranch(t *testing.T) {
	t.Run("returns detected default branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		branch := svc.GetDefaultBranch()
		assert.Equal(t, "master", branch)
	})

	t.Run("returns main when main branch exists", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create main branch
		err = svc.CreateBranch("main")
		require.NoError(t, err)

		branch := svc.GetDefaultBranch()
		assert.Equal(t, "main", branch)
	})
}

func TestService_DiffStats(t *testing.T) {
	t.Run("returns zero stats when on same branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		stats, err := svc.DiffStats("master")
		require.NoError(t, err)
		assert.Equal(t, 0, stats.Files)
		assert.Equal(t, 0, stats.Additions)
		assert.Equal(t, 0, stats.Deletions)
	})

	t.Run("returns zero stats for nonexistent branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		stats, err := svc.DiffStats("nonexistent")
		require.NoError(t, err)
		assert.Equal(t, 0, stats.Files)
	})

	t.Run("returns stats for changes on feature branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create feature branch
		err = svc.CreateBranch("feature")
		require.NoError(t, err)

		// add a new file
		newFile := filepath.Join(dir, "feature.txt")
		require.NoError(t, os.WriteFile(newFile, []byte("line1\nline2\n"), 0o600))
		require.NoError(t, svc.repo.add("feature.txt"))
		require.NoError(t, svc.repo.commit("add feature file"))

		stats, err := svc.DiffStats("master")
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Files)
		assert.Equal(t, 2, stats.Additions)
		assert.Equal(t, 0, stats.Deletions)
	})

	t.Run("local branch wins over a same-named tag", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		require.NoError(t, svc.CreateBranch("feature"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("line1\nline2\n"), 0o600))
		require.NoError(t, svc.repo.add("feature.txt"))
		require.NoError(t, svc.repo.commit("add feature file"))
		runGit(t, dir, "tag", "master")

		stats, err := svc.DiffStats("master")
		require.NoError(t, err)
		assert.Equal(t, DiffStats{Files: 1, Additions: 2}, stats)
	})

	t.Run("returns stats using commit hash as base ref", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// get initial commit hash to use as base ref
		baseHash := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))

		// create feature branch with changes
		err = svc.CreateBranch("feature")
		require.NoError(t, err)

		newFile := filepath.Join(dir, "feature.txt")
		require.NoError(t, os.WriteFile(newFile, []byte("line1\nline2\nline3\n"), 0o600))
		require.NoError(t, svc.repo.add("feature.txt"))
		require.NoError(t, svc.repo.commit("add feature file"))

		// use commit hash instead of branch name
		stats, err := svc.DiffStats(baseHash)
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Files)
		assert.Equal(t, 3, stats.Additions)
		assert.Equal(t, 0, stats.Deletions)

		// also works with short hash (7 chars)
		shortHash := baseHash[:7]
		stats, err = svc.DiffStats(shortHash)
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Files)
		assert.Equal(t, 3, stats.Additions)
		assert.Equal(t, 0, stats.Deletions)
	})
}

func TestService_CommitsBetweenAndDiffNameStatus(t *testing.T) {
	dir := setupExternalTestRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "deleted.txt"), []byte("remove me\n"), 0o600))
	runGit(t, dir, "add", "deleted.txt")
	runGit(t, dir, "commit", "-m", "add base fixture")

	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	require.NoError(t, svc.CreateBranch("feature-facts"))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Updated\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "added.txt"), []byte("new\n"), 0o600))
	runGit(t, dir, "add", "README.md", "added.txt")
	runGit(t, dir, "commit", "-m", "modify and add")

	require.NoError(t, os.Remove(filepath.Join(dir, "deleted.txt")))
	runGit(t, dir, "add", "deleted.txt")
	runGit(t, dir, "commit", "-m", "delete old file")

	commits, err := svc.CommitsBetween("master", "HEAD")
	require.NoError(t, err)
	require.Len(t, commits, 2)
	assert.Len(t, commits[0].Hash, 40)
	assert.Equal(t, "delete old file", commits[0].Subject)
	assert.Len(t, commits[1].Hash, 40)
	assert.Equal(t, "modify and add", commits[1].Subject)

	changes, err := svc.DiffNameStatus("master")
	require.NoError(t, err)
	assert.ElementsMatch(t, []FileChange{
		{Status: "A", Path: "added.txt"},
		{Status: "M", Path: "README.md"},
		{Status: "D", Path: "deleted.txt"},
	}, changes)
}

func TestService_DiffContextVariants(t *testing.T) {
	setup := func(t *testing.T) (*Service, string) {
		t.Helper()
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		require.NoError(t, svc.CreateBranch("feature-ctx"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "added.txt"), []byte("one\ntwo\n"), 0o600))
		runGit(t, dir, "add", "added.txt")
		runGit(t, dir, "commit", "-m", "add file")
		return svc, dir
	}

	t.Run("match the context-free calls", func(t *testing.T) {
		svc, _ := setup(t)
		stats, err := svc.DiffStatsContext(t.Context(), "master")
		require.NoError(t, err)
		legacy, err := svc.DiffStats("master")
		require.NoError(t, err)
		assert.Equal(t, legacy, stats)
		assert.Equal(t, 2, stats.Additions)

		changes, err := svc.DiffNameStatusContext(t.Context(), "master")
		require.NoError(t, err)
		assert.Equal(t, []FileChange{{Status: "A", Path: "added.txt"}}, changes)
	})

	t.Run("unknown base keeps zero stats", func(t *testing.T) {
		svc, _ := setup(t)
		stats, err := svc.DiffStatsContext(t.Context(), "no-such-branch")
		require.NoError(t, err)
		assert.Zero(t, stats)
		hash, err := svc.ResolveDiffBaseContext(t.Context(), "no-such-branch")
		require.NoError(t, err)
		assert.Empty(t, hash)
	})

	t.Run("resolved base gives both lookups the same range", func(t *testing.T) {
		svc, dir := setup(t)
		base := strings.TrimSpace(runGit(t, dir, "rev-parse", "master"))
		// a remote-only main beside a tag of the same name at HEAD: diff stats reach the
		// remote-tracking branch, while Git hands the bare name to the tag
		runGit(t, dir, "update-ref", "refs/remotes/origin/main", base)
		runGit(t, dir, "tag", "main", "HEAD")

		stats, err := svc.DiffStatsContext(t.Context(), "main")
		require.NoError(t, err)
		assert.Equal(t, 2, stats.Additions)
		changes, err := svc.DiffNameStatusContext(t.Context(), "main")
		require.NoError(t, err)
		assert.Empty(t, changes, "the bare name reaches the tag, which is HEAD")

		hash, err := svc.ResolveDiffBaseContext(t.Context(), "main")
		require.NoError(t, err)
		assert.Equal(t, base, hash, "the base resolves as diff stats resolve it")
		resolvedStats, err := svc.DiffStatsContext(t.Context(), hash)
		require.NoError(t, err)
		assert.Equal(t, stats, resolvedStats)
		changes, err = svc.DiffNameStatusContext(t.Context(), hash)
		require.NoError(t, err)
		assert.Equal(t, []FileChange{{Status: "A", Path: "added.txt"}}, changes)
	})

	t.Run("a failed lookup is an error, not an unresolvable base or zero stats", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("custom VCS fixture uses a POSIX shell")
		}
		_, dir := setup(t)
		// a remote-only main, which only the remote-tracking lookup finds
		runGit(t, dir, "update-ref", "refs/remotes/origin/main", strings.TrimSpace(runGit(t, dir, "rev-parse", "master")))
		const fail = `) echo "fatal: object store corrupt" >&2; exit 128;; esac`
		for _, tc := range []struct {
			name, failing, base string
			resolves            bool
		}{
			// the ref is found, then its commit lookup fails
			{name: "commit lookup", failing: `case "$*" in *"^{commit}"*` + fail, base: "master"},
			// every ref lookup fails, so no candidate is found either
			{name: "every lookup", failing: `case "$*" in "show-ref "*|"rev-parse --verify "*` + fail, base: "master"},
			// the local lookup reports main absent, then the remote-tracking lookup fails
			{name: "remote-tracking lookup", failing: `case "$*" in "show-ref --verify --quiet refs/remotes/origin/main"` + fail,
				base: "main"},
			// the base resolves, then the diff's own HEAD lookup fails
			{name: "head lookup", failing: `case "$*" in "rev-parse --verify --quiet HEAD^{commit}"` + fail, base: "master",
				resolves: true},
		} {
			command := filepath.Join(t.TempDir(), "failing-git")
			script := "#!/bin/sh\n" + tc.failing + "\nexec git \"$@\"\n"
			require.NoError(t, os.WriteFile(command, []byte(script), 0o755)) //nolint:gosec // executable test fixture
			svc, err := NewService(dir, noopServiceLogger(), command)
			require.NoError(t, err, tc.name)

			base, err := svc.ResolveDiffBaseContext(t.Context(), tc.base)
			if tc.resolves {
				require.NoError(t, err, tc.name)
				require.NotEmpty(t, base, tc.name)
			} else {
				require.ErrorContains(t, err, "object store corrupt", tc.name)
				assert.Empty(t, base, tc.name)
				base = tc.base
			}
			stats, err := svc.DiffStatsContext(t.Context(), base)
			require.ErrorContains(t, err, "object store corrupt", tc.name)
			assert.Zero(t, stats, tc.name)
		}
	})

	t.Run("canceled context is an error, not zero stats", func(t *testing.T) {
		svc, _ := setup(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := svc.DiffStatsContext(ctx, "master")
		require.ErrorIs(t, err, context.Canceled)
		_, err = svc.DiffNameStatusContext(ctx, "master")
		require.ErrorIs(t, err, context.Canceled)
		_, err = svc.ResolveDiffBaseContext(ctx, "master")
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("a stalled vcs command ends at the deadline", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("custom VCS fixture uses a POSIX shell")
		}
		_, dir := setup(t)
		stall := filepath.Join(t.TempDir(), "stall")
		command := filepath.Join(t.TempDir(), "stalling-git")
		script := "#!/bin/sh\nif [ -e '" + stall + "' ]; then sleep 30; fi\nexec git \"$@\"\n"
		require.NoError(t, os.WriteFile(command, []byte(script), 0o755)) //nolint:gosec // executable test fixture
		svc, err := NewService(dir, noopServiceLogger(), command)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(stall, nil, 0o600))

		for name, call := range map[string]func(context.Context) error{
			"diff stats": func(ctx context.Context) error { _, err := svc.DiffStatsContext(ctx, "master"); return err },
			"name-status": func(ctx context.Context) error {
				_, err := svc.DiffNameStatusContext(ctx, "master")
				return err
			},
			"snapshot": func(ctx context.Context) error { _, err := svc.WorkingTreeSnapshotContext(ctx); return err },
			"resolve": func(ctx context.Context) error {
				_, err := svc.ResolveDiffBaseContext(ctx, "master")
				return err
			},
		} {
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			start := time.Now()
			err := call(ctx)
			cancel()
			require.ErrorIs(t, err, context.DeadlineExceeded, name)
			assert.Less(t, time.Since(start), 15*time.Second, name)
		}
	})
}

func TestService_ShowFile(t *testing.T) {
	dir := setupExternalTestRepo(t)
	reportPath := filepath.Join(dir, "docs", "plans", "completed", "feature.report.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(reportPath), 0o750))
	const report = "# Report: Feature\n\nbody\n\n"
	require.NoError(t, os.WriteFile(reportPath, []byte(report), 0o600))
	runGit(t, dir, "add", "docs/plans/completed/feature.report.md")
	runGit(t, dir, "commit", "-m", "add report")

	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)

	body, err := svc.ShowFile("HEAD", reportPath)
	require.NoError(t, err)
	assert.Equal(t, report, string(body), "ShowFile must preserve the report body exactly")

	_, err = svc.ShowFile("HEAD", filepath.Join(dir, "docs", "plans", "completed", "missing.report.md"))
	require.Error(t, err)
	require.ErrorIs(t, err, ErrPathNotFound)

	_, err = svc.ShowFile("missing-ref", reportPath)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrPathNotFound)
}

func TestService_DiffRangeEmptyContext(t *testing.T) {
	newService := func(t *testing.T, dir string) *Service {
		t.Helper()
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		return svc
	}
	commitFeature := func(t *testing.T, dir string) {
		t.Helper()
		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
		runGit(t, dir, "add", "feature.txt")
		runGit(t, dir, "commit", "-m", "add feature")
	}

	t.Run("feature branch ahead of base is not empty", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		commitFeature(t, dir)

		empty, err := newService(t, dir).DiffRangeEmptyContext(t.Context(), "master")
		require.NoError(t, err)
		assert.False(t, empty)
	})

	t.Run("empty commit ahead of base is empty", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		runGit(t, dir, "checkout", "-b", "feature")
		runGit(t, dir, "commit", "--allow-empty", "-m", "empty feature")

		empty, err := newService(t, dir).DiffRangeEmptyContext(t.Context(), "master")
		require.NoError(t, err)
		assert.True(t, empty)
	})

	t.Run("net reverted changes ahead of base are empty", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		commitFeature(t, dir)
		require.NoError(t, os.Remove(filepath.Join(dir, "feature.txt")))
		runGit(t, dir, "add", "feature.txt")
		runGit(t, dir, "commit", "-m", "revert feature")

		empty, err := newService(t, dir).DiffRangeEmptyContext(t.Context(), "master")
		require.NoError(t, err)
		assert.True(t, empty)
	})

	t.Run("head on base branch is empty", func(t *testing.T) {
		dir := setupExternalTestRepo(t)

		empty, err := newService(t, dir).DiffRangeEmptyContext(t.Context(), "master")
		require.NoError(t, err)
		assert.True(t, empty)
	})

	t.Run("detached head at base tip is empty", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		baseTip := strings.TrimSpace(runGit(t, dir, "rev-parse", "master"))
		runGit(t, dir, "checkout", "--detach", baseTip)

		empty, err := newService(t, dir).DiffRangeEmptyContext(t.Context(), "master")
		require.NoError(t, err)
		assert.True(t, empty)
	})

	t.Run("merged feature branch is empty", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		commitFeature(t, dir)
		runGit(t, dir, "checkout", "master")
		runGit(t, dir, "merge", "--ff-only", "feature")
		runGit(t, dir, "checkout", "feature")

		empty, err := newService(t, dir).DiffRangeEmptyContext(t.Context(), "master")
		require.NoError(t, err)
		assert.True(t, empty)
	})

	t.Run("origin-prefixed base does not fall back to local branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		commitFeature(t, dir)

		_, err := newService(t, dir).DiffRangeEmptyContext(t.Context(), "origin/master")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "base ref not found")
	})

	t.Run("bare base does not fall back to remote tracking branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		commitFeature(t, dir)
		runGit(t, dir, "update-ref", "refs/remotes/origin/base-only", "master")

		_, err := newService(t, dir).DiffRangeEmptyContext(t.Context(), "base-only")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "base ref not found")
	})

	t.Run("existing remote tracking base is accepted literally", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		commitFeature(t, dir)
		runGit(t, dir, "update-ref", "refs/remotes/origin/master", "master")

		empty, err := newService(t, dir).DiffRangeEmptyContext(t.Context(), "origin/master")
		require.NoError(t, err)
		assert.False(t, empty)
	})

	t.Run("unknown base returns a specific error", func(t *testing.T) {
		dir := setupExternalTestRepo(t)

		_, err := newService(t, dir).DiffRangeEmptyContext(t.Context(), "missing-base")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "base ref not found")
	})

	t.Run("unrelated histories return the diff error", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		runGit(t, dir, "checkout", "--orphan", "unrelated")
		runGit(t, dir, "rm", "-rf", ".")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "unrelated.txt"), []byte("unrelated\n"), 0o600))
		runGit(t, dir, "add", "unrelated.txt")
		runGit(t, dir, "commit", "-m", "unrelated root")

		_, err := newService(t, dir).DiffRangeEmptyContext(t.Context(), "master")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "check diff range master...HEAD")
	})

	t.Run("canceled context returns an error", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := newService(t, dir).DiffRangeEmptyContext(ctx, "master")
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})
}

func TestService_CreateWorktreeForPlan(t *testing.T) {
	t.Run("creates worktree with new branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "add-worktree.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit, "untracked plan file should need commit")
		assert.Contains(t, wtPath, filepath.Join(".loopai", "worktrees", "add-worktree"))

		// verify worktree exists and is on the correct branch
		wtSvc, err := NewService(wtPath, noopServiceLogger())
		require.NoError(t, err)
		branch, err := wtSvc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "add-worktree", branch)

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("creates worktree with existing branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create plan file with matching name
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "existing-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		// create the existing branch at the source HEAD, then return to master
		require.NoError(t, svc.CreateBranch("existing-feature"))
		branchHeadBefore, err := svc.repo.headHash()
		require.NoError(t, err)
		require.NoError(t, svc.repo.checkoutBranch("master"))

		log := &mockLogger{}
		svc.log = log

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		assert.False(t, planNeedsCommit, "already-committed plan file should not need commit")

		// verify worktree uses existing branch
		wtSvc, err := NewService(wtPath, noopServiceLogger())
		require.NoError(t, err)
		branch, err := wtSvc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "existing-feature", branch)
		branchHeadAfter, err := wtSvc.repo.headHash()
		require.NoError(t, err)
		assert.Equal(t, branchHeadBefore, branchHeadAfter, "up-to-date reuse must not create a commit")

		assert.Contains(t, log.logs[0], "existing branch")

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("existing branch worktree creation honors cancellation", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		planFile := filepath.Join(dir, "docs", "plans", "cancel-add.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add cancellation plan"))
		require.NoError(t, svc.CreateBranch("cancel-add"))
		require.NoError(t, svc.repo.checkoutBranch("master"))

		ready := filepath.Join(t.TempDir(), "worktree-ready")
		t.Setenv("LOOPAI_TEST_WORKTREE_READY", ready)
		command := filepath.Join(t.TempDir(), "slow-git")
		script := "#!/bin/sh\nif [ \"$1\" = worktree ] && [ \"$2\" = add ]; then git \"$@\" || exit $?; touch \"$LOOPAI_TEST_WORKTREE_READY\"; sleep 30; exit 0; fi\nexec git \"$@\"\n"
		require.NoError(t, os.WriteFile(command, []byte(script), 0o755)) //nolint:gosec // executable test fixture
		svc, err = NewService(dir, noopServiceLogger(), command)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		finished := make(chan error, 1)
		go func() {
			_, _, createErr := svc.CreateWorktreeForPlanContext(ctx, planFile, "")
			finished <- createErr
		}()
		// Cancel after Git has registered the worktree, rather than racing a fixed timeout.
		require.Eventually(t, func() bool {
			_, statErr := os.Stat(ready)
			return statErr == nil
		}, 5*time.Second, 10*time.Millisecond)
		started := time.Now()
		cancel()
		err = <-finished

		require.ErrorIs(t, err, context.Canceled)
		assert.Less(t, time.Since(started), 8*time.Second,
			"cancellation must stop well before the command's 30-second fixture delay")
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "cancel-add"))
	})

	t.Run("auto-commit preflight excludes tracked runtime changes", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		planFile := filepath.Join(dir, "docs", "plans", "runtime-conflict.md")
		runtimeFile := filepath.Join(dir, ".loopai", "progress", "run.log")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.MkdirAll(filepath.Dir(runtimeFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		require.NoError(t, os.WriteFile(runtimeFile, []byte("base\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.add(runtimeFile))
		require.NoError(t, svc.repo.commit("add plan and tracked runtime file"))
		require.NoError(t, svc.CreateBranch("runtime-conflict"))
		require.NoError(t, os.WriteFile(runtimeFile, []byte("branch version\n"), 0o600))
		require.NoError(t, svc.repo.commitFiles("change runtime file on plan branch", runtimeFile))
		require.NoError(t, svc.repo.checkoutBranch("master"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "source.txt"), []byte("source\n"), 0o600))
		require.NoError(t, svc.repo.add("source.txt"))
		require.NoError(t, svc.repo.commit("advance source"))
		require.NoError(t, os.WriteFile(runtimeFile, []byte("dirty source version\n"), 0o600))

		require.NoError(t, svc.PreflightWorktreeForPlanAutoCommitContext(t.Context(), planFile, ""))
		committed, err := svc.AutoCommitAll("must ignore runtime-only changes")
		require.NoError(t, err)
		assert.False(t, committed)
		assert.Contains(t, runGit(t, dir, "status", "--porcelain"), ".loopai/progress/run.log")
	})

	t.Run("auto-commit conflict describes dirty source changes when branch contains HEAD", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		planFile := filepath.Join(dir, "docs", "plans", "ahead-conflict.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))
		sourceHead, err := svc.repo.headHash()
		require.NoError(t, err)
		require.NoError(t, svc.CreateBranch("ahead-conflict"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("plan version\n"), 0o600))
		require.NoError(t, svc.repo.commitFiles("change README on plan branch", "README.md"))
		require.NoError(t, svc.repo.checkoutBranch("master"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("dirty source version\n"), 0o600))

		err = svc.PreflightWorktreeForPlanAutoCommitContext(t.Context(), planFile, "")

		require.ErrorContains(t, err, "auto-committing the source changes")
		require.ErrorContains(t, err, "would conflict")
		assert.NotContains(t, err.Error(), "does not include current HEAD")
		runGit(t, dir, "merge-base", "--is-ancestor", sourceHead, "refs/heads/ahead-conflict")
		assert.Contains(t, runGit(t, dir, "status", "--porcelain"), "README.md",
			"preflight must leave dirty source changes untouched")
	})

	t.Run("clean auto-commit preflight does not require author identity", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		planFile := filepath.Join(dir, "docs", "plans", "identity-free.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add identity-free plan"))
		require.NoError(t, svc.CreateBranch("identity-free"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "branch.txt"), []byte("branch\n"), 0o600))
		require.NoError(t, svc.repo.add("branch.txt"))
		require.NoError(t, svc.repo.commit("advance plan branch"))
		require.NoError(t, svc.repo.checkoutBranch("master"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "source.txt"), []byte("source\n"), 0o600))
		require.NoError(t, svc.repo.add("source.txt"))
		require.NoError(t, svc.repo.commit("advance source branch"))
		runGit(t, dir, "config", "--unset", "user.name")
		runGit(t, dir, "config", "--unset", "user.email")

		command := filepath.Join(t.TempDir(), "identity-free-git")
		script := "#!/bin/sh\nunset GIT_AUTHOR_NAME GIT_AUTHOR_EMAIL GIT_COMMITTER_NAME GIT_COMMITTER_EMAIL\nexport GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1\nexec git \"$@\"\n"
		require.NoError(t, os.WriteFile(command, []byte(script), 0o755)) //nolint:gosec // executable test fixture
		svc, err = NewService(dir, noopServiceLogger(), command)
		require.NoError(t, err)

		require.NoError(t, svc.PreflightWorktreeForPlanAutoCommitContext(t.Context(), planFile, ""))
	})

	t.Run("merges clean divergence into existing branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		const branchName = "stale=a'b"
		require.NoError(t, svc.CreateBranch(branchName))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "branch-only.txt"), []byte("branch work\n"), 0o600))
		require.NoError(t, svc.repo.add("branch-only.txt"))
		require.NoError(t, svc.repo.commit("add branch work"))
		branchHead, err := svc.repo.headHash()
		require.NoError(t, err)
		runGit(t, dir, "config", "branch."+branchName+".mergeOptions", "-s ours")
		require.NoError(t, svc.repo.checkoutBranch("master"))
		planFile := filepath.Join(dir, "docs", "plans", "stale-feature.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("advance source with plan"))
		sourceHead, err := svc.repo.headHash()
		require.NoError(t, err)

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, branchName)
		require.NoError(t, err)
		assert.False(t, planNeedsCommit)
		defer svc.RemoveWorktree(wtPath) //nolint:errcheck // test cleanup

		runGit(t, wtPath, "merge-base", "--is-ancestor", branchHead, "HEAD")
		runGit(t, wtPath, "merge-base", "--is-ancestor", sourceHead, "HEAD")
		assert.Equal(t, "branch work", strings.TrimSpace(runGit(t, wtPath, "show", "HEAD:branch-only.txt")))
		assert.Equal(t, "# Plan", strings.TrimSpace(runGit(t, wtPath, "show", "HEAD:docs/plans/stale-feature.md")),
			"configured branch merge options must not discard source changes")
		assert.Equal(t, branchHead, strings.TrimSpace(runGit(t, wtPath, "rev-parse", "HEAD^1")))
		assert.Equal(t, sourceHead, strings.TrimSpace(runGit(t, wtPath, "rev-parse", "HEAD^2")))
		assert.Contains(t, strings.Join(log.logs, ""),
			"merging source HEAD "+sourceHead[:7]+" into existing plan branch "+branchName)
	})

	t.Run("reuses stale branch when same-named tag contains current HEAD", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		require.NoError(t, svc.CreateBranch("ambiguous-feature"))
		require.NoError(t, svc.repo.checkoutBranch("master"))
		planFile := filepath.Join(dir, "docs", "plans", "ambiguous-feature.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("advance source with plan"))
		runGit(t, dir, "tag", "ambiguous-feature")
		sourceHead, err := svc.repo.headHash()
		require.NoError(t, err)

		wtPath, _, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		defer svc.RemoveWorktree(wtPath) //nolint:errcheck // test cleanup
		assert.Equal(t, sourceHead, strings.TrimSpace(runGit(t, wtPath, "rev-parse", "HEAD")))
		assert.Equal(t, sourceHead, strings.TrimSpace(runGit(t, dir, "rev-parse", "refs/heads/ambiguous-feature")))
	})

	t.Run("rejects conflicting divergence during preflight", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		planFile := filepath.Join(dir, "docs", "plans", "conflicting-feature.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))
		require.NoError(t, svc.CreateBranch("conflicting-feature"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("branch version\n"), 0o600))
		require.NoError(t, svc.repo.commitFiles("change README on plan branch", "README.md"))
		branchHead := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
		require.NoError(t, svc.repo.checkoutBranch("master"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("source version\n"), 0o600))
		require.NoError(t, svc.repo.commitFiles("change README on source", "README.md"))
		sourceHead := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))

		err = svc.PreflightWorktreeForPlan(planFile, "")
		require.ErrorContains(t, err, "would conflict; merge or rebase the source changes into it")
		_, _, createErr := svc.CreateWorktreeForPlan(planFile, "")
		require.ErrorContains(t, createErr, "would conflict")
		assert.Equal(t, sourceHead, strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD")))
		assert.Equal(t, branchHead, strings.TrimSpace(runGit(t, dir, "rev-parse", "conflicting-feature")))
		assert.Empty(t, strings.TrimSpace(runGit(t, dir, "status", "--porcelain")))
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "conflicting-feature"))
	})

	t.Run("removes worktree when fallback merge finds a conflict", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		command := filepath.Join(t.TempDir(), "old-git")
		script := "#!/bin/sh\nif [ \"$1\" = \"merge-tree\" ]; then echo \"error: unknown option 'write-tree'\" >&2; exit 129; fi\nexec git \"$@\"\n"
		require.NoError(t, os.WriteFile(command, []byte(script), 0o755)) //nolint:gosec // executable test fixture
		svc, err := NewService(dir, noopServiceLogger(), command)
		require.NoError(t, err)

		planFile := filepath.Join(dir, "docs", "plans", "fallback-conflict.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))
		require.NoError(t, svc.CreateBranch("fallback-conflict"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("branch version\n"), 0o600))
		require.NoError(t, svc.repo.commitFiles("change README on plan branch", "README.md"))
		require.NoError(t, svc.repo.checkoutBranch("master"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("source version\n"), 0o600))
		require.NoError(t, svc.repo.commitFiles("change README on source", "README.md"))

		_, _, err = svc.CreateWorktreeForPlan(planFile, "")
		require.Error(t, err)
		require.ErrorIs(t, err, ErrMergeConflict)
		require.ErrorContains(t, err, "merge source HEAD into existing plan branch")
		wtPath := filepath.Join(dir, ".loopai", "worktrees", "fallback-conflict")
		assert.NoDirExists(t, wtPath)
		assert.NotContains(t, runGit(t, dir, "worktree", "list", "--porcelain"), wtPath)
	})

	t.Run("propagates ordinary merge-tree failures without creating a worktree", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		command := filepath.Join(t.TempDir(), "broken-git")
		script := "#!/bin/sh\nif [ \"$1\" = \"merge-tree\" ]; then echo \"fatal: bad revision\" >&2; exit 128; fi\nexec git \"$@\"\n"
		require.NoError(t, os.WriteFile(command, []byte(script), 0o755)) //nolint:gosec // executable test fixture
		svc, err := NewService(dir, noopServiceLogger(), command)
		require.NoError(t, err)

		planFile := filepath.Join(dir, "docs", "plans", "prediction-error.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))
		require.NoError(t, svc.CreateBranch("prediction-error"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "branch.txt"), []byte("branch\n"), 0o600))
		require.NoError(t, svc.repo.add("branch.txt"))
		require.NoError(t, svc.repo.commit("advance branch"))
		branchHead := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
		require.NoError(t, svc.repo.checkoutBranch("master"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "source.txt"), []byte("source\n"), 0o600))
		require.NoError(t, svc.repo.add("source.txt"))
		require.NoError(t, svc.repo.commit("advance source"))
		sourceHead := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
		statusBefore := runGit(t, dir, "status", "--porcelain")

		err = svc.PreflightWorktreeForPlan(planFile, "")
		require.ErrorContains(t, err, "predict source merge into existing plan branch")
		require.ErrorContains(t, err, "fatal: bad revision")
		_, _, err = svc.CreateWorktreeForPlan(planFile, "")
		require.ErrorContains(t, err, "predict source merge into existing plan branch")
		assert.Equal(t, sourceHead, strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD")))
		assert.Equal(t, branchHead, strings.TrimSpace(runGit(t, dir, "rev-parse", "prediction-error")))
		assert.Equal(t, statusBefore, runGit(t, dir, "status", "--porcelain"))
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "prediction-error"))
	})

	t.Run("creates worktree from non-default branch HEAD", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "from-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		require.NoError(t, svc.CreateBranch("ch_main"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "source.txt"), []byte("source branch\n"), 0o600))
		require.NoError(t, svc.repo.add("source.txt"))
		require.NoError(t, svc.repo.commit("advance source branch"))
		sourceHead, err := svc.repo.headHash()
		require.NoError(t, err)

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		defer svc.RemoveWorktree(wtPath) //nolint:errcheck // test cleanup
		assert.False(t, planNeedsCommit)
		assert.Equal(t, sourceHead, strings.TrimSpace(runGit(t, wtPath, "rev-parse", "HEAD")))
		require.NotEmpty(t, log.logs)
		assert.Contains(t, log.logs[len(log.logs)-1], "creating worktree with new branch: from-feature (from ch_main)")
	})

	t.Run("fails when plan branch is already checked out", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		require.NoError(t, svc.CreateBranch("feature"))

		planFile := filepath.Join(dir, "docs", "plans", "feature.md")
		_, _, err = svc.CreateWorktreeForPlan(planFile, "")
		require.Error(t, err)
		assert.Equal(t, "plan branch \"feature\" is already checked out here; switch to the source branch or run without --worktree", err.Error())
	})

	t.Run("fails when plan branch differs from current branch only by case", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		require.NoError(t, svc.CreateBranch("Feature"))

		planFile := filepath.Join(dir, "docs", "plans", "feature.md")
		_, _, err = svc.CreateWorktreeForPlan(planFile, "")
		require.ErrorContains(t, err, "plan branch \"feature\" is already checked out here")
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "feature"))
	})

	t.Run("rejects symlinked worktree parent", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		outside := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai"), 0o750))
		if err := os.Symlink(outside, filepath.Join(dir, ".loopai", "worktrees")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		planFile := filepath.Join(dir, "docs", "plans", "escaped.md")
		_, _, err = svc.CreateWorktreeForPlan(planFile, "")
		require.ErrorContains(t, err, "symbolic link")
		assert.NoDirExists(t, filepath.Join(outside, "escaped"))
	})

	t.Run("fails when branch override is already checked out", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		require.NoError(t, svc.CreateBranch("custom-feature"))

		planFile := filepath.Join(dir, "docs", "plans", "different-name.md")
		_, _, err = svc.CreateWorktreeForPlan(planFile, "custom-feature")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "plan branch \"custom-feature\" is already checked out here")
	})

	t.Run("creates worktree from detached HEAD", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "detached-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		detachedHead := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
		runGit(t, dir, "checkout", "--detach", detachedHead)

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		defer svc.RemoveWorktree(wtPath) //nolint:errcheck // test cleanup
		assert.False(t, planNeedsCommit)
		assert.Equal(t, detachedHead, strings.TrimSpace(runGit(t, wtPath, "rev-parse", "HEAD")))
		require.NotEmpty(t, log.logs)
		assert.Contains(t, log.logs[len(log.logs)-1], "creating worktree with new branch: detached-feature (from "+detachedHead[:7]+")")
	})

	t.Run("succeeds from develop when develop is default", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// switch to develop branch
		require.NoError(t, svc.CreateBranch("develop"))

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "develop-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		assert.Contains(t, wtPath, "develop-feature")
		assert.True(t, planNeedsCommit, "untracked plan file should need commit")

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("warns but proceeds with other uncommitted changes", func(t *testing.T) {
		// git worktree add checks out a commit, so an unrelated scratch file in the source
		// checkout never reaches the worktree and must not block the run
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "other.txt"), []byte("other"), 0o600))

		wtPath, _, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		t.Cleanup(func() { _ = svc.RemoveWorktree(wtPath) })

		assert.FileExists(t, filepath.Join(wtPath, "docs", "plans", "feature.md"), "the selected plan is copied")
		assert.NoFileExists(t, filepath.Join(wtPath, "other.txt"), "unrelated dirty files stay in the source checkout")
		assert.FileExists(t, filepath.Join(dir, "other.txt"), "the source checkout is left untouched")
		assert.Contains(t, strings.Join(log.logs, "\n"), "other.txt")
	})

	t.Run("fails while a git operation is in progress", func(t *testing.T) {
		// resolved, staged conflicts look like ordinary staged work, so only the marker reveals
		// the merge; the archive commit at the end of the run would otherwise be refused
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		head := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "MERGE_HEAD"), []byte(head+"\n"), 0o600))

		_, _, err = svc.CreateWorktreeForPlan(planFile, "")
		require.ErrorContains(t, err, "merge in progress")
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "feature"))
	})

	t.Run("fails when worktree already exists", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "dup-worktree.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		// create first worktree
		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit, "untracked plan file should need commit")

		// switch back to master for second attempt
		require.NoError(t, svc.repo.checkoutBranch("master"))

		// second attempt should fail
		_, _, err = svc.CreateWorktreeForPlan(planFile, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "worktree target already exists")

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("auto-commits plan file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create untracked plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "new-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# New Feature"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit, "untracked plan file should need commit")

		// verify plan file was copied into worktree
		wtPlanFile := filepath.Join(wtPath, "docs", "plans", "new-feature.md")
		_, statErr := os.Stat(wtPlanFile)
		assert.NoError(t, statErr, "plan file should exist in worktree")

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("does not commit plan on main", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// record HEAD before creating worktree
		headBefore, err := svc.repo.headHash()
		require.NoError(t, err)

		// create untracked plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "no-commit-on-main.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Regression Test"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit)

		// main repo HEAD must not have advanced (plan is NOT committed on main)
		headAfter, err := svc.repo.headHash()
		require.NoError(t, err)
		assert.Equal(t, headBefore, headAfter, "HEAD on main must not change after CreateWorktreeForPlan")

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("fails when branch is checked out in another worktree", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create plan file and first worktree
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "branch-conflict.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit, "untracked plan file should need commit")
		defer svc.RemoveWorktree(wtPath) //nolint:errcheck // cleanup

		// try to create second worktree at different path but same branch.
		// use AddWorktree directly to bypass dir-exists check.
		secondPath := filepath.Join(dir, ".loopai", "worktrees", "branch-conflict-2")
		err = svc.repo.addWorktree(t.Context(), secondPath, "branch-conflict", false, "")
		require.Error(t, err)
		// Git versions describe the same branch conflict with different wording.
		assert.Regexp(t, `already (used by worktree|checked out at)`, err.Error())
		assert.Contains(t, filepath.ToSlash(err.Error()), filepath.ToSlash(wtPath))
	})

	t.Run("strips date prefix from branch name", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "2024-01-15-add-auth.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit, "untracked plan file should need commit")
		assert.Contains(t, wtPath, "add-auth")

		// verify branch name
		wtSvc, err := NewService(wtPath, noopServiceLogger())
		require.NoError(t, err)
		branch, err := wtSvc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "add-auth", branch)

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})
}

func TestService_CreateWorktreeForPlanStartRef(t *testing.T) {
	t.Run("chain carries multiple untracked plans through successors", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}

		firstWT, needsCommit, err := svc.CreateWorktreeForPlanChainContext(
			t.Context(), plans[0], "", "", plans,
		)
		require.NoError(t, err)
		assert.True(t, needsCommit)
		firstSvc, err := svc.OpenWorktree(firstWT)
		require.NoError(t, err)
		require.NoError(t, firstSvc.CommitPlanFiles(plans, svc.Root()))
		firstTip, err := firstSvc.HeadHash()
		require.NoError(t, err)
		require.NoError(t, svc.RemoveWorktree(firstWT))

		secondWT, needsCommit, err := svc.CreateWorktreeForPlanChainContext(
			t.Context(), plans[1], "", firstTip, plans,
		)
		require.NoError(t, err)
		defer svc.RemoveWorktree(secondWT) //nolint:errcheck // test cleanup
		assert.False(t, needsCommit)
		assert.FileExists(t, filepath.Join(secondWT, "docs", "plans", "one.md"))
		assert.FileExists(t, filepath.Join(secondWT, "docs", "plans", "two.md"))
		runGit(t, secondWT, "merge-base", "--is-ancestor", firstTip, "HEAD")
	})

	t.Run("empty start ref uses source HEAD", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		planFile := filepath.Join(dir, "docs", "plans", "default-start.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "source-only.txt"), []byte("source\n"), 0o600))
		require.NoError(t, svc.repo.add("source-only.txt"))
		require.NoError(t, svc.repo.commit("advance source"))
		sourceHead, err := svc.HeadHash()
		require.NoError(t, err)

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlanFromRefContext(t.Context(), planFile, "", "")
		require.NoError(t, err)
		defer svc.RemoveWorktree(wtPath) //nolint:errcheck // test cleanup
		assert.False(t, planNeedsCommit)
		assert.Equal(t, sourceHead, strings.TrimSpace(runGit(t, wtPath, "rev-parse", "HEAD")))
	})

	t.Run("explicit ref creates branch from exact commit and carries selected plan", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		require.NoError(t, svc.CreateBranch("previous-plan"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "previous-only.txt"), []byte("previous\n"), 0o600))
		require.NoError(t, svc.repo.add("previous-only.txt"))
		require.NoError(t, svc.repo.commit("complete previous plan"))
		previousHead, err := svc.HeadHash()
		require.NoError(t, err)
		require.NoError(t, svc.repo.checkoutBranch("master"))

		planFile := filepath.Join(dir, "docs", "plans", "next-plan.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Next plan\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add next plan to source"))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlanFromRefContext(
			t.Context(), planFile, "", "refs/heads/previous-plan",
		)
		require.NoError(t, err)
		defer svc.RemoveWorktree(wtPath) //nolint:errcheck // test cleanup
		assert.True(t, planNeedsCommit, "the source plan must be copied into a worktree whose ref predates it")
		assert.Equal(t, previousHead, strings.TrimSpace(runGit(t, wtPath, "rev-parse", "HEAD")))
		assert.FileExists(t, filepath.Join(wtPath, "docs", "plans", "next-plan.md"))
		assert.Contains(t, runGit(t, wtPath, "status", "--porcelain", "--untracked-files=all"), "docs/plans/next-plan.md")
	})

	t.Run("missing ref fails before creating a branch or worktree", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile := filepath.Join(dir, "docs", "plans", "missing-start.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		_, _, err = svc.CreateWorktreeForPlanFromRefContext(
			t.Context(), planFile, "", "refs/heads/does-not-exist",
		)
		require.ErrorContains(t, err, `resolve worktree start ref "refs/heads/does-not-exist"`)
		assert.False(t, svc.BranchExists("missing-start"))
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "missing-start"))
	})

	t.Run("existing branch merges explicit ref instead of source HEAD", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile := filepath.Join(dir, "docs", "plans", "reuse-start.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		require.NoError(t, svc.CreateBranch("previous-plan"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "previous-only.txt"), []byte("previous\n"), 0o600))
		require.NoError(t, svc.repo.add("previous-only.txt"))
		require.NoError(t, svc.repo.commit("complete previous plan"))
		previousHead, err := svc.HeadHash()
		require.NoError(t, err)
		require.NoError(t, svc.repo.checkoutBranch("master"))

		require.NoError(t, svc.CreateBranch("reuse-start"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "target-only.txt"), []byte("target\n"), 0o600))
		require.NoError(t, svc.repo.add("target-only.txt"))
		require.NoError(t, svc.repo.commit("advance target branch"))
		targetHead, err := svc.HeadHash()
		require.NoError(t, err)
		require.NoError(t, svc.repo.checkoutBranch("master"))

		require.NoError(t, os.WriteFile(filepath.Join(dir, "source-only.txt"), []byte("source\n"), 0o600))
		require.NoError(t, svc.repo.add("source-only.txt"))
		require.NoError(t, svc.repo.commit("advance source independently"))
		sourceHead, err := svc.HeadHash()
		require.NoError(t, err)

		wtPath, _, err := svc.CreateWorktreeForPlanFromRefContext(
			t.Context(), planFile, "", "refs/heads/previous-plan",
		)
		require.NoError(t, err)
		defer svc.RemoveWorktree(wtPath) //nolint:errcheck // test cleanup
		runGit(t, wtPath, "merge-base", "--is-ancestor", previousHead, "HEAD")
		runGit(t, wtPath, "merge-base", "--is-ancestor", targetHead, "HEAD")
		cmd := exec.Command("git", "merge-base", "--is-ancestor", sourceHead, "HEAD")
		cmd.Dir = wtPath
		require.Error(t, cmd.Run(), "branch reuse must not merge the source checkout HEAD")
		assert.FileExists(t, filepath.Join(wtPath, "previous-only.txt"))
		assert.NoFileExists(t, filepath.Join(wtPath, "source-only.txt"))
	})

	t.Run("predecessor plan edits are preserved", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile := filepath.Join(dir, "docs", "plans", "next.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Source version\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add next plan"))
		require.NoError(t, svc.CreateBranch("previous"))
		require.NoError(t, os.WriteFile(planFile, []byte("# Predecessor version\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("refine next plan"))
		require.NoError(t, svc.repo.checkoutBranch("master"))

		wtPath, needsCommit, err := svc.CreateWorktreeForPlanFromRefContext(
			t.Context(), planFile, "", "refs/heads/previous",
		)
		require.NoError(t, err)
		defer svc.RemoveWorktree(wtPath) //nolint:errcheck // test cleanup
		assert.False(t, needsCommit)
		contents, readErr := os.ReadFile(filepath.Join(wtPath, "docs", "plans", "next.md")) //nolint:gosec // test-owned temporary worktree
		require.NoError(t, readErr)
		assert.Equal(t, "# Predecessor version\n", string(contents))
	})

	t.Run("destination plan symlink is rejected", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires privileges on Windows")
		}
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile := filepath.Join(dir, "docs", "plans", "linked.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Source\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add source plan"))
		require.NoError(t, svc.CreateBranch("previous"))
		require.NoError(t, os.Remove(planFile))
		require.NoError(t, os.Symlink(filepath.Join(dir, "outside.md"), planFile))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("replace plan with symlink"))
		require.NoError(t, svc.repo.checkoutBranch("master"))
		require.NoError(t, os.WriteFile(planFile, []byte("# Dirty source\n"), 0o600))

		_, _, err = svc.CreateWorktreeForPlanFromRefContext(
			t.Context(), planFile, "linked", "refs/heads/previous",
		)
		require.ErrorContains(t, err, "destination plan path is a symbolic link")
		assert.NoFileExists(t, filepath.Join(dir, "outside.md"))
	})

	t.Run("chain successor deleted by predecessor is not resurrected", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}
		require.NoError(t, svc.repo.add("docs/plans/one.md"))
		require.NoError(t, svc.repo.add("docs/plans/two.md"))
		require.NoError(t, svc.repo.commit("add chain plans"))
		require.NoError(t, svc.CreateBranch("previous"))
		require.NoError(t, os.Remove(plans[1]))
		require.NoError(t, svc.repo.add("docs/plans/two.md"))
		require.NoError(t, svc.repo.commit("remove successor plan"))
		previousTip, err := svc.HeadHash()
		require.NoError(t, err)
		require.NoError(t, svc.repo.checkoutBranch("master"))

		_, _, err = svc.CreateWorktreeForPlanChainContext(
			t.Context(), plans[1], "", previousTip, plans,
		)
		require.ErrorContains(t, err, "is missing or not a regular file at predecessor tip")
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "two"))
	})

	t.Run("chain successor replaced by symlink is rejected", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires privileges on Windows")
		}
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}
		require.NoError(t, svc.repo.add("docs/plans/one.md"))
		require.NoError(t, svc.repo.add("docs/plans/two.md"))
		require.NoError(t, svc.repo.commit("add chain plans"))
		require.NoError(t, svc.CreateBranch("previous"))
		require.NoError(t, os.Remove(plans[1]))
		require.NoError(t, os.Symlink("../../../outside.md", plans[1]))
		require.NoError(t, svc.repo.add("docs/plans/two.md"))
		require.NoError(t, svc.repo.commit("replace successor with symlink"))
		previousTip, err := svc.HeadHash()
		require.NoError(t, err)
		require.NoError(t, svc.repo.checkoutBranch("master"))

		_, _, err = svc.CreateWorktreeForPlanChainContext(
			t.Context(), plans[1], "", previousTip, plans,
		)
		require.ErrorContains(t, err, "is missing or not a regular file at predecessor tip")
		assert.NoFileExists(t, filepath.Join(dir, "outside.md"))
	})
}

func TestService_CreateWorktreeForPlanChainPreservesModeOnlyChange(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not preserve POSIX executable mode changes")
	}
	dir := setupExternalTestRepo(t)
	runGit(t, dir, "config", "core.filemode", "true")
	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	plansDir := filepath.Join(dir, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
	for _, planFile := range plans {
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
	}
	require.NoError(t, svc.repo.commit("add mode-preservation plans"))
	require.NoError(t, os.Chmod(plans[0], 0o700)) //nolint:gosec // test intentionally exercises a mode-only change

	wtPath, needsCommit, err := svc.CreateWorktreeForPlanChainContext(t.Context(), plans[0], "", "", plans)
	require.NoError(t, err)
	assert.True(t, needsCommit)
	wtSvc, err := NewService(wtPath, noopServiceLogger())
	require.NoError(t, err)
	require.NoError(t, wtSvc.CommitPlanFiles(plans, svc.Root()))
	defer svc.RemoveWorktree(wtPath) //nolint:errcheck // test cleanup

	info, err := os.Stat(filepath.Join(wtPath, "docs", "plans", "one.md"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	assert.Contains(t, runGit(t, wtPath, "ls-tree", "HEAD", "docs/plans/one.md"), "100755 blob")
}

func TestService_ValidatePlanChain(t *testing.T) {
	t.Run("rejects invalid derived branch before execution", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two..bad.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
			require.NoError(t, svc.repo.add(planFile))
		}
		require.NoError(t, svc.repo.commit("add invalid branch chain"))

		err = svc.ValidatePlanChain(plans)
		require.ErrorContains(t, err, `invalid plan branch "two..bad"`)
		assert.False(t, svc.BranchExists("one"))
	})

	t.Run("rejects ignored untracked successor", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		first := filepath.Join(plansDir, "one.md")
		second := filepath.Join(plansDir, "ignored.md")
		require.NoError(t, os.WriteFile(first, []byte("# One\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("docs/plans/ignored.md\n"), 0o600))
		require.NoError(t, svc.repo.add(first))
		require.NoError(t, svc.repo.add(".gitignore"))
		require.NoError(t, svc.repo.commit("add chain fixtures"))
		require.NoError(t, os.WriteFile(second, []byte("# Ignored\n"), 0o600))

		err = svc.ValidatePlanChain([]string{first, second})
		require.ErrorContains(t, err, "is ignored or otherwise unavailable to Git")
		assert.False(t, svc.BranchExists("one"))
	})
}

func TestService_CreateWorktreeForResumedPlanChainPreservesCommittedProgress(t *testing.T) {
	dir := setupExternalTestRepo(t)
	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	plansDir := filepath.Join(dir, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
	require.NoError(t, os.WriteFile(plans[0], []byte("source base\n"), 0o600))
	require.NoError(t, svc.repo.add(plans[0]))
	require.NoError(t, svc.repo.commit("add tracked first plan"))
	require.NoError(t, os.WriteFile(plans[0], []byte("source initial\n"), 0o600))
	require.NoError(t, os.WriteFile(plans[1], []byte("source second\n"), 0o600))

	firstWT, needsCommit, err := svc.CreateWorktreeForPlanChainContext(
		t.Context(), plans[0], "", "", plans,
	)
	require.NoError(t, err)
	assert.True(t, needsCommit)
	firstSvc, err := NewService(firstWT, noopServiceLogger())
	require.NoError(t, err)
	require.NoError(t, firstSvc.CommitPlanFiles(plans, svc.Root()))
	preparedTip, err := firstSvc.HeadHash()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(firstWT, "docs", "plans", "one.md"), []byte("branch progress\n"), 0o600))
	require.NoError(t, os.Remove(filepath.Join(firstWT, "docs", "plans", "two.md")))
	runGit(t, firstWT, "add", "docs/plans/one.md", "docs/plans/two.md")
	runGit(t, firstWT, "commit", "-m", "record progress and remove successor")
	require.NoError(t, svc.RemoveWorktree(firstWT))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "source-advance.txt"), []byte("unrelated\n"), 0o600))
	require.NoError(t, svc.repo.add("source-advance.txt"))
	require.NoError(t, svc.repo.commit("advance source after interruption"))
	sourceTip, err := svc.HeadHash()
	require.NoError(t, err)

	resumedWT, needsCommit, err := svc.CreateWorktreeForResumedPlanChainContext(
		t.Context(), plans[0], "", "", preparedTip, plans,
	)
	require.NoError(t, err)
	defer svc.RemoveWorktree(resumedWT) //nolint:errcheck // test cleanup
	assert.False(t, needsCommit, "prepared branch state must not be replaced from the source checkout")
	firstContents, err := os.ReadFile(filepath.Join(resumedWT, "docs", "plans", "one.md")) //nolint:gosec // test-owned worktree
	require.NoError(t, err)
	assert.Equal(t, "branch progress\n", string(firstContents))
	assert.NoFileExists(t, filepath.Join(resumedWT, "docs", "plans", "two.md"),
		"a successor deleted by the interrupted member must not be resurrected")
	resumedTip, err := svc.BranchHash("one")
	require.NoError(t, err)
	assert.NotEqual(t, sourceTip, resumedTip)
	containsSource, err := svc.BranchContainsRevisionContext(t.Context(), "one", sourceTip)
	require.NoError(t, err)
	assert.False(t, containsSource, "immutable prepared resume must not merge a later source HEAD")
}

func TestService_FirstPlanChainWorktreeReuseRestoresSourcePlans(t *testing.T) {
	dir := setupExternalTestRepo(t)
	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	plansDir := filepath.Join(dir, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
	for _, planFile := range plans {
		require.NoError(t, os.WriteFile(planFile, []byte("# Source plan\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
	}
	require.NoError(t, svc.repo.commit("add reusable chain plans"))
	require.NoError(t, svc.CreateBranch("one"))
	require.NoError(t, svc.MovePlanToCompleted(plans[0]))
	require.NoError(t, svc.repo.checkoutBranch("master"))

	wtPath, needsCommit, err := svc.CreateWorktreeForPlanChainContext(
		t.Context(), plans[0], "", "", plans,
	)
	require.NoError(t, err)
	defer svc.RemoveWorktree(wtPath) //nolint:errcheck // test cleanup
	assert.True(t, needsCommit)
	contents, err := os.ReadFile(filepath.Join(wtPath, "docs", "plans", "one.md")) //nolint:gosec // test-owned worktree
	require.NoError(t, err)
	assert.Equal(t, "# Source plan\n", string(contents))
}

func TestService_ResumedPlanChainWorktreeRequiresPreparedTip(t *testing.T) {
	dir := setupExternalTestRepo(t)
	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	plansDir := filepath.Join(dir, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
	for _, planFile := range plans {
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
	}
	require.NoError(t, svc.repo.commit("add prepared chain plans"))

	wtPath, _, err := svc.CreateWorktreeForPlanChainContext(t.Context(), plans[0], "", "", plans)
	require.NoError(t, err)
	wtSvc, err := NewService(wtPath, noopServiceLogger())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(wtPath, "prepared.txt"), []byte("prepared\n"), 0o600))
	require.NoError(t, wtSvc.repo.add("prepared.txt"))
	require.NoError(t, wtSvc.repo.commit("record prepared state"))
	preparedTip, err := wtSvc.HeadHash()
	require.NoError(t, err)
	require.NoError(t, svc.RemoveWorktree(wtPath))
	runGit(t, dir, "branch", "-f", "one", "master")

	_, _, err = svc.CreateWorktreeForResumedPlanChainContext(
		t.Context(), plans[0], "", "", preparedTip, plans,
	)
	require.ErrorContains(t, err, "does not contain saved prepared tip")
	assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "one"))
}

func TestService_CreateBranchForPlanChain(t *testing.T) {
	t.Run("branches from feature checkout and commits all untracked plans", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		require.NoError(t, svc.CreateBranch("source-feature"))
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}

		require.NoError(t, svc.CreateBranchForPlanChainContext(t.Context(), plans[0], "", plans))
		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "one", branch)
		assert.Empty(t, strings.TrimSpace(runGit(t, dir, "status", "--porcelain")))
		assert.Contains(t, runGit(t, dir, "show", "--pretty=format:", "--name-only", "HEAD"), "docs/plans/two.md")
	})

	t.Run("canceled context creates no successor branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile := filepath.Join(dir, "docs", "plans", "next.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Next\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add next plan"))
		before, err := svc.HeadHash()
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err = svc.CreateBranchForPlanFromExpectedHEADContext(ctx, planFile, "", before)
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, svc.BranchExists("next"))
		after, hashErr := svc.HeadHash()
		require.NoError(t, hashErr)
		assert.Equal(t, before, after)
	})

	t.Run("existing successor branch merges the expected predecessor tip", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile := filepath.Join(dir, "docs", "plans", "next.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Next\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))
		require.NoError(t, svc.CreateBranch("next"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "target.txt"), []byte("target\n"), 0o600))
		require.NoError(t, svc.repo.add("target.txt"))
		require.NoError(t, svc.repo.commit("advance target"))
		targetTip, err := svc.HeadHash()
		require.NoError(t, err)
		require.NoError(t, svc.repo.checkoutBranch("master"))
		require.NoError(t, svc.CreateBranch("previous"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "previous.txt"), []byte("previous\n"), 0o600))
		require.NoError(t, svc.repo.add("previous.txt"))
		require.NoError(t, svc.repo.commit("complete previous"))
		previousTip, err := svc.HeadHash()
		require.NoError(t, err)

		require.NoError(t, svc.CreateBranchForPlanFromExpectedHEADContext(
			t.Context(), planFile, "", previousTip,
		))
		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "next", branch)
		runGit(t, dir, "merge-base", "--is-ancestor", previousTip, "HEAD")
		runGit(t, dir, "merge-base", "--is-ancestor", targetTip, "HEAD")
	})

	t.Run("interrupted successor preparation finishes from the saved predecessor tip", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile := filepath.Join(dir, "docs", "plans", "next.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Next\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add successor plan"))
		require.NoError(t, svc.CreateBranch("next"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "target.txt"), []byte("target\n"), 0o600))
		require.NoError(t, svc.repo.add("target.txt"))
		require.NoError(t, svc.repo.commit("advance target"))
		require.NoError(t, svc.repo.checkoutBranch("master"))
		require.NoError(t, svc.CreateBranch("previous"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "previous.txt"), []byte("previous\n"), 0o600))
		require.NoError(t, svc.repo.add("previous.txt"))
		require.NoError(t, svc.repo.commit("complete predecessor"))
		previousTip, err := svc.HeadHash()
		require.NoError(t, err)
		require.NoError(t, svc.repo.checkoutBranch("next"), "simulate a crash after target checkout")

		require.NoError(t, svc.CreateBranchForPlanFromExpectedHEADContext(
			t.Context(), planFile, "", previousTip,
		))
		contains, err := svc.BranchContainsRevisionContext(t.Context(), "next", previousTip)
		require.NoError(t, err)
		assert.True(t, contains)
	})

	t.Run("interrupted first branch preparation finishes from the saved source tip", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
			require.NoError(t, svc.repo.add(planFile))
		}
		require.NoError(t, svc.repo.commit("add first-member plans"))
		require.NoError(t, svc.CreateBranch("one"))
		require.NoError(t, svc.repo.checkoutBranch("master"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "source.txt"), []byte("source\n"), 0o600))
		require.NoError(t, svc.repo.add("source.txt"))
		require.NoError(t, svc.repo.commit("advance source"))
		sourceTip, err := svc.HeadHash()
		require.NoError(t, err)
		require.NoError(t, svc.repo.checkoutBranch("one"), "simulate a crash after target checkout")

		require.NoError(t, svc.CreateBranchForPlanChainFromExpectedHEADContext(
			t.Context(), plans[0], "", sourceTip, plans,
		))
		contains, err := svc.BranchContainsRevisionContext(t.Context(), "one", sourceTip)
		require.NoError(t, err)
		assert.True(t, contains)
	})

	t.Run("reused first branch restores clean source plans", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Source plan\n"), 0o600))
			require.NoError(t, svc.repo.add(planFile))
		}
		require.NoError(t, svc.repo.commit("add reusable branch plans"))
		require.NoError(t, svc.CreateBranch("one"))
		require.NoError(t, svc.MovePlanToCompleted(plans[0]))
		require.NoError(t, svc.repo.checkoutBranch("master"))

		require.NoError(t, svc.CreateBranchForPlanChainContext(t.Context(), plans[0], "", plans))
		contents, err := os.ReadFile(plans[0])
		require.NoError(t, err)
		assert.Equal(t, "# Source plan\n", string(contents))
		assert.Equal(t, "one", strings.TrimSpace(runGit(t, dir, "branch", "--show-current")))
	})

	t.Run("reused first branch carries a modified tracked source plan", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Base plan\n"), 0o600))
			require.NoError(t, svc.repo.add(planFile))
		}
		require.NoError(t, svc.repo.commit("add tracked chain plans"))
		require.NoError(t, svc.CreateBranch("one"))
		require.NoError(t, os.WriteFile(plans[0], []byte("# Existing branch plan\n"), 0o600))
		require.NoError(t, svc.repo.add(plans[0]))
		require.NoError(t, svc.repo.commit("change plan on existing branch"))
		require.NoError(t, svc.repo.checkoutBranch("master"))
		require.NoError(t, os.WriteFile(plans[0], []byte("# Dirty source plan\n"), 0o600))

		require.NoError(t, svc.CreateBranchForPlanChainContext(t.Context(), plans[0], "", plans))
		assert.Equal(t, "one", strings.TrimSpace(runGit(t, dir, "branch", "--show-current")))
		assert.Empty(t, strings.TrimSpace(runGit(t, dir, "status", "--porcelain")))
		assert.Equal(t, "# Dirty source plan\n", runGit(t, dir, "show", "HEAD:docs/plans/one.md"))
	})

	t.Run("reused first branch carries a mode-only tracked source plan change", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows does not preserve POSIX executable mode changes")
		}
		dir := setupExternalTestRepo(t)
		runGit(t, dir, "config", "core.filemode", "true")
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
			require.NoError(t, svc.repo.add(planFile))
		}
		require.NoError(t, svc.repo.commit("add mode-only chain plans"))
		runGit(t, dir, "branch", "one")
		require.NoError(t, os.Chmod(plans[0], 0o700)) //nolint:gosec // test intentionally exercises a mode-only change

		require.NoError(t, svc.CreateBranchForPlanChainContext(t.Context(), plans[0], "", plans))
		assert.Equal(t, "one", strings.TrimSpace(runGit(t, dir, "branch", "--show-current")))
		assert.Empty(t, strings.TrimSpace(runGit(t, dir, "status", "--porcelain")))
		assert.Contains(t, runGit(t, dir, "ls-tree", "HEAD", "docs/plans/one.md"), "100755 blob")
	})

	t.Run("reused first branch commits an untracked plan carried through checkout", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		require.NoError(t, os.WriteFile(plans[0], []byte("# One\n"), 0o600))
		require.NoError(t, svc.repo.add(plans[0]))
		require.NoError(t, svc.repo.commit("add first plan"))
		runGit(t, dir, "branch", "one")
		require.NoError(t, os.WriteFile(plans[1], []byte("# Two\n"), 0o600))

		require.NoError(t, svc.CreateBranchForPlanChainContext(t.Context(), plans[0], "", plans))
		assert.Equal(t, "one", strings.TrimSpace(runGit(t, dir, "branch", "--show-current")))
		assert.Empty(t, strings.TrimSpace(runGit(t, dir, "status", "--porcelain")))
		assert.Equal(t, "# Two\n", runGit(t, dir, "show", "HEAD:docs/plans/two.md"))
	})

	t.Run("prepared first branch allows local task changes and requires saved tip", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
			require.NoError(t, svc.repo.add(planFile))
		}
		require.NoError(t, svc.repo.commit("add resumable branch plans"))
		require.NoError(t, svc.CreateBranchForPlanChainContext(t.Context(), plans[0], "", plans))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "prepared.txt"), []byte("prepared\n"), 0o600))
		require.NoError(t, svc.repo.add("prepared.txt"))
		require.NoError(t, svc.repo.commit("record prepared branch state"))
		preparedTip, err := svc.HeadHash()
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "task-work.txt"), []byte("dirty\n"), 0o600))

		require.NoError(t, svc.ResumeFirstPlanChainBranchContext(t.Context(), "one", plans, preparedTip))
		assert.FileExists(t, filepath.Join(dir, "task-work.txt"))
		require.NoError(t, os.Remove(filepath.Join(dir, "task-work.txt")))
		require.NoError(t, svc.repo.checkoutBranch("master"))
		runGit(t, dir, "branch", "-f", "one", "master")

		err = svc.ResumeFirstPlanChainBranchContext(t.Context(), "one", plans, preparedTip)
		require.ErrorContains(t, err, "does not contain saved prepared tip")
	})

	t.Run("existing successor conflict is rejected before checkout", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile := filepath.Join(dir, "docs", "plans", "next.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Next\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "shared.txt"), []byte("base\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.add("shared.txt"))
		require.NoError(t, svc.repo.commit("add fixtures"))
		require.NoError(t, svc.CreateBranch("next"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "shared.txt"), []byte("target\n"), 0o600))
		require.NoError(t, svc.repo.add("shared.txt"))
		require.NoError(t, svc.repo.commit("change target"))
		require.NoError(t, svc.repo.checkoutBranch("master"))
		require.NoError(t, svc.CreateBranch("previous"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "shared.txt"), []byte("previous\n"), 0o600))
		require.NoError(t, svc.repo.add("shared.txt"))
		require.NoError(t, svc.repo.commit("change predecessor"))
		previousTip, err := svc.HeadHash()
		require.NoError(t, err)

		err = svc.CreateBranchForPlanFromExpectedHEADContext(t.Context(), planFile, "", previousTip)
		require.ErrorContains(t, err, "would conflict")
		branch, branchErr := svc.CurrentBranch()
		require.NoError(t, branchErr)
		assert.Equal(t, "previous", branch)
	})

	t.Run("post-checkout cancellation restores predecessor branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile := filepath.Join(dir, "docs", "plans", "next.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Next\n"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))
		require.NoError(t, svc.CreateBranch("next"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "target.txt"), []byte("target\n"), 0o600))
		require.NoError(t, svc.repo.add("target.txt"))
		require.NoError(t, svc.repo.commit("advance target"))
		require.NoError(t, svc.repo.checkoutBranch("master"))
		require.NoError(t, svc.CreateBranch("previous"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "previous.txt"), []byte("previous\n"), 0o600))
		require.NoError(t, svc.repo.add("previous.txt"))
		require.NoError(t, svc.repo.commit("complete previous"))
		previousTip, err := svc.HeadHash()
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		svc.repo = &cancelSecondAncestorBackend{backend: svc.repo, cancel: cancel}
		err = svc.CreateBranchForPlanFromExpectedHEADContext(ctx, planFile, "", previousTip)
		require.ErrorIs(t, err, context.Canceled)
		branch, branchErr := svc.CurrentBranch()
		require.NoError(t, branchErr)
		assert.Equal(t, "previous", branch)
	})
}

type cancelSecondAncestorBackend struct {
	backend
	cancel context.CancelFunc
	calls  int
}

func (b *cancelSecondAncestorBackend) isAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	b.calls++
	if b.calls == 2 {
		b.cancel()
		return false, fmt.Errorf("cancel injected ancestry check: %w", ctx.Err())
	}
	return b.backend.isAncestor(ctx, ancestor, descendant)
}

func TestService_ReconcilePlanChainSourceState(t *testing.T) {
	t.Run("restores tracked plan and removes untracked plan", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		tracked := filepath.Join(plansDir, "tracked.md")
		untracked := filepath.Join(plansDir, "untracked.md")
		require.NoError(t, os.WriteFile(tracked, []byte("base\n"), 0o600))
		require.NoError(t, svc.repo.add(tracked))
		require.NoError(t, svc.repo.commit("add tracked plan"))
		require.NoError(t, os.WriteFile(tracked, []byte("changed\n"), 0o600))
		require.NoError(t, os.WriteFile(untracked, []byte("new\n"), 0o600))

		states, err := svc.CapturePlanChainSourceState([]string{tracked, untracked})
		require.NoError(t, err)
		require.Len(t, states, 2)
		require.NoError(t, svc.ReconcilePlanChainSourceState(states))
		require.NoError(t, svc.ReconcilePlanChainSourceState(states), "reconciliation must be restart-safe")

		contents, err := os.ReadFile(tracked) //nolint:gosec // test-owned temporary repository
		require.NoError(t, err)
		assert.Equal(t, "base\n", string(contents))
		assert.NoFileExists(t, untracked)
		dirty, err := svc.IsDirtyAll()
		require.NoError(t, err)
		assert.False(t, dirty)
	})

	t.Run("concurrent source edit is left untouched", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile := filepath.Join(dir, "plan.md")
		require.NoError(t, os.WriteFile(planFile, []byte("initial\n"), 0o600))
		states, err := svc.CapturePlanChainSourceState([]string{planFile})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(planFile, []byte("concurrent\n"), 0o600))

		err = svc.ReconcilePlanChainSourceState(states)
		require.ErrorContains(t, err, "changed during execution")
		contents, readErr := os.ReadFile(planFile) //nolint:gosec // test-owned temporary repository
		require.NoError(t, readErr)
		assert.Equal(t, "concurrent\n", string(contents))
	})

	t.Run("untracked plan that becomes tracked is left untouched", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile := filepath.Join(dir, "plan.md")
		require.NoError(t, os.WriteFile(planFile, []byte("initial\n"), 0o600))
		states, err := svc.CapturePlanChainSourceState([]string{planFile})
		require.NoError(t, err)
		require.NoError(t, svc.repo.add(planFile))

		err = svc.ReconcilePlanChainSourceState(states)
		require.ErrorContains(t, err, "became tracked during execution")
		assert.FileExists(t, planFile)
		staged := strings.TrimSpace(runGit(t, dir, "diff", "--cached", "--name-only"))
		assert.Equal(t, "plan.md", staged)
	})

	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, dir, planFile string)
	}{
		{
			name: "staged during execution",
			mutate: func(t *testing.T, dir, planFile string) {
				runGit(t, dir, "add", planFile)
			},
		},
		{
			name: "unstaged during execution",
			mutate: func(t *testing.T, dir, planFile string) {
				runGit(t, dir, "restore", "--staged", "--", planFile)
			},
		},
		{
			name: "removed from index during execution",
			mutate: func(t *testing.T, dir, planFile string) {
				runGit(t, dir, "rm", "--cached", "-f", "--", planFile)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupExternalTestRepo(t)
			svc, err := NewService(dir, noopServiceLogger())
			require.NoError(t, err)
			planFile := filepath.Join(dir, "plan.md")
			require.NoError(t, os.WriteFile(planFile, []byte("base\n"), 0o600))
			runGit(t, dir, "add", "plan.md")
			runGit(t, dir, "commit", "-m", "add plan")
			require.NoError(t, os.WriteFile(planFile, []byte("changed\n"), 0o600))
			if tc.name == "unstaged during execution" {
				runGit(t, dir, "add", "plan.md")
			}
			states, err := svc.CapturePlanChainSourceState([]string{planFile})
			require.NoError(t, err)
			tc.mutate(t, dir, "plan.md")

			err = svc.ReconcilePlanChainSourceState(states)
			require.ErrorContains(t, err, "Git state changed during execution")
			contents, readErr := os.ReadFile(planFile) //nolint:gosec // test-owned temporary repository
			require.NoError(t, readErr)
			assert.Equal(t, "changed\n", string(contents))
		})
	}

	t.Run("mode changed during execution is left untouched", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows does not preserve POSIX executable mode changes")
		}
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile := filepath.Join(dir, "plan.md")
		require.NoError(t, os.WriteFile(planFile, []byte("initial\n"), 0o600))
		states, err := svc.CapturePlanChainSourceState([]string{planFile})
		require.NoError(t, err)
		require.NoError(t, os.Chmod(planFile, 0o700)) //nolint:gosec // test intentionally exercises a mode change

		err = svc.ReconcilePlanChainSourceState(states)
		require.ErrorContains(t, err, "mode changed during execution")
		info, statErr := os.Stat(planFile)
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	})

	for _, tracked := range []bool{false, true} {
		name := "untracked"
		if tracked {
			name = "tracked"
		}
		t.Run(name+" plan behind replaced parent symlink is left untouched", func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("symlink creation requires privileges on Windows")
			}
			dir := setupExternalTestRepo(t)
			svc, err := NewService(dir, noopServiceLogger())
			require.NoError(t, err)
			plansDir := filepath.Join(dir, "docs", "plans")
			require.NoError(t, os.MkdirAll(plansDir, 0o750))
			planFile := filepath.Join(plansDir, "plan.md")
			if tracked {
				require.NoError(t, os.WriteFile(planFile, []byte("base\n"), 0o600))
				runGit(t, dir, "add", "docs/plans/plan.md")
				runGit(t, dir, "commit", "-m", "add plan")
			}
			require.NoError(t, os.WriteFile(planFile, []byte("changed\n"), 0o600))
			states, err := svc.CapturePlanChainSourceState([]string{planFile})
			require.NoError(t, err)

			externalDir := t.TempDir()
			externalPlan := filepath.Join(externalDir, "plan.md")
			require.NoError(t, os.WriteFile(externalPlan, []byte("changed\n"), 0o600))
			require.NoError(t, os.Rename(plansDir, plansDir+"-original"))
			require.NoError(t, os.Symlink(externalDir, plansDir))

			err = svc.ReconcilePlanChainSourceState(states)
			require.ErrorContains(t, err, "is a symbolic link")
			contents, readErr := os.ReadFile(externalPlan) //nolint:gosec // test-owned external target
			require.NoError(t, readErr)
			assert.Equal(t, "changed\n", string(contents))
		})
	}
}

func TestService_ValidateFinalizingPlanWorktreeRemoval(t *testing.T) {
	t.Run("accepts clean worktree and interrupted archive move", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile := filepath.Join(dir, "docs", "plans", "plan.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/plan.md")
		runGit(t, dir, "commit", "-m", "add plan")
		require.NoError(t, svc.ValidateFinalizingPlanWorktreeRemoval(planFile))

		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans", "completed"), 0o750))
		runGit(t, dir, "mv", "docs/plans/plan.md", "docs/plans/completed/plan.md")
		require.NoError(t, svc.ValidateFinalizingPlanWorktreeRemoval(planFile))
	})

	t.Run("rejects unrelated or subsequently edited files", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile := filepath.Join(dir, "docs", "plans", "plan.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/plan.md")
		runGit(t, dir, "commit", "-m", "add plan")
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans", "completed"), 0o750))
		runGit(t, dir, "mv", "docs/plans/plan.md", "docs/plans/completed/plan.md")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "user.txt"), []byte("preserve\n"), 0o600))
		require.ErrorContains(t, svc.ValidateFinalizingPlanWorktreeRemoval(planFile), "unrelated changes")

		require.NoError(t, os.Remove(filepath.Join(dir, "user.txt")))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, "docs", "plans", "completed", "plan.md"), []byte("# User edit\n"), 0o600,
		))
		require.ErrorContains(t, svc.ValidateFinalizingPlanWorktreeRemoval(planFile), "other than the interrupted archive move")
	})
}

func TestService_ValidateFinalizingPlanWorktreeRemovalWithReport(t *testing.T) {
	dir := setupExternalTestRepo(t)
	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	planFile := filepath.Join(dir, "docs", "plans", "plan.md")
	reportPath := filepath.Join(dir, "docs", "plans", "completed", "plan.report.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
	runGit(t, dir, "add", "docs/plans/plan.md")
	runGit(t, dir, "commit", "-m", "add plan")
	hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
	require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755)) //nolint:gosec // executable test fixture

	require.ErrorContains(t, svc.MovePlanToCompletedWithReport(planFile, []byte("# Report: Plan\n")), "commit plan move and report")
	require.NoError(t, svc.ValidateFinalizingPlanWorktreeRemoval(planFile), "staged report and plan move are recoverable")

	require.NoError(t, os.WriteFile(reportPath, []byte("# User edit\n"), 0o600))
	require.ErrorContains(t, svc.ValidateFinalizingPlanWorktreeRemoval(planFile), "report changes")
	runGit(t, dir, "checkout", "--", reportPath)
	require.NoError(t, svc.ValidateFinalizingPlanWorktreeRemoval(planFile))

	runGit(t, dir, "reset", "HEAD", "--", reportPath)
	require.ErrorContains(t, svc.ValidateFinalizingPlanWorktreeRemoval(planFile), "report changes", "preserve unattributed untracked sidecars")
	require.NoError(t, os.Remove(reportPath))
	require.NoError(t, svc.ValidateFinalizingPlanWorktreeRemoval(planFile), "interruption before report creation is recoverable")

	require.NoError(t, os.Symlink("../plan.md", reportPath))
	runGit(t, dir, "add", reportPath)
	require.ErrorContains(t, svc.ValidateFinalizingPlanWorktreeRemoval(planFile), "report changes", "never accept a staged symlink as a generated report")
}

func TestService_CommitPlanFile(t *testing.T) {
	t.Run("commits plan file in worktree", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "commit-test.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Commit Test Plan"), 0o600))

		// create worktree (plan is copied in)
		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit)

		// open worktree git service and commit plan (pass main repo root for path resolution)
		wtSvc, err := NewService(wtPath, log)
		require.NoError(t, err)
		err = wtSvc.CommitPlanFile(planFile, svc.Root())
		require.NoError(t, err)

		// verify plan was committed on the feature branch, not on main
		wtBranch, err := wtSvc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "commit-test", wtBranch)

		// main repo should still be clean (plan not committed there)
		mainHasChanges, err := svc.repo.fileHasChanges(planFile)
		require.NoError(t, err)
		assert.True(t, mainHasChanges, "plan file should still be uncommitted in main repo")

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("existing branch with identical plan is a no-op", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "resume-test.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Resume Test Plan"), 0o600))

		// first setup attempt creates the feature branch and commits the plan there.
		// the plan deliberately remains untracked in the main worktree.
		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		require.True(t, planNeedsCommit)

		wtSvc, err := NewService(wtPath, log)
		require.NoError(t, err)
		require.NoError(t, wtSvc.CommitPlanFile(planFile, svc.Root()))
		require.NoError(t, svc.RemoveWorktree(wtPath))

		// a retry reuses the feature branch. CreateWorktreeForPlan still copies the
		// untracked main-worktree plan, but its content already matches the branch.
		retryPath, retryNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		require.True(t, retryNeedsCommit)
		defer svc.RemoveWorktree(retryPath) //nolint:errcheck // test cleanup

		retrySvc, err := NewService(retryPath, log)
		require.NoError(t, err)
		headBefore, err := retrySvc.repo.headHash()
		require.NoError(t, err)

		log.logs = nil
		require.NoError(t, retrySvc.CommitPlanFile(planFile, svc.Root()))

		headAfter, err := retrySvc.repo.headHash()
		require.NoError(t, err)
		assert.Equal(t, headBefore, headAfter, "identical plan must not create an empty commit")
		require.NotEmpty(t, log.logs)
		assert.Contains(t, log.logs[len(log.logs)-1], "plan file already committed")
	})

	t.Run("commits plan file with case-mismatched path", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create plan file with specific case on master
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "Case-Test.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Case Test Plan"), 0o600))

		// create worktree from master (plan is copied in with original case)
		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit)

		// open worktree git service and commit plan with lowercase path (different case)
		wtSvc, err := NewService(wtPath, log)
		require.NoError(t, err)
		lowercasePlan := filepath.Join(plansDir, "case-test.md")
		err = wtSvc.CommitPlanFile(lowercasePlan, svc.Root())
		require.NoError(t, err, "commit should succeed despite case mismatch")

		// verify commit succeeded on the feature branch (branch name derived from original-case plan file)
		wtBranch, err := wtSvc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "Case-Test", wtBranch)

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("branch override used instead of plan filename", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, &mockLogger{})
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "2026-04-30-some-long-generated-name.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		wtPath, _, err := svc.CreateWorktreeForPlan(planFile, "my-custom-branch")
		require.NoError(t, err)
		defer svc.RemoveWorktree(wtPath) //nolint:errcheck // test cleanup, error irrelevant

		// worktree path should use the override, not the plan filename
		assert.Contains(t, wtPath, "my-custom-branch")
		assert.True(t, svc.repo.branchExists("my-custom-branch"))
		assert.False(t, svc.repo.branchExists("some-long-generated-name"))
	})
}

func TestService_RemoveWorktree(t *testing.T) {
	t.Run("removes existing worktree", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create plan and worktree
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "rm-test.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit)

		log.logs = nil // reset logs
		err = svc.RemoveWorktree(wtPath)
		require.NoError(t, err)

		// verify worktree removed
		_, err = os.Stat(wtPath)
		assert.True(t, os.IsNotExist(err))
		assert.Contains(t, log.logs[0], "removed worktree")
	})

	t.Run("no-op when path does not exist", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		err = svc.RemoveWorktree("/nonexistent/path")
		require.NoError(t, err)
		assert.Empty(t, log.logs) // nothing should be logged
	})

	t.Run("preserves branch after removal", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create worktree
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "preserve-branch.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit)

		// remove worktree
		err = svc.RemoveWorktree(wtPath)
		require.NoError(t, err)

		// branch should still exist
		assert.True(t, svc.repo.branchExists("preserve-branch"))
	})
}

func TestService_FileHasChanges(t *testing.T) {
	t.Run("returns true for dirty file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, &mockLogger{})
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("data"), 0o600))
		changed, err := svc.FileHasChanges("dirty.txt")
		require.NoError(t, err)
		assert.True(t, changed)
	})

	t.Run("returns false for clean file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, &mockLogger{})
		require.NoError(t, err)

		// README.md was committed in setupExternalTestRepo
		changed, err := svc.FileHasChanges("README.md")
		require.NoError(t, err)
		assert.False(t, changed)
	})

	t.Run("returns false for nonexistent file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, &mockLogger{})
		require.NoError(t, err)

		changed, err := svc.FileHasChanges("nonexistent.txt")
		require.NoError(t, err)
		assert.False(t, changed)
	})
}

func TestService_BranchExists(t *testing.T) {
	t.Run("returns true for existing branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		require.NoError(t, svc.CreateBranch("release/13.0.0"))
		runGit(t, dir, "checkout", "master")

		assert.True(t, svc.BranchExists("release/13.0.0"))
	})

	t.Run("returns true for current branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		assert.True(t, svc.BranchExists("master"))
	})

	t.Run("returns false for unknown branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		assert.False(t, svc.BranchExists("no-such-branch"))
	})

	t.Run("returns false for commit hash", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		hash, err := svc.HeadHash()
		require.NoError(t, err)

		// a hash is a valid revision but not a branch, so it cannot serve as a branch base
		assert.False(t, svc.BranchExists(hash))
	})

	t.Run("returns false for empty name", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		assert.False(t, svc.BranchExists(""))
	})
}

func TestService_BranchHashContextHonorsCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("custom VCS fixture uses a POSIX shell")
	}
	dir := t.TempDir()
	command := filepath.Join(dir, "slow-git")
	// Keep the output pipe inherited by a child: cancellation must stop the command group,
	// not just the wrapper, or an after-reply callback would still block the next ACP prompt.
	require.NoError(t, os.WriteFile(command, []byte("#!/bin/sh\nsleep 30\n"), 0o700)) //nolint:gosec // executable test fixture
	svc := &Service{repo: &externalBackend{path: dir, command: command}, log: noopServiceLogger()}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	started := time.Now()
	hash, err := svc.BranchHashContext(ctx, "feature")

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Empty(t, hash)
	assert.Less(t, time.Since(started), 2*time.Second,
		"the callback must not wait for the custom VCS command's 30-second delay")
}

func TestService_BranchHash(t *testing.T) {
	t.Run("returns head of a branch that is not checked out", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		require.NoError(t, svc.CreateBranch("feature"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
		runGit(t, dir, "add", "feature.txt")
		runGit(t, dir, "commit", "-m", "feature")
		featureHead, err := svc.HeadHash()
		require.NoError(t, err)
		runGit(t, dir, "checkout", "master")

		masterHead, err := svc.HeadHash()
		require.NoError(t, err)
		got, err := svc.BranchHash("feature")
		require.NoError(t, err)
		assert.Equal(t, featureHead, got)
		assert.NotEqual(t, masterHead, got)
	})

	t.Run("returns head of the current branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		head, err := svc.HeadHash()
		require.NoError(t, err)
		got, err := svc.BranchHash("master")
		require.NoError(t, err)
		assert.Equal(t, head, got)
	})

	t.Run("fails for unknown branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		_, err = svc.BranchHash("no-such-branch")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no-such-branch")
	})

	t.Run("fails for empty name", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		_, err = svc.BranchHash("")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty branch name")
	})
}

func TestService_BranchDiffStats(t *testing.T) {
	setupFeature := func(t *testing.T) *Service {
		t.Helper()
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		require.NoError(t, svc.CreateBranch("feature"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("one\ntwo\n"), 0o600))
		runGit(t, dir, "add", "feature.txt")
		runGit(t, dir, "commit", "-m", "feature")
		runGit(t, dir, "checkout", "master")
		return svc
	}

	t.Run("reports stats for a branch that is not checked out", func(t *testing.T) {
		svc := setupFeature(t)

		stats, err := svc.BranchDiffStats("master", "feature")
		require.NoError(t, err)
		assert.Equal(t, DiffStats{Files: 1, Additions: 2}, stats)
	})

	t.Run("HEAD-based stats stay empty on the base branch", func(t *testing.T) {
		svc := setupFeature(t)

		stats, err := svc.DiffStats("master")
		require.NoError(t, err)
		assert.Equal(t, DiffStats{}, stats)
	})

	t.Run("returns zero stats when branch equals base", func(t *testing.T) {
		svc := setupFeature(t)

		stats, err := svc.BranchDiffStats("master", "master")
		require.NoError(t, err)
		assert.Equal(t, DiffStats{}, stats)
	})

	t.Run("fails for empty branch name", func(t *testing.T) {
		svc := setupFeature(t)

		_, err := svc.BranchDiffStats("master", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty branch name")
	})

	t.Run("returns zero stats for unknown branch", func(t *testing.T) {
		svc := setupFeature(t)

		stats, err := svc.BranchDiffStats("master", "no-such-branch")
		require.NoError(t, err)
		assert.Equal(t, DiffStats{}, stats)
	})

	t.Run("a same-named tag does not shadow the branch", func(t *testing.T) {
		svc := setupFeature(t)
		// git resolves a bare "feature" to refs/tags/feature before refs/heads/feature
		runGit(t, svc.repo.root(), "tag", "feature", "master")

		stats, err := svc.BranchDiffStats("master", "feature")
		require.NoError(t, err)
		assert.Equal(t, DiffStats{Files: 1, Additions: 2}, stats)
	})
}

func TestService_formatDirtyFiles(t *testing.T) {
	svc := &Service{}

	t.Run("single file", func(t *testing.T) {
		result := svc.formatDirtyFiles([]string{"file.txt"})
		assert.Equal(t, "  file.txt", result)
	})

	t.Run("few files", func(t *testing.T) {
		result := svc.formatDirtyFiles([]string{"a.txt", "b.txt", "c.txt"})
		assert.Equal(t, "  a.txt\n  b.txt\n  c.txt", result)
	})

	t.Run("exactly 10 files", func(t *testing.T) {
		files := make([]string, 10)
		for i := range files {
			files[i] = fmt.Sprintf("file%d.txt", i)
		}
		result := svc.formatDirtyFiles(files)
		assert.NotContains(t, result, "more")
		assert.Contains(t, result, "file9.txt")
	})

	t.Run("11 files truncates with and-more suffix", func(t *testing.T) {
		files := make([]string, 11)
		for i := range files {
			files[i] = fmt.Sprintf("file%d.txt", i)
		}
		result := svc.formatDirtyFiles(files)
		assert.Contains(t, result, "file9.txt")
		assert.NotContains(t, result, "file10.txt")
		assert.Contains(t, result, "... and 1 more")
	})

	t.Run("15 files shows 10 plus count", func(t *testing.T) {
		files := make([]string, 15)
		for i := range files {
			files[i] = fmt.Sprintf("file%d.txt", i)
		}
		result := svc.formatDirtyFiles(files)
		assert.Contains(t, result, "... and 5 more")
	})

	t.Run("empty input", func(t *testing.T) {
		assert.Empty(t, svc.formatDirtyFiles(nil))
		assert.Empty(t, svc.formatDirtyFiles([]string{}))
	})
}

func TestService_SetCommitTrailer(t *testing.T) {
	t.Run("stores trailer value", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		svc.SetCommitTrailer("Co-authored-by: test <test@example.com>")
		assert.Equal(t, "Co-authored-by: test <test@example.com>", svc.trailer)
	})

	t.Run("clears trailer with empty string", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		svc.SetCommitTrailer("something")
		svc.SetCommitTrailer("")
		assert.Empty(t, svc.trailer)
	})
}

func TestService_appendTrailer(t *testing.T) {
	svc := &Service{}

	t.Run("returns message unchanged when trailer is empty", func(t *testing.T) {
		assert.Equal(t, "some commit msg", svc.appendTrailer("some commit msg"))
	})

	t.Run("appends trailer with blank line", func(t *testing.T) {
		svc.trailer = "Co-authored-by: bot <bot@example.com>"
		result := svc.appendTrailer("feat: add feature")
		assert.Equal(t, "feat: add feature\n\nCo-authored-by: bot <bot@example.com>", result)
	})

	t.Run("appends trailer to multi-line message", func(t *testing.T) {
		svc.trailer = "Signed-off-by: user"
		result := svc.appendTrailer("fix: bug\n\ndetailed description")
		assert.Equal(t, "fix: bug\n\ndetailed description\n\nSigned-off-by: user", result)
	})
}

func TestService_AutoCommitAll(t *testing.T) {
	t.Run("commits modified and untracked files and respects gitignore", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		svc.SetCommitTrailer("Loopai-Test: auto-commit")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "remove.txt"), []byte("remove me\n"), 0o600))
		require.NoError(t, svc.repo.add("remove.txt"))
		require.NoError(t, svc.repo.commit("add removable fixture"))

		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Modified\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("new\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*.log\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ignored.log"), []byte("ignored\n"), 0o600))
		require.NoError(t, os.Remove(filepath.Join(dir, "remove.txt")))

		committed, err := svc.AutoCommitAll("save working tree")
		require.NoError(t, err)
		assert.True(t, committed)
		assert.Empty(t, runGit(t, dir, "status", "--porcelain"))

		files := runGit(t, dir, "show", "--pretty=format:", "--name-only", "HEAD")
		assert.Contains(t, files, "README.md")
		assert.Contains(t, files, "untracked.txt")
		assert.Contains(t, files, ".gitignore")
		assert.NotContains(t, files, "ignored.log")
		assert.NotContains(t, runGit(t, dir, "ls-tree", "--name-only", "HEAD", "remove.txt"), "remove.txt")
		assert.Contains(t, runGit(t, dir, "show", "--pretty=format:", "--name-status", "HEAD"), "D\tremove.txt")
		message := runGit(t, dir, "log", "-1", "--pretty=%B")
		assert.Equal(t, "save working tree\n\nLoopai-Test: auto-commit", strings.TrimSpace(message))
	})

	t.Run("never commits runtime artifacts that were already staged", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai", "progress"), 0o750))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai", "worktrees", "feature"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", "progress", "run.log"), []byte("secret\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", "worktrees", "feature", "file"), []byte("artifact\n"), 0o600))
		runGit(t, dir, "add", "-f", ".loopai/progress/run.log", ".loopai/worktrees/feature/file")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("commit me\n"), 0o600))

		committed, err := svc.AutoCommitAll("save without runtime artifacts")
		require.NoError(t, err)
		assert.True(t, committed)
		files := runGit(t, dir, "show", "--pretty=format:", "--name-only", "HEAD")
		assert.Contains(t, files, "dirty.txt")
		assert.NotContains(t, files, ".loopai/progress")
		assert.NotContains(t, files, ".loopai/worktrees")
		assert.NotContains(t, runGit(t, dir, "diff", "--cached", "--name-only"), ".loopai/")
	})

	t.Run("succeeds when gitignored runtime artifacts exist on disk", func(t *testing.T) {
		// regression: git add dies with "paths are ignored by one of your .gitignore files"
		// when a command-line pathspec (even an :(exclude) one) names an existing ignored path
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		require.NoError(t, svc.EnsureLocalGitignore())
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai", "progress"), 0o750))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai", "worktrees", "feature"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", "progress", "run.log"), []byte("log\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", "worktrees", "feature", "file"), []byte("artifact\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("commit me\n"), 0o600))

		committed, err := svc.AutoCommitAll("save with runtime artifacts present")
		require.NoError(t, err)
		assert.True(t, committed)
		files := runGit(t, dir, "show", "--pretty=format:", "--name-only", "HEAD")
		assert.Contains(t, files, "dirty.txt")
		assert.NotContains(t, files, ".loopai/progress")
		assert.NotContains(t, files, ".loopai/worktrees")
	})

	t.Run("clean tree is a no-op", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		before, err := svc.HeadHash()
		require.NoError(t, err)
		committed, err := svc.AutoCommitAll("unused")
		require.NoError(t, err)
		assert.False(t, committed)
		after, err := svc.HeadHash()
		require.NoError(t, err)
		assert.Equal(t, before, after)
	})

	t.Run("returns commit errors", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		hooksDir := filepath.Join(dir, ".git", "hooks")
		hook := filepath.Join(hooksDir, "pre-commit")
		require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755)) //nolint:gosec // executable test fixture
		require.NoError(t, os.WriteFile(filepath.Join(dir, "blocked.txt"), []byte("change\n"), 0o600))

		committed, err := svc.AutoCommitAll("blocked")
		require.Error(t, err)
		assert.False(t, committed)
		assert.Contains(t, err.Error(), "auto-commit all: commit")
	})
}

func TestService_AcquireWorktreeCreationLock(t *testing.T) {
	dir := setupExternalTestRepo(t)
	first, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	second, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)

	releaseFirst, err := first.AcquireWorktreeCreationLock()
	require.NoError(t, err)
	type lockResult struct {
		release func() error
		err     error
	}
	acquired := make(chan lockResult, 1)
	go func() {
		release, lockErr := second.AcquireWorktreeCreationLock()
		acquired <- lockResult{release: release, err: lockErr}
	}()

	select {
	case <-acquired:
		t.Fatal("second repository lock acquired before the first was released")
	case <-time.After(100 * time.Millisecond):
	}
	require.NoError(t, releaseFirst())
	select {
	case result := <-acquired:
		require.NoError(t, result.err)
		require.NotNil(t, result.release)
		require.NoError(t, result.release())
	case <-time.After(5 * time.Second):
		t.Fatal("second repository lock did not acquire after release")
	}
}

func TestService_AcquireWorktreeCreationLockContext_Canceled(t *testing.T) {
	dir := setupExternalTestRepo(t)
	first, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	second, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)

	releaseFirst, err := first.AcquireWorktreeCreationLock()
	require.NoError(t, err)
	defer func() { require.NoError(t, releaseFirst()) }()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	release, err := second.AcquireWorktreeCreationLockContext(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, release)
}

func TestService_CommitWithTrailer(t *testing.T) {
	t.Run("trailer appears in commit log", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		svc.SetCommitTrailer("Co-authored-by: ralphex <noreply@ralphex.com>")

		// create plan file and switch to feature branch (mirrors real worktree flow)
		plansDir := filepath.Join(svc.Root(), "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "trailer-test.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.CreateBranch("trailer-test"))

		err = svc.CommitPlanFile(planFile, svc.Root())
		require.NoError(t, err)

		// verify trailer in commit message; branch name comes from current branch
		out := runGit(t, svc.Root(), "log", "-1", "--format=%B")
		assert.Contains(t, out, "add plan: trailer-test")
		assert.Contains(t, out, "Co-authored-by: ralphex <noreply@ralphex.com>")
	})

	t.Run("no trailer when not configured", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		// no SetCommitTrailer call

		plansDir := filepath.Join(svc.Root(), "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "no-trailer.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.CreateBranch("no-trailer"))

		err = svc.CommitPlanFile(planFile, svc.Root())
		require.NoError(t, err)

		out := runGit(t, svc.Root(), "log", "-1", "--format=%B")
		assert.Contains(t, out, "add plan: no-trailer")
		assert.NotContains(t, out, "Co-authored-by")
	})

	t.Run("trailer in CreateBranchForPlan", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		svc.SetCommitTrailer("Co-authored-by: ralphex <noreply@ralphex.com>")

		// create an untracked plan file so CreateBranchForPlan auto-commits it
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "branch-trailer.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		err = svc.CreateBranchForPlan(planFile, "master", "")
		require.NoError(t, err)

		out := runGit(t, dir, "log", "-1", "--format=%B")
		assert.Contains(t, out, "add plan: branch-trailer")
		assert.Contains(t, out, "Co-authored-by: ralphex <noreply@ralphex.com>")
	})

	t.Run("trailer in MovePlanToCompleted", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		svc.SetCommitTrailer("Signed-off-by: test")

		// create and commit a plan file first
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "move-trailer.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		out := runGit(t, dir, "log", "-1", "--format=%B")
		assert.Contains(t, out, "move completed plan: move-trailer.md")
		assert.Contains(t, out, "Signed-off-by: test")
	})
}

func TestService_resolveFilesystemCase(t *testing.T) {
	dir := setupExternalTestRepo(t)
	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)

	tests := []struct {
		name     string
		setup    func(t *testing.T, dir string) string // returns input path
		wantBase string                                // expected basename in result
	}{
		{name: "returns actual case when basename differs", setup: func(t *testing.T, dir string) string {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "Foo-Bar.md"), []byte("x"), 0o600))
			return filepath.Join(dir, "foo-bar.md") // different case
		}, wantBase: "Foo-Bar.md"},
		{name: "returns original path when no match", setup: func(_ *testing.T, dir string) string {
			return filepath.Join(dir, "nonexistent.md")
		}, wantBase: "nonexistent.md"},
		{name: "returns original path when file matches exactly", setup: func(t *testing.T, dir string) string {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "exact.md"), []byte("x"), 0o600))
			return filepath.Join(dir, "exact.md")
		}, wantBase: "exact.md"},
		{name: "returns original path when directory unreadable", setup: func(_ *testing.T, _ string) string {
			return "/nonexistent-dir-abc123/file.md"
		}, wantBase: "file.md"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			input := tt.setup(t, tmpDir)
			got := svc.resolveFilesystemCase(input)
			assert.Equal(t, tt.wantBase, filepath.Base(got))
		})
	}

	t.Run("resolves every path component", func(t *testing.T) {
		actual := filepath.Join(dir, "Docs", "Plans", "My-Plan.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(actual), 0o750))
		require.NoError(t, os.WriteFile(actual, []byte("x"), 0o600))
		input := filepath.Join(dir, "docs", "plans", "my-plan.md")
		assert.Equal(t, actual, svc.resolveFilesystemCase(input))
	})
}

func TestService_ReportSidecarCollisions(t *testing.T) {
	for _, archived := range []bool{false, true} {
		for _, kind := range []string{"regular", "hardlink", "symlink", "dangling symlink"} {
			name := kind
			if archived {
				name += " archived"
			}
			t.Run(name, func(t *testing.T) {
				dir := setupExternalTestRepo(t)
				svc, err := NewService(dir, noopServiceLogger())
				require.NoError(t, err)
				planFile := filepath.Join(dir, "docs", "plans", "feature.md")
				completed := filepath.Join(filepath.Dir(planFile), "completed")
				require.NoError(t, os.MkdirAll(completed, 0o750))
				require.NoError(t, os.WriteFile(planFile, []byte("# Feature\n"), 0o600))
				runGit(t, dir, "add", planFile)
				runGit(t, dir, "commit", "-m", "add plan")
				if archived {
					require.NoError(t, svc.MovePlanToCompleted(planFile))
				}
				reportPath := filepath.Join(completed, "feature.report.md")
				target := filepath.Join(t.TempDir(), "existing.md")
				const original = "original contents\n"
				if kind != "dangling symlink" {
					require.NoError(t, os.WriteFile(target, []byte(original), 0o600))
				}
				switch kind {
				case "regular":
					require.NoError(t, os.WriteFile(reportPath, []byte(original), 0o600))
				case "hardlink":
					require.NoError(t, os.Link(target, reportPath))
				default:
					require.NoError(t, os.Symlink(target, reportPath))
				}

				err = svc.MovePlanToCompletedWithReport(planFile, []byte("# Report: replacement\n"))
				if archived && (kind == "regular" || kind == "hardlink") {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, ErrCompletionReportWrite)
				}
				assert.NoFileExists(t, planFile)
				assert.FileExists(t, filepath.Join(completed, "feature.md"))
				assert.Equal(t, "# Feature\n", runGit(t, dir, "show", "HEAD:docs/plans/completed/feature.md"))
				if kind == "dangling symlink" {
					_, err = os.Lstat(target)
					require.ErrorIs(t, err, os.ErrNotExist)
				} else {
					body, readErr := os.ReadFile(target) //nolint:gosec // test-owned temporary symlink target
					require.NoError(t, readErr)
					assert.Equal(t, original, string(body))
					body, readErr = os.ReadFile(reportPath) //nolint:gosec // test-owned temporary sidecar
					require.NoError(t, readErr)
					assert.Equal(t, original, string(body))
				}
			})
		}
	}
}

func TestService_DiffNameStatusPreservesPaths(t *testing.T) {
	const modifiedPath = "modified\tname.txt"
	const copiedPath = "copy\tdestination.txt"
	dir := setupExternalTestRepo(t)
	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	baseFiles := map[string]string{
		modifiedPath:        "before\n",
		"deleted\nname.txt": "delete\n",
		"old\trename.txt":   "unique renamed content\n",
		"copy-source.txt":   strings.Repeat("copy source line\n", 20),
	}
	for path, body := range baseFiles {
		require.NoError(t, os.WriteFile(filepath.Join(dir, path), []byte(body), 0o600))
		runGit(t, dir, "add", path)
	}
	runGit(t, dir, "commit", "-m", "base files")
	require.NoError(t, svc.CreateBranch("path-facts"))
	runGit(t, dir, "config", "diff.renames", "copies")
	require.NoError(t, os.WriteFile(filepath.Join(dir, modifiedPath), []byte("after\n"), 0o600))
	runGit(t, dir, "rm", "deleted\nname.txt")
	runGit(t, dir, "mv", "old\trename.txt", "renamed\nтест.txt")
	require.NoError(t, os.WriteFile(filepath.Join(dir, copiedPath), []byte(baseFiles["copy-source.txt"]), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "copy-source.txt"), []byte(baseFiles["copy-source.txt"]+"change\n"), 0o600))
	added := []string{"тест.md", "tab\tname.md", "newline\nname.md", "trailing-whitespace \t\n"}
	for _, path := range added {
		require.NoError(t, os.WriteFile(filepath.Join(dir, path), []byte("added "+path), 0o600))
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "change unusual paths")

	changes, err := svc.DiffNameStatus("master")
	require.NoError(t, err)
	expected := make([]FileChange, 0, 5+len(added))
	expected = append(expected,
		FileChange{Status: "M", Path: modifiedPath},
		FileChange{Status: "D", Path: "deleted\nname.txt"},
		FileChange{Status: "R100", Path: "renamed\nтест.txt"},
		FileChange{Status: "C100", Path: copiedPath},
		FileChange{Status: "M", Path: "copy-source.txt"},
	)
	for _, path := range added {
		expected = append(expected, FileChange{Status: "A", Path: path})
	}
	assert.ElementsMatch(t, expected, changes)
}

// baseSyncRepo is a feature checkout with a bare origin and a second clone that advances the
// origin's master branch.
type baseSyncRepo struct {
	dir      string // checkout on branch feature
	upstream string // clone pushing to origin master
	svc      *Service
}

func setupBaseSyncRepo(t *testing.T) baseSyncRepo {
	t.Helper()
	dir := setupExternalTestRepo(t)
	// exact-content assertions must not depend on a system-wide core.autocrlf
	runGit(t, dir, "config", "core.autocrlf", "false")
	commitTestFile(t, dir, "base.txt", "base\n", "add base file")
	remote := t.TempDir()
	runGit(t, remote, "init", "--bare")
	runGit(t, remote, "symbolic-ref", "HEAD", "refs/heads/master")
	runGit(t, dir, "remote", "add", "origin", remote)
	runGit(t, dir, "push", "origin", "master")
	runGit(t, dir, "checkout", "-b", "feature")

	upstream := t.TempDir()
	runGit(t, upstream, "clone", remote, ".")
	runGit(t, upstream, "config", "user.email", "test@test.com")
	runGit(t, upstream, "config", "user.name", "test")
	runGit(t, upstream, "config", "commit.gpgsign", "false")
	runGit(t, upstream, "config", "core.autocrlf", "false")

	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)
	return baseSyncRepo{dir: dir, upstream: upstream, svc: svc}
}

// advanceBase commits name in the upstream clone, pushes it to origin master, and returns the commit.
func (r baseSyncRepo) advanceBase(t *testing.T, name, content string) string {
	t.Helper()
	commitTestFile(t, r.upstream, name, content, "base change to "+name)
	runGit(t, r.upstream, "push", "origin", "master")
	return gitOutput(t, r.upstream, "rev-parse", "HEAD")
}

// fetchAndMerge fetches origin master and starts the no-commit merge.
func (r baseSyncRepo) fetchAndMerge(t *testing.T) MergeResult {
	t.Helper()
	_, err := r.svc.FetchContext(context.Background(), "origin", "master")
	require.NoError(t, err)
	result, err := r.svc.MergeRemoteNoCommitContext(context.Background(), "origin/master")
	require.NoError(t, err)
	return result
}

func commitTestFile(t *testing.T, dir, name, content, msg string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	runGit(t, dir, "add", "--", name)
	runGit(t, dir, "commit", "-m", msg)
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return strings.TrimSpace(runGit(t, dir, args...))
}

func mergeInProgress(t *testing.T, dir string) bool {
	t.Helper()
	cmd := exec.Command("git", "rev-parse", "--verify", "--quiet", "MERGE_HEAD")
	cmd.Dir = dir
	return cmd.Run() == nil
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // test reads files it created under t.TempDir
	require.NoError(t, err)
	return string(data)
}

func writeTestFile(t *testing.T, dir, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
}

func TestService_FetchContext(t *testing.T) {
	t.Run("fetches the advanced base into the remote-tracking ref", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		want := r.advanceBase(t, "base.txt", "moved\n")

		sha, err := r.svc.FetchContext(context.Background(), "origin", "master")
		require.NoError(t, err)
		assert.Equal(t, want, sha)
		assert.Equal(t, want, gitOutput(t, r.dir, "rev-parse", "refs/remotes/origin/master"))
		assert.Equal(t, "feature", gitOutput(t, r.dir, "branch", "--show-current"))
	})

	t.Run("follows a rewritten remote branch", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		r.advanceBase(t, "base.txt", "first\n")
		_, err := r.svc.FetchContext(context.Background(), "origin", "master")
		require.NoError(t, err)
		runGit(t, r.upstream, "reset", "--hard", "HEAD~1")
		commitTestFile(t, r.upstream, "other.txt", "rewritten\n", "rewritten base")
		runGit(t, r.upstream, "push", "--force", "origin", "master")
		want := gitOutput(t, r.upstream, "rev-parse", "HEAD")

		sha, err := r.svc.FetchContext(context.Background(), "origin", "master")
		require.NoError(t, err)
		assert.Equal(t, want, sha)
	})

	t.Run("missing remote", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		_, err := r.svc.FetchContext(context.Background(), "nosuch", "master")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "fetch nosuch/master")
	})

	t.Run("unknown ref", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		_, err := r.svc.FetchContext(context.Background(), "origin", "no-such-branch")
		require.Error(t, err)
		assert.False(t, r.svc.repo.(*externalBackend).refExists("refs/remotes/origin/no-such-branch"))
	})

	t.Run("invalid arguments", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		for _, tc := range []struct{ remote, branch string }{
			{remote: "", branch: "master"},
			{remote: "--upload-pack=x", branch: "master"},
			{remote: "origin", branch: ""},
			{remote: "origin", branch: "bad..name"},
		} {
			_, err := r.svc.FetchContext(context.Background(), tc.remote, tc.branch)
			require.Error(t, err, "remote %q branch %q", tc.remote, tc.branch)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := r.svc.FetchContext(ctx, "origin", "master")
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("honors the configured vcs command", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("shell wrapper requires a POSIX shell")
		}
		r := setupBaseSyncRepo(t)
		want := r.advanceBase(t, "base.txt", "moved\n")
		logPath := filepath.Join(t.TempDir(), "calls.log")
		wrapper := filepath.Join(t.TempDir(), "vcs-wrapper")
		script := "#!/bin/sh\necho \"$@\" >> '" + logPath + "'\nexec git \"$@\"\n"
		require.NoError(t, os.WriteFile(wrapper, []byte(script), 0o700)) //nolint:gosec // test wrapper must be executable
		svc, err := NewService(r.dir, noopServiceLogger(), wrapper)
		require.NoError(t, err)

		sha, err := svc.FetchContext(context.Background(), "origin", "master")
		require.NoError(t, err)
		assert.Equal(t, want, sha)
		assert.Contains(t, readTestFile(t, logPath),
			"fetch --no-tags origin +refs/heads/master:refs/remotes/origin/master")
	})
}

func TestService_MergeRemoteNoCommitContext(t *testing.T) {
	t.Run("already up to date", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		commitTestFile(t, r.dir, "feature.txt", "feature\n", "feature work")
		head := gitOutput(t, r.dir, "rev-parse", "HEAD")

		result := r.fetchAndMerge(t)
		assert.Equal(t, MergeUpToDate, result.State)
		assert.Equal(t, gitOutput(t, r.dir, "rev-parse", "origin/master"), result.Target)
		assert.Empty(t, result.Conflicts)
		assert.False(t, mergeInProgress(t, r.dir))
		assert.Equal(t, head, gitOutput(t, r.dir, "rev-parse", "HEAD"))
	})

	t.Run("clean merge is staged and left uncommitted", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		commitTestFile(t, r.dir, "feature.txt", "feature\n", "feature work")
		head := gitOutput(t, r.dir, "rev-parse", "HEAD")
		target := r.advanceBase(t, "base.txt", "moved\n")

		result := r.fetchAndMerge(t)
		assert.Equal(t, MergeClean, result.State)
		assert.Equal(t, target, result.Target)
		assert.Empty(t, result.Conflicts)
		assert.True(t, mergeInProgress(t, r.dir))
		assert.Equal(t, target, gitOutput(t, r.dir, "rev-parse", "MERGE_HEAD"))
		assert.Equal(t, head, gitOutput(t, r.dir, "rev-parse", "HEAD"))
		assert.Equal(t, "moved\n", readTestFile(t, filepath.Join(r.dir, "base.txt")))

		runGit(t, r.dir, "commit", "--no-edit")
		assert.Equal(t, head, gitOutput(t, r.dir, "rev-parse", "HEAD^1"))
		assert.Equal(t, target, gitOutput(t, r.dir, "rev-parse", "HEAD^2"))
		assert.Contains(t, gitOutput(t, r.dir, "log", "-1", "--format=%s"), "origin/master")
	})

	t.Run("fast-forwardable base still produces a merge", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		head := gitOutput(t, r.dir, "rev-parse", "HEAD")
		r.advanceBase(t, "base.txt", "moved\n")

		result := r.fetchAndMerge(t)
		assert.Equal(t, MergeClean, result.State)
		assert.True(t, mergeInProgress(t, r.dir))
		assert.Equal(t, head, gitOutput(t, r.dir, "rev-parse", "HEAD"))
	})

	t.Run("conflicted merge stays in progress with its unmerged paths", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		commitTestFile(t, r.dir, "README.md", "# feature\n", "feature readme")
		commitTestFile(t, r.dir, "base.txt", "feature side\n", "feature base")
		commitTestFile(t, r.dir, "feature.txt", "feature\n", "feature work")
		head := gitOutput(t, r.dir, "rev-parse", "HEAD")
		commitTestFile(t, r.upstream, "README.md", "# upstream\n", "upstream readme")
		commitTestFile(t, r.upstream, "clean.txt", "clean\n", "upstream clean")
		target := r.advanceBase(t, "base.txt", "upstream side\n")

		result := r.fetchAndMerge(t)
		assert.Equal(t, MergeConflicted, result.State)
		assert.Equal(t, target, result.Target)
		assert.Equal(t, []string{"README.md", "base.txt"}, result.Conflicts)
		assert.True(t, mergeInProgress(t, r.dir))
		assert.Equal(t, head, gitOutput(t, r.dir, "rev-parse", "HEAD"))
		assert.Equal(t, "clean\n", readTestFile(t, filepath.Join(r.dir, "clean.txt")))
		assert.Contains(t, readTestFile(t, filepath.Join(r.dir, "base.txt")), "<<<<<<<")

		_, err := r.svc.MergeRemoteNoCommitContext(context.Background(), "origin/master")
		require.Error(t, err, "a second merge must not start while one is in progress")
		assert.Contains(t, err.Error(), "merge is in progress")
	})

	t.Run("branch mergeOptions are neutralized", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		commitTestFile(t, r.dir, "feature.txt", "feature\n", "feature work")
		runGit(t, r.dir, "config", "branch.feature.mergeOptions", "-s ours")
		r.advanceBase(t, "base.txt", "moved\n")

		result := r.fetchAndMerge(t)
		assert.Equal(t, MergeClean, result.State)
		assert.Equal(t, "moved", gitOutput(t, r.dir, "show", ":base.txt"),
			"the ours strategy would have kept the feature side")
	})

	t.Run("refuses uncommitted tracked changes", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		r.advanceBase(t, "base.txt", "moved\n")
		_, err := r.svc.FetchContext(context.Background(), "origin", "master")
		require.NoError(t, err)
		writeTestFile(t, r.dir, "README.md", "dirty\n")

		_, err = r.svc.MergeRemoteNoCommitContext(context.Background(), "origin/master")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "uncommitted changes")
		assert.False(t, mergeInProgress(t, r.dir))
		assert.Equal(t, "dirty\n", readTestFile(t, filepath.Join(r.dir, "README.md")))
	})

	t.Run("failed merge is abandoned and keeps untracked files", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		commitTestFile(t, r.dir, "feature.txt", "feature\n", "feature work")
		head := gitOutput(t, r.dir, "rev-parse", "HEAD")
		r.advanceBase(t, "new.txt", "from base\n")
		_, err := r.svc.FetchContext(context.Background(), "origin", "master")
		require.NoError(t, err)
		writeTestFile(t, r.dir, "new.txt", "local\n")

		_, err = r.svc.MergeRemoteNoCommitContext(context.Background(), "origin/master")
		require.Error(t, err)
		assert.False(t, mergeInProgress(t, r.dir))
		assert.Equal(t, head, gitOutput(t, r.dir, "rev-parse", "HEAD"))
		assert.Equal(t, "local\n", readTestFile(t, filepath.Join(r.dir, "new.txt")))
	})

	t.Run("invalid and unknown revisions", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		for _, rev := range []string{"", "--abort", "origin/no-such-branch"} {
			_, err := r.svc.MergeRemoteNoCommitContext(context.Background(), rev)
			require.Error(t, err, "revision %q", rev)
		}
		assert.False(t, mergeInProgress(t, r.dir))
	})

	t.Run("canceled context", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		r.advanceBase(t, "base.txt", "moved\n")
		_, err := r.svc.FetchContext(context.Background(), "origin", "master")
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err = r.svc.MergeRemoteNoCommitContext(ctx, "origin/master")
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, mergeInProgress(t, r.dir))
	})
}

func TestService_StageZeroSnapshotAndChangedOutside(t *testing.T) {
	// conflictedMerge starts a merge that conflicts on base.txt and cleanly brings clean.txt.
	conflictedMerge := func(t *testing.T) (baseSyncRepo, MergeResult, MergeSnapshot) {
		t.Helper()
		r := setupBaseSyncRepo(t)
		commitTestFile(t, r.dir, "base.txt", "feature side\n", "feature base")
		commitTestFile(t, r.dir, "feature.txt", "feature\n", "feature work")
		commitTestFile(t, r.upstream, "clean.txt", "clean\n", "upstream clean")
		r.advanceBase(t, "base.txt", "upstream side\n")
		result := r.fetchAndMerge(t)
		require.Equal(t, MergeConflicted, result.State)
		snapshot, err := r.svc.StageZeroSnapshot()
		require.NoError(t, err)
		return r, result, snapshot
	}
	resolve := func(t *testing.T, r baseSyncRepo) {
		t.Helper()
		writeTestFile(t, r.dir, "base.txt", "both sides\n")
		runGit(t, r.dir, "add", "--", "base.txt")
	}

	t.Run("honest resolution changes only conflicted paths", func(t *testing.T) {
		r, result, snapshot := conflictedMerge(t)
		resolve(t, r)
		runGit(t, r.dir, "commit", "--no-edit")

		changed, err := r.svc.ChangedOutside(snapshot, result.Conflicts, "HEAD")
		require.NoError(t, err)
		assert.Empty(t, changed)
	})

	t.Run("tampered unrelated files are reported", func(t *testing.T) {
		r, result, snapshot := conflictedMerge(t)
		resolve(t, r)
		writeTestFile(t, r.dir, "feature.txt", "tampered\n")
		writeTestFile(t, r.dir, "clean.txt", "tampered\n")
		writeTestFile(t, r.dir, "added.txt", "new\n")
		runGit(t, r.dir, "add", "--", "feature.txt", "clean.txt", "added.txt")
		runGit(t, r.dir, "rm", "-q", "--", "README.md")
		runGit(t, r.dir, "commit", "--no-edit")

		changed, err := r.svc.ChangedOutside(snapshot, result.Conflicts, "HEAD")
		require.NoError(t, err)
		assert.Equal(t, []string{"README.md", "added.txt", "clean.txt", "feature.txt"}, changed)
	})

	t.Run("mode change is reported", func(t *testing.T) {
		r, result, snapshot := conflictedMerge(t)
		resolve(t, r)
		runGit(t, r.dir, "update-index", "--chmod=+x", "--", "feature.txt")
		runGit(t, r.dir, "commit", "--no-edit")

		changed, err := r.svc.ChangedOutside(snapshot, result.Conflicts, "HEAD")
		require.NoError(t, err)
		assert.Equal(t, []string{"feature.txt"}, changed)
	})

	t.Run("conflicted paths outside allowed are reported", func(t *testing.T) {
		r, _, snapshot := conflictedMerge(t)
		resolve(t, r)
		runGit(t, r.dir, "commit", "--no-edit")

		changed, err := r.svc.ChangedOutside(snapshot, nil, "HEAD")
		require.NoError(t, err)
		assert.Equal(t, []string{"base.txt"}, changed)
	})

	t.Run("clean merge commit matches its snapshot", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		commitTestFile(t, r.dir, "feature.txt", "feature\n", "feature work")
		r.advanceBase(t, "base.txt", "moved\n")
		require.Equal(t, MergeClean, r.fetchAndMerge(t).State)
		snapshot, err := r.svc.StageZeroSnapshot()
		require.NoError(t, err)
		runGit(t, r.dir, "commit", "--no-edit")

		changed, err := r.svc.ChangedOutside(snapshot, nil, "HEAD")
		require.NoError(t, err)
		assert.Empty(t, changed)
		changed, err = r.svc.ChangedOutside(snapshot, nil, "HEAD^1")
		require.NoError(t, err)
		assert.Equal(t, []string{"base.txt"}, changed, "the pre-merge tree lacks the base change")
	})

	t.Run("errors", func(t *testing.T) {
		r, result, snapshot := conflictedMerge(t)
		_, err := r.svc.ChangedOutside(MergeSnapshot{}, result.Conflicts, "HEAD")
		require.Error(t, err)
		_, err = r.svc.ChangedOutside(snapshot, result.Conflicts, "--all")
		require.Error(t, err)
		_, err = r.svc.ChangedOutside(snapshot, result.Conflicts, "no-such-commit")
		require.Error(t, err)
	})
}

func TestService_MergeAbortContext(t *testing.T) {
	conflictedMerge := func(t *testing.T) (baseSyncRepo, string, MergeSnapshot) {
		t.Helper()
		r := setupBaseSyncRepo(t)
		commitTestFile(t, r.dir, "base.txt", "feature side\n", "feature base")
		commitTestFile(t, r.dir, "feature.txt", "feature\n", "feature work")
		head := gitOutput(t, r.dir, "rev-parse", "HEAD")
		commitTestFile(t, r.upstream, "clean.txt", "clean\n", "upstream clean")
		r.advanceBase(t, "base.txt", "upstream side\n")
		require.Equal(t, MergeConflicted, r.fetchAndMerge(t).State)
		snapshot, err := r.svc.StageZeroSnapshot()
		require.NoError(t, err)
		return r, head, snapshot
	}

	t.Run("aborts and keeps unrelated local changes", func(t *testing.T) {
		r, head, snapshot := conflictedMerge(t)
		writeTestFile(t, r.dir, "base.txt", "resolved\n")
		runGit(t, r.dir, "add", "--", "base.txt")
		writeTestFile(t, r.dir, "feature.txt", "unstaged edit\n")
		writeTestFile(t, r.dir, "scratch.txt", "untracked\n")

		require.NoError(t, r.svc.MergeAbortContext(context.Background(), snapshot))
		assert.False(t, mergeInProgress(t, r.dir))
		assert.Equal(t, head, gitOutput(t, r.dir, "rev-parse", "HEAD"))
		assert.Equal(t, "feature side\n", readTestFile(t, filepath.Join(r.dir, "base.txt")))
		assert.NoFileExists(t, filepath.Join(r.dir, "clean.txt"))
		assert.Equal(t, "unstaged edit\n", readTestFile(t, filepath.Join(r.dir, "feature.txt")))
		assert.Equal(t, "untracked\n", readTestFile(t, filepath.Join(r.dir, "scratch.txt")))
	})

	t.Run("refuses to discard staged changes outside the merge", func(t *testing.T) {
		r, _, snapshot := conflictedMerge(t)
		writeTestFile(t, r.dir, "feature.txt", "staged edit\n")
		writeTestFile(t, r.dir, "added.txt", "staged add\n")
		runGit(t, r.dir, "add", "--", "feature.txt", "added.txt")

		err := r.svc.MergeAbortContext(context.Background(), snapshot)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "added.txt, feature.txt")
		assert.True(t, mergeInProgress(t, r.dir))
		assert.Equal(t, "staged edit\n", readTestFile(t, filepath.Join(r.dir, "feature.txt")))
	})

	t.Run("git refuses unstaged edits to a file the merge changed", func(t *testing.T) {
		r, _, snapshot := conflictedMerge(t)
		writeTestFile(t, r.dir, "clean.txt", "edited\n")

		err := r.svc.MergeAbortContext(context.Background(), snapshot)
		require.Error(t, err)
		assert.Equal(t, "edited\n", readTestFile(t, filepath.Join(r.dir, "clean.txt")))
	})

	t.Run("requires a merge in progress and a snapshot", func(t *testing.T) {
		r, _, snapshot := conflictedMerge(t)
		require.Error(t, r.svc.MergeAbortContext(context.Background(), MergeSnapshot{}))
		require.NoError(t, r.svc.MergeAbortContext(context.Background(), snapshot))
		err := r.svc.MergeAbortContext(context.Background(), snapshot)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no merge in progress")
	})
}

func TestService_AbortCleanMergeContext(t *testing.T) {
	t.Run("aborts a merge it just started", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		head := gitOutput(t, r.dir, "rev-parse", "HEAD")
		r.advanceBase(t, "upstream.txt", "upstream\n")
		require.Equal(t, MergeClean, r.fetchAndMerge(t).State)

		require.NoError(t, r.svc.AbortCleanMergeContext(context.Background()))
		assert.False(t, mergeInProgress(t, r.dir))
		assert.Equal(t, head, gitOutput(t, r.dir, "rev-parse", "HEAD"))
		assert.NoFileExists(t, filepath.Join(r.dir, "upstream.txt"))
	})

	t.Run("refuses without a merge in progress", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		err := r.svc.AbortCleanMergeContext(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no merge in progress")
	})
}

func TestService_RestoreHeadContext(t *testing.T) {
	committedMerge := func(t *testing.T) (baseSyncRepo, string) {
		t.Helper()
		r := setupBaseSyncRepo(t)
		commitTestFile(t, r.dir, "feature.txt", "feature\n", "feature work")
		head := gitOutput(t, r.dir, "rev-parse", "HEAD")
		r.advanceBase(t, "base.txt", "moved\n")
		require.Equal(t, MergeClean, r.fetchAndMerge(t).State)
		runGit(t, r.dir, "commit", "--no-edit")
		return r, head
	}

	t.Run("restores the pre-merge head and keeps unrelated local changes", func(t *testing.T) {
		r, head := committedMerge(t)
		commitTestFile(t, r.dir, "fix.txt", "post-merge commit\n", "session commit")
		writeTestFile(t, r.dir, "feature.txt", "local edit\n")

		require.NoError(t, r.svc.RestoreHeadContext(context.Background(), head))
		assert.Equal(t, head, gitOutput(t, r.dir, "rev-parse", "HEAD"))
		assert.Equal(t, "feature", gitOutput(t, r.dir, "branch", "--show-current"))
		assert.Equal(t, "base\n", readTestFile(t, filepath.Join(r.dir, "base.txt")))
		assert.NoFileExists(t, filepath.Join(r.dir, "fix.txt"))
		assert.Equal(t, "local edit\n", readTestFile(t, filepath.Join(r.dir, "feature.txt")))
	})

	t.Run("refuses to discard a local change to a file the merge changed", func(t *testing.T) {
		r, head := committedMerge(t)
		mergeCommit := gitOutput(t, r.dir, "rev-parse", "HEAD")
		writeTestFile(t, r.dir, "base.txt", "local edit\n")

		err := r.svc.RestoreHeadContext(context.Background(), head)
		require.Error(t, err)
		assert.Equal(t, mergeCommit, gitOutput(t, r.dir, "rev-parse", "HEAD"))
		assert.Equal(t, "local edit\n", readTestFile(t, filepath.Join(r.dir, "base.txt")))
	})

	t.Run("refuses a commit that is not an ancestor", func(t *testing.T) {
		r, _ := committedMerge(t)
		runGit(t, r.dir, "branch", "side", "HEAD~1")
		runGit(t, r.dir, "checkout", "-q", "side")
		commitTestFile(t, r.dir, "side.txt", "side\n", "side work")
		side := gitOutput(t, r.dir, "rev-parse", "HEAD")
		runGit(t, r.dir, "checkout", "-q", "feature")

		err := r.svc.RestoreHeadContext(context.Background(), side)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not an ancestor")
	})

	t.Run("refuses during an uncommitted merge", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		head := gitOutput(t, r.dir, "rev-parse", "HEAD")
		r.advanceBase(t, "base.txt", "moved\n")
		require.Equal(t, MergeClean, r.fetchAndMerge(t).State)

		err := r.svc.RestoreHeadContext(context.Background(), head)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "merge is in progress")
		assert.True(t, mergeInProgress(t, r.dir))
	})

	t.Run("invalid commit", func(t *testing.T) {
		r, _ := committedMerge(t)
		for _, sha := range []string{"", "--hard", "no-such-commit"} {
			require.Error(t, r.svc.RestoreHeadContext(context.Background(), sha), "commit %q", sha)
		}
	})
}

func TestService_OperationInProgress(t *testing.T) {
	r := setupBaseSyncRepo(t)
	op, err := r.svc.OperationInProgress()
	require.NoError(t, err)
	assert.Empty(t, op)

	r.advanceBase(t, "base.txt", "moved\n")
	require.Equal(t, MergeClean, r.fetchAndMerge(t).State)
	op, err = r.svc.OperationInProgress()
	require.NoError(t, err)
	assert.Equal(t, "merge", op)
}

func TestService_CommitMergeContext(t *testing.T) {
	t.Run("commits a clean merge with the trailer", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		commitTestFile(t, r.dir, "feature.txt", "feature\n", "feature work")
		head := gitOutput(t, r.dir, "rev-parse", "HEAD")
		base := r.advanceBase(t, "base.txt", "moved\n")
		require.Equal(t, MergeClean, r.fetchAndMerge(t).State)
		r.svc.SetCommitTrailer("Co-authored-by: test <test@example.com>")

		require.NoError(t, r.svc.CommitMergeContext(context.Background(), "Merge origin/master"))
		assert.False(t, mergeInProgress(t, r.dir))
		parents, err := r.svc.CommitParents("HEAD")
		require.NoError(t, err)
		assert.Equal(t, []string{head, base}, parents)
		msg := gitOutput(t, r.dir, "log", "-1", "--format=%B")
		assert.Equal(t, "Merge origin/master\n\nCo-authored-by: test <test@example.com>", msg)
	})

	t.Run("refuses unresolved conflicts", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		commitTestFile(t, r.dir, "base.txt", "feature side\n", "feature base")
		head := gitOutput(t, r.dir, "rev-parse", "HEAD")
		r.advanceBase(t, "base.txt", "upstream side\n")
		require.Equal(t, MergeConflicted, r.fetchAndMerge(t).State)

		err := r.svc.CommitMergeContext(context.Background(), "Merge origin/master")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unresolved paths: base.txt")
		assert.True(t, mergeInProgress(t, r.dir))
		assert.Equal(t, head, gitOutput(t, r.dir, "rev-parse", "HEAD"))
	})

	t.Run("refuses without a merge in progress", func(t *testing.T) {
		r := setupBaseSyncRepo(t)
		err := r.svc.CommitMergeContext(context.Background(), "Merge origin/master")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no merge in progress")
	})
}

func TestService_CommitParents(t *testing.T) {
	r := setupBaseSyncRepo(t)
	first := gitOutput(t, r.dir, "rev-parse", "HEAD~1")
	parents, err := r.svc.CommitParents("HEAD")
	require.NoError(t, err)
	assert.Equal(t, []string{first}, parents)

	root := gitOutput(t, r.dir, "rev-list", "--max-parents=0", "HEAD")
	parents, err = r.svc.CommitParents(root)
	require.NoError(t, err)
	assert.Empty(t, parents)

	for _, commit := range []string{"", "--all", "no-such-commit"} {
		_, err := r.svc.CommitParents(commit)
		require.Error(t, err, "commit %q", commit)
	}
}

func TestService_WorkingTreeSnapshotContext(t *testing.T) {
	newService := func(t *testing.T, dir string) *Service {
		t.Helper()
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		return svc
	}
	treeFiles := func(t *testing.T, dir, tree string) []string {
		t.Helper()
		out := strings.TrimSpace(runGit(t, dir, "ls-tree", "-r", "--name-only", tree))
		if out == "" {
			return nil
		}
		return strings.Split(out, "\n")
	}
	statsByPath := func(stats []FileStat) map[string]FileStat {
		m := make(map[string]FileStat, len(stats))
		for _, st := range stats {
			m[st.Path] = st
		}
		return m
	}

	t.Run("clean tree equals HEAD tree", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		tree, err := newService(t, dir).WorkingTreeSnapshotContext(t.Context())
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD^{tree}")), tree)
	})

	t.Run("captures modified and untracked files, skips ignored and runtime paths", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored.txt\n"), 0o600))
		runGit(t, dir, "add", ".gitignore")
		runGit(t, dir, "commit", "-m", "ignore")
		svc := newService(t, dir)
		before, err := svc.WorkingTreeSnapshotContext(t.Context())
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test\nmore\nlines\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "new.go"), []byte("package x\n\nfunc X() {}\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ignored.txt"), []byte("ignored\n"), 0o600))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai", "progress"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai", "progress", "progress-x.txt"), []byte("log\n"), 0o600))

		after, err := svc.WorkingTreeSnapshotContext(t.Context())
		require.NoError(t, err)
		files := treeFiles(t, dir, after)
		assert.Contains(t, files, "new.go")
		assert.NotContains(t, files, "ignored.txt")
		assert.NotContains(t, files, ".loopai/progress/progress-x.txt")

		stats, err := svc.TreeNumstatContext(t.Context(), before, after)
		require.NoError(t, err)
		byPath := statsByPath(stats)
		assert.Len(t, byPath, 2)
		assert.Equal(t, FileStat{Path: "README.md", Additions: 2, Deletions: 0}, byPath["README.md"])
		assert.Equal(t, FileStat{Path: "new.go", Additions: 3, Deletions: 0}, byPath["new.go"])
	})

	t.Run("does not change the real index or status", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("changed\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "staged.txt"), []byte("staged\n"), 0o600))
		runGit(t, dir, "add", "staged.txt")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("untracked\n"), 0o600))
		indexPath := filepath.Join(dir, ".git", "index")
		indexBefore, err := os.ReadFile(indexPath) //nolint:gosec // test fixture path
		require.NoError(t, err)
		statusBefore := runGit(t, dir, "status", "--porcelain")
		headBefore := runGit(t, dir, "rev-parse", "HEAD")

		_, err = newService(t, dir).WorkingTreeSnapshotContext(t.Context())
		require.NoError(t, err)

		indexAfter, err := os.ReadFile(indexPath) //nolint:gosec // test fixture path
		require.NoError(t, err)
		assert.Equal(t, indexBefore, indexAfter, "snapshot must not rewrite the real index")
		assert.Equal(t, statusBefore, runGit(t, dir, "status", "--porcelain"))
		assert.Equal(t, headBefore, runGit(t, dir, "rev-parse", "HEAD"))
		leftovers, err := filepath.Glob(filepath.Join(dir, ".git", "loopai-snapshot-index-*"))
		require.NoError(t, err)
		assert.Empty(t, leftovers, "temporary index must be removed")
	})

	t.Run("linked worktree uses its own index", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		wtDir := filepath.Join(t.TempDir(), "linked")
		runGit(t, dir, "worktree", "add", "-b", "linked", wtDir)
		require.NoError(t, os.WriteFile(filepath.Join(wtDir, "README.md"), []byte("# Test\nlinked\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(wtDir, "untracked.go"), []byte("package x\n"), 0o600))
		wtIndex := filepath.Join(dir, ".git", "worktrees", "linked", "index")
		wtIndexBefore, err := os.ReadFile(wtIndex) //nolint:gosec // test fixture path
		require.NoError(t, err)
		mainIndexBefore, err := os.ReadFile(filepath.Join(dir, ".git", "index")) //nolint:gosec // test fixture path
		require.NoError(t, err)
		statusBefore := runGit(t, wtDir, "status", "--porcelain")

		svc := newService(t, wtDir)
		tree, err := svc.WorkingTreeSnapshotContext(t.Context())
		require.NoError(t, err)
		stats, err := svc.TreeNumstatContext(t.Context(), "HEAD^{tree}", tree)
		require.NoError(t, err)

		byPath := statsByPath(stats)
		assert.Equal(t, FileStat{Path: "README.md", Additions: 1}, byPath["README.md"])
		assert.Equal(t, FileStat{Path: "untracked.go", Additions: 1}, byPath["untracked.go"])
		wtIndexAfter, err := os.ReadFile(wtIndex) //nolint:gosec // test fixture path
		require.NoError(t, err)
		assert.Equal(t, wtIndexBefore, wtIndexAfter, "snapshot must not rewrite the linked worktree's index")
		mainIndexAfter, err := os.ReadFile(filepath.Join(dir, ".git", "index")) //nolint:gosec // test fixture path
		require.NoError(t, err)
		assert.Equal(t, mainIndexBefore, mainIndexAfter, "snapshot must not touch the primary checkout's index")
		assert.Equal(t, statusBefore, runGit(t, wtDir, "status", "--porcelain"))
		leftovers, err := filepath.Glob(filepath.Join(dir, ".git", "worktrees", "linked", "loopai-snapshot-index-*"))
		require.NoError(t, err)
		assert.Empty(t, leftovers, "temporary index must be removed")
	})

	t.Run("rename is counted as a rename", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		var body strings.Builder
		for i := range 40 {
			fmt.Fprintf(&body, "line %d\n", i)
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, "old.txt"), []byte(body.String()), 0o600))
		runGit(t, dir, "add", "old.txt")
		runGit(t, dir, "commit", "-m", "old")
		svc := newService(t, dir)
		before, err := svc.WorkingTreeSnapshotContext(t.Context())
		require.NoError(t, err)

		require.NoError(t, os.Rename(filepath.Join(dir, "old.txt"), filepath.Join(dir, "renamed.txt")))
		after, err := svc.WorkingTreeSnapshotContext(t.Context())
		require.NoError(t, err)

		stats, err := svc.TreeNumstatContext(t.Context(), before, after)
		require.NoError(t, err)
		assert.Equal(t, []FileStat{{Path: "renamed.txt", Additions: 0, Deletions: 0}}, stats)
	})

	t.Run("binary file counts zero lines", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc := newService(t, dir)
		before, err := svc.WorkingTreeSnapshotContext(t.Context())
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "blob.bin"), []byte{0, 1, 2, 0, 3, '\n', 0}, 0o600))
		after, err := svc.WorkingTreeSnapshotContext(t.Context())
		require.NoError(t, err)

		stats, err := svc.TreeNumstatContext(t.Context(), before, after)
		require.NoError(t, err)
		assert.Equal(t, []FileStat{{Path: "blob.bin", Additions: 0, Deletions: 0}}, stats)
	})

	t.Run("paths with spaces and tabs survive", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows forbids tabs in filenames")
		}
		dir := setupExternalTestRepo(t)
		svc := newService(t, dir)
		before, err := svc.WorkingTreeSnapshotContext(t.Context())
		require.NoError(t, err)

		name := "a b\tc.txt"
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0o600))
		after, err := svc.WorkingTreeSnapshotContext(t.Context())
		require.NoError(t, err)

		stats, err := svc.TreeNumstatContext(t.Context(), before, after)
		require.NoError(t, err)
		assert.Equal(t, []FileStat{{Path: name, Additions: 1, Deletions: 0}}, stats)
	})

	t.Run("honors the configured vcs command", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		marker := filepath.Join(t.TempDir(), "calls")
		command := filepath.Join(t.TempDir(), "logging-git")
		script := "#!/bin/sh\necho \"$1\" >> '" + marker + "'\nexec git \"$@\"\n"
		require.NoError(t, os.WriteFile(command, []byte(script), 0o755)) //nolint:gosec // executable test fixture
		svc, err := NewService(dir, noopServiceLogger(), command)
		require.NoError(t, err)

		tree, err := svc.WorkingTreeSnapshotContext(t.Context())
		require.NoError(t, err)
		_, err = svc.TreeNumstatContext(t.Context(), "HEAD", tree)
		require.NoError(t, err)

		calls, err := os.ReadFile(marker) //nolint:gosec // test fixture path
		require.NoError(t, err)
		assert.Contains(t, string(calls), "write-tree")
		assert.Contains(t, string(calls), "diff")
	})

	t.Run("canceled context returns an error", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := newService(t, dir).WorkingTreeSnapshotContext(ctx)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestService_TreeNumstatContext(t *testing.T) {
	newService := func(t *testing.T, dir string) *Service {
		t.Helper()
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		return svc
	}

	t.Run("compares commits", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		first := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("replaced\n"), 0o600))
		runGit(t, dir, "commit", "-am", "replace")

		stats, err := newService(t, dir).TreeNumstatContext(t.Context(), first, "HEAD")
		require.NoError(t, err)
		assert.Equal(t, []FileStat{{Path: "README.md", Additions: 1, Deletions: 1}}, stats)
	})

	t.Run("identical trees report nothing", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		stats, err := newService(t, dir).TreeNumstatContext(t.Context(), "HEAD", "HEAD")
		require.NoError(t, err)
		assert.Empty(t, stats)
	})

	t.Run("unknown tree id returns an error", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		_, err := newService(t, dir).TreeNumstatContext(t.Context(), "0123456789abcdef0123456789abcdef01234567", "HEAD")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tree numstat")
	})

	t.Run("empty or option-like tree is rejected", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc := newService(t, dir)
		_, err := svc.TreeNumstatContext(t.Context(), "", "HEAD")
		require.Error(t, err)
		_, err = svc.TreeNumstatContext(t.Context(), "HEAD", "--output=x")
		require.Error(t, err)
		assert.NoFileExists(t, filepath.Join(dir, "x"))
	})

	t.Run("canceled context returns an error", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := newService(t, dir).TreeNumstatContext(ctx, "HEAD", "HEAD")
		require.ErrorIs(t, err, context.Canceled)
	})
}
