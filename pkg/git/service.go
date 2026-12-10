package git

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/umputun/ralphex/pkg/plan"
)

//go:generate moq -out mocks/logger.go -pkg mocks -skip-ensure -fmt goimports . Logger

// Logger provides logging for git operations output.
// Compatible with *color.Color and standard log.Logger.
// The return values from Printf are ignored by Service methods.
type Logger interface {
	Printf(format string, args ...any) (int, error)
}

// backend defines the low-level git operations interface.
type backend interface {
	root() string
	headHash() (string, error)
	hasCommits() (bool, error)
	currentBranch() (string, error)
	originURL() (string, error)
	originPushURLs() ([]string, error)
	getDefaultBranch() string
	validateBranchName(name string) error
	branchExists(name string) bool
	branchHash(ctx context.Context, name string) (string, error)
	revParse(ref string) (string, error)
	revisionExists(ctx context.Context, revision string) (bool, error)
	fileExistsAt(ref, path string) (bool, error)
	showFile(ref, path string) ([]byte, error)
	createBranch(name string) error
	checkoutBranch(name string) error
	mergeBranch(ctx context.Context, name, expectedHead string) error
	mergeRevision(ctx context.Context, revision, expectedHead string) error
	mergeBranchTip(ctx context.Context, name, commit string) error
	deleteBranch(name string) error
	push(ctx context.Context, branch string) error
	worktrees() ([]Worktree, error)
	diffFingerprint() (string, error)
	isDirty() (bool, error)
	isDirtyAll() (bool, error)
	untrackedFiles() ([]string, error)
	fileHasChanges(path string) (bool, error)
	fileTracked(path string) (bool, error)
	pathIgnored(path string) (bool, error)
	fileStateFingerprint(path string) (string, error)
	hasChangesOtherThan(paths ...string) ([]string, error)
	operationInProgress() (string, error)
	gitCommonDir() (string, error)
	gitDir(ctx context.Context) (string, error)
	ensureRuntimeExcludes(patterns ...string) error
	add(path string) error
	moveFile(src, dst string) error
	commit(msg string) error
	commitFiles(msg string, paths ...string) error
	autoCommitAll(msg string) (bool, error)
	createInitialCommit(msg string) error
	commitsBetween(base, head string) ([]Commit, error)
	diffNameStatus(ctx context.Context, base string) ([]FileChange, error)
	diffStats(ctx context.Context, baseBranch, headRef string) (DiffStats, error)
	resolveDiffBase(ctx context.Context, baseBranch string) (string, error)
	diffRangeEmpty(ctx context.Context, baseRef, headRef string) (bool, error)
	addWorktree(ctx context.Context, path, branch string, createBranch bool, startRef string) error
	removeWorktree(path string) error
	removeWorktreeSafe(path string) error
	pruneWorktrees() error
	isAncestor(ctx context.Context, ancestor, descendant string) (bool, error)
	mergeWouldConflict(ctx context.Context, base, branch string) (bool, error)
	mergeWorkingTreeWouldConflict(ctx context.Context, base string) (bool, error)
	workingTreeSnapshot(ctx context.Context) (string, error)
	treeNumstat(ctx context.Context, from, to string) ([]FileStat, error)
	restoreFile(path string) error
	snapshotIndex() (indexSnapshot, error)
	fetchRemoteBranch(ctx context.Context, remote, branch string) (string, error)
	mergeNoCommit(ctx context.Context, revision string) (MergeResult, error)
	indexEntries() (map[string]treeEntry, map[string]struct{}, error)
	treeEntries(commit string) (map[string]treeEntry, error)
	mergeAbort(ctx context.Context) error
	resetKeep(ctx context.Context, commit string) error
	commitMerge(ctx context.Context, msg string) error
	commitParents(commit string) ([]string, error)
}

// ErrMergeConflict identifies a merge that could not be completed because of conflicts.
// The repository is returned to its pre-merge state before this error is returned.
var ErrMergeConflict = errors.New("merge conflict")

// ErrCompletionReportWrite identifies a completion-report sidecar failure that
// happened after the plan was already archived (or was found already archived).
// Callers may warn and continue because the plan move itself succeeded.
var ErrCompletionReportWrite = errors.New("completion report write failed")

// ErrPathNotFound identifies a path that does not exist as a regular file at a Git revision.
var ErrPathNotFound = errors.New("path not found")

// errMergeTreeUnsupported indicates that the installed Git does not support the
// merge-tree --write-tree form used for non-mutating conflict prediction.
var errMergeTreeUnsupported = errors.New("git merge-tree --write-tree unsupported")

// DiffStats holds statistics about changes between two commits.
type DiffStats struct {
	Files     int // number of files changed
	Additions int // lines added
	Deletions int // lines deleted
}

// Commit identifies a commit and its one-line subject.
type Commit struct {
	Hash    string `json:"hash"`
	Subject string `json:"subject"`
}

// FileChange identifies a changed path and its Git name-status code.
type FileChange struct {
	Status string `json:"status"`
	Path   string `json:"path"`
}

// FileStat holds the line counts of one changed path. Path is the new path of a rename, and a
// binary file counts 0/0.
type FileStat struct {
	Path      string
	Additions int
	Deletions int
}

// Worktree describes one registered Git worktree and the local branch checked out there.
// Branch is empty for a detached worktree.
type Worktree struct {
	Path   string
	Branch string
}

// PlanSourceState records an initially dirty chain plan in the source checkout. Digest, GitState,
// and Mode protect concurrent content, index, tracking, and permission changes while a worktree
// chain runs; Tracked selects restore-to-HEAD versus removal.
type PlanSourceState struct {
	Path     string `json:"path"`
	Digest   string `json:"digest"`
	GitState string `json:"git_state"`
	Mode     uint32 `json:"mode"`
	Tracked  bool   `json:"tracked"`
}

// ErrNotSameRepository indicates that a path opened as a worktree belongs to another repository.
var ErrNotSameRepository = errors.New("repository does not share source Git metadata")

// Service provides git operations for loopai workflows.
// It is the single public API for the git package.
type Service struct {
	repo    backend
	log     Logger
	command string
	trailer string // optional trailer line appended to all commits
}

// NewService opens a git repository and returns a Service.
// path is the path to the repository (use "." for current directory).
// log is used for progress output during operations.
// vcsCmd optionally specifies the vcs command to use (default: "git").
func NewService(path string, log Logger, vcsCmd ...string) (*Service, error) {
	command := "git"
	if len(vcsCmd) > 0 && vcsCmd[0] != "" {
		command = vcsCmd[0]
	}
	b, err := newExternalBackend(path, command)
	if err != nil {
		return nil, err
	}
	return &Service{repo: b, log: log, command: command}, nil
}

// OpenWorktree opens another worktree from the same repository using the same Git command and logger.
func (s *Service) OpenWorktree(path string) (*Service, error) {
	opened, err := NewService(path, s.log, s.command)
	if err != nil {
		return nil, err
	}
	sourceCommonDir, err := s.repo.gitCommonDir()
	if err != nil {
		return nil, fmt.Errorf("locate source repository metadata: %w", err)
	}
	openedCommonDir, err := opened.repo.gitCommonDir()
	if err != nil {
		return nil, fmt.Errorf("locate opened repository metadata: %w", err)
	}
	if !sameGitDirectory(sourceCommonDir, openedCommonDir) {
		return nil, fmt.Errorf("open worktree %s: %w", path, ErrNotSameRepository)
	}
	opened.trailer = s.trailer
	return opened, nil
}

func sameGitDirectory(a, b string) bool {
	infoA, statErrA := os.Stat(a)
	infoB, statErrB := os.Stat(b)
	if statErrA == nil && statErrB == nil {
		return os.SameFile(infoA, infoB)
	}
	resolvedA, errA := filepath.EvalSymlinks(a)
	resolvedB, errB := filepath.EvalSymlinks(b)
	if errA == nil && errB == nil {
		return filepath.Clean(resolvedA) == filepath.Clean(resolvedB)
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// SetCommitTrailer sets an optional trailer line appended to all commit messages.
// when set, a blank line and the trailer are appended after the commit message.
func (s *Service) SetCommitTrailer(trailer string) {
	s.trailer = trailer
}

// appendTrailer appends the configured trailer to a commit message.
// returns the message unchanged when no trailer is configured.
func (s *Service) appendTrailer(msg string) string {
	if s.trailer == "" {
		return msg
	}
	return msg + "\n\n" + s.trailer
}

// AutoCommitAll stages all non-ignored changes and commits them with the given message.
// It returns false without creating a commit when the working tree is clean.
func (s *Service) AutoCommitAll(message string) (bool, error) {
	committed, err := s.repo.autoCommitAll(s.appendTrailer(message))
	if err != nil {
		return false, fmt.Errorf("auto-commit all: %w", err)
	}
	return committed, nil
}

// AcquireWorktreeCreationLock serializes source auto-commit and worktree creation across
// loopai processes using the repository's shared Git metadata directory.
func (s *Service) AcquireWorktreeCreationLock() (func() error, error) {
	return s.AcquireWorktreeCreationLockContext(context.Background())
}

// AcquireWorktreeCreationLockContext is AcquireWorktreeCreationLock with cancellation support.
func (s *Service) AcquireWorktreeCreationLockContext(ctx context.Context) (func() error, error) {
	commonDir, err := s.repo.gitCommonDir()
	if err != nil {
		return nil, fmt.Errorf("locate repository lock directory: %w", err)
	}
	lockFile, err := os.OpenFile(filepath.Join(commonDir, "loopai-worktree-create.lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // commonDir is resolved by Git
	if err != nil {
		return nil, fmt.Errorf("open worktree creation lock: %w", err)
	}
	if err := lockRepositoryFile(ctx, lockFile); err != nil {
		_ = lockFile.Close()
		return nil, fmt.Errorf("acquire worktree creation lock: %w", err)
	}

	return func() error {
		unlockErr := unlockRepositoryFile(lockFile)
		closeErr := lockFile.Close()
		if unlockErr != nil {
			return fmt.Errorf("release worktree creation lock: %w", unlockErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close worktree creation lock: %w", closeErr)
		}
		return nil
	}, nil
}

// Root returns the absolute path to the repository root.
func (s *Service) Root() string {
	return s.repo.root()
}

// HeadHash returns the current HEAD commit hash as a hex string.
func (s *Service) HeadHash() (string, error) {
	return s.repo.headHash()
}

// ContainsRevisionContext reports whether revision is an ancestor of this checkout's HEAD.
func (s *Service) ContainsRevisionContext(ctx context.Context, revision string) (bool, error) {
	contains, err := s.repo.isAncestor(ctx, revision, "HEAD")
	if err != nil {
		return false, fmt.Errorf("check whether HEAD contains %q: %w", revision, err)
	}
	return contains, nil
}

// DiffRangeEmptyContext reports whether git diff base...HEAD contains no committed changes.
// Uncommitted changes are not considered because the review's first-iteration diff compares
// commits.
func (s *Service) DiffRangeEmptyContext(ctx context.Context, base string) (bool, error) {
	exists, err := s.repo.revisionExists(ctx, base)
	if err != nil {
		return false, fmt.Errorf("resolve diff base %q: %w", base, err)
	}
	if !exists {
		return false, fmt.Errorf("resolve diff base %q: base ref not found", base)
	}
	empty, err := s.repo.diffRangeEmpty(ctx, base, "HEAD")
	if err != nil {
		return false, fmt.Errorf("check diff range %s...HEAD: %w", base, err)
	}
	return empty, nil
}

// BranchContainsRevisionContext reports whether revision is an ancestor of a local branch tip.
func (s *Service) BranchContainsRevisionContext(ctx context.Context, branch, revision string) (bool, error) {
	if branch == "" || revision == "" {
		return false, errors.New("branch ancestry check requires a branch and revision")
	}
	contains, err := s.repo.isAncestor(ctx, revision, "refs/heads/"+branch)
	if err != nil {
		return false, fmt.Errorf("check whether branch %q contains %q: %w", branch, revision, err)
	}
	return contains, nil
}

// WorkingTreeSnapshotContext returns the id of a tree holding the working directory as git add -A
// would stage it: tracked changes and untracked non-ignored files included, loopai runtime paths
// excluded. It builds the tree in a temporary index, so the real index, working tree, and refs do
// not change; the blobs it writes are unreferenced and pruned by git gc.
func (s *Service) WorkingTreeSnapshotContext(ctx context.Context) (string, error) {
	tree, err := s.repo.workingTreeSnapshot(ctx)
	if err != nil {
		return "", fmt.Errorf("working-tree snapshot: %w", err)
	}
	return tree, nil
}

// TreeNumstatContext returns per-file line counts between two trees or commits, with renames
// detected and reported under their new path. A binary file counts 0/0.
func (s *Service) TreeNumstatContext(ctx context.Context, from, to string) ([]FileStat, error) {
	stats, err := s.repo.treeNumstat(ctx, from, to)
	if err != nil {
		return nil, fmt.Errorf("tree numstat %s..%s: %w", from, to, err)
	}
	return stats, nil
}

// DiffFingerprint returns a hash of the current working tree state (tracked diffs + untracked file content).
// used for stalemate detection - if the fingerprint changes between rounds, Claude made edits.
func (s *Service) DiffFingerprint() (string, error) {
	return s.repo.diffFingerprint()
}

// CurrentBranch returns the name of the current branch, or empty string for detached HEAD state.
func (s *Service) CurrentBranch() (string, error) {
	branch, err := s.repo.currentBranch()
	if err != nil {
		return "", fmt.Errorf("current branch: %w", err)
	}
	return branch, nil
}

// OriginURL returns the configured URL for the origin remote without applying Git URL rewrites.
func (s *Service) OriginURL() (string, error) {
	remoteURL, err := s.repo.originURL()
	if err != nil {
		return "", fmt.Errorf("read origin remote URL: %w", err)
	}
	return remoteURL, nil
}

// OriginPushURLs returns every effective URL Git will use when pushing to origin. Unlike
// OriginURL, these URLs include pushurl and URL-rewrite configuration.
func (s *Service) OriginPushURLs() ([]string, error) {
	remoteURLs, err := s.repo.originPushURLs()
	if err != nil {
		return nil, fmt.Errorf("read effective origin push URLs: %w", err)
	}
	return remoteURLs, nil
}

// CheckoutBranch switches the working tree to an existing local branch.
func (s *Service) CheckoutBranch(name string) error {
	if err := s.repo.checkoutBranch(name); err != nil {
		return fmt.Errorf("checkout branch %q: %w", name, err)
	}
	return nil
}

// IsDirty reports whether the working tree has staged or modified tracked files.
func (s *Service) IsDirty() (bool, error) {
	dirty, err := s.repo.isDirty()
	if err != nil {
		return false, fmt.Errorf("check working tree: %w", err)
	}
	return dirty, nil
}

// IsDirtyAll reports whether the working tree has any staged, unstaged, or untracked changes.
func (s *Service) IsDirtyAll() (bool, error) {
	dirty, err := s.repo.isDirtyAll()
	if err != nil {
		return false, fmt.Errorf("check complete working tree: %w", err)
	}
	return dirty, nil
}

// WorkTreeContains reports whether the absolute path, which need not exist, lies inside this
// checkout's work tree, comparing symlink-resolved paths.
func (s *Service) WorkTreeContains(path string) bool {
	rel, err := filepath.Rel(s.repo.root(), resolveExistingPrefix(path))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// PathIgnored reports whether git ignores path, which must lie inside the work tree; it need not
// exist. A tracked path is not ignored, since an ignore rule does not apply to it, and a path under
// an ignored directory is.
func (s *Service) PathIgnored(path string) (bool, error) {
	ignored, err := s.repo.pathIgnored(path)
	if err != nil {
		return false, fmt.Errorf("check ignored path: %w", err)
	}
	return ignored, nil
}

// UntrackedFiles lists every untracked, non-ignored file individually, relative to the worktree
// root with forward slashes.
func (s *Service) UntrackedFiles() ([]string, error) {
	files, err := s.repo.untrackedFiles()
	if err != nil {
		return nil, fmt.Errorf("list untracked files: %w", err)
	}
	return files, nil
}

// IsDefaultBranch returns true if the current branch matches the given default branch.
// strips "origin/" prefix from defaultBranch for comparison (auto-detect may return "origin/main").
// when defaultBranch is empty, falls back to checking "main" and "master".
func (s *Service) IsDefaultBranch(defaultBranch string) (bool, error) {
	branch, err := s.repo.currentBranch()
	if err != nil {
		return false, fmt.Errorf("is default branch: %w", err)
	}
	return s.matchesDefaultBranch(branch, defaultBranch), nil
}

// matchesDefaultBranch checks if branch matches the given default branch.
// strips "origin/" prefix from defaultBranch for comparison.
// when defaultBranch is empty, falls back to checking "main" and "master".
func (s *Service) matchesDefaultBranch(branch, defaultBranch string) bool {
	if defaultBranch == "" {
		return branch == "main" || branch == "master"
	}
	normalized := strings.TrimPrefix(defaultBranch, "origin/")
	return branch == normalized
}

// GetDefaultBranch returns the default branch name.
// detects from origin/HEAD or common branch names (main, master, trunk, develop).
func (s *Service) GetDefaultBranch() string {
	return s.repo.getDefaultBranch()
}

// HasCommits returns true if the repository has at least one commit.
func (s *Service) HasCommits() (bool, error) {
	has, err := s.repo.hasCommits()
	if err != nil {
		return false, fmt.Errorf("has commits: %w", err)
	}
	return has, nil
}

// CreateBranch creates a new branch and switches to it.
func (s *Service) CreateBranch(name string) error {
	if err := s.repo.createBranch(name); err != nil {
		return fmt.Errorf("create branch: %w", err)
	}
	return nil
}

// BranchExists reports whether a local branch with the given name exists.
// a commit hash or any other revision that is not a local branch returns false.
func (s *Service) BranchExists(name string) bool {
	if name == "" {
		return false
	}
	return s.repo.branchExists(name)
}

// BranchHash returns the commit hash a local branch points at, without requiring it to be
// checked out anywhere.
func (s *Service) BranchHash(name string) (string, error) {
	return s.BranchHashContext(context.Background(), name)
}

// BranchHashContext returns a local branch's commit hash and honors cancellation.
func (s *Service) BranchHashContext(ctx context.Context, name string) (string, error) {
	if name == "" {
		return "", errors.New("branch head: empty branch name")
	}
	hash, err := s.repo.branchHash(ctx, name)
	if err != nil {
		return "", fmt.Errorf("branch head: %w", err)
	}
	return hash, nil
}

// RevisionExistsContext reports whether revision resolves to a commit and honors cancellation.
// Missing or malformed revisions return false without an error; repository and command failures
// are returned to the caller.
func (s *Service) RevisionExistsContext(ctx context.Context, revision string) (bool, error) {
	if revision == "" {
		return false, nil
	}
	exists, err := s.repo.revisionExists(ctx, revision)
	if err != nil {
		return false, fmt.Errorf("check revision %q: %w", revision, err)
	}
	return exists, nil
}

// PlanArchivedAtRevision reports whether planFile has been removed from its active path and exists
// in completed/ at revision. Both supported date-prefix spellings are checked because plan agents
// may normalize the filename before MovePlanToCompleted commits the archive.
func (s *Service) PlanArchivedAtRevision(revision, planFile string) (bool, error) {
	planFile = s.resolveFilesystemCase(planFile)
	if resolvedDir, err := filepath.EvalSymlinks(filepath.Dir(planFile)); err == nil {
		planFile = filepath.Join(resolvedDir, filepath.Base(planFile))
	}
	activePaths := []string{planFile}
	archivePaths := []string{filepath.Join(filepath.Dir(planFile), "completed", filepath.Base(planFile))}
	if altBase := plan.AltDateBasename(filepath.Base(planFile)); altBase != "" {
		activePaths = append(activePaths, filepath.Join(filepath.Dir(planFile), altBase))
		archivePaths = append(archivePaths, filepath.Join(filepath.Dir(planFile), "completed", altBase))
	}
	for _, path := range activePaths {
		exists, err := s.repo.fileExistsAt(revision, path)
		if err != nil {
			return false, fmt.Errorf("inspect active plan %q at %q: %w", path, revision, err)
		}
		if exists {
			return false, nil
		}
	}
	for _, path := range archivePaths {
		exists, err := s.repo.fileExistsAt(revision, path)
		if err != nil {
			return false, fmt.Errorf("inspect archived plan %q at %q: %w", path, revision, err)
		}
		if exists {
			return true, nil
		}
	}
	return false, nil
}

// ShowFile returns the contents of a regular file at ref without modifying the working tree.
func (s *Service) ShowFile(ref, path string) ([]byte, error) {
	content, err := s.repo.showFile(ref, path)
	if err != nil {
		return nil, fmt.Errorf("show %q at %q: %w", path, ref, err)
	}
	return content, nil
}

// ResolveBaseBranch validates an explicit local base branch or auto-detects main/master.
func (s *Service) ResolveBaseBranch(explicit string) (string, error) {
	if explicit != "" {
		if !s.repo.branchExists(explicit) {
			return "", fmt.Errorf("base branch %q does not exist", explicit)
		}
		return explicit, nil
	}

	for _, name := range []string{"main", "master"} {
		if s.repo.branchExists(name) {
			return name, nil
		}
	}
	return "", errors.New("base branch not found: neither main nor master exists")
}

// MergeBranch merges branch into the currently checked-out branch.
func (s *Service) MergeBranch(branch string) error {
	return s.MergeBranchCommitContext(context.Background(), branch, "refs/heads/"+branch)
}

// MergeBranchContext merges branch into the current branch and honors cancellation.
func (s *Service) MergeBranchContext(ctx context.Context, branch string) error {
	return s.MergeBranchCommitContext(ctx, branch, "refs/heads/"+branch)
}

// MergeBranchCommitContext merges branch and verifies that expectedHead is incorporated into the
// resulting HEAD. A successful Git command that does not satisfy that invariant is rolled back.
func (s *Service) MergeBranchCommitContext(ctx context.Context, branch, expectedHead string) error {
	if err := s.repo.mergeBranch(ctx, branch, expectedHead); err != nil {
		return fmt.Errorf("merge branch %q: %w", branch, err)
	}
	return nil
}

// MergeBranchTipContext merges commit, the tip of branch as the caller read it, into the current
// branch. Unlike MergeBranchCommitContext it merges the commit itself rather than refs/heads/<branch>,
// so commits added to the branch after the caller read its tip are not merged; the merge commit
// message still names the branch.
func (s *Service) MergeBranchTipContext(ctx context.Context, branch, commit string) error {
	if err := s.repo.mergeBranchTip(ctx, branch, commit); err != nil {
		return fmt.Errorf("merge branch %q at %s: %w", branch, commit, err)
	}
	return nil
}

// DeleteBranch safely deletes a fully merged local branch.
func (s *Service) DeleteBranch(name string) error {
	if err := s.repo.deleteBranch(name); err != nil {
		return fmt.Errorf("delete branch %q: %w", name, err)
	}
	return nil
}

// Push pushes branch to origin and configures it as the upstream branch.
func (s *Service) Push(branch string) error {
	return s.PushContext(context.Background(), branch)
}

// PushContext pushes branch to origin, configures its upstream, and honors cancellation.
func (s *Service) PushContext(ctx context.Context, branch string) error {
	if err := s.repo.push(ctx, branch); err != nil {
		return fmt.Errorf("push branch %q: %w", branch, err)
	}
	return nil
}

// MergeState classifies the outcome of MergeRemoteNoCommitContext.
type MergeState string

// merge states reported by MergeRemoteNoCommitContext.
const (
	MergeUpToDate   MergeState = "up_to_date" // HEAD already contains the revision; nothing was started
	MergeClean      MergeState = "clean"      // merge staged without conflicts and left uncommitted
	MergeConflicted MergeState = "conflicted" // merge left in progress with unmerged paths
)

// MergeResult describes a merge started by MergeRemoteNoCommitContext.
type MergeResult struct {
	State     MergeState
	Target    string   // commit the revision resolved to, recorded as MERGE_HEAD unless up to date
	Conflicts []string // sorted repository-relative unmerged paths, only for MergeConflicted
}

// treeEntry identifies one file in a tree or the index by mode and object id.
type treeEntry struct {
	mode   string
	object string
}

// MergeSnapshot records the index of an uncommitted merge: the stage-0 entry of every path the
// merge resolved and the set of paths it left conflicted. The zero value is not a snapshot.
type MergeSnapshot struct {
	entries  map[string]treeEntry
	unmerged map[string]struct{}
}

// FetchContext fetches branch from remote into refs/remotes/<remote>/<branch> through the
// configured vcs command and returns the fetched commit.
func (s *Service) FetchContext(ctx context.Context, remote, branch string) (string, error) {
	sha, err := s.repo.fetchRemoteBranch(ctx, remote, branch)
	if err != nil {
		return "", fmt.Errorf("fetch %s/%s: %w", remote, branch, err)
	}
	return sha, nil
}

// MergeRemoteNoCommitContext merges rev into the current checkout with --no-commit --no-ff, with
// the branch's mergeOptions neutralized. It requires a clean tracked tree and no Git operation in
// progress. Unlike MergeBranchContext it leaves a conflicted merge in place and reports its
// unmerged paths, so the caller can resolve or abort it; any other failure is aborted before the
// error is returned.
func (s *Service) MergeRemoteNoCommitContext(ctx context.Context, rev string) (MergeResult, error) {
	result, err := s.repo.mergeNoCommit(ctx, rev)
	if err != nil {
		return MergeResult{}, fmt.Errorf("merge %q: %w", rev, err)
	}
	return result, nil
}

// StageZeroSnapshot records the index right after MergeRemoteNoCommitContext: the mode and object
// of every non-conflicted entry, and which paths carry conflict stages.
func (s *Service) StageZeroSnapshot() (MergeSnapshot, error) {
	entries, unmerged, err := s.repo.indexEntries()
	if err != nil {
		return MergeSnapshot{}, fmt.Errorf("snapshot merge index: %w", err)
	}
	return MergeSnapshot{entries: entries, unmerged: unmerged}, nil
}

// ChangedOutside reports, sorted, every path outside allowed whose entry in commit's tree differs
// from snapshot, including paths added or removed relative to it. allowed holds repository-relative
// paths such as MergeResult.Conflicts. An empty result proves the commit changed nothing the merge
// had already resolved.
func (s *Service) ChangedOutside(snapshot MergeSnapshot, allowed []string, commit string) ([]string, error) {
	if snapshot.entries == nil {
		return nil, errors.New("compare merge result: empty merge snapshot")
	}
	entries, err := s.repo.treeEntries(commit)
	if err != nil {
		return nil, fmt.Errorf("compare merge result: %w", err)
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, path := range allowed {
		allowedSet[filepath.ToSlash(path)] = struct{}{}
	}
	return differingEntries(snapshot.entries, entries, allowedSet), nil
}

// MergeAbortContext aborts the merge in progress after verifying that the abort discards only
// merge output. git merge --abort resets the index, and it silently drops a staged change whose
// working-tree file matches the index, so any stage-0 entry that differs from snapshot outside the
// paths the merge left conflicted makes it refuse. Git itself refuses when a file the merge changed
// carries unstaged edits; unstaged edits to other files and untracked files are kept.
func (s *Service) MergeAbortContext(ctx context.Context, snapshot MergeSnapshot) error {
	if snapshot.entries == nil {
		return errors.New("abort merge: empty merge snapshot")
	}
	op, err := s.repo.operationInProgress()
	if err != nil {
		return fmt.Errorf("abort merge: %w", err)
	}
	if op != "merge" {
		return errors.New("abort merge: no merge in progress")
	}
	entries, unmerged, err := s.repo.indexEntries()
	if err != nil {
		return fmt.Errorf("abort merge: %w", err)
	}
	changed := differingEntries(snapshot.entries, entries, snapshot.unmerged)
	for path := range unmerged {
		if _, ok := snapshot.unmerged[path]; !ok {
			changed = append(changed, path)
		}
	}
	if len(changed) > 0 {
		slices.Sort(changed)
		changed = slices.Compact(changed)
		return fmt.Errorf("refuse to abort merge: staged changes not produced by the merge would be discarded: %s",
			strings.Join(changed, ", "))
	}
	if err := s.repo.mergeAbort(ctx); err != nil {
		return fmt.Errorf("abort merge: %w", err)
	}
	return nil
}

// AbortCleanMergeContext aborts the merge in progress without a snapshot comparison. It is only
// safe for a merge MergeRemoteNoCommitContext just started on its required clean tree, before
// anything else touched the index, when StageZeroSnapshot could not record the merge's result.
func (s *Service) AbortCleanMergeContext(ctx context.Context) error {
	op, err := s.repo.operationInProgress()
	if err != nil {
		return fmt.Errorf("abort merge: %w", err)
	}
	if op != "merge" {
		return errors.New("abort merge: no merge in progress")
	}
	if err := s.repo.mergeAbort(ctx); err != nil {
		return fmt.Errorf("abort merge: %w", err)
	}
	return nil
}

// RestoreHeadContext moves the current branch back to sha, an ancestor of HEAD, with
// git reset --keep. It refuses while a Git operation is in progress (use MergeAbortContext for an
// uncommitted merge), and Git refuses when a file with local changes differs between HEAD and sha,
// so local changes are either kept or the restore fails; commits after sha are dropped.
func (s *Service) RestoreHeadContext(ctx context.Context, sha string) error {
	if sha == "" || strings.HasPrefix(sha, "-") {
		return fmt.Errorf("restore HEAD: invalid commit %q", sha)
	}
	op, err := s.repo.operationInProgress()
	if err != nil {
		return fmt.Errorf("restore HEAD to %s: %w", sha, err)
	}
	if op != "" {
		return fmt.Errorf("restore HEAD to %s: refuse while a %s is in progress", sha, op)
	}
	ancestor, err := s.repo.isAncestor(ctx, sha, "HEAD")
	if err != nil {
		return fmt.Errorf("restore HEAD to %s: %w", sha, err)
	}
	if !ancestor {
		return fmt.Errorf("restore HEAD to %s: not an ancestor of HEAD", sha)
	}
	if err := s.repo.resetKeep(ctx, sha); err != nil {
		return fmt.Errorf("restore HEAD to %s: %w", sha, err)
	}
	return nil
}

// OperationInProgress names the unfinished Git operation in this checkout, such as "merge" while
// MERGE_HEAD exists, or returns an empty string when there is none.
func (s *Service) OperationInProgress() (string, error) {
	op, err := s.repo.operationInProgress()
	if err != nil {
		return "", fmt.Errorf("operation in progress: %w", err)
	}
	return op, nil
}

// CommitMergeContext commits the merge in progress with message and the configured trailer. It
// refuses when no merge is in progress or the index still carries conflict stages, so it can only
// record a merge whose every path is resolved.
func (s *Service) CommitMergeContext(ctx context.Context, message string) error {
	op, err := s.repo.operationInProgress()
	if err != nil {
		return fmt.Errorf("commit merge: %w", err)
	}
	if op != "merge" {
		return errors.New("commit merge: no merge in progress")
	}
	_, unmerged, err := s.repo.indexEntries()
	if err != nil {
		return fmt.Errorf("commit merge: %w", err)
	}
	if len(unmerged) > 0 {
		return fmt.Errorf("commit merge: unresolved paths: %s", strings.Join(slices.Sorted(maps.Keys(unmerged)), ", "))
	}
	if err := s.repo.commitMerge(ctx, s.appendTrailer(message)); err != nil {
		return fmt.Errorf("commit merge: %w", err)
	}
	return nil
}

// CommitParents returns the parents of commit in order: the first parent, then any merged ones.
func (s *Service) CommitParents(commit string) ([]string, error) {
	parents, err := s.repo.commitParents(commit)
	if err != nil {
		return nil, fmt.Errorf("commit parents: %w", err)
	}
	return parents, nil
}

// differingEntries returns the paths outside allowed whose entry is present in only one of want
// and got or differs between them, sorted.
func differingEntries(want, got map[string]treeEntry, allowed map[string]struct{}) []string {
	var changed []string
	for path, entry := range want {
		if _, ok := allowed[path]; ok {
			continue
		}
		if other, ok := got[path]; !ok || other != entry {
			changed = append(changed, path)
		}
	}
	for path := range got {
		if _, ok := allowed[path]; ok {
			continue
		}
		if _, ok := want[path]; !ok {
			changed = append(changed, path)
		}
	}
	slices.Sort(changed)
	return changed
}

// Worktrees returns every registered worktree. Git lists the primary worktree first.
func (s *Service) Worktrees() ([]Worktree, error) {
	worktrees, err := s.repo.worktrees()
	if err != nil {
		return nil, fmt.Errorf("list worktrees: %w", err)
	}
	return worktrees, nil
}

// RemoveWorktreeSafe removes a clean registered worktree without forcing deletion.
func (s *Service) RemoveWorktreeSafe(path string) error {
	if err := s.repo.removeWorktreeSafe(path); err != nil {
		return fmt.Errorf("remove clean worktree: %w", err)
	}
	return nil
}

// EffectiveBranchName returns branchOverride when set, otherwise derives the branch name from
// planFile after resolving its actual on-disk filename case. Keeping this consistent with
// worktree creation ensures progress paths and resume validation use the branch Git created.
func (s *Service) EffectiveBranchName(planFile, branchOverride string) string {
	if branchOverride != "" {
		return branchOverride
	}
	return plan.ExtractBranchName(s.resolveFilesystemCase(planFile))
}

// ValidatePlanChain verifies repository-dependent chain invariants before any plan branch is
// created. The CLI's filesystem validation cannot tell whether an untracked plan is ignored or
// whether a derived name is a valid literal Git branch.
func (s *Service) ValidatePlanChain(planFiles []string) error {
	for _, planFile := range planFiles {
		resolved := s.resolveFilesystemCase(planFile)
		if err := s.validateWorktreePlanFile(resolved); err != nil {
			return fmt.Errorf("validate plan chain entry %q: %w", planFile, err)
		}
		branchName := s.EffectiveBranchName(resolved, "")
		if err := s.repo.validateBranchName(branchName); err != nil {
			return fmt.Errorf("invalid plan branch %q for %q: %w", branchName, planFile, err)
		}
	}
	return nil
}

// ValidatePlanFile verifies that a plan is a regular, repository-contained path that Git can
// carry. It is used again inside a prepared worktree so a tree-entry substitution cannot reach the
// plan parser.
func (s *Service) ValidatePlanFile(planFile string) error {
	return s.validateWorktreePlanFile(planFile)
}

// inspectPlanChanges returns dirty files other than the plan and whether the plan itself changed.
func (s *Service) inspectPlanChanges(planFile string) ([]string, bool, error) {
	dirtyFiles, err := s.repo.hasChangesOtherThan(planFile)
	if err != nil {
		return nil, false, fmt.Errorf("check uncommitted files: %w", err)
	}
	planHasChanges, err := s.repo.fileHasChanges(planFile)
	if err != nil {
		return nil, false, fmt.Errorf("check plan file status: %w", err)
	}
	return dirtyFiles, planHasChanges, nil
}

func (s *Service) inspectPlanChainChanges(planFiles []string) ([]string, []string, error) {
	dirtyFiles, err := s.repo.hasChangesOtherThan(planFiles...)
	if err != nil {
		return nil, nil, fmt.Errorf("check uncommitted files: %w", err)
	}
	changedPlans := make([]string, 0, len(planFiles))
	for _, planFile := range planFiles {
		changed, changeErr := s.repo.fileHasChanges(planFile)
		if changeErr != nil {
			return nil, nil, fmt.Errorf("check plan file status %q: %w", planFile, changeErr)
		}
		if changed {
			changedPlans = append(changedPlans, planFile)
		}
	}
	return dirtyFiles, changedPlans, nil
}

// validateWorktreePlanFile rejects plans that cannot be carried into the new worktree.
// In particular, ignored untracked files and paths outside the repository must fail before
// --commit is allowed to mutate the source checkout.
func (s *Service) validateWorktreePlanFile(planFile string) error {
	if !filepath.IsAbs(planFile) {
		planFile = filepath.Join(s.repo.root(), planFile)
	}
	planFile = s.resolveFilesystemCase(planFile)
	info, err := os.Lstat(planFile)
	if err != nil {
		return fmt.Errorf("inspect plan file %q: %w", planFile, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("plan file %q is not a regular file", planFile)
	}

	changed, err := s.repo.fileHasChanges(planFile)
	if err != nil {
		return fmt.Errorf("validate plan file %q: %w", planFile, err)
	}
	if changed {
		return nil
	}
	tracked, err := s.repo.fileTracked(planFile)
	if err != nil {
		return fmt.Errorf("check tracked plan file %q: %w", planFile, err)
	}
	if !tracked {
		return fmt.Errorf("plan file %q is ignored or otherwise unavailable to Git", planFile)
	}
	return nil
}

// prepareBranchPlan validates the non-worktree branch-creation path.
func (s *Service) prepareBranchPlan(planFile, defaultBranch, branchOverride string) (string, bool, error) {
	currentBranch, err := s.repo.currentBranch()
	if err != nil {
		return "", false, fmt.Errorf("check current branch: %w", err)
	}
	if !s.matchesDefaultBranch(currentBranch, defaultBranch) {
		return "", false, nil // already on feature branch, caller should skip
	}

	branchName := s.EffectiveBranchName(planFile, branchOverride)
	dirtyFiles, planHasChanges, err := s.inspectPlanChanges(planFile)
	if err != nil {
		return "", false, err
	}
	if len(dirtyFiles) > 0 {
		fileList := s.formatDirtyFiles(dirtyFiles)
		return "", false, fmt.Errorf("cannot create branch %q: worktree has uncommitted changes\n\n"+
			"uncommitted files:\n%s\n\n"+
			"loopai needs to create a feature branch from %s to isolate plan work.\n\n"+
			"options:\n"+
			"  git stash && loopai %s && git stash pop   # stash changes temporarily\n"+
			"  git commit -am \"wip\"                       # commit changes first\n"+
			"  loopai --review                            # skip branch creation (review-only mode)",
			branchName, fileList, currentBranch, planFile)
	}
	return branchName, planHasChanges, nil
}

// prepareWorktreePlan validates worktree creation from the current HEAD.
func (s *Service) prepareWorktreePlan(planFile, branchOverride string) (string, bool, error) {
	currentBranch, err := s.repo.currentBranch()
	if err != nil {
		return "", false, fmt.Errorf("check current branch: %w", err)
	}
	branchName := s.EffectiveBranchName(planFile, branchOverride)
	if currentBranch == branchName {
		return "", false, fmt.Errorf("plan branch %q is already checked out here; switch to the source branch or run without --worktree", branchName)
	}
	dirtyFiles, planHasChanges, err := s.inspectPlanChanges(planFile)
	if err != nil {
		return "", false, err
	}
	if len(dirtyFiles) > 0 {
		// git worktree add checks out a commit, so unrelated source-checkout changes never reach
		// the worktree; an uncommitted selected plan is copied separately. the archive commit that
		// later runs in this checkout is pathspec-restricted and refuses to overwrite an existing
		// completed/ copy, so these files stay untouched. a detached run archives on its own
		// branch instead and never commits here.
		s.log.Printf("warning: source checkout has uncommitted files not copied into the worktree\n"+
			"an uncommitted selected plan is copied separately\n\n"+
			"uncommitted files:\n%s\n", s.formatDirtyFiles(dirtyFiles))
	}
	return branchName, planHasChanges, nil
}

// CreateBranchForPlan creates or switches to a feature branch for plan execution.
// If already on a feature branch (not the default branch), returns nil immediately.
// If on the default branch, extracts branch name from plan file and creates/switches to it.
// If plan file has uncommitted changes and is the only dirty file, auto-commits it.
// defaultBranch is the resolved default branch name (e.g. "main", "develop").
// branchOverride, when non-empty, is used directly instead of deriving the name from planFile.
func (s *Service) CreateBranchForPlan(planFile, defaultBranch, branchOverride string) error {
	planFile = s.resolveFilesystemCase(planFile)
	branchName, planHasChanges, err := s.prepareBranchPlan(planFile, defaultBranch, branchOverride)
	if err != nil {
		return err
	}
	if branchName == "" {
		return nil // already on feature branch
	}

	// create or switch to branch
	if s.repo.branchExists(branchName) {
		s.log.Printf("switching to existing branch: %s\n", branchName)
		if err := s.repo.checkoutBranch(branchName); err != nil {
			return fmt.Errorf("checkout branch %s: %w", branchName, err)
		}
	} else {
		s.log.Printf("creating branch: %s\n", branchName)
		if err := s.repo.createBranch(branchName); err != nil {
			return fmt.Errorf("create branch %s: %w", branchName, err)
		}
	}

	// auto-commit plan file if it was the only uncommitted file
	if planHasChanges {
		s.log.Printf("committing plan file: %s\n", filepath.Base(planFile))
		if err := s.repo.add(planFile); err != nil {
			return fmt.Errorf("stage plan file: %w", err)
		}
		if err := s.repo.commit(s.appendTrailer("add plan: " + branchName)); err != nil {
			return fmt.Errorf("commit plan file: %w", err)
		}
	}

	return nil
}

// CreateBranchForPlanFromCurrentHEADContext creates or reuses a chained plan branch from the
// currently checked-out plan branch. Unlike CreateBranchForPlan, it intentionally does not skip
// when HEAD is already on a feature branch. Chained plan phases must commit everything before the
// hand-off, so any dirty state is rejected rather than auto-committed onto the successor branch.
func (s *Service) CreateBranchForPlanFromCurrentHEADContext(
	ctx context.Context, planFile, branchOverride string,
) error {
	return s.createBranchForPlanFromCurrentHEADContext(ctx, planFile, branchOverride, "", nil)
}

// CreateBranchForPlanChainContext creates the first non-worktree chain branch from the current
// HEAD even when the source checkout is already on a feature branch. The listed plan files are the
// only dirty paths allowed and are committed together on the new chain branch.
func (s *Service) CreateBranchForPlanChainContext(
	ctx context.Context, planFile, branchOverride string, chainPlanFiles []string,
) error {
	return s.createBranchForPlanFromCurrentHEADContext(ctx, planFile, branchOverride, "", chainPlanFiles)
}

// CreateBranchForPlanChainFromExpectedHEADContext retries preparation of the first non-worktree
// chain member against the immutable source tip captured before any checkout. It also repairs the
// crash window where an existing plan branch was checked out but not yet synchronized.
func (s *Service) CreateBranchForPlanChainFromExpectedHEADContext(
	ctx context.Context, planFile, branchOverride, expectedHead string, chainPlanFiles []string,
) error {
	return s.createBranchForPlanFromExpectedHEADContext(
		ctx, planFile, branchOverride, expectedHead, chainPlanFiles,
	)
}

// CreateBranchForPlanFromExpectedHEADContext creates a successor branch only when the checkout is
// still at the immutable predecessor tip captured by the chain coordinator.
func (s *Service) CreateBranchForPlanFromExpectedHEADContext(
	ctx context.Context, planFile, branchOverride, expectedHead string,
) error {
	return s.createBranchForPlanFromExpectedHEADContext(ctx, planFile, branchOverride, expectedHead, nil)
}

func (s *Service) createBranchForPlanFromExpectedHEADContext(
	ctx context.Context, planFile, branchOverride, expectedHead string, chainPlanFiles []string,
) error {
	planFile = s.resolveFilesystemCase(planFile)
	branchName := s.EffectiveBranchName(planFile, branchOverride)
	currentBranch, err := s.repo.currentBranch()
	if err != nil {
		return fmt.Errorf("identify current branch before recovering chained plan %q: %w", branchName, err)
	}
	if currentBranch == branchName || (currentBranch != "" && strings.EqualFold(currentBranch, branchName)) {
		return s.finishInterruptedChainedBranchPreparation(
			ctx, branchName, expectedHead, chainPlanFiles,
		)
	}
	return s.createBranchForPlanFromCurrentHEADContext(
		ctx, planFile, branchOverride, expectedHead, chainPlanFiles,
	)
}

func (s *Service) finishInterruptedChainedBranchPreparation(
	ctx context.Context, branchName, expectedHead string, chainPlanFiles []string,
) error {
	if expectedHead == "" {
		return fmt.Errorf("recover chained plan branch %q: saved start tip is missing", branchName)
	}
	changedPlans, err := s.validateChainedBranchDirtyState(branchName, chainPlanFiles)
	if err != nil {
		return err
	}
	containsStart, err := s.repo.isAncestor(ctx, expectedHead, "HEAD")
	if err != nil {
		return fmt.Errorf("recover chained plan branch %q: validate saved start tip: %w", branchName, err)
	}
	if !containsStart {
		if err := s.repo.mergeRevision(ctx, expectedHead, expectedHead); err != nil {
			return fmt.Errorf("recover chained plan branch %q: merge saved start tip: %w", branchName, err)
		}
	}
	return s.commitChangedChainPlans(branchName, changedPlans)
}

func (s *Service) createBranchForPlanFromCurrentHEADContext(
	ctx context.Context, planFile, branchOverride, expectedHead string, chainPlanFiles []string,
) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("start chained plan branch: %w", err)
	}
	planFile = s.resolveFilesystemCase(planFile)
	branchName := s.EffectiveBranchName(planFile, branchOverride)
	changedPlans, currentBranch, startCommit, err := s.prepareChainedBranchSource(
		branchName, expectedHead, chainPlanFiles,
	)
	if err != nil {
		return err
	}
	reusingBranch := s.repo.branchExists(branchName)
	var planSnapshots []planFileSnapshot
	var sourceIndex indexSnapshot
	if reusingBranch && len(chainPlanFiles) > 0 {
		planSnapshots, err = s.snapshotPlanFiles(chainPlanFiles)
		if err != nil {
			return fmt.Errorf("snapshot chain plans before reusing branch %q: %w", branchName, err)
		}
		sourceIndex, err = s.repo.snapshotIndex()
		if err != nil {
			return fmt.Errorf("snapshot Git index before reusing branch %q: %w", branchName, err)
		}
		if err = s.cleanPlanSnapshotPaths(planSnapshots); err != nil {
			restoreErr := s.restorePlanSnapshotsAndIndex(planSnapshots, sourceIndex)
			return errors.Join(fmt.Errorf("prepare chain plans for branch reuse %q: %w", branchName, err), restoreErr)
		}
	}
	if switchErr := s.switchToChainedPlanBranch(ctx, branchName, currentBranch, startCommit); switchErr != nil {
		if reusingBranch {
			restoreErr := s.restorePlanSnapshotsAndIndex(planSnapshots, sourceIndex)
			return errors.Join(switchErr, restoreErr)
		}
		return switchErr
	}
	if reusingBranch && len(planSnapshots) > 0 {
		var restoredPlans []string
		restoredPlans, err = s.restorePlanSnapshots(planSnapshots)
		if err != nil {
			return s.rollbackReusedChainedBranch(currentBranch, startCommit, planSnapshots, sourceIndex,
				fmt.Errorf("restore chain plans on reused branch %q: %w", branchName, err))
		}
		// Checkout can carry a dirty or untracked source plan onto the reused branch
		// byte-for-byte. Keep those source changes even when no snapshot rewrite was needed;
		// commitChangedChainPlans asks Git which candidates still differ from the new HEAD.
		changedPlans = append(changedPlans, restoredPlans...)
	}
	if err = s.commitChangedChainPlans(branchName, changedPlans); err != nil && reusingBranch {
		return s.rollbackReusedChainedBranch(currentBranch, startCommit, planSnapshots, sourceIndex, err)
	}
	return err
}

type planFileSnapshot struct {
	path string
	data []byte
	mode os.FileMode
}

func (s *Service) snapshotPlanFiles(planFiles []string) ([]planFileSnapshot, error) {
	snapshots := make([]planFileSnapshot, 0, len(planFiles))
	for _, planFile := range planFiles {
		path := s.resolveFilesystemCase(planFile)
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			path = resolved
		}
		info, err := os.Lstat(path)
		if err != nil {
			return nil, fmt.Errorf("inspect plan file %q: %w", path, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("plan file %q is not a regular file", path)
		}
		data, err := os.ReadFile(path) //nolint:gosec // validated repository plan path
		if err != nil {
			return nil, fmt.Errorf("read plan file %q: %w", path, err)
		}
		snapshots = append(snapshots, planFileSnapshot{path: path, data: data, mode: info.Mode()})
	}
	return snapshots, nil
}

func (s *Service) restorePlanSnapshots(snapshots []planFileSnapshot) ([]string, error) {
	changedPlans := make([]string, 0, len(snapshots))
	for _, snapshot := range snapshots {
		relPath, err := filepath.Rel(s.repo.root(), snapshot.path)
		if err != nil || filepath.IsAbs(relPath) || relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("plan file escapes repository root: %s", snapshot.path)
		}
		dstDir, err := mkdirAllNoSymlinks(s.repo.root(), filepath.Dir(relPath))
		if err != nil {
			return nil, err
		}
		dstPath := filepath.Join(dstDir, filepath.Base(relPath))
		if err := validateCopyDestination(dstPath); err != nil {
			return nil, err
		}
		current, readErr := os.ReadFile(dstPath) //nolint:gosec // root-contained path validated above
		if readErr == nil {
			info, statErr := os.Lstat(dstPath)
			if statErr != nil {
				return nil, fmt.Errorf("inspect destination plan %q: %w", dstPath, statErr)
			}
			if bytes.Equal(current, snapshot.data) && info.Mode().Perm() == snapshot.mode.Perm() {
				continue
			}
		} else if !os.IsNotExist(readErr) {
			return nil, fmt.Errorf("read destination plan %q: %w", dstPath, readErr)
		}
		if err := writeFileReplacing(snapshot.data, snapshot.mode.Perm(), dstDir, dstPath); err != nil {
			return nil, err
		}
		changedPlans = append(changedPlans, dstPath)
	}
	return changedPlans, nil
}

// cleanPlanSnapshotPaths makes a branch checkout possible when a reused branch has different
// versions of initially dirty plan inputs. The caller owns snapshots of both file contents and the
// index and must restore them on failure.
func (s *Service) cleanPlanSnapshotPaths(snapshots []planFileSnapshot) error {
	for _, snapshot := range snapshots {
		tracked, err := s.repo.fileTracked(snapshot.path)
		if err != nil {
			return fmt.Errorf("check tracked plan file %q: %w", snapshot.path, err)
		}
		if tracked {
			if err = s.repo.restoreFile(snapshot.path); err != nil {
				return fmt.Errorf("temporarily restore plan file %q: %w", snapshot.path, err)
			}
			continue
		}
		if err = os.Remove(snapshot.path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("temporarily remove untracked plan file %q: %w", snapshot.path, err)
		}
	}
	return nil
}

func (s *Service) restorePlanSnapshotsAndIndex(snapshots []planFileSnapshot, sourceIndex indexSnapshot) error {
	_, filesErr := s.restorePlanSnapshots(snapshots)
	return errors.Join(filesErr, sourceIndex.restore())
}

func (s *Service) rollbackReusedChainedBranch(
	currentBranch, startCommit string, snapshots []planFileSnapshot, sourceIndex indexSnapshot, cause error,
) error {
	cleanErr := s.cleanPlanSnapshotPaths(snapshots)
	restoreBranchErr := s.restoreChainedPlanSource(currentBranch, startCommit, cause)
	restorePlansErr := s.restorePlanSnapshotsAndIndex(snapshots, sourceIndex)
	return errors.Join(restoreBranchErr, cleanErr, restorePlansErr)
}

func (s *Service) prepareChainedBranchSource(
	branchName, expectedHead string, chainPlanFiles []string,
) ([]string, string, string, error) {
	if branchName == "" {
		return nil, "", "", errors.New("plan branch name is empty")
	}
	if err := s.repo.validateBranchName(branchName); err != nil {
		return nil, "", "", fmt.Errorf("invalid plan branch %q: %w", branchName, err)
	}
	changedPlans, err := s.validateChainedBranchDirtyState(branchName, chainPlanFiles)
	if err != nil {
		return nil, "", "", err
	}
	currentBranch, err := s.repo.currentBranch()
	if err != nil {
		return nil, "", "", fmt.Errorf("identify current branch before starting chained plan %q: %w", branchName, err)
	}
	if currentBranch == branchName || (currentBranch != "" && strings.EqualFold(currentBranch, branchName)) {
		return nil, "", "", fmt.Errorf("cannot start chained plan branch %q: previous and next plans resolve to the same branch", branchName)
	}
	startCommit, err := s.repo.headHash()
	if err != nil {
		return nil, "", "", fmt.Errorf("identify current HEAD before starting chained plan %q: %w", branchName, err)
	}
	if expectedHead != "" && startCommit != expectedHead {
		return nil, "", "", fmt.Errorf("cannot start chained plan branch %q: previous plan tip changed from %s to %s", branchName, expectedHead, startCommit)
	}
	return changedPlans, currentBranch, startCommit, nil
}

func (s *Service) validateChainedBranchDirtyState(branchName string, chainPlanFiles []string) ([]string, error) {
	if len(chainPlanFiles) == 0 {
		dirty, err := s.repo.isDirtyAll()
		if err != nil {
			return nil, fmt.Errorf("check working tree before starting chained plan %q: %w", branchName, err)
		}
		if dirty {
			return nil, fmt.Errorf("cannot start chained plan branch %q: working tree has uncommitted changes; each plan must leave a clean tree before the next plan starts", branchName)
		}
		return nil, nil
	}
	resolvedPlans := make([]string, 0, len(chainPlanFiles))
	for _, path := range chainPlanFiles {
		resolvedPlans = append(resolvedPlans, s.resolveFilesystemCase(path))
	}
	dirtyFiles, changedPlans, err := s.inspectPlanChainChanges(resolvedPlans)
	if err != nil {
		return nil, err
	}
	if len(dirtyFiles) > 0 {
		return nil, fmt.Errorf("cannot start chained plan branch %q: working tree has uncommitted changes outside the plan chain\n\nuncommitted files:\n%s",
			branchName, s.formatDirtyFiles(dirtyFiles))
	}
	return changedPlans, nil
}

func (s *Service) switchToChainedPlanBranch(
	ctx context.Context, branchName, currentBranch, startCommit string,
) error {
	if !s.repo.branchExists(branchName) {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("start chained plan branch: %w", err)
		}
		s.log.Printf("creating chained plan branch: %s (from current HEAD)\n", branchName)
		if err := s.repo.createBranch(branchName); err != nil {
			return fmt.Errorf("create chained plan branch %s: %w", branchName, err)
		}
		return nil
	}
	startRef := "current HEAD"
	if currentBranch != "" {
		startRef = "refs/heads/" + currentBranch
	}
	if err := s.validateExistingPlanBranchAt(ctx, branchName, startCommit, startRef); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("start chained plan branch: %w", err)
	}
	s.log.Printf("switching to existing chained plan branch: %s\n", branchName)
	if err := s.repo.checkoutBranch(branchName); err != nil {
		return fmt.Errorf("checkout chained plan branch %s: %w", branchName, err)
	}
	containsStart, err := s.repo.isAncestor(ctx, startCommit, "HEAD")
	if err != nil {
		return s.restoreChainedPlanSource(currentBranch, startCommit,
			fmt.Errorf("check chained plan branch %q against previous plan tip: %w", branchName, err))
	}
	if containsStart {
		return nil
	}
	if err := s.repo.mergeRevision(ctx, startCommit, startCommit); err != nil {
		return s.restoreChainedPlanSource(currentBranch, startCommit,
			fmt.Errorf("merge previous plan tip into chained plan branch %q: %w", branchName, err))
	}
	return nil
}

func (s *Service) restoreChainedPlanSource(currentBranch, startCommit string, cause error) error {
	target := currentBranch
	if target == "" {
		target = startCommit
	}
	if err := s.repo.checkoutBranch(target); err != nil {
		return errors.Join(cause, fmt.Errorf("restore chained plan source %q: %w", target, err))
	}
	return cause
}

// ResumePlanChainBranchContext switches to an already-created successor branch and verifies that
// it still contains the immutable completed predecessor tip. Dirty state is accepted only when the
// target branch is already checked out, matching ordinary interrupted non-worktree resume behavior.
func (s *Service) ResumePlanChainBranchContext(ctx context.Context, branch, predecessorTip string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("resume chained plan branch: %w", err)
	}
	if !s.repo.branchExists(branch) {
		return fmt.Errorf("resume chained plan branch %q: branch does not exist", branch)
	}
	current, err := s.repo.currentBranch()
	if err != nil {
		return fmt.Errorf("identify current branch before resuming chained plan %q: %w", branch, err)
	}
	startCommit, err := s.repo.headHash()
	if err != nil {
		return fmt.Errorf("identify current HEAD before resuming chained plan %q: %w", branch, err)
	}
	switched := current != branch
	if switched {
		dirty, dirtyErr := s.repo.isDirtyAll()
		if dirtyErr != nil {
			return fmt.Errorf("check working tree before resuming chained plan %q: %w", branch, dirtyErr)
		}
		if dirty {
			return fmt.Errorf("cannot resume chained plan branch %q from another branch with uncommitted changes", branch)
		}
		if checkoutErr := s.repo.checkoutBranch(branch); checkoutErr != nil {
			return fmt.Errorf("checkout chained plan branch %q for resume: %w", branch, checkoutErr)
		}
	}
	contains, err := s.repo.isAncestor(ctx, predecessorTip, "HEAD")
	if err != nil {
		cause := fmt.Errorf("validate resumed chained plan branch %q: %w", branch, err)
		if switched {
			return s.restoreChainedPlanSource(current, startCommit, cause)
		}
		return cause
	}
	if !contains {
		cause := fmt.Errorf("cannot resume chained plan branch %q: HEAD does not contain predecessor tip %s", branch, predecessorTip)
		if switched {
			return s.restoreChainedPlanSource(current, startCommit, cause)
		}
		return cause
	}
	return nil
}

// ResumeFirstPlanChainBranchContext resumes an interrupted first non-worktree member. If branch is
// already checked out, dirty chain-plan inputs are accepted and committed so a crash during initial
// branch preparation can finish safely; unrelated dirty files remain an error.
func (s *Service) ResumeFirstPlanChainBranchContext(
	ctx context.Context, branch string, chainPlanFiles []string, preparedTip string,
) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("resume first chained plan branch: %w", err)
	}
	if !s.repo.branchExists(branch) {
		return fmt.Errorf("resume first chained plan branch %q: branch does not exist", branch)
	}
	current, err := s.repo.currentBranch()
	if err != nil {
		return fmt.Errorf("identify current branch before resuming first chained plan %q: %w", branch, err)
	}
	if preparedTip != "" {
		return s.resumePreparedPlanChainBranch(ctx, branch, current, preparedTip)
	}
	if current != branch && (current == "" || !strings.EqualFold(current, branch)) {
		dirty, dirtyErr := s.repo.isDirtyAll()
		if dirtyErr != nil {
			return fmt.Errorf("check working tree before resuming first chained plan %q: %w", branch, dirtyErr)
		}
		if dirty {
			return fmt.Errorf("cannot resume first chained plan branch %q from another branch with uncommitted changes", branch)
		}
		if checkoutErr := s.repo.checkoutBranch(branch); checkoutErr != nil {
			return fmt.Errorf("checkout first chained plan branch %q for resume: %w", branch, checkoutErr)
		}
	}
	changedPlans, err := s.validateChainedBranchDirtyState(branch, chainPlanFiles)
	if err != nil {
		return err
	}
	return s.commitChangedChainPlans(branch, changedPlans)
}

func (s *Service) resumePreparedPlanChainBranch(
	ctx context.Context, branch, current, preparedTip string,
) error {
	if current != branch && (current == "" || !strings.EqualFold(current, branch)) {
		dirty, err := s.repo.isDirtyAll()
		if err != nil {
			return fmt.Errorf("check working tree before resuming prepared chain branch %q: %w", branch, err)
		}
		if dirty {
			return fmt.Errorf("cannot resume prepared chain branch %q from another branch with uncommitted changes", branch)
		}
		if err := s.repo.checkoutBranch(branch); err != nil {
			return fmt.Errorf("checkout prepared chain branch %q for resume: %w", branch, err)
		}
	}
	contains, err := s.repo.isAncestor(ctx, preparedTip, "HEAD")
	if err != nil {
		return fmt.Errorf("validate prepared chain branch %q: %w", branch, err)
	}
	if !contains {
		return fmt.Errorf("cannot resume prepared chain branch %q: HEAD does not contain saved prepared tip %s", branch, preparedTip)
	}
	return nil
}

func (s *Service) commitChangedChainPlans(branchName string, changedPlans []string) error {
	committablePlans := make([]string, 0, len(changedPlans))
	seen := make(map[string]struct{}, len(changedPlans))
	for _, changedPlan := range changedPlans {
		if _, exists := seen[changedPlan]; exists {
			continue
		}
		seen[changedPlan] = struct{}{}
		if err := s.repo.add(changedPlan); err != nil {
			return fmt.Errorf("stage chain plan file %q: %w", changedPlan, err)
		}
		changed, err := s.repo.fileHasChanges(changedPlan)
		if err != nil {
			return fmt.Errorf("check staged chain plan file %q: %w", changedPlan, err)
		}
		if changed {
			committablePlans = append(committablePlans, changedPlan)
		}
	}
	if len(committablePlans) == 0 {
		return nil
	}
	if err := s.repo.commitFiles(s.appendTrailer("add plan chain: "+branchName), committablePlans...); err != nil {
		return fmt.Errorf("commit chain plan files: %w", err)
	}
	return nil
}

// CreateWorktreeForPlan creates an isolated git worktree for plan execution from the current HEAD.
// It derives the branch name from the plan file and creates the worktree at
// .loopai/worktrees/<branch>.
// returns (worktree path, planNeedsCommit, error). when planNeedsCommit is true the caller
// must commit the plan file in the worktree context (via CommitPlanFile on the worktree's
// git service) so the commit lands on the feature branch rather than the default branch.
// branchOverride, when non-empty, is used directly instead of deriving the name from planFile.
func (s *Service) CreateWorktreeForPlan(planFile, branchOverride string) (string, bool, error) {
	return s.CreateWorktreeForPlanContext(context.Background(), planFile, branchOverride)
}

// CreateWorktreeForPlanContext is CreateWorktreeForPlan with caller cancellation.
func (s *Service) CreateWorktreeForPlanContext(
	ctx context.Context, planFile, branchOverride string,
) (string, bool, error) {
	return s.createWorktreeForPlan(ctx, planFile, branchOverride, "", "", nil, false)
}

// CreateWorktreeForPlanFromRefContext creates a plan worktree whose new branch starts at
// startRef. An empty startRef preserves CreateWorktreeForPlanContext's current-HEAD behavior.
// Existing plan branches are synchronized with startRef before they are reused.
func (s *Service) CreateWorktreeForPlanFromRefContext(
	ctx context.Context, planFile, branchOverride, startRef string,
) (string, bool, error) {
	return s.createWorktreeForPlan(ctx, planFile, branchOverride, "", startRef, nil, false)
}

// CreateWorktreeForPlanAfterAutoCommit creates a plan worktree after sourceHeadBefore was
// auto-committed. An existing plan branch that contained the previous source HEAD is brought
// forward by merging the new source commit after the worktree is created.
func (s *Service) CreateWorktreeForPlanAfterAutoCommit(
	ctx context.Context, planFile, branchOverride, sourceHeadBefore string,
) (string, bool, error) {
	if sourceHeadBefore == "" {
		return "", false, errors.New("source HEAD before auto-commit is empty")
	}
	return s.createWorktreeForPlan(ctx, planFile, branchOverride, sourceHeadBefore, "", nil, false)
}

// CreateWorktreeForPlanChainContext creates a chain worktree while treating every listed plan as
// an allowed source-checkout change. The first worktree carries all changed plans into the stacked
// branch; successors preserve the predecessor's committed copy when it already exists.
func (s *Service) CreateWorktreeForPlanChainContext(
	ctx context.Context, planFile, branchOverride, startRef string, chainPlanFiles []string,
) (string, bool, error) {
	return s.createWorktreeForPlan(ctx, planFile, branchOverride, "", startRef, chainPlanFiles, false)
}

// CreateWorktreeForResumedPlanChainContext recreates a removed first-member worktree without
// replacing or resurrecting plan state already committed on its fully prepared branch.
func (s *Service) CreateWorktreeForResumedPlanChainContext(
	ctx context.Context, planFile, branchOverride, startRef, preparedTip string, chainPlanFiles []string,
) (string, bool, error) {
	return s.createWorktreeForPlan(ctx, planFile, branchOverride, preparedTip, startRef, chainPlanFiles, true)
}

func (s *Service) createWorktreeForPlan(
	ctx context.Context, planFile, branchOverride, existingBranchAncestor, startRef string,
	chainPlanFiles []string, preserveExistingChainPlans bool,
) (string, bool, error) {
	planFile = s.resolveFilesystemCase(planFile)
	startCommit, err := s.resolveWorktreeStartCommit(startRef)
	if err != nil {
		return "", false, err
	}

	// prune stale worktree entries first
	if pruneErr := s.repo.pruneWorktrees(); pruneErr != nil {
		s.log.Printf("warning: prune worktrees: %v\n", pruneErr)
	}

	branchName := s.EffectiveBranchName(planFile, branchOverride)
	if validateErr := s.validatePreparedPlanChainBranch(
		ctx, branchName, existingBranchAncestor, preserveExistingChainPlans,
	); validateErr != nil {
		return "", false, validateErr
	}

	validationAncestor := existingBranchAncestor
	if validationAncestor == "" {
		validationAncestor = startCommit
	}
	if preflightErr := s.preflightWorktreeForPlan(ctx, planFile, branchOverride, validationAncestor, startRef); preflightErr != nil {
		return "", false, preflightErr
	}
	wtPath := filepath.Join(s.repo.root(), ".loopai", "worktrees", branchName)

	planHasChanges, changedChainPlans, err := s.inspectWorktreePlanChanges(
		planFile, branchOverride, chainPlanFiles,
	)
	if err != nil {
		return "", false, err
	}
	source, err := s.repo.currentBranch()
	if err != nil {
		return "", false, fmt.Errorf("identify worktree source: %w", err)
	}
	if source == "" {
		head, headErr := s.repo.headHash()
		if headErr != nil {
			return "", false, fmt.Errorf("identify worktree source commit: %w", headErr)
		}
		const shortHashLength = 7
		if len(head) > shortHashLength {
			head = head[:shortHashLength]
		}
		source = head
	}

	// create worktree with branch
	reusingBranch := s.repo.branchExists(branchName)
	mergeStartCommit := startCommit
	if preserveExistingChainPlans {
		// A prepared first-member branch is an immutable resume target. It has already
		// been validated against the saved tip, so never synchronize it with a source
		// checkout that may have advanced while the worktree was absent.
		mergeStartCommit = existingBranchAncestor
	}
	if reusingBranch {
		if err := s.createExistingPlanWorktree(
			ctx, wtPath, branchName, validationAncestor, mergeStartCommit, startRef,
		); err != nil {
			return "", false, err
		}
	} else {
		if startRef != "" {
			source = startRef
		}
		s.log.Printf("creating worktree with new branch: %s (from %s)\n", branchName, source)
		if err := s.repo.addWorktree(ctx, wtPath, branchName, true, startCommit); err != nil {
			addErr := fmt.Errorf("add worktree with new branch: %w", err)
			return "", false, s.cleanupFailedWorktreeAdd(wtPath, addErr)
		}
	}

	// A first chain worktree freezes every uncommitted plan into the stacked branch. A successor
	// preserves the plan from its predecessor when present, so plan N can intentionally edit plan
	// N+1. The source copy is used only when the explicit start commit predates the plan.
	filesToCopy, copyErr := s.worktreePlanFilesToCopy(
		planFile, startCommit, startRef, planHasChanges, changedChainPlans,
		len(chainPlanFiles) > 0, reusingBranch, chainPlanFiles,
	)
	if copyErr == nil && preserveExistingChainPlans {
		filesToCopy = nil
	}
	if copyErr != nil {
		_ = s.repo.removeWorktree(wtPath)
		return "", false, copyErr
	}
	if copyErr = s.copyPlanFilesToWorktree(filesToCopy, wtPath); copyErr != nil {
		_ = s.repo.removeWorktree(wtPath)
		return "", false, copyErr
	}
	planHasChanges = len(filesToCopy) > 0

	return wtPath, planHasChanges, nil
}

func (s *Service) validatePreparedPlanChainBranch(
	ctx context.Context, branchName, preparedTip string, required bool,
) error {
	if !required {
		return nil
	}
	if !s.repo.branchExists(branchName) {
		return fmt.Errorf("resume prepared plan branch %q: branch does not exist", branchName)
	}
	containsPrepared, err := s.repo.isAncestor(ctx, preparedTip, "refs/heads/"+branchName)
	if err != nil {
		return fmt.Errorf("validate prepared plan branch %q: %w", branchName, err)
	}
	if !containsPrepared {
		return fmt.Errorf("resume prepared plan branch %q: branch does not contain saved prepared tip %s", branchName, preparedTip)
	}
	return nil
}

func (s *Service) inspectWorktreePlanChanges(
	planFile, branchOverride string, chainPlanFiles []string,
) (bool, []string, error) {
	// a single plan archives in this checkout at the end of the run, and a chain or a detached
	// run, which both archive on the run's own branch, restore their source plans here, so do not
	// start while another Git operation owns its index. the dirty list cannot reveal one:
	// resolved, staged conflicts look like ordinary staged work.
	op, opErr := s.repo.operationInProgress()
	if opErr != nil {
		return false, nil, fmt.Errorf("check for unfinished git operation: %w", opErr)
	}
	if op != "" {
		return false, nil, fmt.Errorf("cannot create worktree: %s in progress in %s\n\n"+
			"loopai archives the completed plan in this checkout at the end of the run; "+
			"finish or abort the git operation first", op, s.repo.root())
	}
	if len(chainPlanFiles) == 0 {
		_, changed, err := s.prepareWorktreePlan(planFile, branchOverride)
		return changed, nil, err
	}
	resolvedPlans := make([]string, 0, len(chainPlanFiles))
	for _, path := range chainPlanFiles {
		resolvedPlans = append(resolvedPlans, s.resolveFilesystemCase(path))
	}
	dirtyFiles, changedPlans, err := s.inspectPlanChainChanges(resolvedPlans)
	if err != nil {
		return false, nil, err
	}
	if len(dirtyFiles) > 0 {
		return false, nil, fmt.Errorf("cannot create worktree: worktree has uncommitted changes outside the plan chain\n\nuncommitted files:\n%s",
			s.formatDirtyFiles(dirtyFiles))
	}
	return false, changedPlans, nil
}

func (s *Service) worktreePlanFilesToCopy(
	planFile, startCommit, startRef string, planHasChanges bool, changedChainPlans []string,
	chain, reusingBranch bool, chainPlanFiles []string,
) ([]string, error) {
	if startRef == "" {
		if chain {
			if reusingBranch {
				return chainPlanFiles, nil
			}
			return changedChainPlans, nil
		}
		if planHasChanges {
			return []string{planFile}, nil
		}
		return nil, nil
	}
	existsAtStart, err := s.repo.fileExistsAt(startCommit, planFile)
	if err != nil {
		return nil, fmt.Errorf("inspect plan at worktree start: %w", err)
	}
	if chain && !existsAtStart {
		return nil, fmt.Errorf("chained plan %q is missing or not a regular file at predecessor tip %s", planFile, startCommit)
	}
	if !existsAtStart || (!chain && planHasChanges) {
		return []string{planFile}, nil
	}
	return nil, nil
}

func (s *Service) copyPlanFilesToWorktree(planFiles []string, wtPath string) error {
	for _, planFile := range planFiles {
		if err := s.copyToWorktree(planFile, wtPath); err != nil {
			return fmt.Errorf("copy plan to worktree: %w", err)
		}
	}
	return nil
}

func (s *Service) createExistingPlanWorktree(
	ctx context.Context, wtPath, branchName, validationAncestor, startCommit, startRef string,
) error {
	if err := s.validateExistingPlanBranchAt(ctx, branchName, validationAncestor, startRef); err != nil {
		return err
	}
	s.log.Printf("creating worktree with existing branch: %s\n", branchName)
	if err := s.repo.addWorktree(ctx, wtPath, branchName, false, ""); err != nil {
		addErr := fmt.Errorf("add worktree with existing branch: %w", err)
		return s.cleanupFailedWorktreeAdd(wtPath, addErr)
	}
	mergeErr := s.mergeWorktreeStart(ctx, wtPath, branchName, startCommit, startRef)
	if mergeErr == nil {
		return nil
	}
	if removeErr := s.repo.removeWorktree(wtPath); removeErr != nil {
		return errors.Join(mergeErr, fmt.Errorf("remove worktree after source merge failure: %w", removeErr))
	}
	return mergeErr
}

func (s *Service) cleanupFailedWorktreeAdd(wtPath string, cause error) error {
	if _, err := os.Stat(wtPath); err != nil {
		return cause
	}
	if removeErr := s.repo.removeWorktree(wtPath); removeErr != nil {
		return errors.Join(cause, fmt.Errorf("remove partial worktree after creation failure: %w", removeErr))
	}
	return cause
}

func (s *Service) mergeWorktreeStart(
	ctx context.Context, wtPath, branchName, startCommit, startRef string,
) error {
	if startCommit == "" {
		var err error
		startCommit, err = s.repo.headHash()
		if err != nil {
			return fmt.Errorf("identify source HEAD: %w", err)
		}
	}
	wtSvc, err := s.OpenWorktree(wtPath)
	if err != nil {
		return fmt.Errorf("open existing plan worktree: %w", err)
	}
	containsSource, err := wtSvc.repo.isAncestor(ctx, startCommit, "HEAD")
	if err != nil {
		return fmt.Errorf("check existing plan branch against %s: %w", worktreeStartLabel(startRef), err)
	}
	if containsSource {
		return nil
	}
	shortHead := startCommit
	const shortHashLength = 7
	if len(shortHead) > shortHashLength {
		shortHead = shortHead[:shortHashLength]
	}
	s.log.Printf("merging %s %s into existing plan branch %s\n", worktreeStartLabel(startRef), shortHead, branchName)
	if err := wtSvc.repo.mergeRevision(ctx, startCommit, startCommit); err != nil {
		return fmt.Errorf("merge %s into existing plan branch: %w", worktreeStartLabel(startRef), err)
	}
	return nil
}

func (s *Service) resolveWorktreeStartCommit(startRef string) (string, error) {
	if startRef == "" {
		return "", nil
	}
	commit, err := s.repo.revParse(startRef + "^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve worktree start ref %q: %w", startRef, err)
	}
	return commit, nil
}

func worktreeStartLabel(startRef string) string {
	if startRef == "" {
		return "source HEAD"
	}
	return fmt.Sprintf("start ref %q", startRef)
}

// PreflightWorktreeForPlan rejects deterministic target conflicts without changing repository
// state. Callers that may mutate the source checkout must run this while holding the repository
// lock before installing runtime ignores, and again afterward before creating an auto-commit.
func (s *Service) PreflightWorktreeForPlan(planFile, branchOverride string) error {
	return s.PreflightWorktreeForPlanContext(context.Background(), planFile, branchOverride)
}

// PreflightWorktreeForPlanContext is PreflightWorktreeForPlan with caller cancellation.
func (s *Service) PreflightWorktreeForPlanContext(ctx context.Context, planFile, branchOverride string) error {
	return s.preflightWorktreeForPlan(ctx, planFile, branchOverride, "", "")
}

// PreflightWorktreeForPlanFromRefContext validates worktree creation from startRef without
// changing repository state. An empty startRef preserves the current-HEAD behavior.
func (s *Service) PreflightWorktreeForPlanFromRefContext(
	ctx context.Context, planFile, branchOverride, startRef string,
) error {
	startCommit, err := s.resolveWorktreeStartCommit(startRef)
	if err != nil {
		return err
	}
	return s.preflightWorktreeForPlan(ctx, planFile, branchOverride, startCommit, startRef)
}

// PreflightWorktreeForPlanAutoCommitContext validates the tree that AutoCommitAll would
// create, so conflicts introduced by dirty source files are rejected before source mutation.
func (s *Service) PreflightWorktreeForPlanAutoCommitContext(
	ctx context.Context, planFile, branchOverride string,
) error {
	if err := s.preflightWorktreeForPlan(ctx, planFile, branchOverride, "", ""); err != nil {
		return err
	}
	branchName := s.EffectiveBranchName(s.resolveFilesystemCase(planFile), branchOverride)
	if !s.repo.branchExists(branchName) {
		return nil
	}
	wouldConflict, err := s.repo.mergeWorkingTreeWouldConflict(ctx, "refs/heads/"+branchName)
	if errors.Is(err, errMergeTreeUnsupported) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("predict auto-committed source merge into existing plan branch %q: %w", branchName, err)
	}
	if wouldConflict {
		return autoCommittedSourceConflictError(branchName)
	}
	return nil
}

func (s *Service) preflightWorktreeForPlan(
	ctx context.Context, planFile, branchOverride, existingBranchAncestor, startRef string,
) error {
	planFile = s.resolveFilesystemCase(planFile)
	branchName := s.EffectiveBranchName(planFile, branchOverride)
	if branchName == "" {
		return errors.New("plan branch name is empty")
	}
	if err := s.repo.validateBranchName(branchName); err != nil {
		return fmt.Errorf("invalid plan branch %q: %w", branchName, err)
	}
	wtPath := filepath.Join(s.repo.root(), ".loopai", "worktrees", branchName)
	if err := s.validateRuntimeDirectoryPath(filepath.Dir(wtPath)); err != nil {
		return fmt.Errorf("invalid worktree target parent: %w", err)
	}

	currentBranch, err := s.repo.currentBranch()
	if err != nil {
		return fmt.Errorf("check current branch: %w", err)
	}
	if currentBranch == branchName || (currentBranch != "" && strings.EqualFold(currentBranch, branchName)) {
		return fmt.Errorf("plan branch %q is already checked out here; switch to the source branch or run without --worktree", branchName)
	}
	if _, statErr := os.Lstat(wtPath); statErr == nil {
		return fmt.Errorf("worktree target already exists at %s", wtPath)
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("inspect worktree target %s: %w", wtPath, statErr)
	}

	worktrees, err := s.repo.worktrees()
	if err != nil {
		return fmt.Errorf("inspect registered worktrees: %w", err)
	}
	for _, worktree := range worktrees {
		if worktree.Branch != branchName && !strings.EqualFold(worktree.Branch, branchName) {
			continue
		}
		if _, statErr := os.Lstat(worktree.Path); statErr == nil {
			return fmt.Errorf("plan branch %q is already used by worktree at %s", branchName, worktree.Path)
		} else if !os.IsNotExist(statErr) {
			return fmt.Errorf("inspect registered worktree %s: %w", worktree.Path, statErr)
		}
	}

	if s.repo.branchExists(branchName) {
		if err := s.validateExistingPlanBranchAt(ctx, branchName, existingBranchAncestor, startRef); err != nil {
			return err
		}
	}
	return s.validateWorktreePlanFile(planFile)
}

func (s *Service) validateExistingPlanBranchAt(
	ctx context.Context, branchName, requiredAncestor, startRef string,
) error {
	if requiredAncestor == "" {
		var err error
		requiredAncestor, err = s.repo.headHash()
		if err != nil {
			return fmt.Errorf("identify current HEAD before reusing plan branch: %w", err)
		}
	}
	branchRef := "refs/heads/" + branchName
	containsHead, err := s.repo.isAncestor(ctx, requiredAncestor, branchRef)
	if err != nil {
		return fmt.Errorf("verify existing plan branch %q: %w", branchName, err)
	}
	if containsHead {
		return nil
	}
	wouldConflict, err := s.repo.mergeWouldConflict(ctx, branchRef, requiredAncestor)
	if errors.Is(err, errMergeTreeUnsupported) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("predict source merge into existing plan branch %q: %w", branchName, err)
	}
	if wouldConflict {
		return existingPlanBranchConflictError(branchName, startRef)
	}
	return nil
}

func existingPlanBranchConflictError(branchName, startRef string) error {
	if startRef == "" {
		return fmt.Errorf("existing plan branch %q does not include current HEAD and merging the source changes would conflict; merge or rebase the source changes into it, or choose another --branch", branchName)
	}
	return fmt.Errorf("existing plan branch %q does not include start ref %q and merging the start-ref changes would conflict; merge or rebase the start-ref changes into it, or choose another plan", branchName, startRef)
}

func autoCommittedSourceConflictError(branchName string) error {
	return fmt.Errorf("auto-committing the source changes and merging the resulting commit into existing plan branch %q would conflict; commit and merge or rebase the source changes into it manually, or choose another --branch", branchName)
}

// CommitPlanFile stages and commits a plan file on the current branch.
// mainRepoRoot is the root of the main repository, used to compute the plan file's
// relative path when the service operates inside a worktree.
// the plan file path is resolved to actual on-disk case before staging
// to handle case-insensitive filesystems (macOS APFS).
func (s *Service) CommitPlanFile(planFile, mainRepoRoot string) error {
	return s.CommitPlanFiles([]string{planFile}, mainRepoRoot)
}

// CommitPlanFiles stages and commits plan files on the current branch. Paths are interpreted
// relative to mainRepoRoot so callers operating in a linked worktree can pass source paths.
func (s *Service) CommitPlanFiles(planFiles []string, mainRepoRoot string) error {
	if len(planFiles) == 0 {
		return errors.New("commit plan files: no paths provided")
	}
	branchName, err := s.repo.currentBranch()
	if err != nil || branchName == "" {
		branchName = plan.ExtractBranchName(planFiles[0])
	}

	localPlans := make([]string, 0, len(planFiles))
	hasChanges := false
	for _, planFile := range planFiles {
		// Compute the plan file's relative path from the main repo root, then resolve it inside
		// this repo's root. The caller may be operating in a linked worktree.
		absPlan, absErr := filepath.Abs(planFile)
		if absErr != nil {
			return fmt.Errorf("resolve plan path: %w", absErr)
		}
		if resolved, evalErr := filepath.EvalSymlinks(absPlan); evalErr == nil {
			absPlan = resolved
		}
		relPlan, relErr := filepath.Rel(mainRepoRoot, absPlan)
		if relErr != nil {
			return fmt.Errorf("relative plan path: %w", relErr)
		}
		localPlan := s.resolveFilesystemCase(filepath.Join(s.repo.root(), relPlan))
		if addErr := s.repo.add(localPlan); addErr != nil {
			return fmt.Errorf("stage plan file %q: %w", planFile, addErr)
		}
		changed, changeErr := s.repo.fileHasChanges(localPlan)
		if changeErr != nil {
			return fmt.Errorf("check staged plan file %q: %w", planFile, changeErr)
		}
		hasChanges = hasChanges || changed
		localPlans = append(localPlans, localPlan)
	}
	if !hasChanges {
		if len(planFiles) == 1 {
			s.log.Printf("plan file already committed: %s\n", filepath.Base(planFiles[0]))
		} else {
			s.log.Printf("plan files already committed: %s\n", filepath.Base(planFiles[0]))
		}
		return nil
	}

	if len(planFiles) == 1 {
		s.log.Printf("committing plan file: %s\n", filepath.Base(planFiles[0]))
	} else {
		s.log.Printf("committing %d plan files\n", len(planFiles))
	}
	if err := s.repo.commitFiles(s.appendTrailer("add plan: "+branchName), localPlans...); err != nil {
		return fmt.Errorf("commit plan files: %w", err)
	}
	return nil
}

// copyToWorktree copies a file from the main repo working tree into the worktree,
// preserving its relative path from the repo root.
func (s *Service) copyToWorktree(srcPath, wtPath string) error {
	absSrc, dstDir, dstPath, err := s.resolveWorktreeCopyPaths(srcPath, wtPath)
	if err != nil {
		return err
	}
	if err := validateCopyDestination(dstPath); err != nil {
		return err
	}
	return copyFileReplacing(absSrc, dstDir, dstPath)
}

func (s *Service) resolveWorktreeCopyPaths(srcPath, wtPath string) (string, string, string, error) {
	absSrc, err := filepath.Abs(srcPath)
	if err != nil {
		return "", "", "", fmt.Errorf("resolve source path: %w", err)
	}
	// resolve symlinks to match s.repo.root() which is also resolved (via EvalSymlinks in NewService)
	absSrc, err = filepath.EvalSymlinks(absSrc)
	if err != nil {
		return "", "", "", fmt.Errorf("eval symlinks for source: %w", err)
	}
	relPath, err := filepath.Rel(s.repo.root(), absSrc)
	if err != nil {
		return "", "", "", fmt.Errorf("relative path: %w", err)
	}
	if filepath.IsAbs(relPath) || relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) {
		return "", "", "", fmt.Errorf("source plan escapes repository root: %s", srcPath)
	}

	resolvedWorktree, err := filepath.EvalSymlinks(wtPath)
	if err != nil {
		return "", "", "", fmt.Errorf("resolve worktree path: %w", err)
	}
	dstDir, err := mkdirAllNoSymlinks(resolvedWorktree, filepath.Dir(relPath))
	if err != nil {
		return "", "", "", err
	}
	return absSrc, dstDir, filepath.Join(dstDir, filepath.Base(relPath)), nil
}

func validateCopyDestination(dstPath string) error {
	if info, statErr := os.Lstat(dstPath); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("destination plan path is a symbolic link: %s", dstPath)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("destination plan path is not a regular file: %s", dstPath)
		}
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("inspect destination plan path: %w", statErr)
	}
	return nil
}

func copyFileReplacing(absSrc, dstDir, dstPath string) error {
	src, err := os.Open(absSrc) //nolint:gosec // validated repository-contained plan path
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	defer src.Close()
	srcInfo, err := src.Stat()
	if err != nil {
		return fmt.Errorf("inspect source: %w", err)
	}

	dst, err := os.CreateTemp(dstDir, ".loopai-plan-*")
	if err != nil {
		return fmt.Errorf("create temporary destination: %w", err)
	}
	tmpPath := dst.Name()
	defer os.Remove(tmpPath) //nolint:errcheck // best-effort cleanup after errors or rename
	if err := dst.Chmod(srcInfo.Mode().Perm()); err != nil {
		_ = dst.Close()
		return fmt.Errorf("set copied plan permissions: %w", err)
	}

	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return fmt.Errorf("copy file: %w", err)
	}
	if closeErr := dst.Close(); closeErr != nil {
		return fmt.Errorf("close copied plan: %w", closeErr)
	}
	if renameErr := os.Rename(tmpPath, dstPath); renameErr != nil {
		// Windows cannot atomically replace an existing file. The destination was lstat-validated
		// above, so remove only that regular file and retry without following a symlink.
		if removeErr := os.Remove(dstPath); removeErr != nil && !os.IsNotExist(removeErr) {
			return fmt.Errorf("replace destination plan: %w", removeErr)
		}
		if retryErr := os.Rename(tmpPath, dstPath); retryErr != nil {
			return fmt.Errorf("install copied plan: %w", retryErr)
		}
	}
	return nil
}

func writeFileReplacing(data []byte, mode os.FileMode, dstDir, dstPath string) error {
	dst, err := os.CreateTemp(dstDir, ".loopai-plan-*")
	if err != nil {
		return fmt.Errorf("create temporary destination: %w", err)
	}
	tmpPath := dst.Name()
	defer os.Remove(tmpPath) //nolint:errcheck // best-effort cleanup after errors or rename
	if err := dst.Chmod(mode); err != nil {
		_ = dst.Close()
		return fmt.Errorf("set copied plan permissions: %w", err)
	}
	if _, err := dst.Write(data); err != nil {
		_ = dst.Close()
		return fmt.Errorf("write copied plan: %w", err)
	}
	if err := dst.Close(); err != nil {
		return fmt.Errorf("close copied plan: %w", err)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		if removeErr := os.Remove(dstPath); removeErr != nil && !os.IsNotExist(removeErr) {
			return fmt.Errorf("replace destination plan: %w", removeErr)
		}
		if retryErr := os.Rename(tmpPath, dstPath); retryErr != nil {
			return fmt.Errorf("install copied plan: %w", retryErr)
		}
	}
	return nil
}

func mkdirAllNoSymlinks(root, relDir string) (string, error) {
	current := root
	for component := range strings.SplitSeq(filepath.Clean(relDir), string(filepath.Separator)) {
		if component == "." || component == "" {
			continue
		}
		if component == ".." {
			return "", fmt.Errorf("destination directory escapes worktree root: %s", relDir)
		}
		next := filepath.Join(current, component)
		info, err := os.Lstat(next)
		switch {
		case err == nil:
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("destination directory is a symbolic link: %s", next)
			}
			if !info.IsDir() {
				return "", fmt.Errorf("destination path component is not a directory: %s", next)
			}
		case os.IsNotExist(err):
			if mkdirErr := os.Mkdir(next, 0o750); mkdirErr != nil {
				return "", fmt.Errorf("create destination directory: %w", mkdirErr)
			}
		default:
			return "", fmt.Errorf("inspect destination directory: %w", err)
		}
		current = next
	}
	return current, nil
}

// resolveFilesystemCase returns the path with the actual on-disk case for every component.
// falls back to the original path if the directory can't be read or no match is found.
// this handles macOS APFS case-insensitive filesystems where git tracks one case
// but the caller may provide a different case.
func (s *Service) resolveFilesystemCase(path string) string {
	original := path
	wasAbs := filepath.IsAbs(path)
	if !wasAbs {
		path = filepath.Join(s.repo.root(), path)
	}
	path = filepath.Clean(path)
	volume := filepath.VolumeName(path)
	rest := strings.TrimPrefix(path, volume)
	rest = strings.TrimLeft(rest, string(filepath.Separator))
	current := volume + string(filepath.Separator)
	if volume == "" {
		current = string(filepath.Separator)
	}
	for component := range strings.SplitSeq(rest, string(filepath.Separator)) {
		if component == "" {
			continue
		}
		entries, err := os.ReadDir(current)
		if err != nil {
			return original
		}
		match := ""
		for _, entry := range entries {
			if entry.Name() == component {
				match = component
				break
			}
			if match == "" && strings.EqualFold(entry.Name(), component) {
				match = entry.Name()
			}
		}
		if match == "" {
			return original
		}
		current = filepath.Join(current, match)
	}
	if wasAbs {
		return current
	}
	rel, err := filepath.Rel(s.repo.root(), current)
	if err != nil {
		return original
	}
	return rel
}

// RemoveWorktree removes a git worktree at the given path.
// no-op if the worktree directory doesn't exist or was already removed.
func (s *Service) RemoveWorktree(path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil // already removed
	}
	if err := s.repo.removeWorktree(path); err != nil {
		return fmt.Errorf("remove worktree: %w", err)
	}
	s.log.Printf("removed worktree: %s\n", path)
	return nil
}

// MovePlanToCompleted moves a plan file to the completed/ subdirectory and commits.
// The commit is restricted to the plan paths, so unrelated staged changes in the
// repository are left staged rather than swept into it.
// Creates the completed/ directory if it doesn't exist.
// Uses git mv if the file is tracked, falls back to os.Rename for untracked files.
// If the source file doesn't exist but the destination does, logs a message and returns nil.
// Also returns nil when the source is missing and a basename with the alternate date-prefix
// convention (YYYY-MM-DD ↔ YYYYMMDD) exists in completed/, treating an LLM-driven
// date-format rename as already-moved.
// When the source is missing but a file with the alternate date-prefix exists alongside it
// (in-place rename, e.g. git mv 2026-05-12-foo.md 20260512-foo.md), the renamed file is
// used as the source so the move can complete with its current name. If an alternate-date
// copy already exists at the destination (e.g. from a prior same-day run with the same slug),
// the move is skipped so neither file is clobbered.
func (s *Service) MovePlanToCompleted(planFile string) error {
	// create completed directory
	completedDir := filepath.Join(filepath.Dir(planFile), "completed")
	if err := os.MkdirAll(completedDir, 0o750); err != nil {
		return fmt.Errorf("create completed dir: %w", err)
	}

	sourceFile, destPath, done := s.resolvePlanMoveTargets(planFile, completedDir)
	if done {
		return nil
	}

	// paths come from the branch taken, never from re-testing the file. git mv stages the
	// source deletion, so the source must be committed alongside the destination or the
	// rename is only half recorded. The fallback carries no such guarantee - an untracked
	// source reaches it, but so does a tracked one when the destination already exists -
	// and naming a path git does not know fails the whole commit.
	commitPaths := []string{destPath}

	// use git mv
	if err := s.repo.moveFile(sourceFile, destPath); err != nil {
		// fallback for anything git mv refuses, an untracked source most commonly
		// git mv refuses an existing destination but os.Rename replaces it without a word, and an
		// uncommitted archive copy has no other copy anywhere. lstat so a symlink is the collision
		// rather than whatever it points at.
		if _, statErr := os.Lstat(destPath); statErr == nil {
			return fmt.Errorf("move plan: %s already exists, refusing to overwrite it with %s "+
				"- resolve by hand and re-run", destPath, sourceFile)
		}
		if renameErr := os.Rename(sourceFile, destPath); renameErr != nil {
			return fmt.Errorf("move plan: %w", renameErr)
		}
		// stage the new location - log if fails but continue
		if addErr := s.repo.add(destPath); addErr != nil {
			s.log.Printf("warning: failed to stage moved plan: %v\n", addErr)
		}
	} else {
		commitPaths = append(commitPaths, sourceFile)
	}

	// commit the move, restricted to the plan paths. a bare commit would take the whole
	// index, and in worktree mode this runs against the user's main checkout, where
	// anything staged during the run would land under ralphex's message.
	commitMsg := "move completed plan: " + filepath.Base(sourceFile)
	if err := s.repo.commitFiles(s.appendTrailer(commitMsg), commitPaths...); err != nil {
		return fmt.Errorf("commit plan move: %w", err)
	}

	s.log.Printf("moved plan to %s\n", destPath)
	return nil
}

// MovePlanToCompletedWithReport moves a plan into completed/ and writes its
// completion-report sidecar in the same commit. An empty report preserves the
// legacy MovePlanToCompleted behavior, including its commit message.
//
// If the plan is already archived, the missing sidecar is added in a standalone
// commit. Sidecar preparation failures after the plan move are reported through
// ErrCompletionReportWrite after committing the plan move without the report.
func (s *Service) MovePlanToCompletedWithReport(planFile string, report []byte) error {
	if len(report) == 0 {
		return s.MovePlanToCompleted(planFile)
	}

	completedDir := filepath.Join(filepath.Dir(planFile), "completed")
	if err := os.MkdirAll(completedDir, 0o750); err != nil {
		return fmt.Errorf("create completed dir: %w", err)
	}

	sourceFile, destPath, done := s.resolvePlanMoveTargets(planFile, completedDir)
	reportPath := strings.TrimSuffix(destPath, filepath.Ext(destPath)) + ".report.md"
	if done {
		return s.writeReportForArchivedPlan(reportPath, destPath, report)
	}

	if err := s.repo.moveFile(sourceFile, destPath); err != nil {
		// git mv refuses an existing destination but os.Rename replaces it without a word, and an
		// uncommitted archive copy has no other copy anywhere. lstat so a symlink is the collision
		// rather than whatever it points at.
		if _, statErr := os.Lstat(destPath); statErr == nil {
			return fmt.Errorf("move plan: %s already exists, refusing to overwrite it with %s "+
				"- resolve by hand and re-run", destPath, sourceFile)
		}
		if renameErr := os.Rename(sourceFile, destPath); renameErr != nil {
			return fmt.Errorf("move plan: %w", renameErr)
		}
		if addErr := s.repo.add(destPath); addErr != nil {
			s.log.Printf("warning: failed to stage moved plan: %v\n", addErr)
		}
	}

	if err := createCompletionReport(reportPath, report); err != nil {
		return s.commitPlanMoveAfterReportFailure(sourceFile, destPath, err)
	}
	if err := s.repo.add(reportPath); err != nil {
		_ = os.Remove(reportPath)
		return s.commitPlanMoveAfterReportFailure(sourceFile, destPath, fmt.Errorf("stage sidecar: %w", err))
	}

	commitMsg := "move completed plan: " + filepath.Base(sourceFile) + " (+ report)"
	if err := s.commitReportPlanMove(commitMsg, sourceFile, destPath, reportPath); err != nil {
		return fmt.Errorf("commit plan move and report: %w", err)
	}

	s.log.Printf("moved plan to %s and wrote completion report to %s\n", destPath, reportPath)
	return nil
}

func (s *Service) writeReportForArchivedPlan(reportPath, destPath string, report []byte) error {
	if info, err := os.Lstat(reportPath); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: inspect sidecar: %s is not a regular file", ErrCompletionReportWrite, reportPath)
		}
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("%w: inspect sidecar: %w", ErrCompletionReportWrite, err)
	}
	if err := createCompletionReport(reportPath, report); err != nil {
		return fmt.Errorf("%w: %w", ErrCompletionReportWrite, err)
	}
	if err := s.repo.add(reportPath); err != nil {
		_ = os.Remove(reportPath)
		return fmt.Errorf("%w: stage sidecar: %w", ErrCompletionReportWrite, err)
	}
	commitMsg := "add completion report: " + filepath.Base(destPath)
	if err := s.repo.commitFiles(s.appendTrailer(commitMsg), reportPath); err != nil {
		return fmt.Errorf("commit completion report: %w", err)
	}
	s.log.Printf("wrote completion report to %s\n", reportPath)
	return nil
}

// createCompletionReport never follows or overwrites an existing sidecar, including
// symlinks and hard links. O_EXCL also protects the gap after an absence check.
func createCompletionReport(path string, report []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // repository documents are intentionally world-readable
	if err != nil {
		return fmt.Errorf("create sidecar: %w", err)
	}
	_, writeErr := f.Write(report)
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("write sidecar: %w", err)
	}
	return nil
}

func (s *Service) commitPlanMoveAfterReportFailure(sourceFile, destPath string, reportErr error) error {
	commitMsg := "move completed plan: " + filepath.Base(sourceFile)
	if err := s.commitReportPlanMove(commitMsg, sourceFile, destPath); err != nil {
		return fmt.Errorf("commit plan move after completion report failure: %w", err)
	}
	s.log.Printf("moved plan to %s\n", destPath)
	return fmt.Errorf("%w: %w", ErrCompletionReportWrite, reportErr)
}

// commitReportPlanMove excludes unrelated staged files from report archival commits.
func (s *Service) commitReportPlanMove(msg, sourceFile, destPath string, extraPaths ...string) error {
	paths := append([]string{destPath}, extraPaths...)
	// an untracked or newly staged source has no deletion to commit and no remaining pathspec.
	sourceChanged, err := s.repo.fileHasChanges(sourceFile)
	if err != nil {
		return fmt.Errorf("inspect archived plan source: %w", err)
	}
	if sourceChanged {
		paths = append(paths, sourceFile)
	}
	return s.repo.commitFiles(s.appendTrailer(msg), paths...)
}

// ValidateFinalizingPlanWorktreeRemoval permits crash recovery to force-remove a generated
// worktree only when it is clean or its sole changes are the exact staged active-to-completed plan
// move, with or without a staged report, or a staged report alone after archival. This prevents recovery
// from discarding unrelated edits made after the interrupted process released its run lock.
func (s *Service) ValidateFinalizingPlanWorktreeRemoval(planFile string) error {
	if resolvedDir, resolveErr := filepath.EvalSymlinks(filepath.Dir(planFile)); resolveErr == nil {
		planFile = filepath.Join(resolvedDir, filepath.Base(planFile))
	}
	completedPath := filepath.Join(filepath.Dir(planFile), "completed", filepath.Base(planFile))
	reportPath := strings.TrimSuffix(completedPath, filepath.Ext(completedPath)) + ".report.md"
	reportChanged, err := s.validateFinalizingReport(reportPath)
	if err != nil {
		return err
	}
	allowedPaths := []string{planFile, completedPath}
	if reportChanged {
		allowedPaths = append(allowedPaths, reportPath)
	}
	dirtyFiles, err := s.repo.hasChangesOtherThan(allowedPaths...)
	if err != nil {
		return fmt.Errorf("inspect finalized worktree changes: %w", err)
	}
	if len(dirtyFiles) > 0 {
		return fmt.Errorf("finalized worktree contains unrelated changes: %s", strings.Join(dirtyFiles, ", "))
	}
	activeChanged, err := s.repo.fileHasChanges(planFile)
	if err != nil {
		return fmt.Errorf("inspect finalized active plan: %w", err)
	}
	_, activeStatErr := os.Lstat(planFile)
	if activeStatErr != nil && !os.IsNotExist(activeStatErr) {
		return fmt.Errorf("inspect finalized active plan path: %w", activeStatErr)
	}
	_, completedStatErr := os.Lstat(completedPath)
	completedExists := completedStatErr == nil
	if completedStatErr != nil && !os.IsNotExist(completedStatErr) {
		return fmt.Errorf("inspect finalized archived plan path: %w", completedStatErr)
	}
	activeState, err := s.repo.fileStateFingerprint(planFile)
	if err != nil {
		return fmt.Errorf("inspect finalized active plan state: %w", err)
	}
	completedState := ""
	completedChanged := false
	if completedExists {
		completedChanged, err = s.repo.fileHasChanges(completedPath)
		if err != nil {
			return fmt.Errorf("inspect finalized archived plan: %w", err)
		}
		completedState, err = s.repo.fileStateFingerprint(completedPath)
		if err != nil {
			return fmt.Errorf("inspect finalized archived plan state: %w", err)
		}
	}
	if !activeChanged && !completedChanged {
		return nil
	}
	activeStatus, _, _ := strings.Cut(activeState, "\x00")
	completedStatus, _, _ := strings.Cut(completedState, "\x00")
	if strings.HasPrefix(activeStatus, "D ") && strings.HasPrefix(completedStatus, "A ") {
		return nil
	}
	return fmt.Errorf(
		"finalized worktree contains plan changes other than the interrupted archive move (active status %q, archived status %q)",
		activeStatus, completedStatus,
	)
}

// validateFinalizingReport accepts only a regular staged addition without subsequent
// working-tree edits. Untracked sidecars cannot be attributed to the interrupted archive.
func (s *Service) validateFinalizingReport(reportPath string) (bool, error) {
	info, err := os.Lstat(reportPath)
	if os.IsNotExist(err) {
		return false, nil // any deletion remains subject to the unrelated-changes check
	}
	if err != nil {
		return false, fmt.Errorf("inspect finalized report path: %w", err)
	}
	changed, err := s.repo.fileHasChanges(reportPath)
	if err != nil {
		return false, fmt.Errorf("inspect finalized report: %w", err)
	}
	if !changed {
		return false, nil
	}
	state, err := s.repo.fileStateFingerprint(reportPath)
	if err != nil {
		return false, fmt.Errorf("inspect finalized report state: %w", err)
	}
	if !info.Mode().IsRegular() || !strings.HasPrefix(state, "A ") {
		return false, fmt.Errorf("finalized worktree contains report changes other than the interrupted archive addition: %s", reportPath)
	}
	return true, nil
}

// resolvePlanMoveTargets determines the source and destination for MovePlanToCompleted,
// accounting for files already moved to completed/ or renamed between the dashed
// (YYYY-MM-DD) and compact (YYYYMMDD) date-prefix conventions. done=true means the plan
// is already archived - the source is gone and a completed/ copy is there under either
// basename - and nothing more, because the caller reports a done move as archived. A
// source that still exists returns done=false whatever sits in completed/, so a collision
// reaches the move path and fails at its overwrite guard rather than passing for success.
// Probe order mirrors resolvePlanFilePath in pkg/processor/prompts.go: the in-place
// alternate source is checked before any completed/ probe so a current renamed file
// wins over a stale completed/ copy left from a prior run.
func (s *Service) resolvePlanMoveTargets(planFile, completedDir string) (sourceFile, destPath string, done bool) {
	destPath = filepath.Join(completedDir, filepath.Base(planFile))
	sourceFile = planFile

	if _, err := os.Stat(planFile); !os.IsNotExist(err) {
		return sourceFile, destPath, false
	}

	altBase := plan.AltDateBasename(filepath.Base(planFile))

	// file may have been renamed in place (same dir, alt basename) — use it as source.
	// checked before completed/ probes so a current renamed file wins over a stale
	// completed/<original> copy from a prior run.
	if altBase != "" {
		altSourcePath := filepath.Join(filepath.Dir(planFile), altBase)
		if _, altSrcErr := os.Stat(altSourcePath); altSrcErr == nil {
			// a stale completed/<altBase> alongside the active source is a collision, not an
			// archived plan. done=false so it reaches the move path and fails at its overwrite
			// guard: the caller treats done=true as archived, and this plan is not.
			return altSourcePath, filepath.Join(completedDir, altBase), false
		}
	}

	if _, destErr := os.Stat(destPath); destErr == nil {
		s.log.Printf("plan already in completed/\n")
		return sourceFile, destPath, true
	}

	if altBase == "" {
		return sourceFile, destPath, false
	}

	altDestPath := filepath.Join(completedDir, altBase)
	if _, altErr := os.Stat(altDestPath); altErr == nil {
		s.log.Printf("plan already in completed/ (renamed: %s)\n", altBase)
		return sourceFile, destPath, true
	}

	return sourceFile, destPath, false
}

// ErrInitialCommitDeclined is returned when an empty repository's initial-commit prompt is declined.
var ErrInitialCommitDeclined = errors.New("no commits - please create initial commit manually")

// EnsureHasCommits checks that the repository has at least one commit.
// If the repository is empty, calls promptFn to ask user whether to create initial commit.
// promptFn should return true to create the commit, false to abort.
// Returns error if repo is empty and user declined or promptFn returned false.
func (s *Service) EnsureHasCommits(promptFn func() bool) error {
	hasCommits, err := s.repo.hasCommits()
	if err != nil {
		return fmt.Errorf("check commits: %w", err)
	}
	if hasCommits {
		return nil
	}

	// prompt user to create initial commit
	if !promptFn() {
		return ErrInitialCommitDeclined
	}

	// create the commit
	if err := s.repo.createInitialCommit(s.appendTrailer("initial commit")); err != nil {
		return fmt.Errorf("create initial commit: %w", err)
	}
	return nil
}

// DiffStats returns change statistics between baseBranch and HEAD.
// returns zero stats if baseBranch doesn't exist or HEAD equals baseBranch, and an error when a Git
// lookup fails for any reason other than an absent ref, so a failure never reads as an empty diff.
func (s *Service) DiffStats(baseBranch string) (DiffStats, error) {
	return s.repo.diffStats(context.Background(), baseBranch, "HEAD")
}

// DiffStatsContext is DiffStats bounded by ctx: once ctx ends it returns the context error
// instead of zero stats.
func (s *Service) DiffStatsContext(ctx context.Context, baseBranch string) (DiffStats, error) {
	return s.repo.diffStats(ctx, baseBranch, "HEAD")
}

// ResolveDiffBaseContext returns the hash of the commit DiffStats measures baseBranch from,
// which a bare name reaches through its origin/<name> remote-tracking branch when no local branch
// exists, or an empty string when baseBranch names no commit. Passing the hash to both DiffStats
// and DiffNameStatus makes them describe the same range, which a bare name does not guarantee:
// DiffNameStatus hands it to Git unchanged, where a tag of that name wins over the remote branch.
// A failed Git command is an error rather than an empty hash, and once ctx ends so is the context
// error.
func (s *Service) ResolveDiffBaseContext(ctx context.Context, baseBranch string) (string, error) {
	return s.repo.resolveDiffBase(ctx, baseBranch)
}

// CommitsBetween returns commits reachable from head but not base, newest first.
func (s *Service) CommitsBetween(base, head string) ([]Commit, error) {
	return s.repo.commitsBetween(base, head)
}

// DiffNameStatus returns the status and path of files changed between base and HEAD.
func (s *Service) DiffNameStatus(base string) ([]FileChange, error) {
	return s.repo.diffNameStatus(context.Background(), base)
}

// DiffNameStatusContext is DiffNameStatus bounded by ctx.
func (s *Service) DiffNameStatusContext(ctx context.Context, base string) ([]FileChange, error) {
	return s.repo.diffNameStatus(ctx, base)
}

// BranchDiffStats returns change statistics between baseBranch and a named branch, without
// requiring that branch to be checked out. returns zero stats for an unknown branch. the branch is
// fully qualified because Git resolves a bare name to a same-named tag first, which would silently
// report the tag's diff instead of the branch's.
func (s *Service) BranchDiffStats(baseBranch, branch string) (DiffStats, error) {
	if branch == "" {
		return DiffStats{}, errors.New("branch diff stats: empty branch name")
	}
	return s.repo.diffStats(context.Background(), baseBranch, "refs/heads/"+branch)
}

// EnsureLocalGitignore ensures progress and worktree artifacts are ignored without overwriting
// project-owned ignore files. Missing files get self-contained rules; custom existing files are
// preserved and repository-local excludes provide the best available fallback.
func (s *Service) EnsureLocalGitignore() error {
	loopaiDir := filepath.Join(s.repo.root(), ".loopai")
	if err := s.validateRuntimeDirectoryPath(loopaiDir); err != nil {
		return fmt.Errorf("validate .loopai dir: %w", err)
	}
	if err := os.MkdirAll(loopaiDir, 0o750); err != nil {
		return fmt.Errorf("create .loopai dir: %w", err)
	}
	runtimePaths := loopaiRuntimePaths()
	runtimeDirs := make([]string, 0, len(runtimePaths))
	runtimeExcludes := make([]string, 0, len(runtimePaths))
	var content strings.Builder
	content.WriteString(".gitignore\n")
	for _, runtimePath := range runtimePaths {
		runtimeDir, ok := strings.CutPrefix(runtimePath, ".loopai/")
		if !ok || runtimeDir == "" {
			return fmt.Errorf("invalid loopai runtime path %q", runtimePath)
		}
		runtimeDirs = append(runtimeDirs, runtimeDir)
		runtimeExcludes = append(runtimeExcludes, "/"+runtimePath+"/")
		content.WriteString(runtimeDir + "/\n")
		if err := s.validateRuntimeDirectoryPath(filepath.Join(loopaiDir, filepath.FromSlash(runtimeDir))); err != nil {
			return fmt.Errorf("validate .loopai runtime directories: %w", err)
		}
	}

	gitignorePath := filepath.Join(loopaiDir, ".gitignore")
	gitignoreContent := content.String()

	if existing, err := os.ReadFile(gitignorePath); err == nil { //nolint:gosec // .gitignore is world-readable
		if string(existing) == gitignoreContent {
			return nil
		}
		upgraded, upgradeErr := s.upgradeGeneratedGitignore(gitignorePath, string(existing), gitignoreContent)
		if upgradeErr != nil || upgraded {
			return upgradeErr
		}
		return s.preserveCustomGitignore(loopaiDir, runtimeDirs, runtimeExcludes)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read .loopai/.gitignore: %w", err)
	}

	if err := os.WriteFile(gitignorePath, []byte(gitignoreContent), 0o644); err != nil { //nolint:gosec // .gitignore needs world-readable
		return fmt.Errorf("write .loopai/.gitignore: %w", err)
	}

	s.log.Printf("created .loopai/.gitignore\n")
	return nil
}

// preserveCustomGitignore keeps a project-owned .loopai/.gitignore and ignores the runtime
// directories through repository-local excludes and per-directory ignore files instead.
func (s *Service) preserveCustomGitignore(loopaiDir string, runtimeDirs, runtimeExcludes []string) error {
	if err := s.repo.ensureRuntimeExcludes(runtimeExcludes...); err != nil {
		return fmt.Errorf("preserve custom .loopai/.gitignore: %w", err)
	}
	for _, runtimeDir := range runtimeDirs {
		if err := EnsureRuntimeDirectoryIgnored(filepath.Join(loopaiDir, filepath.FromSlash(runtimeDir))); err != nil {
			return fmt.Errorf("preserve custom .loopai/.gitignore: %w", err)
		}
	}
	s.log.Printf("preserved custom .loopai/.gitignore and configured repository-local runtime excludes\n")
	return nil
}

// legacyLocalGitignores lists .loopai/.gitignore contents earlier versions generated before a
// runtime directory was added. Such a file is loopai's own and is rewritten rather than treated as
// project-owned, which would install repository-local excludes on every run.
var legacyLocalGitignores = []string{".gitignore\nprogress/\nworktrees/\n"}

// upgradeGeneratedGitignore rewrites a .loopai/.gitignore that an earlier version generated with the
// current content. A tracked copy is left alone, since rewriting it would dirty the checkout.
func (s *Service) upgradeGeneratedGitignore(path, existing, content string) (bool, error) {
	if !slices.Contains(legacyLocalGitignores, existing) {
		return false, nil
	}
	tracked, err := s.repo.fileTracked(path)
	if err != nil {
		return false, fmt.Errorf("check .loopai/.gitignore: %w", err)
	}
	if tracked {
		return false, nil
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil { //nolint:gosec // .gitignore needs world-readable
		return false, fmt.Errorf("update .loopai/.gitignore: %w", err)
	}
	s.log.Printf("updated .loopai/.gitignore\n")
	return true, nil
}

// validateRuntimeDirectoryPath rejects symlinked and non-directory components beneath the
// canonical repository root. Runtime paths are repository-controlled, so following one of their
// symlinks could otherwise make loopai create ignore files or worktrees outside the checkout.
// Missing components are safe: their nearest existing parent has already been validated.
func (s *Service) validateRuntimeDirectoryPath(path string) error {
	root := filepath.Clean(s.repo.root())
	target := filepath.Clean(path)
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return fmt.Errorf("resolve runtime path %s: %w", target, err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("runtime path %s is outside repository %s", target, root)
	}

	current := root
	for component := range strings.SplitSeq(rel, string(filepath.Separator)) {
		if component == "" || component == "." {
			continue
		}
		current = filepath.Join(current, component)
		info, statErr := os.Lstat(current)
		switch {
		case os.IsNotExist(statErr):
			return nil
		case statErr != nil:
			return fmt.Errorf("inspect runtime path %s: %w", current, statErr)
		case info.Mode()&os.ModeSymlink != 0:
			return fmt.Errorf("runtime path %s is a symbolic link", current)
		case !info.IsDir():
			return fmt.Errorf("runtime path %s is not a directory", current)
		}
	}
	return nil
}

// EnsureRuntimeDirectoryIgnored creates dir when missing and installs a higher-precedence ignore
// rule inside it, a .gitignore matching everything, only when that file does not already exist.
// Existing files may be tracked project configuration and must never be rewritten by loopai. It
// needs neither a repository nor a Git command, so a writer that cannot rely on .loopai/.gitignore
// (a file that ignores itself and is never committed) can keep its own runtime directory out of
// the status of whatever repository holds it.
func EnsureRuntimeDirectoryIgnored(dir string) error {
	if info, err := os.Lstat(dir); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("runtime path %s is not a directory", dir)
		}
	} else if os.IsNotExist(err) {
		if mkdirErr := os.MkdirAll(dir, 0o750); mkdirErr != nil {
			return fmt.Errorf("create runtime directory %s: %w", dir, mkdirErr)
		}
	} else {
		return fmt.Errorf("inspect runtime directory %s: %w", dir, err)
	}

	ignorePath := filepath.Join(dir, ".gitignore")
	if info, err := os.Lstat(ignorePath); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("runtime ignore file %s is a symbolic link", ignorePath)
	} else if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("inspect runtime ignore file %s: %w", ignorePath, err)
	}

	if _, err := os.Lstat(ignorePath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect runtime ignore file %s: %w", ignorePath, err)
	}
	if writeErr := os.WriteFile(ignorePath, []byte("*\n"), 0o600); writeErr != nil {
		return fmt.Errorf("write runtime ignore file %s: %w", ignorePath, writeErr)
	}
	return nil
}

// FileHasChanges returns true if the given file has uncommitted changes (staged or unstaged).
func (s *Service) FileHasChanges(path string) (bool, error) {
	changed, err := s.repo.fileHasChanges(path)
	if err != nil {
		return false, fmt.Errorf("file has changes %q: %w", path, err)
	}
	return changed, nil
}

// CapturePlanChainSourceState snapshots only changed plan inputs. Clean tracked plans already allow
// close-out merges; dirty tracked and untracked plans must be reconciled after a successful chain.
func (s *Service) CapturePlanChainSourceState(planFiles []string) ([]PlanSourceState, error) {
	states := make([]PlanSourceState, 0, len(planFiles))
	for _, planFile := range planFiles {
		path := planFile
		if !filepath.IsAbs(path) {
			path = filepath.Join(s.repo.root(), path)
		}
		if resolvedDir, resolveErr := filepath.EvalSymlinks(filepath.Dir(path)); resolveErr == nil {
			path = filepath.Join(resolvedDir, filepath.Base(path))
		}
		changed, err := s.repo.fileHasChanges(path)
		if err != nil {
			return nil, fmt.Errorf("inspect source plan %q: %w", planFile, err)
		}
		if !changed {
			continue
		}
		rel, err := filepath.Rel(s.repo.root(), path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return nil, fmt.Errorf("resolve source plan %q inside repository", planFile)
		}
		info, err := os.Lstat(path)
		if err != nil {
			return nil, fmt.Errorf("inspect source plan %q: %w", planFile, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("source plan %q is not a regular file", planFile)
		}
		data, err := os.ReadFile(path) //nolint:gosec // validated regular plan path inside repository
		if err != nil {
			return nil, fmt.Errorf("read source plan %q: %w", planFile, err)
		}
		tracked, err := s.repo.fileTracked(path)
		if err != nil {
			return nil, fmt.Errorf("inspect source plan tracking for %q: %w", planFile, err)
		}
		gitState, err := s.repo.fileStateFingerprint(path)
		if err != nil {
			return nil, fmt.Errorf("capture source plan Git state for %q: %w", planFile, err)
		}
		digest := sha256.Sum256(data)
		states = append(states, PlanSourceState{
			Path: filepath.ToSlash(rel), Digest: hex.EncodeToString(digest[:]), GitState: gitState,
			Mode: uint32(info.Mode().Perm()), Tracked: tracked,
		})
	}
	return states, nil
}

// ReconcilePlanChainSourceState makes the source checkout merge-ready after a successful worktree
// chain. It refuses to touch any input whose contents changed since capture.
func (s *Service) ReconcilePlanChainSourceState(states []PlanSourceState) error {
	var reconcileErrs []error
	for _, state := range states {
		if err := s.reconcilePlanChainSourceState(state); err != nil {
			reconcileErrs = append(reconcileErrs, err)
		}
	}
	return errors.Join(reconcileErrs...)
}

func (s *Service) reconcilePlanChainSourceState(state PlanSourceState) error {
	path, err := s.planChainSourcePath(state.Path)
	if err != nil {
		return err
	}
	if err = s.validatePlanChainSourceParents(path); err != nil {
		return fmt.Errorf("refuse unsafe source plan %q: %w", state.Path, err)
	}
	if state.Tracked {
		changed, changeErr := s.repo.fileHasChanges(path)
		if changeErr != nil {
			return fmt.Errorf("inspect tracked source plan %q: %w", state.Path, changeErr)
		}
		if !changed {
			return nil // already restored by an earlier reconciliation attempt
		}
	}
	exists, err := s.capturedPlanChainSourceStillMatches(path, state)
	if err != nil {
		return err
	}
	if !exists {
		if state.Tracked {
			return fmt.Errorf("tracked source plan %q was deleted during execution; left untouched", state.Path)
		}
		return nil
	}
	if err = s.validatePlanChainSourceParents(path); err != nil {
		return fmt.Errorf("refuse unsafe source plan %q: %w", state.Path, err)
	}
	if state.Tracked {
		if err = s.repo.restoreFile(path); err != nil {
			return fmt.Errorf("restore tracked source plan %q: %w", state.Path, err)
		}
		return nil
	}
	if err = os.Remove(path); err != nil {
		return fmt.Errorf("remove consumed untracked source plan %q: %w", state.Path, err)
	}
	return nil
}

func (s *Service) planChainSourcePath(storedPath string) (string, error) {
	path := filepath.Join(s.repo.root(), filepath.FromSlash(storedPath))
	rel, err := filepath.Rel(s.repo.root(), path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("refuse source plan path outside repository: %q", storedPath)
	}
	return path, nil
}

func (s *Service) capturedPlanChainSourceStillMatches(path string, state PlanSourceState) (bool, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect source plan %q: %w", state.Path, err)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("refuse changed non-regular source plan %q", state.Path)
	}
	if uint32(info.Mode().Perm()) != state.Mode {
		return false, fmt.Errorf("source plan %q mode changed during execution; left untouched", state.Path)
	}
	data, err := os.ReadFile(path) //nolint:gosec // path is constrained to the repository root
	if err != nil {
		return false, fmt.Errorf("read source plan %q: %w", state.Path, err)
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != state.Digest {
		return false, fmt.Errorf("source plan %q changed during execution; left untouched", state.Path)
	}
	return true, s.validatePlanChainSourceGitState(path, state)
}

func (s *Service) validatePlanChainSourceGitState(path string, state PlanSourceState) error {
	gitState, err := s.repo.fileStateFingerprint(path)
	if err != nil {
		return fmt.Errorf("inspect source plan Git state for %q: %w", state.Path, err)
	}
	if gitState == state.GitState {
		return nil
	}
	if !state.Tracked {
		tracked, trackErr := s.repo.fileTracked(path)
		if trackErr != nil {
			return fmt.Errorf("inspect source plan tracking for %q: %w", state.Path, trackErr)
		}
		if tracked {
			return fmt.Errorf("source plan %q became tracked during execution; left untouched", state.Path)
		}
	}
	return fmt.Errorf("source plan %q Git state changed during execution; left untouched", state.Path)
}

// validatePlanChainSourceParents rejects path-topology changes before source reconciliation.
// A lexical containment check is insufficient because an intermediate symlink can redirect
// os.Remove or git restore outside the checkout.
func (s *Service) validatePlanChainSourceParents(path string) error {
	root := filepath.Clean(s.repo.root())
	parent := filepath.Dir(filepath.Clean(path))
	rel, err := filepath.Rel(root, parent)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return errors.New("parent path is outside repository")
	}
	current := root
	for component := range strings.SplitSeq(rel, string(filepath.Separator)) {
		if component == "" || component == "." {
			continue
		}
		current = filepath.Join(current, component)
		info, statErr := os.Lstat(current)
		switch {
		case os.IsNotExist(statErr):
			return nil
		case statErr != nil:
			return fmt.Errorf("inspect parent %s: %w", current, statErr)
		case info.Mode()&os.ModeSymlink != 0:
			return fmt.Errorf("parent %s is a symbolic link", current)
		case !info.IsDir():
			return fmt.Errorf("parent %s is not a directory", current)
		}
	}
	return nil
}

// formatDirtyFiles formats a list of dirty file paths for display in error messages.
// truncates to 10 files with "and N more" suffix.
func (s *Service) formatDirtyFiles(files []string) string {
	const maxFiles = 10
	var b strings.Builder
	for i, f := range files {
		if i >= maxFiles {
			fmt.Fprintf(&b, "  ... and %d more", len(files)-maxFiles)
			break
		}
		fmt.Fprintf(&b, "  %s\n", f)
	}
	return strings.TrimRight(b.String(), "\n")
}
