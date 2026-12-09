package processor

import (
	"context"
	"fmt"
	"path"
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
// opens the named one. it is best-effort: a Git failure marks the affected stage partial and never
// reaches the caller.
func (r *Runner) openStage(ctx context.Context, stage string) {
	r.moveStageCursor(ctx, stage)
}

// closeStage attributes the changes of the open stage and leaves no stage open, so later changes,
// such as the base merged by finalize, belong to no stage.
func (r *Runner) closeStage(ctx context.Context) {
	r.moveStageCursor(ctx, "")
}

// moveStageCursor implements openStage and closeStage; next is empty for a close.
func (r *Runner) moveStageCursor(ctx context.Context, next string) {
	if r.stageGit == nil || ctx.Err() != nil {
		return
	}
	cursor, firstOpen := r.stageCursorState()
	if cursor == nil && next == "" {
		return
	}

	opCtx, cancel := context.WithTimeout(ctx, r.stageOpTimeout())
	defer cancel()

	var failures []error
	baseline := r.firstStageBaseline(next != "" && firstOpen, &failures)

	tree, snapErr := r.stageGit.WorkingTreeSnapshotContext(opCtx)
	if snapErr != nil && ctx.Err() != nil {
		// the run is stopping: keep the cursor, so a resumed invocation attributes this stage whole
		return
	}
	if snapErr != nil {
		failures = append(failures, fmt.Errorf("snapshot: %w", snapErr))
	}

	stats, outgoingPartial, err := r.measureOutgoingStage(opCtx, cursor, tree, snapErr != nil)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		failures = append(failures, err)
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
		if next == "" {
			record.StageCursor = nil
			return
		}
		// a failed snapshot leaves the new stage without a tree: it is measured as partial when it ends
		record.StageCursor = &StageCursor{Stage: next, Tree: tree}
		entry := stageEntry(&record.Stages, next)
		entry.Partial = entry.Partial || snapErr != nil
	})

	for _, err := range failures {
		r.logStageFailure(err)
	}
}

// firstStageBaseline measures the baseline when wanted, appending a failure to failures.
func (r *Runner) firstStageBaseline(wanted bool, failures *[]error) *StageBaseline {
	if !wanted {
		return nil
	}
	measured, found, err := r.measureStageBaseline()
	if err != nil {
		*failures = append(*failures, fmt.Errorf("baseline: %w", err))
	}
	if !found {
		return nil
	}
	return &measured
}

// measureOutgoingStage diffs the open stage's tree against the new snapshot. partial is true when
// the stage cannot be measured: the new snapshot failed, the stage's own opening snapshot failed
// (reported then), or the numstat failed, which is the only case returning an error.
func (r *Runner) measureOutgoingStage(ctx context.Context, cursor *StageCursor, tree string,
	snapshotFailed bool) (stats []gitpkg.FileStat, partial bool, err error) {
	switch {
	case cursor == nil:
		return nil, false, nil
	case snapshotFailed, cursor.Tree == "":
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
	firstOpen := cursor == nil && len(r.record.Stages) == 0 && r.record.StageBaseline == nil
	return cursor, firstOpen
}

// measureStageBaseline returns the branch diff present before measurement began; found is false
// when the branch held no changes yet or no fact source is configured.
func (r *Runner) measureStageBaseline() (baseline StageBaseline, found bool, err error) {
	if r.factsSource == nil {
		return StageBaseline{}, false, nil
	}
	stats, err := r.factsSource.DiffStats(r.DiffBase())
	if err != nil {
		return StageBaseline{}, false, fmt.Errorf("diff stats: %w", err)
	}
	if stats.Additions+stats.Deletions <= 0 {
		return StageBaseline{}, false, nil
	}
	return StageBaseline{Additions: stats.Additions, Deletions: stats.Deletions}, true, nil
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

// carryStageData copies the stage fields of one record into another, deep, so a rebuilt record
// keeps every stage measured before the rebuild.
func carryStageData(dst *RunRecord, src RunRecord) {
	cloned := cloneRunRecord(RunRecord{Stages: src.Stages, StageCursor: src.StageCursor, StageBaseline: src.StageBaseline})
	dst.Stages, dst.StageCursor, dst.StageBaseline = cloned.Stages, cloned.StageCursor, cloned.StageBaseline
}
