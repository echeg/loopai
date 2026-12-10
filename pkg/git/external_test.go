package git

import (
	"context"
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

func TestExternalBackendCloseoutCommandsHonorCancellation(t *testing.T) {
	dir := t.TempDir()
	command := filepath.Join(t.TempDir(), "slow-git")
	require.NoError(t, os.WriteFile(command, []byte("#!/bin/sh\nif [ \"$1\" = rev-parse ] && [ \"$2\" = HEAD ]; then printf '%s\\n' deadbeef; exit 0; fi\nif [ \"$1\" = symbolic-ref ] && [ \"$2\" = HEAD ]; then printf '%s\\n' refs/heads/master; exit 0; fi\nif [ \"$1\" = -c ]; then shift 2; fi\ncase \"$1\" in check-ref-format) exit 0 ;; merge|push) sleep 30 ;; esac\nexit 1\n"), 0o755)) //nolint:gosec // executable test fixture
	backend := &externalBackend{path: dir, command: command}

	for _, tc := range []struct {
		name string
		call func(context.Context) error
	}{
		{name: "merge", call: func(ctx context.Context) error { return backend.mergeBranch(ctx, "feature", "feature") }},
		{name: "push", call: func(ctx context.Context) error { return backend.push(ctx, "feature") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			started := time.Now()
			err := tc.call(ctx)
			require.Error(t, err)
			assert.Less(t, time.Since(started), 8*time.Second,
				"cancellation must stop well before the command's 30-second fixture delay")
		})
	}
}

func TestDirectCancellationPreservesCallerSession(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "git", "--version")
	configureDirectCommandCancellation(cmd)

	assert.Nil(t, cmd.SysProcAttr)
	assert.Equal(t, commandWaitDelay, cmd.WaitDelay)
}

func TestExternalBackendFileExistsAtAcceptsOnlyRegularFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on Windows")
	}
	dir := setupExternalTestRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "regular.md"), []byte("regular\n"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "plans"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "plans", "nested.md"), []byte("nested\n"), 0o600))
	require.NoError(t, os.Symlink("regular.md", filepath.Join(dir, "linked.md")))
	runGit(t, dir, "add", "regular.md", "plans/nested.md", "linked.md")
	runGit(t, dir, "commit", "-m", "add tree entry modes")

	backend, err := newExternalBackend(dir, "git")
	require.NoError(t, err)
	for _, tc := range []struct {
		path string
		want bool
	}{
		{path: "regular.md", want: true},
		{path: "linked.md", want: false},
		{path: "plans", want: false},
		{path: "missing.md", want: false},
	} {
		got, existsErr := backend.fileExistsAt("HEAD", tc.path)
		require.NoError(t, existsErr)
		assert.Equal(t, tc.want, got, tc.path)
	}
}

func TestExternalBackendMergeWouldConflict(t *testing.T) {
	for _, tc := range []struct {
		name       string
		branchData string
		baseData   string
		conflict   bool
	}{
		{name: "clean merge", branchData: "plan work\n", baseData: "source work\n", conflict: false},
		{name: "conflicting merge", branchData: "plan version\n", baseData: "source version\n", conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupExternalTestRepo(t)
			runGit(t, dir, "checkout", "-b", "plan")
			branchFile := "README.md"
			if !tc.conflict {
				branchFile = "plan.txt"
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, branchFile), []byte(tc.branchData), 0o600))
			runGit(t, dir, "add", branchFile)
			runGit(t, dir, "commit", "-m", "plan work")

			runGit(t, dir, "checkout", "master")
			baseFile := "README.md"
			if !tc.conflict {
				baseFile = "source.txt"
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, baseFile), []byte(tc.baseData), 0o600))
			runGit(t, dir, "add", baseFile)
			runGit(t, dir, "commit", "-m", "source work")

			backend, err := newExternalBackend(dir, "git")
			require.NoError(t, err)
			before := runGit(t, dir, "status", "--porcelain=v1")
			conflict, err := backend.mergeWouldConflict(t.Context(), "master", "plan")
			require.NoError(t, err)
			assert.Equal(t, tc.conflict, conflict)
			assert.Equal(t, before, runGit(t, dir, "status", "--porcelain=v1"))
		})
	}
}

func TestExternalBackendMergeWouldConflictUnsupported(t *testing.T) {
	for _, diagnostic := range []string{
		"error: unknown option 'write-tree'",
		"fatal: unknown rev --write-tree",
		"fatal: --write-tree is not a valid object name",
	} {
		t.Run(diagnostic, func(t *testing.T) {
			dir := t.TempDir()
			command := filepath.Join(t.TempDir(), "old-git")
			script := "#!/bin/sh\nif [ \"$LC_ALL\" = C ]; then echo \"" + diagnostic + "\" >&2; else echo \"erreur: option inconnue write-tree\" >&2; fi\nexit 129\n"
			require.NoError(t, os.WriteFile(command, []byte(script), 0o755)) //nolint:gosec // executable test fixture
			backend := &externalBackend{path: dir, command: command}

			conflict, err := backend.mergeWouldConflict(t.Context(), "master", "plan")

			assert.False(t, conflict)
			assert.ErrorIs(t, err, errMergeTreeUnsupported)
		})
	}
}

func TestExternalBackendMergeWouldConflictHonorsCancellation(t *testing.T) {
	dir := t.TempDir()
	command := filepath.Join(t.TempDir(), "slow-git")
	require.NoError(t, os.WriteFile(command, []byte("#!/bin/sh\nsleep 30\n"), 0o755)) //nolint:gosec // executable test fixture
	backend := &externalBackend{path: dir, command: command}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	started := time.Now()
	conflict, err := backend.mergeWouldConflict(ctx, "master", "plan")

	assert.False(t, conflict)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(started), 8*time.Second,
		"cancellation must stop well before the command's 30-second fixture delay")
}

func TestExternalBackendMergeWorkingTreeWouldConflictPreservesIndexMetadata(t *testing.T) {
	dir := setupExternalTestRepo(t)
	runGit(t, dir, "checkout", "-b", "plan")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("plan version\n"), 0o600))
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "plan change")
	runGit(t, dir, "checkout", "master")
	runGit(t, dir, "update-index", "--assume-unchanged", "README.md")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("dirty source version\n"), 0o600))

	backend, err := newExternalBackend(dir, "git")
	require.NoError(t, err)
	indexBefore, err := backend.snapshotIndex()
	require.NoError(t, err)

	conflict, err := backend.mergeWorkingTreeWouldConflict(t.Context(), "refs/heads/plan")

	require.NoError(t, err)
	assert.False(t, conflict, "prediction must model git add -A from the real index, including assume-unchanged entries")
	indexAfter, err := backend.snapshotIndex()
	require.NoError(t, err)
	assert.Equal(t, indexBefore.data, indexAfter.data, "prediction must not alter the real index")
}

// setupExternalTestRepo creates a temp git repo using the git CLI for external backend tests.
func setupExternalTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	// init repo and rename default branch to "master" explicitly;
	// avoids dependence on git config init.defaultBranch without requiring git >= 2.28 (-b flag)
	runGit(t, dir, "init")
	runGit(t, dir, "checkout", "-B", "master")
	runGit(t, dir, "config", "user.email", "test@test.com")
	runGit(t, dir, "config", "user.name", "test")
	runGit(t, dir, "config", "commit.gpgsign", "false")

	// create a file and commit
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test\n"), 0o600))
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "initial commit")

	return dir
}

// runGit runs a git command in the given directory and fails the test on error.
func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return string(out)
}

func TestNewExternalBackend(t *testing.T) {
	t.Run("opens valid repo", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)
		assert.NotNil(t, eb)
	})

	t.Run("fails on non-repo", func(t *testing.T) {
		dir := t.TempDir()
		_, err := newExternalBackend(dir, "git")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "open git repository")
	})

	t.Run("opens git worktree", func(t *testing.T) {
		mainDir := setupExternalTestRepo(t)
		wtDir := filepath.Join(t.TempDir(), "worktree")
		runGit(t, mainDir, "worktree", "add", wtDir, "-b", "wt-branch")
		eb, err := newExternalBackend(wtDir, "git")
		require.NoError(t, err)
		branch, err := eb.currentBranch()
		require.NoError(t, err)
		assert.Equal(t, "wt-branch", branch)
	})

	t.Run("stores custom command", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)
		assert.Equal(t, "git", eb.command)
	})
}

func TestExternalBackend_Root(t *testing.T) {
	dir := setupExternalTestRepo(t)
	eb, err := newExternalBackend(dir, "git")
	require.NoError(t, err)
	assert.NotEmpty(t, eb.root())
}

func TestExternalBackend_headHash(t *testing.T) {
	t.Run("returns valid 40-char hex string", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		hash, err := eb.headHash()
		require.NoError(t, err)
		assert.Len(t, hash, 40)
		assert.Regexp(t, `^[0-9a-f]{40}$`, hash)
	})

	t.Run("changes after new commit", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		hash1, err := eb.headHash()
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new"), 0o600))
		runGit(t, dir, "add", "new.txt")
		runGit(t, dir, "commit", "-m", "second commit")

		hash2, err := eb.headHash()
		require.NoError(t, err)
		assert.NotEqual(t, hash1, hash2)
	})

	t.Run("fails on empty repo", func(t *testing.T) {
		dir := t.TempDir()
		runGit(t, dir, "init")

		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		_, err = eb.headHash()
		require.Error(t, err)
	})
}

func TestExternalBackend_RevisionExists(t *testing.T) {
	t.Run("distinguishes commits from missing revisions", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)
		head, err := eb.headHash()
		require.NoError(t, err)

		exists, err := eb.revisionExists(t.Context(), head)
		require.NoError(t, err)
		assert.True(t, exists)

		exists, err = eb.revisionExists(t.Context(), strings.Repeat("1", 40))
		require.NoError(t, err)
		assert.False(t, exists)
	})

	t.Run("propagates cancellation", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		exists, err := eb.revisionExists(ctx, "HEAD")
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, exists)
	})

	t.Run("propagates repository errors", func(t *testing.T) {
		eb := &externalBackend{path: t.TempDir(), command: "git"}

		exists, err := eb.revisionExists(t.Context(), "HEAD")
		require.Error(t, err)
		assert.False(t, exists)
		assert.Contains(t, err.Error(), "not a git repository")
	})
}

func TestExternalBackend_HasCommits(t *testing.T) {
	t.Run("returns true for repo with commits", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		has, err := eb.hasCommits()
		require.NoError(t, err)
		assert.True(t, has)
	})

	t.Run("returns false for empty repo", func(t *testing.T) {
		dir := t.TempDir()
		runGit(t, dir, "init")

		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		has, err := eb.hasCommits()
		require.NoError(t, err)
		assert.False(t, has)
	})

	t.Run("returns error for non-repo exit-128", func(t *testing.T) {
		// construct externalBackend pointing to a non-repo directory;
		// git rev-parse HEAD exits 128 with "not a git repository" which must propagate as error.
		dir := t.TempDir()
		eb := &externalBackend{path: dir, command: "git"}

		has, err := eb.hasCommits()
		require.Error(t, err, "non-repo exit-128 should return error, not silently report no commits")
		assert.False(t, has)
		assert.Contains(t, err.Error(), "check HEAD")
	})
}

func TestExternalBackend_CurrentBranch(t *testing.T) {
	t.Run("returns default branch for new repo", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		branch, err := eb.currentBranch()
		require.NoError(t, err)
		assert.NotEmpty(t, branch)
	})

	t.Run("returns feature branch name", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, eb.createBranch("feature-test"))
		branch, err := eb.currentBranch()
		require.NoError(t, err)
		assert.Equal(t, "feature-test", branch)
	})

	t.Run("returns canonical branch name when a tag has the same name", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, eb.createBranch("release"))
		runGit(t, dir, "tag", "release")
		branch, err := eb.currentBranch()
		require.NoError(t, err)
		assert.Equal(t, "release", branch)
	})

	t.Run("returns empty string for detached HEAD", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		hash, err := eb.headHash()
		require.NoError(t, err)
		runGit(t, dir, "checkout", hash)

		branch, err := eb.currentBranch()
		require.NoError(t, err)
		assert.Empty(t, branch)
	})

	t.Run("returns error for non-repo exit-128", func(t *testing.T) {
		// construct externalBackend pointing to a non-repo directory;
		// git symbolic-ref exits 128 with "not a git repository" which must propagate as error.
		dir := t.TempDir()
		eb := &externalBackend{path: dir, command: "git"}

		branch, err := eb.currentBranch()
		require.Error(t, err, "non-repo exit-128 should return error, not silently report detached HEAD")
		assert.Empty(t, branch)
		assert.Contains(t, err.Error(), "get current branch")
	})
}

func TestExternalBackend_GetDefaultBranch(t *testing.T) {
	t.Run("returns existing default branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		branch := eb.getDefaultBranch()
		// default from git init is usually master or main
		assert.Contains(t, []string{"main", "master"}, branch)
	})

	t.Run("returns main when main branch exists", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, eb.createBranch("main"))
		branch := eb.getDefaultBranch()
		assert.Equal(t, "main", branch)
	})

	t.Run("falls back to master", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		// create a non-standard branch and delete the default one
		runGit(t, dir, "checkout", "-b", "unusual-name")
		runGit(t, dir, "branch", "-D", "master")

		branch := eb.getDefaultBranch()
		assert.Equal(t, "master", branch) // fallback
	})
}

func TestExternalBackend_BranchExists(t *testing.T) {
	t.Run("returns true for existing branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		// get default branch name (could be master or main depending on git config)
		branch, err := eb.currentBranch()
		require.NoError(t, err)
		assert.True(t, eb.branchExists(branch))
	})

	t.Run("returns false for non-existent branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		assert.False(t, eb.branchExists("nonexistent"))
	})

	t.Run("returns true for created branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, eb.createBranch("new-branch"))
		assert.True(t, eb.branchExists("new-branch"))
	})
}

func TestExternalBackend_CreateBranch(t *testing.T) {
	t.Run("creates and switches to branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		err = eb.createBranch("new-feature")
		require.NoError(t, err)

		branch, err := eb.currentBranch()
		require.NoError(t, err)
		assert.Equal(t, "new-feature", branch)
	})

	t.Run("fails when branch already exists", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, eb.createBranch("existing"))
		require.NoError(t, eb.checkoutBranch("master"))

		err = eb.createBranch("existing")
		require.Error(t, err)
	})
}

func TestExternalBackend_CheckoutBranch(t *testing.T) {
	t.Run("switches to existing branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, eb.createBranch("feature"))
		require.NoError(t, eb.checkoutBranch("master"))

		branch, err := eb.currentBranch()
		require.NoError(t, err)
		assert.Equal(t, "master", branch)
	})

	t.Run("fails on non-existent branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		err = eb.checkoutBranch("nonexistent")
		assert.Error(t, err)
	})

	t.Run("switches to branch whose name starts with a dash", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)
		runGit(t, dir, "update-ref", "refs/heads/-feature", "HEAD")

		require.NoError(t, eb.checkoutBranch("-feature"))
		branch, branchErr := eb.currentBranch()
		require.NoError(t, branchErr)
		assert.Equal(t, "-feature", branch)
	})
}

func TestExternalBackend_IsDirty(t *testing.T) {
	t.Run("clean worktree returns false", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		dirty, err := eb.isDirty()
		require.NoError(t, err)
		assert.False(t, dirty)
	})

	t.Run("staged file returns true", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "staged.txt"), []byte("staged"), 0o600))
		runGit(t, dir, "add", "staged.txt")

		dirty, err := eb.isDirty()
		require.NoError(t, err)
		assert.True(t, dirty)
	})

	t.Run("modified tracked file returns true", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Modified\n"), 0o600))

		dirty, err := eb.isDirty()
		require.NoError(t, err)
		assert.True(t, dirty)
	})

	t.Run("deleted tracked file returns true", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, os.Remove(filepath.Join(dir, "README.md")))

		dirty, err := eb.isDirty()
		require.NoError(t, err)
		assert.True(t, dirty)
	})

	t.Run("untracked file only returns false", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("untracked"), 0o600))

		dirty, err := eb.isDirty()
		require.NoError(t, err)
		assert.False(t, dirty)
	})

	t.Run("gitignored file should not make repo dirty", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored.txt\n"), 0o600))
		runGit(t, dir, "add", ".gitignore")
		runGit(t, dir, "commit", "-m", "add gitignore")

		require.NoError(t, os.WriteFile(filepath.Join(dir, "ignored.txt"), []byte("should be ignored"), 0o600))

		dirty, err := eb.isDirty()
		require.NoError(t, err)
		assert.False(t, dirty)
	})
}

func TestExternalBackend_FileHasChanges(t *testing.T) {
	t.Run("returns false for committed file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		has, err := eb.fileHasChanges("README.md")
		require.NoError(t, err)
		assert.False(t, has)
	})

	t.Run("returns true for untracked file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		has, err := eb.fileHasChanges(filepath.Join("docs", "plans", "feature.md"))
		require.NoError(t, err)
		assert.True(t, has)
	})

	t.Run("returns true for modified file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Modified"), 0o600))

		has, err := eb.fileHasChanges("README.md")
		require.NoError(t, err)
		assert.True(t, has)
	})

	t.Run("returns true for staged file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(plansDir, "feature.md"), []byte("# Plan"), 0o600))
		runGit(t, dir, "add", filepath.Join("docs", "plans", "feature.md"))

		has, err := eb.fileHasChanges(filepath.Join("docs", "plans", "feature.md"))
		require.NoError(t, err)
		assert.True(t, has)
	})

	t.Run("returns false for nonexistent file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		has, err := eb.fileHasChanges("nonexistent.md")
		require.NoError(t, err)
		assert.False(t, has)
	})
}

func TestExternalBackend_FileTracked(t *testing.T) {
	dir := setupExternalTestRepo(t)
	eb, err := newExternalBackend(dir, "git")
	require.NoError(t, err)

	tracked, err := eb.fileTracked("README.md")
	require.NoError(t, err)
	assert.True(t, tracked)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked.md"), []byte("# Plan\n"), 0o600))
	tracked, err = eb.fileTracked("untracked.md")
	require.NoError(t, err)
	assert.False(t, tracked)

	tracked, err = eb.fileTracked(filepath.Join(t.TempDir(), "outside.md"))
	require.Error(t, err)
	assert.False(t, tracked)
}

func TestExternalBackend_PathIgnored(t *testing.T) {
	dir := setupExternalTestRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("journal/\n*.log\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tracked.log"), []byte("log\n"), 0o600))
	runGit(t, dir, "add", "-f", ".gitignore", "tracked.log")
	runGit(t, dir, "commit", "-m", "ignore rules")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked.md"), []byte("# Plan\n"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "journal"), 0o700))
	eb, err := newExternalBackend(dir, "git")
	require.NoError(t, err)

	tests := []struct {
		name string
		path string
		want bool
	}{
		{name: "ignored directory", path: "journal", want: true},
		{name: "missing directory matching a directory-only rule", path: "elsewhere/journal", want: false},
		{name: "absolute path below a missing ignored directory", path: filepath.Join(dir, "journal", "run", "x", "events.jsonl"), want: true},
		{name: "missing file under an ignored directory", path: "journal/run/events.jsonl", want: true},
		{name: "absolute path under an ignored directory", path: filepath.Join(dir, "journal", "events.jsonl"), want: true},
		{name: "ignored file pattern", path: "debug.log", want: true},
		{name: "tracked path matching an ignore rule", path: "tracked.log", want: false},
		{name: "tracked path", path: "README.md", want: false},
		{name: "untracked non-ignored path", path: "untracked.md", want: false},
		{name: "missing non-ignored path", path: "other/events.jsonl", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ignored, err := eb.pathIgnored(tc.path)
			require.NoError(t, err)
			assert.Equal(t, tc.want, ignored)
		})
	}

	t.Run("path outside the repository", func(t *testing.T) {
		ignored, err := eb.pathIgnored(filepath.Join(t.TempDir(), "events.jsonl"))
		require.Error(t, err)
		assert.False(t, ignored)
	})

	t.Run("command failure", func(t *testing.T) {
		broken := &externalBackend{path: filepath.Join(t.TempDir(), "gone"), command: "git"}
		ignored, err := broken.pathIgnored("events.jsonl")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "git check-ignore")
		assert.False(t, ignored)
	})
}

func TestResolveExistingPrefix(t *testing.T) {
	base := t.TempDir()
	resolvedBase, err := filepath.EvalSymlinks(base)
	require.NoError(t, err)
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(base, link))

	assert.Equal(t, resolvedBase, resolveExistingPrefix(base))
	assert.Equal(t, filepath.Join(resolvedBase, "a", "b"), resolveExistingPrefix(filepath.Join(base, "a", "b")))
	assert.Equal(t, filepath.Join(resolvedBase, "a"), resolveExistingPrefix(filepath.Join(link, "a")))
}

func TestExternalBackend_HasChangesOtherThan(t *testing.T) {
	t.Run("returns empty when no changes", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		dirty, err := eb.hasChangesOtherThan("nonexistent.md")
		require.NoError(t, err)
		assert.Empty(t, dirty)
	})

	t.Run("returns empty when only target file is untracked", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join("docs", "plans", "feature.md")
		require.NoError(t, os.WriteFile(filepath.Join(dir, planFile), []byte("# Plan"), 0o600))

		dirty, err := eb.hasChangesOtherThan(planFile)
		require.NoError(t, err)
		assert.Empty(t, dirty)
	})

	t.Run("returns dirty file when other file is untracked", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join("docs", "plans", "feature.md")
		require.NoError(t, os.WriteFile(filepath.Join(dir, planFile), []byte("# Plan"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "other.txt"), []byte("other"), 0o600))

		dirty, err := eb.hasChangesOtherThan(planFile)
		require.NoError(t, err)
		assert.Equal(t, []string{"other.txt"}, dirty)
	})

	t.Run("returns dirty file when tracked file is modified", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join("docs", "plans", "feature.md")
		require.NoError(t, os.WriteFile(filepath.Join(dir, planFile), []byte("# Plan"), 0o600))

		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Modified"), 0o600))

		dirty, err := eb.hasChangesOtherThan(planFile)
		require.NoError(t, err)
		assert.Equal(t, []string{"README.md"}, dirty)
	})

	t.Run("preserves exact case on case-sensitive filesystems", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		upper := filepath.Join(plansDir, "My-Plan.md")
		lower := filepath.Join(plansDir, "my-plan.md")
		require.NoError(t, os.WriteFile(upper, []byte("# Upper\n"), 0o600))
		require.NoError(t, os.WriteFile(lower, []byte("# Lower\n"), 0o600))
		upperInfo, err := os.Stat(upper)
		require.NoError(t, err)
		lowerInfo, err := os.Stat(lower)
		require.NoError(t, err)
		if os.SameFile(upperInfo, lowerInfo) {
			t.Skip("filesystem is case-insensitive")
		}

		dirty, err := eb.hasChangesOtherThan(filepath.Join("docs", "plans", "My-Plan.md"))
		require.NoError(t, err)
		assert.Equal(t, []string{"docs/plans/my-plan.md"}, dirty)
	})

	t.Run("handles excluded plan names that porcelain normally quotes", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows forbids quotes in filenames")
		}
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		specialName := "quoted\"line" + "\n" + "plan.md"
		planFile := filepath.Join("docs", "plans", specialName)
		require.NoError(t, os.WriteFile(filepath.Join(dir, planFile), []byte("# Plan\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "other.txt"), []byte("other\n"), 0o600))

		dirty, err := eb.hasChangesOtherThan(planFile)
		require.NoError(t, err)
		assert.Equal(t, []string{"other.txt"}, dirty)
	})

	t.Run("reports unrelated source of rename into excluded plan", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "outside.md"), []byte("outside\n"), 0o600))
		runGit(t, dir, "add", "outside.md")
		runGit(t, dir, "commit", "-m", "add rename source")
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		runGit(t, dir, "mv", "outside.md", "docs/plans/one.md")

		dirty, err := eb.hasChangesOtherThan("docs/plans/one.md")
		require.NoError(t, err)
		assert.Equal(t, []string{"outside.md"}, dirty)
	})
}

func TestExternalBackend_Add(t *testing.T) {
	t.Run("stages new file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "newfile.txt"), []byte("test content"), 0o600))
		err = eb.add("newfile.txt")
		require.NoError(t, err)

		// verify file is staged
		out := runGit(t, dir, "status", "--porcelain")
		assert.Contains(t, out, "newfile.txt")
		assert.Contains(t, out, "A ")
	})

	t.Run("stages with absolute path", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		absPath := filepath.Join(dir, "newfile.txt")
		require.NoError(t, os.WriteFile(absPath, []byte("test"), 0o600))
		err = eb.add(absPath)
		require.NoError(t, err)
	})

	t.Run("fails on non-existent file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)
		err = eb.add("nonexistent.txt")
		assert.Error(t, err)
	})
}

func TestExternalBackend_MoveFile(t *testing.T) {
	t.Run("moves file and stages changes", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, os.MkdirAll(filepath.Join(dir, "subdir"), 0o750))
		err = eb.moveFile("README.md", filepath.Join("subdir", "README.md"))
		require.NoError(t, err)

		// verify old file removed
		_, err = os.Stat(filepath.Join(dir, "README.md"))
		assert.True(t, os.IsNotExist(err))

		// verify new file exists
		_, err = os.Stat(filepath.Join(dir, "subdir", "README.md"))
		require.NoError(t, err)
	})

	t.Run("fails on non-existent source", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		err = eb.moveFile("nonexistent.txt", "dest.txt")
		assert.Error(t, err)
	})
}

func TestExternalBackend_Commit(t *testing.T) {
	t.Run("creates commit", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "commit-test.txt"), []byte("test"), 0o600))
		require.NoError(t, eb.add("commit-test.txt"))
		err = eb.commit("test commit message")
		require.NoError(t, err)

		// verify commit message
		out := runGit(t, dir, "log", "-1", "--format=%s")
		assert.Contains(t, out, "test commit message")
	})

	t.Run("fails with no staged changes", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		err = eb.commit("empty commit")
		assert.Error(t, err)
	})
}

func TestExternalBackend_CommitFiles(t *testing.T) {
	t.Run("commits only specified file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		// stage two files
		require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b"), 0o600))
		require.NoError(t, eb.add("a.txt"))
		require.NoError(t, eb.add("b.txt"))

		// commit only a.txt
		err = eb.commitFiles("commit a only", "a.txt")
		require.NoError(t, err)

		// a.txt should be clean, b.txt should still be staged
		aChanged, err := eb.fileHasChanges("a.txt")
		require.NoError(t, err)
		assert.False(t, aChanged, "a.txt should be committed")

		bChanged, err := eb.fileHasChanges("b.txt")
		require.NoError(t, err)
		assert.True(t, bChanged, "b.txt should still be staged")
	})

	t.Run("fails with no paths even with staged files", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		// stage a file so the index is not empty
		require.NoError(t, os.WriteFile(filepath.Join(dir, "staged.txt"), []byte("data"), 0o600))
		_, err = eb.run("add", "staged.txt")
		require.NoError(t, err)

		err = eb.commitFiles("should fail")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no paths provided")
	})
}

func TestExternalBackend_CreateInitialCommit(t *testing.T) {
	t.Run("creates commit with files", func(t *testing.T) {
		dir := t.TempDir()
		runGit(t, dir, "init")
		runGit(t, dir, "config", "user.email", "test@test.com")
		runGit(t, dir, "config", "user.name", "test")
		runGit(t, dir, "config", "commit.gpgsign", "false")

		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o600))

		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		err = eb.createInitialCommit("initial commit")
		require.NoError(t, err)

		has, err := eb.hasCommits()
		require.NoError(t, err)
		assert.True(t, has)
	})

	t.Run("fails with no files", func(t *testing.T) {
		dir := t.TempDir()
		runGit(t, dir, "init")
		runGit(t, dir, "config", "user.email", "test@test.com")
		runGit(t, dir, "config", "user.name", "test")
		runGit(t, dir, "config", "commit.gpgsign", "false")

		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		err = eb.createInitialCommit("initial commit")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no files to commit")
	})

	t.Run("respects gitignore", func(t *testing.T) {
		dir := t.TempDir()
		runGit(t, dir, "init")
		runGit(t, dir, "config", "user.email", "test@test.com")
		runGit(t, dir, "config", "user.name", "test")
		runGit(t, dir, "config", "commit.gpgsign", "false")

		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*.log\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "debug.log"), []byte("log content"), 0o600))

		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		err = eb.createInitialCommit("initial commit")
		require.NoError(t, err)

		// verify debug.log was not committed
		out := runGit(t, dir, "ls-tree", "-r", "--name-only", "HEAD")
		assert.Contains(t, out, "README.md")
		assert.Contains(t, out, ".gitignore")
		assert.NotContains(t, out, "debug.log")
	})
}

func TestExternalBackend_AutoCommitAll(t *testing.T) {
	t.Run("returns false with no changes", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		before := runGit(t, dir, "rev-parse", "HEAD")
		committed, err := eb.autoCommitAll("unused")
		require.NoError(t, err)
		assert.False(t, committed)
		assert.Equal(t, before, runGit(t, dir, "rev-parse", "HEAD"))
	})

	t.Run("no-op preserves staged runtime changes", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		runtimeDir := filepath.Join(dir, ".loopai", "progress")
		require.NoError(t, os.MkdirAll(runtimeDir, 0o750))
		runtimeFile := filepath.Join(runtimeDir, "run.log")
		require.NoError(t, os.WriteFile(runtimeFile, []byte("initial\n"), 0o600))
		runGit(t, dir, "add", "-f", ".loopai/progress/run.log")
		runGit(t, dir, "commit", "-m", "track runtime history")
		require.NoError(t, os.WriteFile(runtimeFile, []byte("staged update\n"), 0o600))
		runGit(t, dir, "add", ".loopai/progress/run.log")

		statusBefore := runGit(t, dir, "status", "--porcelain")
		stagedBefore := runGit(t, dir, "diff", "--cached", "--binary")
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		committed, err := eb.autoCommitAll("unused")
		require.NoError(t, err)
		assert.False(t, committed)
		assert.Equal(t, statusBefore, runGit(t, dir, "status", "--porcelain"))
		assert.Equal(t, stagedBefore, runGit(t, dir, "diff", "--cached", "--binary"))
	})

	t.Run("rejects dirty submodule without creating a partial commit", func(t *testing.T) {
		submodule := setupExternalTestRepo(t)
		require.NoError(t, os.WriteFile(filepath.Join(submodule, "nested.txt"), []byte("initial\n"), 0o600))
		runGit(t, submodule, "add", "nested.txt")
		runGit(t, submodule, "commit", "-m", "add nested file")

		dir := setupExternalTestRepo(t)
		runGit(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", submodule, "nested")
		runGit(t, dir, "commit", "-m", "add submodule")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "nested", "nested.txt"), []byte("dirty\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ordinary.txt"), []byte("must not commit\n"), 0o600))

		headBefore := runGit(t, dir, "rev-parse", "HEAD")
		indexBefore := runGit(t, dir, "diff", "--cached", "--binary")
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		committed, err := eb.autoCommitAll("must stay atomic")
		require.ErrorContains(t, err, "dirty submodules")
		assert.False(t, committed)
		assert.Equal(t, headBefore, runGit(t, dir, "rev-parse", "HEAD"))
		assert.Equal(t, indexBefore, runGit(t, dir, "diff", "--cached", "--binary"))
		assert.Contains(t, runGit(t, dir, "status", "--porcelain"), "ordinary.txt")
	})

	for _, tc := range []struct {
		name      string
		fail      string
		wantError string
	}{
		{name: "returns add errors", fail: "add", wantError: "stage files"},
		{name: "returns status errors", fail: "status", wantError: "check status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupExternalTestRepo(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("dirty\n"), 0o600))
			command := filepath.Join(t.TempDir(), "failing-git")
			script := "#!/bin/sh\nif [ \"$1\" = \"" + tc.fail + "\" ]; then echo forced failure >&2; exit 1; fi\nexec git \"$@\"\n"
			require.NoError(t, os.WriteFile(command, []byte(script), 0o755)) //nolint:gosec // executable test fixture
			eb, err := newExternalBackend(dir, command)
			require.NoError(t, err)

			committed, err := eb.autoCommitAll("blocked")
			require.ErrorContains(t, err, tc.wantError)
			assert.False(t, committed)
		})
	}

	t.Run("restores index when commit fails", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		readme := filepath.Join(dir, "README.md")
		require.NoError(t, os.WriteFile(readme, []byte("# Staged\n"), 0o600))
		runGit(t, dir, "add", "README.md")
		require.NoError(t, os.WriteFile(readme, []byte("# Staged\n\nunstaged\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("untracked\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "hooks", "pre-commit"), []byte("#!/bin/sh\nexit 1\n"), 0o755)) //nolint:gosec // executable test fixture

		statusBefore := runGit(t, dir, "status", "--porcelain")
		stagedBefore := runGit(t, dir, "diff", "--cached", "--binary")
		unstagedBefore := runGit(t, dir, "diff", "--binary")
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		committed, err := eb.autoCommitAll("blocked")
		require.ErrorContains(t, err, "commit")
		assert.False(t, committed)
		assert.Equal(t, statusBefore, runGit(t, dir, "status", "--porcelain"))
		assert.Equal(t, stagedBefore, runGit(t, dir, "diff", "--cached", "--binary"))
		assert.Equal(t, unstagedBefore, runGit(t, dir, "diff", "--binary"))
	})

	t.Run("refuses to finish an in-progress merge", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
		runGit(t, dir, "add", "feature.txt")
		runGit(t, dir, "commit", "-m", "feature change")
		runGit(t, dir, "checkout", "master")
		runGit(t, dir, "merge", "--no-ff", "--no-commit", "feature")

		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)
		headBefore := runGit(t, dir, "rev-parse", "HEAD")
		committed, err := eb.autoCommitAll("must not finish merge")

		require.ErrorContains(t, err, "merge is in progress")
		assert.False(t, committed)
		assert.Equal(t, headBefore, runGit(t, dir, "rev-parse", "HEAD"))
		assert.FileExists(t, filepath.Join(dir, ".git", "MERGE_HEAD"))
	})
}

func TestExternalBackend_diffStats(t *testing.T) {
	t.Run("returns zero stats when branches are equal", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		stats, err := eb.diffStats(t.Context(), "master", "HEAD")
		require.NoError(t, err)
		assert.Equal(t, DiffStats{}, stats)
	})

	t.Run("returns zero stats for nonexistent branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		stats, err := eb.diffStats(t.Context(), "nonexistent", "HEAD")
		require.NoError(t, err)
		assert.Equal(t, DiffStats{}, stats)
	})

	t.Run("returns stats for a branch that is not checked out", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, eb.createBranch("feature"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "new.txt"), []byte("line1\nline2\n"), 0o600))
		require.NoError(t, eb.add("new.txt"))
		require.NoError(t, eb.commit("add new file"))
		_, err = eb.run("checkout", "master")
		require.NoError(t, err)

		stats, err := eb.diffStats(t.Context(), "master", "feature")
		require.NoError(t, err)
		assert.Equal(t, DiffStats{Files: 1, Additions: 2}, stats)
	})

	t.Run("returns stats for added file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, eb.createBranch("feature"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "new.txt"), []byte("line1\nline2\nline3\n"), 0o600))
		require.NoError(t, eb.add("new.txt"))
		require.NoError(t, eb.commit("add new file"))

		stats, err := eb.diffStats(t.Context(), "master", "HEAD")
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Files)
		assert.Equal(t, 3, stats.Additions)
		assert.Equal(t, 0, stats.Deletions)
	})

	t.Run("returns stats for modified file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, eb.createBranch("feature"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Modified\nNew line\n"), 0o600))
		require.NoError(t, eb.add("README.md"))
		require.NoError(t, eb.commit("modify readme"))

		stats, err := eb.diffStats(t.Context(), "master", "HEAD")
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Files)
		assert.Equal(t, 2, stats.Additions)
		assert.Equal(t, 1, stats.Deletions)
	})

	t.Run("returns stats for multiple files", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		require.NoError(t, eb.createBranch("feature"))

		require.NoError(t, os.WriteFile(filepath.Join(dir, "new.txt"), []byte("1\n2\n3\n4\n5\n"), 0o600))
		require.NoError(t, eb.add("new.txt"))

		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Changed\nLine2\nLine3\n"), 0o600))
		require.NoError(t, eb.add("README.md"))
		require.NoError(t, eb.commit("add and modify"))

		stats, err := eb.diffStats(t.Context(), "master", "HEAD")
		require.NoError(t, err)
		assert.Equal(t, 2, stats.Files)
		assert.Equal(t, 8, stats.Additions) // 5 from new.txt + 3 from README.md
		assert.Equal(t, 1, stats.Deletions) // 1 from README.md
	})
}

func TestExternalBackend_toRelative(t *testing.T) {
	dir := setupExternalTestRepo(t)
	eb, err := newExternalBackend(dir, "git")
	require.NoError(t, err)

	t.Run("returns repo-relative path unchanged", func(t *testing.T) {
		rel, err := eb.toRelative("docs/plans/test.md")
		require.NoError(t, err)
		assert.Equal(t, "docs/plans/test.md", rel)
	})

	t.Run("converts os-specific separators to forward slashes", func(t *testing.T) {
		rel, err := eb.toRelative(filepath.Join("docs", "plans", "test.md"))
		require.NoError(t, err)
		assert.Equal(t, "docs/plans/test.md", rel, "git reports forward slashes on every platform")
	})

	t.Run("rejects .. path", func(t *testing.T) {
		_, err := eb.toRelative("../outside.txt")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "escapes repository root")
	})

	t.Run("converts absolute path to relative", func(t *testing.T) {
		absPath := filepath.Join(eb.path, "docs", "plans", "test.md")
		rel, err := eb.toRelative(absPath)
		require.NoError(t, err)
		assert.Equal(t, "docs/plans/test.md", rel)
	})

	t.Run("rejects absolute path outside repo", func(t *testing.T) {
		// t.TempDir is absolute on every platform; a unix-style literal would fall into the
		// relative branch on windows and never reach the check under test
		outside := filepath.Join(t.TempDir(), "file.txt")
		_, err := eb.toRelative(outside)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "outside repository")
	})
}

func TestExternalBackend_AddWorktree(t *testing.T) {
	t.Run("creates worktree with new branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		wtDir := filepath.Join(t.TempDir(), "wt")
		err = eb.addWorktree(t.Context(), wtDir, "wt-branch", true, "")
		require.NoError(t, err)

		// verify worktree exists and is on the correct branch
		wtEB, err := newExternalBackend(wtDir, "git")
		require.NoError(t, err)
		branch, err := wtEB.currentBranch()
		require.NoError(t, err)
		assert.Equal(t, "wt-branch", branch)
	})

	t.Run("creates worktree with existing branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		// create a branch first, then go back to master
		require.NoError(t, eb.createBranch("existing-branch"))
		require.NoError(t, eb.checkoutBranch("master"))

		wtDir := filepath.Join(t.TempDir(), "wt")
		err = eb.addWorktree(t.Context(), wtDir, "existing-branch", false, "")
		require.NoError(t, err)

		// verify worktree is on the existing branch
		wtEB, err := newExternalBackend(wtDir, "git")
		require.NoError(t, err)
		branch, err := wtEB.currentBranch()
		require.NoError(t, err)
		assert.Equal(t, "existing-branch", branch)
	})

	t.Run("fails when branch already checked out", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		// master is currently checked out, trying to create worktree for it should fail
		wtDir := filepath.Join(t.TempDir(), "wt")
		err = eb.addWorktree(t.Context(), wtDir, "master", false, "")
		require.Error(t, err)
	})
}

func TestExternalBackend_RemoveWorktree(t *testing.T) {
	t.Run("removes existing worktree", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		wtDir := filepath.Join(t.TempDir(), "wt")
		require.NoError(t, eb.addWorktree(t.Context(), wtDir, "wt-branch", true, ""))

		err = eb.removeWorktree(wtDir)
		require.NoError(t, err)

		// verify worktree directory is removed
		_, err = os.Stat(wtDir)
		assert.True(t, os.IsNotExist(err))
	})

	t.Run("fails on nonexistent worktree", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		err = eb.removeWorktree("/nonexistent/path")
		require.Error(t, err)
	})
}

func TestExternalBackend_PruneWorktrees(t *testing.T) {
	t.Run("prunes stale entries", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		// create and manually delete a worktree dir to leave a stale entry
		wtDir := filepath.Join(t.TempDir(), "wt")
		require.NoError(t, eb.addWorktree(t.Context(), wtDir, "stale-branch", true, ""))
		require.NoError(t, os.RemoveAll(wtDir))

		// prune should clean up the stale entry
		err = eb.pruneWorktrees()
		require.NoError(t, err)
	})

	t.Run("succeeds with no stale entries", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		err = eb.pruneWorktrees()
		require.NoError(t, err)
	})
}

func TestParsePorcelainV1Z(t *testing.T) {
	changes, err := parsePorcelainV1Z("?? plain file.txt\x00R  new\nname.md\x00old\"name.md\x00")
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"plain file.txt"}, {"new\nname.md", "old\"name.md"}}, changes)

	_, err = parsePorcelainV1Z("R  destination.md\x00")
	require.ErrorContains(t, err, "missing its source path")
}

func TestParseIndexListing(t *testing.T) {
	listing, err := parseIndexListing("100644 aaa 0\tplain.txt\x00100755 bbb 2\tdir/tab\tname\x00")
	require.NoError(t, err)
	assert.Equal(t, []indexListing{
		{path: "plain.txt", stage: "0", entry: treeEntry{mode: "100644", object: "aaa"}},
		{path: "dir/tab\tname", stage: "2", entry: treeEntry{mode: "100755", object: "bbb"}},
	}, listing)

	for _, malformed := range []string{"100644 aaa\tmissing-stage.txt\x00", "100644 aaa 0 no-tab\x00", "100644 aaa 0\t\x00"} {
		_, err = parseIndexListing(malformed)
		require.ErrorContains(t, err, "parse index entry", "record %q", malformed)
	}
}

func TestExternalBackend_ClassifyNoCommitMergeWithoutMergeHead(t *testing.T) {
	dir := setupExternalTestRepo(t)
	head := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
	backend, err := newExternalBackend(dir, "git")
	require.NoError(t, err)

	// a successful merge of a non-ancestor that left no MERGE_HEAD must not read as up to date
	res, err := backend.classifyNoCommitMerge(t.Context(), nil, head, "0123456789abcdef0123456789abcdef01234567")

	require.ErrorContains(t, err, "recorded no MERGE_HEAD")
	assert.Equal(t, MergeResult{}, res)
}

func TestExternalBackend_ClassifyNoCommitMergeAbandonsUnwantedMerges(t *testing.T) {
	// startMerge leaves an uncommitted merge of a new side commit in place and returns the
	// pre-merge HEAD and the side commit
	startMerge := func(t *testing.T, dir string) (head, side string) {
		t.Helper()
		head = strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
		runGit(t, dir, "checkout", "-b", "side")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "side.txt"), []byte("side\n"), 0o600))
		runGit(t, dir, "add", "side.txt")
		runGit(t, dir, "commit", "-m", "side")
		side = strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
		runGit(t, dir, "checkout", "master")
		runGit(t, dir, "merge", "--no-commit", "--no-ff", "side")
		return head, side
	}
	mergeInProgress := func(dir string) bool {
		_, err := os.Stat(filepath.Join(dir, ".git", "MERGE_HEAD"))
		return err == nil
	}

	t.Run("canceled context aborts the merge", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		backend, err := newExternalBackend(dir, "git")
		require.NoError(t, err)
		head, side := startMerge(t, dir)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		res, err := backend.classifyNoCommitMerge(ctx, nil, head, side)

		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, MergeResult{}, res)
		assert.False(t, mergeInProgress(dir), "a canceled merge must not be left for the resumed run")
		assert.NoFileExists(t, filepath.Join(dir, "side.txt"))
	})

	t.Run("a different MERGE_HEAD aborts the merge", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		backend, err := newExternalBackend(dir, "git")
		require.NoError(t, err)
		head, side := startMerge(t, dir)
		const want = "0123456789abcdef0123456789abcdef01234567"

		res, err := backend.classifyNoCommitMerge(t.Context(), nil, head, want)

		require.ErrorContains(t, err, "merge recorded "+side+" instead of "+want)
		assert.Equal(t, MergeResult{}, res)
		assert.False(t, mergeInProgress(dir))
	})

	t.Run("a moved HEAD is rolled back", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		backend, err := newExternalBackend(dir, "git")
		require.NoError(t, err)
		head := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "moved.txt"), []byte("moved\n"), 0o600))
		runGit(t, dir, "add", "moved.txt")
		runGit(t, dir, "commit", "-m", "moved")

		res, err := backend.classifyNoCommitMerge(t.Context(), nil, head, head)

		require.ErrorContains(t, err, "merge moved HEAD despite --no-commit")
		assert.Equal(t, MergeResult{}, res)
		assert.Equal(t, head, strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD")))
	})
}

func TestExternalBackend_CustomCommand(t *testing.T) {
	t.Run("uses custom command in run", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)
		assert.Equal(t, "git", eb.command)

		// verify it works with the command
		out, err := eb.run("status", "--porcelain")
		require.NoError(t, err)
		assert.Empty(t, out)
	})

	t.Run("fails with invalid command", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		_, err := newExternalBackend(dir, "nonexistent-vcs-command")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "open git repository")
	})

	t.Run("propagates command to all operations", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		eb, err := newExternalBackend(dir, "git")
		require.NoError(t, err)

		// verify command is used by checking basic operations work
		_, err = eb.hasCommits()
		require.NoError(t, err)

		_, err = eb.currentBranch()
		require.NoError(t, err)

		_ = eb.getDefaultBranch()
	})
}

func TestParseNumstatZ(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    []FileStat
		wantErr string
	}{
		{name: "empty", input: "", want: nil},
		{name: "plain records", input: "3\t1\ta.go\x0010\t0\tdir/b.md\x00",
			want: []FileStat{{Path: "a.go", Additions: 3, Deletions: 1}, {Path: "dir/b.md", Additions: 10}}},
		{name: "binary", input: "-\t-\timg.png\x00", want: []FileStat{{Path: "img.png"}}},
		{name: "rename", input: "2\t1\t\x00old.go\x00new.go\x005\t0\tc.go\x00",
			want: []FileStat{{Path: "new.go", Additions: 2, Deletions: 1}, {Path: "c.go", Additions: 5}}},
		{name: "truncated rename", input: "2\t1\t\x00old.go", wantErr: "missing paths"},
		{name: "missing tab", input: "garbage\x00", wantErr: "parse numstat record"},
		{name: "bad count", input: "x\t1\ta.go\x00", wantErr: "parse numstat count"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseNumstatZ([]byte(tt.input))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
