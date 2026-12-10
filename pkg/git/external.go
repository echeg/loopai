package git

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	mergeCleanupTimeout = 5 * time.Second
	commandWaitDelay    = 250 * time.Millisecond
)

type commandCancellation uint8

const (
	commandCancellationNone commandCancellation = iota
	commandCancellationDirect
	commandCancellationGroup
)

// externalBackend implements the backend interface by shelling out to the git CLI.
type externalBackend struct {
	path    string // absolute path to repository root
	command string // vcs command to use (default: "git")
}

// newExternalBackend creates an externalBackend that shells out to the given vcs command.
// validates the path is inside a repository using rev-parse.
func newExternalBackend(path, command string) (*externalBackend, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve path: %w", err)
	}

	// validate path is a repo and get the toplevel
	cmd := exec.CommandContext(context.Background(), command, "rev-parse", "--show-toplevel")
	cmd.Dir = absPath
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("open git repository %s: %s", absPath, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("open git repository %s: %w", absPath, err)
	}

	root := strings.TrimSpace(string(out))

	// resolve symlinks for consistent path comparison (macOS /var -> /private/var)
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("eval symlinks: %w", err)
	}

	return &externalBackend{path: root, command: command}, nil
}

// run executes a git command and returns combined stdout+stderr with trailing whitespace removed.
// leading whitespace is preserved (important for porcelain format parsing).
// on failure, returns error with the combined output for diagnostics.
func (e *externalBackend) run(args ...string) (string, error) {
	return e.runCommand(context.Background(), commandCancellationNone, args...)
}

func (e *externalBackend) runContext(ctx context.Context, args ...string) (string, error) {
	return e.runCommand(ctx, commandCancellationGroup, args...)
}

func (e *externalBackend) runContextWithEnv(ctx context.Context, env []string, args ...string) (string, error) {
	return e.runCommandWithEnv(ctx, commandCancellationGroup, env, args...)
}

func (e *externalBackend) runContextWithTerminal(ctx context.Context, args ...string) (string, error) {
	return e.runCommand(ctx, commandCancellationDirect, args...)
}

func configureDirectCommandCancellation(cmd *exec.Cmd) {
	// Keep Git in the caller's session so terminal credential prompts remain available.
	// WaitDelay still bounds waits on pipes inherited by a credential helper after cancel.
	cmd.WaitDelay = commandWaitDelay
}

func (e *externalBackend) runCommand(ctx context.Context, cancellation commandCancellation, args ...string) (string, error) {
	return e.runCommandWithEnv(ctx, cancellation, nil, args...)
}

func (e *externalBackend) runCommandWithEnv(
	ctx context.Context, cancellation commandCancellation, env []string, args ...string,
) (string, error) {
	cmd := exec.CommandContext(ctx, e.command, args...)
	cmd.Dir = e.path
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	switch cancellation {
	case commandCancellationNone:
	case commandCancellationDirect:
		configureDirectCommandCancellation(cmd)
	case commandCancellationGroup:
		configureCommandCancellation(cmd)
	}
	// Capture stdout and stderr together so command failures retain Git's diagnostics.
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	err := cmd.Run()
	out := output.Bytes()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return "", fmt.Errorf("%s %s: %s", e.command, args[0], msg)
		}
		return "", fmt.Errorf("%s %s: %w", e.command, args[0], err)
	}
	return strings.TrimRight(string(out), " \t\n\r"), nil
}

// compile-time check: externalBackend must satisfy the backend interface
var _ backend = (*externalBackend)(nil)

// root returns the absolute path to the repository root.
func (e *externalBackend) root() string {
	return e.path
}

func (e *externalBackend) gitCommonDir() (string, error) {
	out, err := e.run("rev-parse", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("get Git common directory: %w", err)
	}
	if !filepath.IsAbs(out) {
		out = filepath.Join(e.path, out)
	}
	return filepath.Clean(out), nil
}

func (e *externalBackend) ensureRuntimeExcludes(patterns ...string) error {
	out, err := e.run("rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return fmt.Errorf("locate Git exclude file: %w", err)
	}
	if !filepath.IsAbs(out) {
		out = filepath.Join(e.path, out)
	}
	excludePath := filepath.Clean(out)
	data, err := os.ReadFile(excludePath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read Git exclude file: %w", err)
	}
	existing := make(map[string]struct{})
	for line := range strings.SplitSeq(string(data), "\n") {
		existing[strings.TrimSpace(line)] = struct{}{}
	}
	missing := make([]string, 0, len(patterns))
	for _, pattern := range patterns {
		if _, ok := existing[pattern]; !ok {
			missing = append(missing, pattern)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if mkdirErr := os.MkdirAll(filepath.Dir(excludePath), 0o750); mkdirErr != nil {
		return fmt.Errorf("create Git info directory: %w", mkdirErr)
	}
	f, err := os.OpenFile(excludePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open Git exclude file: %w", err)
	}
	prefix := ""
	if len(data) > 0 && data[len(data)-1] != '\n' {
		prefix = "\n"
	}
	_, writeErr := fmt.Fprintf(f, "%s%s\n", prefix, strings.Join(missing, "\n"))
	closeErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("write Git exclude file: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close Git exclude file: %w", closeErr)
	}
	return nil
}

// headHash returns the current HEAD commit hash.
func (e *externalBackend) headHash() (string, error) {
	out, err := e.run("rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("get HEAD: %w", err)
	}
	return out, nil
}

// revParse resolves any revision to its commit hash.
func (e *externalBackend) revParse(ref string) (string, error) {
	out, err := e.run("rev-parse", ref)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", ref, err)
	}
	return out, nil
}

func (e *externalBackend) revisionExists(ctx context.Context, revision string) (bool, error) {
	_, exists, err := e.verifyCommit(ctx, revision)
	return exists, err
}

// verifyCommit resolves revision to a commit and returns its hash. A revision naming no commit, which
// `rev-parse --verify --quiet` reports through exit status 1, is not an error; any other failure,
// such as a broken repository or a failing vcs_command, is.
func (e *externalBackend) verifyCommit(ctx context.Context, revision string) (hash string, exists bool, err error) {
	return e.probe(ctx, "rev-parse", "--verify", "--quiet", revision+"^{commit}")
}

// probe runs a Git lookup that reports an absent object through exit status 1, as
// `rev-parse --verify --quiet` and `show-ref --verify --quiet` do. It returns the trimmed stdout and
// true on success, false on exit status 1, and an error for any other failure, or the context error
// once ctx ends.
func (e *externalBackend) probe(ctx context.Context, args ...string) (stdout string, found bool, err error) {
	cmd := exec.CommandContext(ctx, e.command, args...)
	cmd.Dir = e.path
	configureCommandCancellation(cmd)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	runErr := cmd.Run()
	if runErr == nil {
		return strings.TrimSpace(out.String()), true, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", false, fmt.Errorf("git %s: %w", args[0], ctxErr)
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) && exitErr.ExitCode() == 1 {
		return "", false, nil
	}
	details := strings.TrimSpace(stderr.String() + out.String())
	if details != "" {
		return "", false, fmt.Errorf("git %s: %s", args[0], details)
	}
	return "", false, fmt.Errorf("git %s: %w", args[0], runErr)
}

// fileExistsAt reports whether path is a regular file in ref. Git represents symlinks as blobs
// too, so checking object existence or type is insufficient: only normal executable/non-executable
// blob modes are accepted. A missing or non-regular entry is not an error; malformed revisions and
// other repository failures are.
func (e *externalBackend) fileExistsAt(ref, path string) (bool, error) {
	rel, err := e.toRelative(path)
	if err != nil {
		return false, err
	}
	out, err := e.run("ls-tree", "-z", ref, "--", filepath.ToSlash(rel))
	if err != nil {
		// Keep the previous actionable missing-revision diagnostic instead of presenting every
		// ls-tree failure as though the path were simply absent.
		if _, resolveErr := e.revParse(ref + "^{commit}"); resolveErr != nil {
			return false, resolveErr
		}
		return false, fmt.Errorf("inspect path %q at %q: %w", rel, ref, err)
	}
	if out == "" {
		return false, nil
	}
	metadata, _, found := strings.Cut(out, "\t")
	if !found {
		return false, fmt.Errorf("inspect path %q at %q: malformed ls-tree output", rel, ref)
	}
	fields := strings.Fields(metadata)
	if len(fields) != 3 {
		return false, fmt.Errorf("inspect path %q at %q: malformed ls-tree metadata", rel, ref)
	}
	return fields[1] == "blob" && (fields[0] == "100644" || fields[0] == "100755"), nil
}

func (e *externalBackend) showFile(ref, path string) ([]byte, error) {
	rel, err := e.toRelative(path)
	if err != nil {
		return nil, err
	}
	exists, err := e.fileExistsAt(ref, rel)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrPathNotFound, filepath.ToSlash(rel))
	}

	cmd := exec.CommandContext(context.Background(), e.command, "show", ref+":"+filepath.ToSlash(rel))
	cmd.Dir = e.path
	content, err := cmd.Output()
	if err == nil {
		return content, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
		return nil, fmt.Errorf("git show: %s", strings.TrimSpace(string(exitErr.Stderr)))
	}
	return nil, fmt.Errorf("git show: %w", err)
}

// diffFingerprint returns a sha256 hash of the working tree state (tracked diffs + untracked file content).
// includes untracked file content hashes so that edits to existing untracked files are detected,
// not just new file creation.
func (e *externalBackend) diffFingerprint() (string, error) {
	out, err := e.run("diff", "HEAD")
	if err != nil {
		return "", fmt.Errorf("diff fingerprint: %w", err)
	}
	untracked, err := e.run("ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return "", fmt.Errorf("diff fingerprint (untracked): %w", err)
	}

	h := sha256.New()
	h.Write([]byte(out))
	h.Write([]byte{0})

	// for each untracked file, include both name and content hash so that edits
	// to existing untracked files change the fingerprint (not just new file creation).
	// -z flag produces null-terminated output, safe for filenames with special characters
	if untracked != "" {
		for name := range strings.SplitSeq(untracked, "\x00") {
			if name == "" {
				continue
			}
			h.Write([]byte(name))
			h.Write([]byte{0})
			// git hash-object computes blob hash from file content
			if blobHash, hashErr := e.run("hash-object", "--", name); hashErr == nil {
				h.Write([]byte(blobHash))
			}
			h.Write([]byte{0})
		}
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// hasCommits returns true if the repository has at least one commit.
func (e *externalBackend) hasCommits() (bool, error) {
	cmd := exec.CommandContext(context.Background(), e.command, "rev-parse", "HEAD")
	cmd.Dir = e.path
	cmd.Env = append(os.Environ(), "LC_ALL=C") // force English stderr for reliable parsing
	if _, err := cmd.Output(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 128 {
			// git outputs "ambiguous argument 'HEAD'" when HEAD doesn't exist (empty repo);
			// other exit-128 causes (corruption, permission errors) propagate as errors.
			// note: must use cmd.Output() (not cmd.Run()) so ExitError.Stderr is populated.
			stderr := strings.ToLower(string(exitErr.Stderr))
			if strings.Contains(stderr, "ambiguous argument") {
				return false, nil // no commits (empty repo, HEAD not found)
			}
			return false, fmt.Errorf("check HEAD: %s", strings.TrimSpace(string(exitErr.Stderr)))
		}
		return false, fmt.Errorf("check HEAD: %w", err) // unexpected exit code or exec failure
	}
	return true, nil
}

// currentBranch returns the name of the current branch, or empty string for detached HEAD.
func (e *externalBackend) currentBranch() (string, error) {
	return e.currentBranchContext(context.Background())
}

func (e *externalBackend) currentBranchContext(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, e.command, "symbolic-ref", "HEAD")
	cmd.Dir = e.path
	cmd.Env = append(os.Environ(), "LC_ALL=C") // force English stderr for reliable parsing
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 128 {
			// only treat as "detached HEAD" when stderr indicates symbolic-ref failure;
			// other exit-128 causes (corruption, permission errors) should propagate as errors
			stderr := strings.ToLower(string(exitErr.Stderr))
			if strings.Contains(stderr, "not a symbolic ref") {
				return "", nil // detached HEAD (symbolic-ref fails when not on a branch)
			}
			return "", fmt.Errorf("get current branch: %s", strings.TrimSpace(string(exitErr.Stderr)))
		}
		return "", fmt.Errorf("get current branch: %w", err) // unexpected exit code or exec failure
	}
	ref := strings.TrimSpace(string(out))
	const headsPrefix = "refs/heads/"
	if !strings.HasPrefix(ref, headsPrefix) {
		return "", fmt.Errorf("get current branch: HEAD points to unexpected symbolic ref %q", ref)
	}
	return strings.TrimPrefix(ref, headsPrefix), nil
}

func (e *externalBackend) originURL() (string, error) {
	out, err := e.run("config", "--get", "remote.origin.url")
	if err != nil {
		return "", fmt.Errorf("get origin URL: %w", err)
	}
	if strings.TrimSpace(out) == "" {
		return "", errors.New("origin URL is empty")
	}
	return strings.TrimSpace(out), nil
}

func (e *externalBackend) originPushURLs() ([]string, error) {
	out, err := e.run("remote", "get-url", "--push", "--all", "origin")
	if err != nil {
		return nil, fmt.Errorf("get effective origin push URLs: %w", err)
	}
	var urls []string
	for line := range strings.SplitSeq(out, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			urls = append(urls, trimmed)
		}
	}
	if len(urls) == 0 {
		return nil, errors.New("effective origin push URL is empty")
	}
	return urls, nil
}

// getDefaultBranch returns the default branch name.
// detects from origin/HEAD symbolic reference, falls back to checking common branch names.
func (e *externalBackend) getDefaultBranch() string {
	// try origin/HEAD first
	cmd := exec.CommandContext(context.Background(), e.command, "symbolic-ref", "refs/remotes/origin/HEAD")
	cmd.Dir = e.path
	out, err := cmd.Output()
	if err == nil {
		ref := strings.TrimSpace(string(out))
		// ref is like "refs/remotes/origin/main"
		if strings.HasPrefix(ref, "refs/remotes/origin/") {
			branchName := ref[len("refs/remotes/origin/"):]

			// check if local branch exists
			if e.refExists("refs/heads/" + branchName) {
				return branchName
			}
			// local branch doesn't exist, return remote-tracking ref
			return "origin/" + branchName
		}
	}

	// fallback: check which common branch names exist
	for _, name := range []string{"main", "master", "trunk", "develop"} {
		if e.refExists("refs/heads/" + name) {
			return name
		}
	}

	return "master"
}

// validateBranchName checks a prospective local branch name without changing repository state.
func (e *externalBackend) validateBranchName(name string) error {
	canonical, err := e.run("check-ref-format", "--branch", name)
	if err != nil {
		return fmt.Errorf("check branch name: %w", err)
	}
	// --branch expands reflog shorthand such as @{-1}. Those expressions are valid
	// inputs to Git, but they are not literal branch names and would make later
	// existence checks and worktree creation operate on different refs.
	if canonical != name {
		return fmt.Errorf("check branch name: resolves to %q instead of naming a literal branch", canonical)
	}
	return nil
}

// branchExists checks if a branch with the given name exists.
func (e *externalBackend) branchExists(name string) bool {
	return e.refExists("refs/heads/" + name)
}

// branchHash returns the commit hash a local branch points at.
func (e *externalBackend) branchHash(ctx context.Context, name string) (string, error) {
	out, err := e.runContext(ctx, "rev-parse", "--verify", "refs/heads/"+name)
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return "", fmt.Errorf("get branch %q head: %w", name, err)
	}
	return out, nil
}

// createBranch creates a new branch and switches to it.
func (e *externalBackend) createBranch(name string) error {
	_, err := e.run("checkout", "-b", name)
	if err != nil {
		return fmt.Errorf("create branch: %w", err)
	}
	return nil
}

// checkoutBranch switches to an existing branch.
func (e *externalBackend) checkoutBranch(name string) error {
	args := []string{"switch", "--no-overwrite-ignore"}
	if !e.branchExists(name) {
		args = append(args, "--detach")
	}
	_, err := e.run(append(args, "--", name)...)
	if err != nil {
		return fmt.Errorf("checkout branch: %w", err)
	}
	return nil
}

// mergeBranch merges the named branch into the current HEAD. Command-line overrides prevent the
// current branch's mergeOptions from silently changing close-out semantics. Any merge left in
// progress is aborted; ErrMergeConflict is returned only when unmerged paths exist. A nominally
// successful merge is rolled back unless it incorporates expectedHead.
func (e *externalBackend) mergeBranch(ctx context.Context, name, expectedHead string) error {
	return e.mergeRevision(ctx, "refs/heads/"+name, expectedHead)
}

// mergeBranchTip merges commit, the tip of the named branch as the caller read it, into the current
// HEAD. The commit is merged by hash, so commits added to the branch afterwards are not merged with
// it, and the message names the branch the way a merge of refs/heads/<name> would.
func (e *externalBackend) mergeBranchTip(ctx context.Context, name, commit string) error {
	return e.mergeRevisionWithMessage(ctx, commit, commit, fmt.Sprintf("Merge branch '%s'", name))
}

func (e *externalBackend) mergeRevision(ctx context.Context, revision, expectedHead string) error {
	return e.mergeRevisionWithMessage(ctx, revision, expectedHead, "")
}

// mergeRevisionWithMessage is mergeRevision with an explicit merge commit message; an empty message
// keeps Git's default.
func (e *externalBackend) mergeRevisionWithMessage(ctx context.Context, revision, expectedHead, message string) error {
	preMergeHead, err := e.headHash()
	if err != nil {
		return fmt.Errorf("read pre-merge HEAD: %w", err)
	}
	currentBranch, err := e.currentBranchContext(ctx)
	if err != nil {
		return fmt.Errorf("read current branch before merge: %w", err)
	}
	args := []string{"merge", "--commit", "--no-squash", "--no-overwrite-ignore"}
	if message != "" {
		args = append(args, "-m", message)
	}
	mergeArgs, cleanup, err := neutralizedMergeArgs(currentBranch, append(args, revision)...)
	if err != nil {
		return err
	}
	defer cleanup()
	_, err = e.runContext(ctx, mergeArgs...)
	if err == nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), mergeCleanupTimeout)
		defer cancel()
		incorporated, verifyErr := e.isAncestor(cleanupCtx, expectedHead, "HEAD")
		if verifyErr == nil && incorporated {
			return nil
		}
		if verifyErr != nil {
			return e.rollbackSuccessfulMerge(cleanupCtx, preMergeHead,
				fmt.Errorf("verify merged commit %q: %w", expectedHead, verifyErr))
		}
		return e.rollbackSuccessfulMerge(cleanupCtx, preMergeHead,
			fmt.Errorf("merge completed without incorporating expected commit %q", expectedHead))
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = ctxErr
	}

	cleanupCtx, cancel := context.WithTimeout(context.Background(), mergeCleanupTimeout)
	defer cancel()
	postMergeHead, inspectHeadErr := e.runContext(cleanupCtx, "rev-parse", "HEAD")
	if inspectHeadErr == nil && postMergeHead != preMergeHead {
		return e.rollbackSuccessfulMerge(cleanupCtx, preMergeHead, fmt.Errorf("merge: %w", err))
	}
	mergeHead := exec.CommandContext(cleanupCtx, e.command, "rev-parse", "--verify", "--quiet", "MERGE_HEAD")
	mergeHead.Dir = e.path
	if mergeHead.Run() == nil {
		return e.abortFailedMerge(cleanupCtx, err)
	}
	if inspectHeadErr != nil {
		return errors.Join(fmt.Errorf("merge: %w", err), fmt.Errorf("inspect HEAD after failed merge: %w", inspectHeadErr))
	}
	return fmt.Errorf("merge: %w", err)
}

func (e *externalBackend) isAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	cmd := exec.CommandContext(ctx, e.command, "merge-base", "--is-ancestor", ancestor, descendant)
	cmd.Dir = e.path
	configureCommandCancellation(cmd)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, fmt.Errorf("git merge-base: %w", ctxErr)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	details := strings.TrimSpace(output.String())
	if details != "" {
		return false, fmt.Errorf("git merge-base: %s", details)
	}
	return false, fmt.Errorf("git merge-base: %w", err)
}

// mergeWouldConflict predicts whether merging branch into base would conflict without
// changing the index or a worktree. Git 2.38 added the --write-tree form; callers may
// fall back to attempting the real merge when an older Git reports it as unsupported.
func (e *externalBackend) mergeWouldConflict(ctx context.Context, base, branch string) (bool, error) {
	cmd := exec.CommandContext(ctx, e.command, "merge-tree", "--write-tree", base, branch)
	cmd.Dir = e.path
	cmd.Env = append(os.Environ(), "LC_ALL=C") // force English stderr for reliable parsing
	configureCommandCancellation(cmd)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	err := cmd.Run()
	if err == nil {
		return false, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, fmt.Errorf("git merge-tree: %w", ctxErr)
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return true, nil
	}

	details := strings.TrimSpace(output.String())
	if mergeTreeWriteTreeUnsupported(details) {
		return false, errMergeTreeUnsupported
	}
	if details != "" {
		return false, fmt.Errorf("git merge-tree: %s", details)
	}
	return false, fmt.Errorf("git merge-tree: %w", err)
}

// mergeWorkingTreeWouldConflict predicts the merge using the tree AutoCommitAll would
// commit. A temporary index lets git add -A model that commit without changing the real
// index, worktree, or source ref.
func (e *externalBackend) mergeWorkingTreeWouldConflict(ctx context.Context, base string) (bool, error) {
	tree, err := e.writeWorkingTreeTree(ctx, "ralphex-merge-index-", "merge prediction")
	if err != nil {
		return false, err
	}
	run := func(args ...string) (string, error) {
		out, runErr := e.runContext(ctx, args...)
		if runErr != nil && ctx.Err() != nil {
			return "", fmt.Errorf("git %s: %w", args[0], ctx.Err())
		}
		return out, runErr
	}
	headTree, err := run("rev-parse", "HEAD^{tree}")
	if err != nil {
		return false, fmt.Errorf("identify committed source tree: %w", err)
	}
	if tree == headTree {
		return e.mergeWouldConflict(ctx, base, "HEAD")
	}
	snapshot, err := run("commit-tree", tree, "-p", "HEAD", "-m", "loopai preflight source snapshot")
	if err != nil {
		return false, fmt.Errorf("create source snapshot commit: %w", err)
	}
	return e.mergeWouldConflict(ctx, base, snapshot)
}

// writeWorkingTreeTree writes the tree git add -A would stage, with loopai runtime paths restored
// to HEAD, through a temporary index seeded from the real one. Seeding keeps the stat cache, so
// unchanged files are not rehashed, and the real index, worktree, and refs stay untouched. The
// blobs of changed and untracked files land in the object store as unreferenced objects. prefix
// names the temporary index file and purpose labels the error messages.
func (e *externalBackend) writeWorkingTreeTree(ctx context.Context, prefix, purpose string) (string, error) {
	index, err := e.snapshotIndexContext(ctx)
	if err != nil {
		return "", fmt.Errorf("snapshot Git index for %s: %w", purpose, err)
	}
	indexFile, err := os.CreateTemp(filepath.Dir(index.path), prefix+"*")
	if err != nil {
		return "", fmt.Errorf("create temporary Git index: %w", err)
	}
	indexPath := indexFile.Name()
	if index.existed {
		if _, err = indexFile.Write(index.data); err != nil {
			_ = indexFile.Close()
			_ = os.Remove(indexPath)
			return "", fmt.Errorf("copy Git index for %s: %w", purpose, err)
		}
	}
	if closeErr := indexFile.Close(); closeErr != nil {
		_ = os.Remove(indexPath)
		return "", fmt.Errorf("close temporary Git index: %w", closeErr)
	}
	if !index.existed {
		if removeErr := os.Remove(indexPath); removeErr != nil {
			return "", fmt.Errorf("prepare temporary Git index: %w", removeErr)
		}
	}
	defer os.Remove(indexPath)           //nolint:errcheck // best-effort cleanup of an isolated temporary file
	defer os.Remove(indexPath + ".lock") //nolint:errcheck // cancellation can leave the temporary index lock behind

	env := []string{"GIT_INDEX_FILE=" + indexPath}
	run := func(args ...string) (string, error) {
		out, runErr := e.runContextWithEnv(ctx, env, args...)
		if runErr != nil && ctx.Err() != nil {
			return "", fmt.Errorf("git %s: %w", args[0], ctx.Err())
		}
		return out, runErr
	}
	if !index.existed {
		if _, err = run("read-tree", "HEAD"); err != nil {
			return "", fmt.Errorf("initialize temporary Git index: %w", err)
		}
	}
	if _, err = run("add", "-A"); err != nil {
		return "", fmt.Errorf("stage source snapshot in temporary Git index: %w", err)
	}
	runtimePaths := loopaiRuntimePaths()
	resetArgs := append([]string{"reset", "--quiet", "HEAD", "--"}, runtimePaths...)
	if _, err = run(resetArgs...); err != nil {
		return "", fmt.Errorf("exclude runtime artifacts from source snapshot: %w", err)
	}
	tree, err := run("write-tree")
	if err != nil {
		return "", fmt.Errorf("write source snapshot tree: %w", err)
	}
	return tree, nil
}

// workingTreeSnapshot returns the tree of the working directory: tracked changes and untracked
// non-ignored files included, loopai runtime paths excluded.
func (e *externalBackend) workingTreeSnapshot(ctx context.Context) (string, error) {
	return e.writeWorkingTreeTree(ctx, "loopai-snapshot-index-", "working-tree snapshot")
}

// treeNumstat returns per-file line counts between two trees. It reads stdout alone, because a
// rename-detection warning on stderr would otherwise corrupt the NUL-separated records, and
// disables external diff drivers and textconv so the counts describe the stored content.
func (e *externalBackend) treeNumstat(ctx context.Context, from, to string) ([]FileStat, error) {
	if from == "" || to == "" {
		return nil, errors.New("tree numstat requires two trees")
	}
	for _, rev := range []string{from, to} {
		if strings.HasPrefix(rev, "-") {
			return nil, fmt.Errorf("invalid tree %q", rev)
		}
	}
	cmd := exec.CommandContext(ctx, e.command, "diff", "--numstat", "-z", "-M",
		"--no-ext-diff", "--no-textconv", "--no-color", from, to, "--")
	cmd.Dir = e.path
	configureCommandCancellation(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("git diff --numstat: %w", ctxErr)
		}
		if details := strings.TrimSpace(stderr.String()); details != "" {
			return nil, fmt.Errorf("git diff --numstat: %s", details)
		}
		return nil, fmt.Errorf("git diff --numstat: %w", err)
	}
	return parseNumstatZ(stdout.Bytes())
}

// parseNumstatZ parses git diff --numstat -z output. A plain record is
// "<added>\t<deleted>\t<path>\0"; a rename or copy leaves the path empty and follows the counts with
// "<old>\0<new>\0". A binary file reports "-" counts, read as 0.
func parseNumstatZ(out []byte) ([]FileStat, error) {
	fields := strings.Split(string(out), "\x00")
	var stats []FileStat
	for i := 0; i < len(fields); i++ {
		record := fields[i]
		if record == "" {
			continue
		}
		added, rest, ok := strings.Cut(record, "\t")
		if !ok {
			return nil, fmt.Errorf("parse numstat record %q", record)
		}
		deleted, path, ok := strings.Cut(rest, "\t")
		if !ok {
			return nil, fmt.Errorf("parse numstat record %q", record)
		}
		if path == "" {
			if i+2 >= len(fields) {
				return nil, fmt.Errorf("parse numstat rename record %q: missing paths", record)
			}
			path = fields[i+2]
			i += 2
		}
		stat := FileStat{Path: path}
		var err error
		if stat.Additions, err = numstatCount(added); err != nil {
			return nil, err
		}
		if stat.Deletions, err = numstatCount(deleted); err != nil {
			return nil, err
		}
		stats = append(stats, stat)
	}
	return stats, nil
}

func numstatCount(value string) (int, error) {
	if value == "-" {
		return 0, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("parse numstat count %q: %w", value, err)
	}
	return n, nil
}

// neutralizedMergeArgs prefixes a merge command with a config include that clears the current
// branch's mergeOptions. Branch mergeOptions can select a strategy such as "ours", which creates a
// merge commit and passes an ancestry check while discarding the merged tree, or --ff-only and
// --squash, which change what a merge produces. Clearing the option at command scope keeps Git's
// ordinary merge semantics. A temporary included config handles '=' in valid branch names without
// relying on the split-quoted GIT_CONFIG_PARAMETERS form, which requires Git 2.31 or newer. The
// returned cleanup removes the temporary file and is safe to call when no file was written.
func neutralizedMergeArgs(currentBranch string, args ...string) ([]string, func(), error) {
	if currentBranch == "" {
		return args, func() {}, nil
	}
	configPath, err := writeMergeOptionsOverride(currentBranch)
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		_ = os.Remove(configPath) // best-effort cleanup of an isolated temporary file
	}
	return append([]string{"-c", "include.path=" + configPath}, args...), cleanup, nil
}

// contextError prefers the context's cancellation over a killed command's exit status, so callers
// can match context.Canceled and context.DeadlineExceeded with errors.Is.
func contextError(ctx context.Context, op string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("%s: %w", op, ctxErr)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// fetchRemoteBranch fetches branch from remote into refs/remotes/<remote>/<branch> and returns the
// fetched commit. The explicit refspec makes the result independent of the remote's configured
// fetch refspecs, and the forced update follows a rewritten remote branch the way a default fetch
// does. Terminal cancellation keeps credential prompts available, as push does.
func (e *externalBackend) fetchRemoteBranch(ctx context.Context, remote, branch string) (string, error) {
	if remote == "" || strings.HasPrefix(remote, "-") {
		return "", fmt.Errorf("invalid remote name %q", remote)
	}
	if branch == "" {
		return "", errors.New("fetch requires a branch name")
	}
	src := "refs/heads/" + branch
	dst := "refs/remotes/" + remote + "/" + branch
	for _, ref := range []string{src, dst} {
		if _, err := e.runContext(ctx, "check-ref-format", ref); err != nil {
			return "", contextError(ctx, "validate fetch ref "+ref, err)
		}
	}
	if _, err := e.runContextWithTerminal(ctx, "fetch", "--no-tags", remote, "+"+src+":"+dst); err != nil {
		return "", contextError(ctx, "fetch", err)
	}
	sha, err := e.runContext(ctx, "rev-parse", "--verify", dst+"^{commit}")
	if err != nil {
		return "", contextError(ctx, "resolve fetched "+dst, err)
	}
	return sha, nil
}

// mergeNoCommit starts a non-fast-forward merge of revision into the clean current checkout and
// stops before committing. Unlike mergeRevision it never aborts a conflicted merge: the caller
// decides whether to resolve or abort it. The revision is resolved once up front, and the merge is
// abandoned unless Git recorded exactly that commit as MERGE_HEAD.
func (e *externalBackend) mergeNoCommit(ctx context.Context, revision string) (MergeResult, error) {
	target, err := e.prepareNoCommitMerge(ctx, revision)
	if err != nil {
		return MergeResult{}, err
	}
	upToDate, err := e.isAncestor(ctx, target, "HEAD")
	if err != nil {
		return MergeResult{}, fmt.Errorf("check whether HEAD contains %q: %w", revision, err)
	}
	if upToDate {
		return MergeResult{State: MergeUpToDate, Target: target}, nil
	}
	preMergeHead, err := e.headHash()
	if err != nil {
		return MergeResult{}, fmt.Errorf("read pre-merge HEAD: %w", err)
	}
	currentBranch, err := e.currentBranchContext(ctx)
	if err != nil {
		return MergeResult{}, fmt.Errorf("read current branch before merge: %w", err)
	}
	mergeArgs, cleanup, err := neutralizedMergeArgs(currentBranch,
		"merge", "--no-commit", "--no-ff", "--no-squash", "--no-overwrite-ignore", revision)
	if err != nil {
		return MergeResult{}, err
	}
	defer cleanup()
	_, mergeErr := e.runContext(ctx, mergeArgs...)
	return e.classifyNoCommitMerge(ctx, mergeErr, preMergeHead, target)
}

// prepareNoCommitMerge validates revision and the checkout before mergeNoCommit and returns the
// commit revision resolves to.
func (e *externalBackend) prepareNoCommitMerge(ctx context.Context, revision string) (string, error) {
	if revision == "" || strings.HasPrefix(revision, "-") {
		return "", fmt.Errorf("invalid merge revision %q", revision)
	}
	op, err := e.operationInProgress()
	if err != nil {
		return "", err
	}
	if op != "" {
		return "", fmt.Errorf("refuse to merge while a %s is in progress", op)
	}
	dirty, err := e.isDirty()
	if err != nil {
		return "", err
	}
	if dirty {
		// an abort resets the index, so a pre-existing staged change would be indistinguishable
		// from merge output; requiring a clean tree keeps every later restore lossless
		return "", errors.New("refuse to merge into a checkout with uncommitted changes")
	}
	target, err := e.runContext(ctx, "rev-parse", "--verify", revision+"^{commit}")
	if err != nil {
		return "", contextError(ctx, fmt.Sprintf("resolve merge revision %q", revision), err)
	}
	return target, nil
}

// classifyNoCommitMerge inspects the checkout after git merge --no-commit returned mergeErr. A
// conflicted merge of target is kept; every other failure is aborted before it is returned.
func (e *externalBackend) classifyNoCommitMerge(
	ctx context.Context, mergeErr error, preMergeHead, target string,
) (MergeResult, error) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), mergeCleanupTimeout)
	defer cancel()
	postMergeHead, err := e.runContext(cleanupCtx, "rev-parse", "HEAD")
	if err != nil {
		return MergeResult{}, fmt.Errorf("inspect HEAD after merge: %w", err)
	}
	if postMergeHead != preMergeHead {
		// --no-commit --no-ff never moves HEAD; the tree was clean, so a hard reset loses nothing
		return MergeResult{}, e.rollbackSuccessfulMerge(cleanupCtx, preMergeHead,
			errors.New("merge moved HEAD despite --no-commit"))
	}
	mergeHead, mergeInProgress := e.mergeHead(cleanupCtx)
	abandon := func(cause error) error {
		if !mergeInProgress {
			return cause
		}
		if _, abortErr := e.runContext(cleanupCtx, "merge", "--abort"); abortErr != nil {
			return fmt.Errorf("%w (abort failed: %w)", cause, abortErr)
		}
		return cause
	}
	if ctx.Err() != nil {
		return MergeResult{}, abandon(contextError(ctx, "merge", mergeErr))
	}
	if mergeInProgress && mergeHead != target {
		return MergeResult{}, abandon(fmt.Errorf("merge recorded %s instead of %s", mergeHead, target))
	}
	if mergeErr == nil {
		if !mergeInProgress {
			// target is not an ancestor of HEAD, so a --no-commit --no-ff merge must record MERGE_HEAD;
			// reporting up to date here would let an unsynced branch pass as synced
			return MergeResult{}, fmt.Errorf("merge of %s recorded no MERGE_HEAD", target)
		}
		return MergeResult{State: MergeClean, Target: target}, nil
	}
	unmerged, err := e.unmergedPaths(cleanupCtx)
	if err != nil {
		return MergeResult{}, abandon(fmt.Errorf("merge: %w (inspect unmerged paths: %w)", mergeErr, err))
	}
	if !mergeInProgress || len(unmerged) == 0 {
		return MergeResult{}, abandon(fmt.Errorf("merge: %w", mergeErr))
	}
	return MergeResult{State: MergeConflicted, Target: target, Conflicts: unmerged}, nil
}

// mergeHead returns MERGE_HEAD and whether a merge is in progress.
func (e *externalBackend) mergeHead(ctx context.Context) (string, bool) {
	out, err := e.runContext(ctx, "rev-parse", "--verify", "--quiet", "MERGE_HEAD")
	if err != nil || out == "" {
		return "", false
	}
	return out, true
}

// unmergedPaths lists the distinct paths with conflict stages in the index, sorted.
func (e *externalBackend) unmergedPaths(ctx context.Context) ([]string, error) {
	out, err := e.runContext(ctx, "ls-files", "-u", "-z")
	if err != nil {
		return nil, contextError(ctx, "list unmerged paths", err)
	}
	entries, err := parseIndexListing(out)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var paths []string
	for _, entry := range entries {
		if _, ok := seen[entry.path]; ok {
			continue
		}
		seen[entry.path] = struct{}{}
		paths = append(paths, entry.path)
	}
	slices.Sort(paths)
	return paths, nil
}

// indexListing is one record of git ls-files -s output.
type indexListing struct {
	path  string
	stage string
	entry treeEntry
}

// parseIndexListing parses NUL-terminated "<mode> <object> <stage>\t<path>" records.
func parseIndexListing(out string) ([]indexListing, error) {
	var result []indexListing
	for record := range strings.SplitSeq(out, "\x00") {
		if record == "" {
			continue
		}
		meta, path, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || path == "" {
			return nil, fmt.Errorf("parse index entry %q", record)
		}
		result = append(result, indexListing{
			path: path, stage: fields[2], entry: treeEntry{mode: fields[0], object: fields[1]},
		})
	}
	return result, nil
}

// indexEntries returns the index's stage-0 entries and the set of paths that carry conflict
// stages. Paths are repository-relative with forward slashes.
func (e *externalBackend) indexEntries() (map[string]treeEntry, map[string]struct{}, error) {
	out, err := e.run("ls-files", "-s", "-z")
	if err != nil {
		return nil, nil, fmt.Errorf("list index entries: %w", err)
	}
	listing, err := parseIndexListing(out)
	if err != nil {
		return nil, nil, err
	}
	entries := make(map[string]treeEntry, len(listing))
	unmerged := make(map[string]struct{})
	for _, item := range listing {
		if item.stage != "0" {
			unmerged[item.path] = struct{}{}
			continue
		}
		entries[item.path] = item.entry
	}
	return entries, unmerged, nil
}

// treeEntries returns every non-tree entry of commit's tree, keyed by repository-relative path.
func (e *externalBackend) treeEntries(commit string) (map[string]treeEntry, error) {
	if commit == "" || strings.HasPrefix(commit, "-") {
		return nil, fmt.Errorf("invalid commit %q", commit)
	}
	out, err := e.run("ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return nil, fmt.Errorf("list tree of %q: %w", commit, err)
	}
	entries := make(map[string]treeEntry)
	for record := range strings.SplitSeq(out, "\x00") {
		if record == "" {
			continue
		}
		meta, path, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || path == "" {
			return nil, fmt.Errorf("parse tree entry %q", record)
		}
		entries[path] = treeEntry{mode: fields[0], object: fields[2]}
	}
	return entries, nil
}

// mergeAbort aborts the merge in progress.
func (e *externalBackend) mergeAbort(ctx context.Context) error {
	if _, err := e.runContext(ctx, "merge", "--abort"); err != nil {
		return contextError(ctx, "abort merge", err)
	}
	return nil
}

// resetKeep moves the current branch to commit with git reset --keep, which keeps local changes
// and refuses when a file with local changes differs between HEAD and commit.
func (e *externalBackend) resetKeep(ctx context.Context, commit string) error {
	if commit == "" || strings.HasPrefix(commit, "-") {
		return fmt.Errorf("invalid commit %q", commit)
	}
	if _, err := e.runContext(ctx, "reset", "--keep", commit); err != nil {
		return contextError(ctx, "reset --keep", err)
	}
	return nil
}

// commitMerge records the merge in progress as a commit with msg. Hooks run as for any commit.
func (e *externalBackend) commitMerge(ctx context.Context, msg string) error {
	if _, err := e.runContext(ctx, "commit", "--no-edit", "-m", msg); err != nil {
		return contextError(ctx, "commit merge", err)
	}
	return nil
}

// commitParents lists the parents of commit in order.
func (e *externalBackend) commitParents(commit string) ([]string, error) {
	if commit == "" || strings.HasPrefix(commit, "-") {
		return nil, fmt.Errorf("invalid commit %q", commit)
	}
	out, err := e.run("rev-list", "--parents", "-n", "1", commit+"^{commit}", "--")
	if err != nil {
		return nil, fmt.Errorf("list parents of %q: %w", commit, err)
	}
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return nil, fmt.Errorf("list parents of %q: empty output", commit)
	}
	return fields[1:], nil
}

func writeMergeOptionsOverride(branch string) (string, error) {
	file, err := os.CreateTemp("", "ralphex-merge-config-*")
	if err != nil {
		return "", fmt.Errorf("create temporary merge config: %w", err)
	}
	path := file.Name()
	escapedBranch := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(branch)
	_, writeErr := fmt.Fprintf(file, "[branch \"%s\"]\n\tmergeOptions =\n", escapedBranch)
	closeErr := file.Close()
	if writeErr != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("write temporary merge config: %w", writeErr)
	}
	if closeErr != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("close temporary merge config: %w", closeErr)
	}
	return path, nil
}

func mergeTreeWriteTreeUnsupported(output string) bool {
	lower := strings.ToLower(output)
	return strings.Contains(lower, "write-tree") &&
		(strings.Contains(lower, "unknown option") || strings.Contains(lower, "unknown switch") ||
			strings.Contains(lower, "unknown rev") || strings.Contains(lower, "not a valid object name"))
}

func (e *externalBackend) rollbackSuccessfulMerge(ctx context.Context, preMergeHead string, cause error) error {
	if _, err := e.runContext(ctx, "reset", "--hard", preMergeHead); err != nil {
		return fmt.Errorf("%w; additionally failed to restore pre-merge HEAD %q: %w", cause, preMergeHead, err)
	}
	return cause
}

func (e *externalBackend) abortFailedMerge(ctx context.Context, mergeErr error) error {
	unmerged, inspectErr := e.runContext(ctx, "ls-files", "-u")
	_, abortErr := e.runContext(ctx, "merge", "--abort")
	switch {
	case inspectErr != nil && abortErr != nil:
		return fmt.Errorf("merge: %w (inspect unmerged paths: %w; abort failed: %w)", mergeErr, inspectErr, abortErr)
	case inspectErr != nil:
		return fmt.Errorf("merge: %w (inspect unmerged paths: %w)", mergeErr, inspectErr)
	case unmerged != "" && abortErr != nil:
		return fmt.Errorf("%w: %w (abort failed: %w)", ErrMergeConflict, mergeErr, abortErr)
	case unmerged != "":
		return fmt.Errorf("%w: %w", ErrMergeConflict, mergeErr)
	case abortErr != nil:
		return fmt.Errorf("merge: %w (abort failed: %w)", mergeErr, abortErr)
	default:
		return fmt.Errorf("merge: %w", mergeErr)
	}
}

// deleteBranch safely deletes a local branch, refusing unmerged branches.
func (e *externalBackend) deleteBranch(name string) error {
	if _, err := e.run("branch", "-d", "--", name); err != nil {
		return fmt.Errorf("delete branch: %w", err)
	}
	return nil
}

// push pushes a branch to origin and records the upstream relationship.
func (e *externalBackend) push(ctx context.Context, branch string) error {
	ref := "refs/heads/" + branch
	if _, err := e.runContext(ctx, "check-ref-format", ref); err != nil {
		return fmt.Errorf("validate branch ref: %w", err)
	}
	if _, err := e.runContextWithTerminal(ctx, "push", "-u", "origin", ref+":"+ref); err != nil {
		return fmt.Errorf("push: %w", err)
	}
	return nil
}

// worktrees returns registered worktrees in Git's stable porcelain format.
func (e *externalBackend) worktrees() ([]Worktree, error) {
	out, err := e.run("worktree", "list", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("list worktrees: %w", err)
	}

	var result []Worktree
	var current Worktree
	flush := func() {
		if current.Path != "" {
			result = append(result, current)
		}
		current = Worktree{}
	}
	for line := range strings.SplitSeq(out+"\n", "\n") {
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "worktree "):
			current.Path = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "branch refs/heads/"):
			current.Branch = strings.TrimPrefix(line, "branch refs/heads/")
		}
	}
	return result, nil
}

// isDirty returns true if the worktree has uncommitted changes (staged or modified tracked files).
func (e *externalBackend) isDirty() (bool, error) {
	out, err := e.run("status", "--porcelain")
	if err != nil {
		return false, fmt.Errorf("get status: %w", err)
	}
	if out == "" {
		return false, nil
	}

	// check each line - only count tracked changes (not untracked files marked with ??)
	for line := range strings.SplitSeq(out, "\n") {
		if line == "" {
			continue
		}
		// untracked files (lines starting with "??") don't count as dirty
		if strings.HasPrefix(line, "??") {
			continue
		}
		return true, nil
	}
	return false, nil
}

// isDirtyAll reports every porcelain entry, including untracked files.
func (e *externalBackend) isDirtyAll() (bool, error) {
	out, err := e.run("status", "--porcelain")
	if err != nil {
		return false, fmt.Errorf("get status: %w", err)
	}
	return out != "", nil
}

// untrackedFiles lists every untracked, non-ignored file individually, with forward slashes.
func (e *externalBackend) untrackedFiles() ([]string, error) {
	out, err := e.run("status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return nil, fmt.Errorf("get status: %w", err)
	}
	var files []string
	for record := range strings.SplitSeq(out, "\x00") {
		if path, ok := strings.CutPrefix(record, "?? "); ok {
			files = append(files, filepath.ToSlash(path))
		}
	}
	return files, nil
}

// fileHasChanges returns true if the given file has uncommitted changes.
func (e *externalBackend) fileHasChanges(path string) (bool, error) {
	rel, err := e.toRelative(path)
	if err != nil {
		return false, err
	}

	// use -uall to list individual files, not collapsed directories
	out, err := e.run("status", "--porcelain", "-uall", "--", rel)
	if err != nil {
		return false, fmt.Errorf("check file status: %w", err)
	}
	return out != "", nil
}

// fileTracked reports whether path is present in the Git index.
func (e *externalBackend) fileTracked(path string) (bool, error) {
	rel, err := e.toRelative(path)
	if err != nil {
		return false, err
	}
	out, err := e.run("ls-files", "-z", "--cached", "--", rel)
	if err != nil {
		return false, fmt.Errorf("check tracked file: %w", err)
	}
	return out != "", nil
}

// pathIgnored reports whether path is ignored through git check-ignore, whose exit status is 0 for
// an ignored path, 1 for one that is not, and anything else for an error.
func (e *externalBackend) pathIgnored(path string) (bool, error) {
	if filepath.IsAbs(path) {
		path = resolveExistingPrefix(path)
	}
	rel, err := e.toRelative(path)
	if err != nil {
		return false, err
	}
	cmd := exec.CommandContext(context.Background(), e.command, "check-ignore", "-q", "--", rel)
	cmd.Dir = e.path
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return false, fmt.Errorf("%s check-ignore: %s", e.command, msg)
	}
	return false, fmt.Errorf("%s check-ignore: %w", e.command, err)
}

// resolveExistingPrefix resolves the symlinks of the longest existing prefix of the absolute path and
// appends the rest unchanged, so a path below a missing directory compares with the symlink-resolved
// repository root too (macOS /var -> /private/var); toRelative resolves only an existing parent.
func resolveExistingPrefix(path string) string {
	path = filepath.Clean(path)
	var rest []string
	for dir := path; ; {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(append([]string{resolved}, rest...)...)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return path
		}
		rest = append([]string{filepath.Base(dir)}, rest...)
		dir = parent
	}
}

// fileStateFingerprint returns the exact per-path porcelain and index state. Source-plan
// reconciliation compares it with the captured value so index-only concurrent changes are never
// discarded by a later git restore.
func (e *externalBackend) fileStateFingerprint(path string) (string, error) {
	rel, err := e.toRelative(path)
	if err != nil {
		return "", err
	}
	status, err := e.run("status", "--porcelain=v1", "-z", "-uall", "--", rel)
	if err != nil {
		return "", fmt.Errorf("read file status: %w", err)
	}
	index, err := e.run("ls-files", "--stage", "-z", "--", rel)
	if err != nil {
		return "", fmt.Errorf("read file index entry: %w", err)
	}
	return status + "\x00" + index, nil
}

func (e *externalBackend) restoreFile(path string) error {
	rel, err := e.toRelative(path)
	if err != nil {
		return err
	}
	if _, err = e.run("restore", "--source=HEAD", "--staged", "--worktree", "--", rel); err != nil {
		return fmt.Errorf("restore file: %w", err)
	}
	return nil
}

// hasChangesOtherThan returns the list of dirty file paths (excluding the given paths).
// this includes modified/deleted tracked files, staged changes, and untracked files (excluding gitignored).
// an empty slice means no other changes.
func (e *externalBackend) hasChangesOtherThan(paths ...string) ([]string, error) {
	excluded := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		rel, err := e.toRelative(path)
		if err != nil {
			return nil, err
		}
		excluded[filepath.ToSlash(rel)] = struct{}{}
	}

	// NUL delimiters make every valid Git filename unambiguous. In -z mode a rename/copy
	// record contains the destination in the status record followed by the source as the next
	// NUL-delimited field; both paths must be classified so an unrelated source deletion cannot
	// hide behind an excluded destination plan.
	out, err := e.run("status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return nil, fmt.Errorf("get status: %w", err)
	}

	if out == "" {
		return nil, nil
	}

	changes, err := parsePorcelainV1Z(out)
	if err != nil {
		return nil, fmt.Errorf("parse status: %w", err)
	}
	dirty := make([]string, 0, len(changes))
	for _, changePaths := range changes {
		for _, filePath := range changePaths {
			filePath = filepath.ToSlash(filePath)
			if _, ok := excluded[filePath]; ok || isLoopaiRuntimePath(filePath) {
				continue
			}
			dirty = append(dirty, filePath)
		}
	}
	return dirty, nil
}

func parsePorcelainV1Z(out string) ([][]string, error) {
	fields := strings.Split(out, "\x00")
	changes := make([][]string, 0, len(fields))
	for i := 0; i < len(fields); i++ {
		record := fields[i]
		if record == "" {
			if i != len(fields)-1 {
				return nil, errors.New("empty path in porcelain status")
			}
			break
		}
		if len(record) < 4 || record[2] != ' ' {
			return nil, fmt.Errorf("malformed porcelain status record %q", record)
		}
		paths := []string{record[3:]}
		if record[0] == 'R' || record[0] == 'C' || record[1] == 'R' || record[1] == 'C' {
			i++
			if i >= len(fields) || fields[i] == "" {
				return nil, fmt.Errorf("rename/copy status for %q is missing its source path", record[3:])
			}
			paths = append(paths, fields[i])
		}
		changes = append(changes, paths)
	}
	return changes, nil
}

func isLoopaiRuntimePath(path string) bool {
	path = filepath.ToSlash(path)
	for _, runtimePath := range loopaiRuntimePaths() {
		if path == runtimePath || strings.HasPrefix(path, runtimePath+"/") {
			return true
		}
	}
	return false
}

func loopaiRuntimePaths() []string {
	return []string{".loopai/progress", ".loopai/worktrees", ".loopai/acp"}
}

func loopaiRuntimeExclusionPathspecs() []string {
	paths := loopaiRuntimePaths()
	pathspecs := make([]string, 0, len(paths)*2)
	for _, path := range paths {
		pathspecs = append(pathspecs, ":(exclude)"+path, ":(exclude)"+path+"/**")
	}
	return pathspecs
}

// add stages a file for commit.
func (e *externalBackend) add(path string) error {
	rel, err := e.toRelative(path)
	if err != nil {
		return err
	}
	_, err = e.run("add", "--", rel)
	if err != nil {
		return fmt.Errorf("add file: %w", err)
	}
	return nil
}

// moveFile moves a file using git mv.
func (e *externalBackend) moveFile(src, dst string) error {
	srcRel, err := e.toRelative(src)
	if err != nil {
		return fmt.Errorf("invalid source path: %w", err)
	}
	dstRel, err := e.toRelative(dst)
	if err != nil {
		return fmt.Errorf("invalid destination path: %w", err)
	}
	_, err = e.run("mv", "--", srcRel, dstRel)
	if err != nil {
		return fmt.Errorf("move file: %w", err)
	}
	return nil
}

// commit creates a commit with the given message.
func (e *externalBackend) commit(msg string) error {
	_, err := e.run("commit", "-m", msg)
	if err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// commitFiles creates a commit restricted to the given paths only.
// other staged files remain staged but are excluded from this commit.
func (e *externalBackend) commitFiles(msg string, paths ...string) error {
	if len(paths) == 0 {
		return errors.New("commit files: no paths provided")
	}
	args := []string{"commit", "-m", msg, "--"}
	for _, p := range paths {
		rel, err := e.toRelative(p)
		if err != nil {
			return err
		}
		args = append(args, rel)
	}
	if _, err := e.run(args...); err != nil {
		return fmt.Errorf("commit files: %w", err)
	}
	return nil
}

// autoCommitAll stages all non-ignored files and commits them when anything changed.
func (e *externalBackend) autoCommitAll(msg string) (bool, error) {
	if err := e.validateAutoCommitState(); err != nil {
		return false, err
	}
	index, err := e.snapshotIndex()
	if err != nil {
		return false, err
	}
	restoreOnError := func(cause error) error {
		if restoreErr := index.restore(); restoreErr != nil {
			return errors.Join(cause, fmt.Errorf("restore Git index: %w", restoreErr))
		}
		return cause
	}

	// No :(exclude) pathspecs here: git add dies with "paths are ignored by one of
	// your .gitignore files" when any command-line pathspec — exclude magic included —
	// names an existing ignored path, which .loopai/progress and .loopai/worktrees are
	// on every run with prior history. Plain add -A skips ignored files natively; the
	// reset below strips runtime paths staged through a negated custom .loopai/.gitignore.
	_, err = e.run("add", "-A", "--", ".")
	if err != nil {
		return false, restoreOnError(fmt.Errorf("stage files: %w", err))
	}
	// Pathspec exclusions do not remove entries that were already staged before
	// this operation. Restore runtime paths to HEAD so the commit cannot capture
	// those entries either.
	runtimePaths := loopaiRuntimePaths()
	resetArgs := append([]string{"reset", "--quiet", "HEAD", "--"}, runtimePaths...)
	if _, err = e.run(resetArgs...); err != nil {
		return false, restoreOnError(fmt.Errorf("unstage runtime artifacts: %w", err))
	}

	// Check for staged non-runtime changes. Runtime files may remain visible when
	// this low-level method is used before EnsureLocalGitignore. Any remaining
	// unstaged entry means git add -A could not capture the full working-tree state
	// (most commonly dirty content inside a submodule), so refuse a partial commit.
	statusArgs := make([]string, 0, 4+len(loopaiRuntimePaths())*2)
	statusArgs = append(statusArgs, "status", "--porcelain", "--", ".")
	statusArgs = append(statusArgs, loopaiRuntimeExclusionPathspecs()...)
	out, err := e.run(statusArgs...)
	if err != nil {
		return false, restoreOnError(fmt.Errorf("check status: %w", err))
	}
	if out == "" {
		if restoreErr := index.restore(); restoreErr != nil {
			return false, fmt.Errorf("restore Git index after no-op auto-commit: %w", restoreErr)
		}
		return false, nil
	}
	for line := range strings.SplitSeq(out, "\n") {
		if len(line) < 2 {
			return false, restoreOnError(fmt.Errorf("parse status after staging: unexpected porcelain entry %q", line))
		}
		if line[0] == '?' || line[1] != ' ' {
			return false, restoreOnError(errors.New("working tree still has unstaged changes after git add -A; dirty submodules or concurrently modified files cannot be auto-committed safely"))
		}
	}

	_, err = e.run("commit", "-m", msg)
	if err != nil {
		return false, restoreOnError(fmt.Errorf("commit: %w", err))
	}
	return true, nil
}

type indexSnapshot struct {
	path    string
	data    []byte
	mode    os.FileMode
	existed bool
}

func (e *externalBackend) snapshotIndex() (indexSnapshot, error) {
	return e.snapshotIndexContext(context.Background())
}

// snapshotIndexContext is snapshotIndex with the index lookup bounded by ctx.
func (e *externalBackend) snapshotIndexContext(ctx context.Context) (indexSnapshot, error) {
	path, err := e.runContext(ctx, "rev-parse", "--git-path", "index")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return indexSnapshot{}, fmt.Errorf("locate Git index before auto-commit: %w", ctxErr)
		}
		return indexSnapshot{}, fmt.Errorf("locate Git index before auto-commit: %w", err)
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(e.path, path)
	}
	path = filepath.Clean(path)
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return indexSnapshot{path: path}, nil
	}
	if err != nil {
		return indexSnapshot{}, fmt.Errorf("inspect Git index before auto-commit: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return indexSnapshot{}, fmt.Errorf("read Git index before auto-commit: %w", err)
	}
	return indexSnapshot{path: path, data: data, mode: info.Mode(), existed: true}, nil
}

func (s indexSnapshot) restore() error {
	if !s.existed {
		if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove newly created index: %w", err)
		}
		return nil
	}
	if err := os.WriteFile(s.path, s.data, s.mode.Perm()); err != nil {
		return fmt.Errorf("write saved index: %w", err)
	}
	return nil
}

func (e *externalBackend) validateAutoCommitState() error {
	unmerged, err := e.run("ls-files", "-u")
	if err != nil {
		return fmt.Errorf("check unmerged paths before auto-commit: %w", err)
	}
	if unmerged != "" {
		return errors.New("refuse auto-commit with unmerged paths; finish or abort the current Git operation first")
	}

	op, err := e.operationInProgress()
	if err != nil {
		return fmt.Errorf("inspect Git operation state before auto-commit: %w", err)
	}
	if op != "" {
		return fmt.Errorf("refuse auto-commit while a %s is in progress; finish or abort it first", op)
	}
	return nil
}

// operationMarkers maps Git state paths to the unfinished operations they signal.
var operationMarkers = []struct{ path, name string }{
	{path: "MERGE_HEAD", name: "merge"},
	{path: "CHERRY_PICK_HEAD", name: "cherry-pick"},
	{path: "REVERT_HEAD", name: "revert"},
	{path: "rebase-merge", name: "rebase"},
	{path: "rebase-apply", name: "rebase or am"},
	{path: "sequencer", name: "sequenced Git operation"},
	{path: "BISECT_START", name: "bisect"},
}

// operationInProgress returns the name of an unfinished Git operation in this checkout, or empty
// when there is none. The marker paths are the only signal: once conflicts are resolved and staged,
// an in-progress merge is indistinguishable from ordinary staged work in status output.
func (e *externalBackend) operationInProgress() (string, error) {
	gitDir, err := e.gitDir(context.Background())
	if err != nil {
		return "", fmt.Errorf("locate Git operation state: %w", err)
	}
	for _, marker := range operationMarkers {
		_, statErr := os.Stat(filepath.Join(gitDir, marker.path))
		switch {
		case statErr == nil:
			return marker.name, nil
		case os.IsNotExist(statErr):
			continue
		default:
			return "", fmt.Errorf("inspect %s state: %w", marker.name, statErr)
		}
	}
	return "", nil
}

func (e *externalBackend) gitDir(ctx context.Context) (string, error) {
	out, err := e.runContext(ctx, "rev-parse", "--git-dir")
	if err != nil {
		return "", fmt.Errorf("get Git directory: %w", err)
	}
	if !filepath.IsAbs(out) {
		out = filepath.Join(e.path, out)
	}
	return filepath.Clean(out), nil
}

// createInitialCommit stages all non-ignored files and creates an initial commit.
func (e *externalBackend) createInitialCommit(msg string) error {
	committed, err := e.autoCommitAll(msg)
	if err != nil {
		return err
	}
	if !committed {
		return errors.New("no files to commit")
	}
	return nil
}

func (e *externalBackend) commitsBetween(base, head string) ([]Commit, error) {
	out, err := e.run("log", "--format=%H%x00%s", base+".."+head)
	if err != nil {
		return nil, fmt.Errorf("list commits between %s and %s: %w", base, head, err)
	}
	if out == "" {
		return []Commit{}, nil
	}

	commits := make([]Commit, 0)
	for line := range strings.SplitSeq(out, "\n") {
		hash, subject, ok := strings.Cut(line, "\x00")
		if !ok || hash == "" {
			return nil, fmt.Errorf("parse commit log line %q", line)
		}
		commits = append(commits, Commit{Hash: hash, Subject: subject})
	}
	return commits, nil
}

func (e *externalBackend) diffNameStatus(ctx context.Context, base string) ([]FileChange, error) {
	// The terminating NUL keeps run's trailing-whitespace trim from touching
	// filenames, while -z disables Git's quoting of non-ASCII and control bytes.
	out, err := e.runContext(ctx, "diff", "--name-status", "-z", base+"...HEAD")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("diff name-status: %w", ctxErr)
		}
		return nil, fmt.Errorf("diff name-status: %w", err)
	}
	if out == "" {
		return []FileChange{}, nil
	}

	changes := make([]FileChange, 0)
	for out != "" {
		status, rest, ok := strings.Cut(out, "\x00")
		if !ok || status == "" {
			return nil, fmt.Errorf("parse diff name-status status %q", out)
		}
		path, rest, ok := strings.Cut(rest, "\x00")
		if !ok || path == "" {
			return nil, fmt.Errorf("parse diff name-status path for %q", status)
		}
		if status[0] == 'R' || status[0] == 'C' {
			path, rest, ok = strings.Cut(rest, "\x00")
			if !ok || path == "" {
				return nil, fmt.Errorf("parse diff name-status destination for %q", status)
			}
		}
		changes = append(changes, FileChange{Status: status, Path: path})
		out = rest
	}
	return changes, nil
}

// diffStats returns change statistics between baseBranch and headRef, which must be a
// resolvable revision such as HEAD or a branch name.
// returns zero stats if either side names no commit or both point at the same commit. A Git lookup
// that fails for another reason is an error, and so is the context error once ctx ends, since either
// would otherwise read as an unresolved ref.
func (e *externalBackend) diffStats(ctx context.Context, baseBranch, headRef string) (DiffStats, error) {
	// check if base branch exists (try local, remote, origin/ prefix)
	baseRef, err := e.resolveRef(ctx, baseBranch)
	if err != nil {
		return DiffStats{}, fmt.Errorf("diff numstat: resolve %q: %w", baseBranch, err)
	}
	if baseRef == "" {
		return DiffStats{}, nil
	}

	// check if the head side equals base
	headHash, headFound, err := e.verifyCommit(ctx, headRef)
	if err != nil {
		return DiffStats{}, fmt.Errorf("diff numstat: resolve %q: %w", headRef, err)
	}
	baseHash, baseFound, err := e.verifyCommit(ctx, baseRef)
	if err != nil {
		return DiffStats{}, fmt.Errorf("diff numstat: resolve %q: %w", baseRef, err)
	}
	if !headFound || !baseFound || baseHash == headHash {
		return DiffStats{}, nil
	}

	// get numstat
	out, err := e.runContext(ctx, "diff", "--numstat", baseRef+"..."+headRef)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return DiffStats{}, fmt.Errorf("diff numstat: %w", ctxErr)
		}
		return DiffStats{}, fmt.Errorf("diff numstat: %w", err)
	}

	if out == "" {
		return DiffStats{}, nil
	}

	var result DiffStats
	for line := range strings.SplitSeq(out, "\n") {
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) < 3 {
			continue
		}
		// binary files show "-" for additions/deletions
		if parts[0] == "-" || parts[1] == "-" {
			result.Files++
			continue
		}
		additions, _ := strconv.Atoi(parts[0])
		deletions, _ := strconv.Atoi(parts[1])
		result.Files++
		result.Additions += additions
		result.Deletions += deletions
	}
	return result, nil
}

// diffRangeEmpty reports whether the exact three-dot tree diff is empty. Git uses exit code 1
// for a non-empty diff; every other failure (including a missing merge base) remains an error.
func (e *externalBackend) diffRangeEmpty(ctx context.Context, baseRef, headRef string) (bool, error) {
	cmd := exec.CommandContext(ctx, e.command, "diff", "--quiet", baseRef+"..."+headRef, "--")
	cmd.Dir = e.path
	configureCommandCancellation(cmd)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, fmt.Errorf("git diff: %w", ctxErr)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	details := strings.TrimSpace(output.String())
	if details != "" {
		return false, fmt.Errorf("git diff: %s", details)
	}
	return false, fmt.Errorf("git diff: %w", err)
}

// resolveDiffBase returns the commit hash diffStats would measure baseBranch from, or an empty string
// when baseBranch resolves to no commit. A failed Git command is an error rather than an empty result,
// since a caller would otherwise read it as a base with no changes to measure; so is the context error
// once ctx ends.
func (e *externalBackend) resolveDiffBase(ctx context.Context, baseBranch string) (string, error) {
	baseRef, err := e.resolveRef(ctx, baseBranch)
	if err != nil {
		return "", fmt.Errorf("resolve diff base %q: %w", baseBranch, err)
	}
	if baseRef == "" {
		return "", nil
	}
	hash, _, err := e.verifyCommit(ctx, baseRef)
	if err != nil {
		return "", fmt.Errorf("resolve diff base %q: %w", baseBranch, err)
	}
	return hash, nil
}

// resolveRef tries to resolve a branch name to a valid git ref.
// checks local branch, remote tracking (origin/<name>), "origin/" prefixed names,
// and finally arbitrary refs like commit hashes or tags via rev-parse. It returns an empty ref when
// every lookup reports the name absent, and an error as soon as one fails for another reason, or once
// ctx ends: a later candidate found after a failed lookup may not be the ref an earlier one would have
// matched, so a failure never falls through to the next candidate.
func (e *externalBackend) resolveRef(ctx context.Context, branchName string) (string, error) {
	candidates := []string{"refs/heads/" + branchName, "refs/remotes/origin/" + branchName}
	if remoteName, ok := strings.CutPrefix(branchName, "origin/"); ok {
		// try as-is for "origin/" prefixed names
		candidates = append(candidates, "refs/remotes/origin/"+remoteName)
	}
	for _, ref := range candidates {
		_, found, err := e.probe(ctx, "show-ref", "--verify", "--quiet", ref)
		if err != nil {
			return "", err
		}
		if found {
			return ref, nil
		}
	}

	// try as arbitrary ref (commit hash, tag, etc.) via rev-parse
	_, found, err := e.probe(ctx, "rev-parse", "--verify", "--quiet", branchName)
	if err != nil || !found {
		return "", err
	}
	return branchName, nil
}

// refExists checks if a git reference exists.
func (e *externalBackend) refExists(ref string) bool {
	cmd := exec.CommandContext(context.Background(), e.command, "show-ref", "--verify", "--quiet", ref)
	cmd.Dir = e.path
	return cmd.Run() == nil
}

// toRelative converts a path to be relative to the repository root, always with forward slashes.
// git speaks forward slashes on every platform, both in its own output (status --porcelain) and in
// the paths it accepts as arguments, while filepath.Clean and filepath.Rel yield backslashes on
// windows - an unconverted result would never match the paths git reports back.
func (e *externalBackend) toRelative(path string) (string, error) {
	if !filepath.IsAbs(path) {
		cleaned := filepath.Clean(path)
		if strings.HasPrefix(cleaned, "..") {
			return "", fmt.Errorf("path %q escapes repository root", path)
		}
		return filepath.ToSlash(cleaned), nil
	}

	// resolve symlinks for consistent comparison (macOS /var -> /private/var)
	resolved, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		// if can't resolve, use original path
		resolved = filepath.Dir(path)
	}
	path = filepath.Join(resolved, filepath.Base(path))

	rel, err := filepath.Rel(e.path, path)
	if err != nil {
		return "", fmt.Errorf("path outside repository: %w", err)
	}
	if strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("path %q is outside repository root %q", path, e.path)
	}
	return filepath.ToSlash(rel), nil
}

// addWorktree creates a git worktree at the given path.
// when createBranch is true, creates a new branch with `git worktree add <path> -b <branch> [<start-ref>]`.
// when createBranch is false, uses existing branch with `git worktree add <path> <branch>`.
func (e *externalBackend) addWorktree(
	ctx context.Context, path, branch string, createBranch bool, startRef string,
) error {
	var args []string
	if createBranch {
		args = []string{"worktree", "add", path, "-b", branch}
		if startRef != "" {
			args = append(args, startRef)
		}
	} else {
		args = []string{"worktree", "add", path, branch}
	}
	_, err := e.runContext(ctx, args...)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("add worktree: %w", ctxErr)
		}
		return fmt.Errorf("add worktree: %w", err)
	}
	return nil
}

// removeWorktree removes a git worktree at the given path.
func (e *externalBackend) removeWorktree(path string) error {
	_, err := e.run("worktree", "remove", "--force", path)
	if err != nil {
		return fmt.Errorf("remove worktree: %w", err)
	}
	return nil
}

// removeWorktreeSafe refuses to discard modifications or untracked files. Ignored files are
// deliberately allowed and are deleted by the non-forced `git worktree remove` operation.
func (e *externalBackend) removeWorktreeSafe(path string) error {
	target, err := newExternalBackend(path, e.command)
	if err != nil {
		return fmt.Errorf("inspect worktree before removal: %w", err)
	}
	out, err := target.run("status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return fmt.Errorf("inspect worktree content before removal: %w", err)
	}
	if out != "" {
		return errors.New("remove worktree: worktree contains modified or untracked files")
	}
	_, err = e.run("worktree", "remove", path)
	if err != nil {
		return fmt.Errorf("remove worktree: %w", err)
	}
	return nil
}

// pruneWorktrees prunes stale worktree entries.
func (e *externalBackend) pruneWorktrees() error {
	_, err := e.run("worktree", "prune")
	if err != nil {
		return fmt.Errorf("prune worktrees: %w", err)
	}
	return nil
}
