package processor

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	gitpkg "github.com/umputun/ralphex/pkg/git"
)

// StageChange holds the lines one stage of a run changed, measured between working-tree snapshots.
// Added lines are split by path category; deletions are kept as one total.
type StageChange struct {
	Stage   string `json:"stage"`
	Code    int    `json:"code"`
	Tests   int    `json:"tests"`
	Docs    int    `json:"docs"`
	Other   int    `json:"other"`
	Deleted int    `json:"deleted"`
	// Partial is set when a snapshot or numstat failed, so the entry undercounts the stage.
	Partial bool `json:"partial,omitempty"`
}

// Added returns the stage's added lines across every category.
func (s StageChange) Added() int {
	return s.Code + s.Tests + s.Docs + s.Other
}

// addFileStats folds per-file numstat results into the stage's counters.
// Binary files arrive as 0/0 and therefore add nothing.
func (s *StageChange) addFileStats(stats []gitpkg.FileStat) {
	for _, stat := range stats {
		switch classifyChangePath(stat.Path) {
		case changeCategoryOther:
			s.Other += stat.Additions
		case changeCategoryTests:
			s.Tests += stat.Additions
		case changeCategoryDocs:
			s.Docs += stat.Additions
		default:
			s.Code += stat.Additions
		}
		s.Deleted += stat.Deletions
	}
}

// StageCursor names the stage currently open and the working-tree snapshot taken when it opened.
type StageCursor struct {
	Stage string `json:"stage"`
	Tree  string `json:"tree,omitempty"`
}

// StageBaseline is the size of the branch diff when stage measurement began, so lines the branch
// already held are not mistaken for the tasks stage's own work.
type StageBaseline struct {
	Additions int `json:"additions"`
	Deletions int `json:"deletions"`
}

// changeCategory is the fixed, non-configurable class a changed path is counted under.
type changeCategory int

const (
	changeCategoryCode changeCategory = iota
	changeCategoryTests
	changeCategoryDocs
	changeCategoryOther
)

// vendoredSegments mark third-party code wherever they appear as a directory.
var vendoredSegments = map[string]bool{"vendor": true, "node_modules": true, "third_party": true}

// lockFiles are generated dependency manifests counted as other.
var lockFiles = map[string]bool{
	"go.sum": true, "package-lock.json": true, "yarn.lock": true, "pnpm-lock.yaml": true, "Cargo.lock": true,
}

// testSegments mark test trees wherever they appear as a directory.
var testSegments = map[string]bool{"test": true, "tests": true, "testdata": true, "__tests__": true, "e2e": true}

// docExtensions are compared case-insensitively.
var docExtensions = map[string]bool{".md": true, ".rst": true, ".adoc": true}

// classifyChangePath sorts a Git-printed, forward-slash path into a category. Rules are checked in
// the order other, tests, docs, code, so vendored tests count as other and tests under docs/ as tests.
func classifyChangePath(p string) changeCategory {
	segments := strings.Split(p, "/")
	dirs, base := segments[:len(segments)-1], segments[len(segments)-1]

	if lockFiles[base] || strings.HasSuffix(base, ".lock") || anySegment(dirs, vendoredSegments) {
		return changeCategoryOther
	}
	if anySegment(dirs, testSegments) || isTestFileName(base) {
		return changeCategoryTests
	}
	if docExtensions[strings.ToLower(path.Ext(base))] || (len(dirs) > 0 && dirs[0] == "docs") {
		return changeCategoryDocs
	}
	return changeCategoryCode
}

func anySegment(dirs []string, set map[string]bool) bool {
	for _, dir := range dirs {
		if set[dir] {
			return true
		}
	}
	return false
}

func isTestFileName(base string) bool {
	return strings.Contains(base, "_test.") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") ||
		strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "Tests.cs") || strings.HasSuffix(base, "Test.cs")
}

// StageGit takes the working-tree snapshots that attribute changed lines to the stages of a run,
// and measures the branch diff present when measurement begins. Every call takes the stage
// operation's context, so a stalled vcs_command cannot outlive its timeout or the run.
type StageGit interface {
	WorkingTreeSnapshotContext(ctx context.Context) (string, error)
	TreeNumstatContext(ctx context.Context, from, to string) ([]gitpkg.FileStat, error)
	// ResolveDiffBaseContext returns the commit DiffStatsContext measures base from, or "" for none.
	ResolveDiffBaseContext(ctx context.Context, base string) (string, error)
	DiffStatsContext(ctx context.Context, base string) (gitpkg.DiffStats, error)
	DiffNameStatusContext(ctx context.Context, base string) ([]gitpkg.FileChange, error)
	// Root returns the absolute, symlink-resolved repository root the snapshots describe.
	Root() string
}

// stage keys of the run's measured stages; each external reviewer is keyed by ExternalReviewer.Key.
const (
	stageTasks          = "tasks"
	stageInternalReview = "internal review"
	stagePostReview     = "post-review"
)

// stageSnapshotTimeout bounds one stage change: the snapshot and the numstat that follows it.
const stageSnapshotTimeout = 2 * time.Minute

// SetStageGit configures per-stage change measurement. a nil source turns every stage change into
// a no-op, so the report carries no stage table.
func (r *Runner) SetStageGit(g StageGit) {
	r.stageGit = g
}

// SetStageSourceRoot names the root of the checkout loopai was started in, for a run executing in a
// linked worktree whose root the stage source reports instead. An absolute plans_dir names a
// directory of that checkout, so it is made repository-relative against it when it does not lie in
// the worktree.
func (r *Runner) SetStageSourceRoot(root string) {
	r.stageSourceRoot = root
}

// openStage attributes the working-tree changes since the open stage's snapshot to that stage and
// opens the named one; an empty stage only closes the open one. It is best-effort: a Git failure
// marks the affected stage partial and never reaches the caller. With reports disabled nothing is
// measured, since the report's stage table is the only reader of the measurements.
func (r *Runner) openStage(ctx context.Context, stage string) {
	if r.stageGit == nil || !r.cfg.ReportEnabled || ctx.Err() != nil {
		return
	}
	cursor, firstOpen := r.stageCursorState()
	if cursor == nil && stage == "" {
		return
	}

	opCtx, cancel := context.WithTimeout(ctx, r.stageOpTimeout())
	defer cancel()

	var baseline *StageBaseline
	if stage != "" && firstOpen {
		baseline = r.stageBaseline(opCtx)
		if ctx.Err() != nil {
			return
		}
	}

	tree, snapErr := r.stageGit.WorkingTreeSnapshotContext(opCtx)
	if snapErr != nil {
		if ctx.Err() != nil {
			// the run is stopping: keep the cursor, so a resumed invocation attributes this stage whole
			return
		}
		r.logStageFailure(fmt.Errorf("snapshot: %w", snapErr))
		tree = "" // the new stage gets no tree: it is measured as partial when it ends
	}

	stats, outgoingPartial, err := r.measureOutgoingStage(opCtx, cursor, tree)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		r.logStageFailure(err)
	}

	r.updateStageRecord(func(record *RunRecord) {
		if baseline != nil && record.StageBaseline == nil {
			record.StageBaseline = baseline
		}
		if cursor != nil {
			entry := stageEntry(&record.Stages, cursor.Stage)
			entry.addFileStats(stats)
			entry.Partial = entry.Partial || outgoingPartial
		}
		if stage == "" {
			record.StageCursor = nil
			return
		}
		record.StageCursor = &StageCursor{Stage: stage, Tree: tree}
		entry := stageEntry(&record.Stages, stage)
		entry.Partial = entry.Partial || tree == ""
	})
}

// closeStage attributes the changes of the open stage and leaves no stage open, so later changes,
// such as the base merged by finalize, belong to no stage.
func (r *Runner) closeStage(ctx context.Context) {
	r.openStage(ctx, "")
}

// measureOutgoingStage diffs the open stage's tree against the new snapshot. partial is true when
// the stage cannot be measured: the new snapshot failed (tree is empty), the stage's own opening
// snapshot failed (reported then), or the numstat failed, which is the only case returning an error.
func (r *Runner) measureOutgoingStage(ctx context.Context, cursor *StageCursor,
	tree string) (stats []gitpkg.FileStat, partial bool, err error) {
	switch {
	case cursor == nil:
		return nil, false, nil
	case tree == "", cursor.Tree == "":
		return nil, true, nil
	}
	stats, err = r.stageGit.TreeNumstatContext(ctx, cursor.Tree, tree)
	if err != nil {
		return nil, true, fmt.Errorf("numstat %s: %w", cursor.Stage, err)
	}
	return stats, false, nil
}

// stageCursorState returns a copy of the open stage and whether the record holds no stage data yet.
func (r *Runner) stageCursorState() (*StageCursor, bool) {
	if r.recorder != nil {
		r.recorder.mu.Lock()
		defer r.recorder.mu.Unlock()
	}
	var cursor *StageCursor
	if r.record.StageCursor != nil {
		copied := *r.record.StageCursor
		cursor = &copied
	}
	return cursor, !r.record.hasStageData()
}

// stageBaseline returns the branch diff present before measurement began, or nil when the branch
// held no changes yet or its only changes are plan files: loopai commits an uncommitted plan on the
// new branch before the run starts, and those lines are no work the tasks row could be compared
// with. Both lookups take the commit the diff base resolves to, since a bare branch name can
// reach a different revision in each: a remote-tracking branch for the stats and a same-named tag
// for the name-status. A failed resolution or diff-stats lookup records no baseline. A failed
// name-status lookup keeps it, because a baseline only hides the vs tasks column and states the
// pre-existing size, while a missing one would present those lines as if measurement had begun on
// a clean branch. Every failure is logged unless the run is stopping.
func (r *Runner) stageBaseline(ctx context.Context) *StageBaseline {
	base, err := r.stageGit.ResolveDiffBaseContext(ctx, r.DiffBase())
	if err != nil {
		r.logStageBaselineFailure(ctx, fmt.Errorf("baseline: resolve diff base: %w", err))
		return nil
	}
	if base == "" {
		return nil // an unresolvable base gives zero diff stats, so no baseline either
	}
	stats, err := r.stageGit.DiffStatsContext(ctx, base)
	if err != nil {
		r.logStageBaselineFailure(ctx, fmt.Errorf("baseline: diff stats: %w", err))
		return nil
	}
	if stats.Additions+stats.Deletions <= 0 {
		return nil
	}
	baseline := &StageBaseline{Additions: stats.Additions, Deletions: stats.Deletions}
	changes, err := r.stageGit.DiffNameStatusContext(ctx, base)
	if err != nil {
		r.logStageBaselineFailure(ctx, fmt.Errorf("baseline: diff name-status: %w", err))
		return baseline
	}
	root := r.stageGit.Root()
	if !slices.ContainsFunc(changes, func(change gitpkg.FileChange) bool { return !r.isPlanPath(root, change.Path) }) {
		return nil
	}
	return baseline
}

func (r *Runner) logStageBaselineFailure(ctx context.Context, err error) {
	if ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return // the run is stopping, not failing
	}
	r.logStageFailure(err)
}

// isPlanPath reports whether a Git-printed, repository-relative path is the run's plan file or a
// Markdown file directly in the plans directory, such as the other plans of a chain committed
// together with the first one. Both configured paths are first brought into the repository-relative
// forms Git may print for them, so neither a suffix, an absolute plans directory, nor a symlink
// inside the repository decides the match. The plan file is the copy the run ticks, inside root; an
// absolute plans directory may instead name the invoking checkout's, which a worktree run reaches
// through the source root.
func (r *Runner) isPlanPath(root, p string) bool {
	if slices.Contains(repoRelativePaths(root, r.cfg.PlanFile), p) {
		return true
	}
	plansDir := "docs/plans"
	if r.cfg.AppConfig != nil && r.cfg.AppConfig.PlansDir != "" {
		plansDir = r.cfg.AppConfig.PlansDir
	}
	dirs := repoRelativePaths(root, plansDir)
	if len(dirs) == 0 && r.stageSourceRoot != "" {
		dirs = repoRelativePaths(r.stageSourceRoot, plansDir)
	}
	return strings.EqualFold(path.Ext(p), ".md") && slices.Contains(dirs, path.Dir(p))
}

// repoRelativePaths returns the forward-slash paths Git may print for p, relative to the repository
// root: p as given and, when symlinks lead it elsewhere, p resolved. Both count because Git lists a
// symlink under its own path but a file reached through a symlinked directory under the target's.
// A relative p is taken as relative to the root, where loopai runs; an absolute one is made relative
// to root, which is symlink-resolved. Forms outside the repository are dropped, so the result is
// empty when p is empty or lies outside it.
func repoRelativePaths(root, p string) []string {
	if p == "" {
		return nil
	}
	var forms []string
	add := func(rel string) {
		if inside, ok := insideRepo(rel); ok && !slices.Contains(forms, inside) {
			forms = append(forms, inside)
		}
	}
	abs := p
	if filepath.IsAbs(p) {
		if root == "" {
			return nil
		}
		if rel, err := filepath.Rel(root, p); err == nil {
			add(rel)
		}
	} else {
		add(filepath.Clean(p))
		if root == "" {
			return forms
		}
		abs = filepath.Join(root, p)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		// the path itself may be gone; its directory still identifies where it was
		dir, dirErr := filepath.EvalSymlinks(filepath.Dir(abs))
		if dirErr != nil {
			return forms
		}
		resolved = filepath.Join(dir, filepath.Base(abs))
	}
	if rel, err := filepath.Rel(root, resolved); err == nil {
		add(rel)
	}
	return forms
}

// insideRepo converts a cleaned root-relative path to forward slashes, rejecting one that leaves
// the repository.
func insideRepo(rel string) (string, bool) {
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func (r *Runner) updateStageRecord(mutate func(*RunRecord)) {
	if r.recorder == nil {
		mutate(&r.record)
		return
	}
	r.recorder.update(mutate)
}

func (r *Runner) stageOpTimeout() time.Duration {
	if r.stageTimeout > 0 {
		return r.stageTimeout
	}
	return stageSnapshotTimeout
}

// logStageFailure reports the first stage measurement failure of a run; later ones only mark
// their stages partial.
func (r *Runner) logStageFailure(err error) {
	if r.stageFailureLogged {
		return
	}
	r.stageFailureLogged = true
	r.log.Print("stage changes: %v; the report's stage table is partial", err)
}

// stageEntry returns the stage's entry, appending an empty one on first use, so entries keep the
// order in which stages first opened.
func stageEntry(stages *[]StageChange, stage string) *StageChange {
	for i := range *stages {
		if (*stages)[i].Stage == stage {
			return &(*stages)[i]
		}
	}
	*stages = append(*stages, StageChange{Stage: stage})
	return &(*stages)[len(*stages)-1]
}

// hasStageData reports whether the record carries any stage measurement worth persisting.
func (record RunRecord) hasStageData() bool {
	return len(record.Stages) > 0 || record.StageCursor != nil || record.StageBaseline != nil
}

// carryStageData copies the stage fields of a record being replaced into its replacement, so a
// rebuilt record keeps every stage measured before the rebuild.
func carryStageData(dst *RunRecord, src RunRecord) {
	dst.Stages, dst.StageCursor, dst.StageBaseline = src.Stages, src.StageCursor, src.StageBaseline
}
