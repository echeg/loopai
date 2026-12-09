package processor

import (
	"context"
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

// StageGit takes the working-tree snapshots that attribute changed lines to the stages of a run.
type StageGit interface {
	WorkingTreeSnapshotContext(ctx context.Context) (string, error)
	TreeNumstatContext(ctx context.Context, from, to string) ([]gitpkg.FileStat, error)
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

// openStage attributes the working-tree changes since the open stage's snapshot to that stage and
// opens the named one; an empty stage only closes the open one. It is best-effort: a Git failure
// marks the affected stage partial and never reaches the caller.
func (r *Runner) openStage(ctx context.Context, stage string) {
	if r.stageGit == nil || ctx.Err() != nil {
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
		baseline = r.stageBaseline()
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

// stageBaseline returns the branch diff present before measurement began, or nil when no fact
// source is configured, the branch held no changes yet, or its only changes are plan files: loopai
// commits an uncommitted plan on the new branch before the run starts, and those lines are no work
// the tasks row could be compared with. A failure is logged and records no baseline.
func (r *Runner) stageBaseline() *StageBaseline {
	if r.factsSource == nil {
		return nil
	}
	base := r.DiffBase()
	stats, err := r.factsSource.DiffStats(base)
	if err != nil {
		r.logStageFailure(fmt.Errorf("baseline: diff stats: %w", err))
		return nil
	}
	if stats.Additions+stats.Deletions <= 0 {
		return nil
	}
	changes, err := r.factsSource.DiffNameStatus(base)
	if err != nil {
		r.logStageFailure(fmt.Errorf("baseline: diff name-status: %w", err))
		return nil
	}
	if !slices.ContainsFunc(changes, func(change gitpkg.FileChange) bool { return !r.isPlanPath(change.Path) }) {
		return nil
	}
	return &StageBaseline{Additions: stats.Additions, Deletions: stats.Deletions}
}

// isPlanPath reports whether a Git-printed, repository-relative path is the run's plan file or a
// Markdown file directly in the plans directory, such as the other plans of a chain committed
// together with the first one.
func (r *Runner) isPlanPath(p string) bool {
	if r.cfg.PlanFile != "" {
		planFile := filepath.ToSlash(filepath.Clean(r.cfg.PlanFile))
		if planFile == p || strings.HasSuffix(planFile, "/"+p) {
			return true
		}
	}
	plansDir := "docs/plans"
	if r.cfg.AppConfig != nil && r.cfg.AppConfig.PlansDir != "" {
		plansDir = r.cfg.AppConfig.PlansDir
	}
	return path.Dir(p) == path.Clean(filepath.ToSlash(plansDir)) && strings.EqualFold(path.Ext(p), ".md")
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
