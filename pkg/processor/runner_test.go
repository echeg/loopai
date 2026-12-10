package processor

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/ralphex/pkg/config"
	"github.com/umputun/ralphex/pkg/executor"
	gitpkg "github.com/umputun/ralphex/pkg/git"
	"github.com/umputun/ralphex/pkg/processor/mocks"
	"github.com/umputun/ralphex/pkg/processor/phase"
	"github.com/umputun/ralphex/pkg/status"
)

// newMockExecutor creates a mock executor with predefined results.
func newMockExecutor(results []executor.Result) *mocks.ExecutorMock {
	idx := 0
	return &mocks.ExecutorMock{
		RunFunc: func(_ context.Context, _ string) executor.Result {
			if idx >= len(results) {
				return executor.Result{Error: errors.New("no more mock results")}
			}
			result := results[idx]
			idx++
			return result
		},
	}
}

// newMockLogger creates a mock logger with no-op implementations.
func newRunnerMockLogger(path string) *mocks.LoggerMock {
	return &mocks.LoggerMock{
		PrintFunc:          func(_ string, _ ...any) {},
		PrintRawFunc:       func(_ string, _ ...any) {},
		PrintSectionFunc:   func(_ status.Section) {},
		PrintAlignedFunc:   func(_ string) {},
		LogQuestionFunc:    func(_ string, _ []string) {},
		LogAnswerFunc:      func(_ string) {},
		LogDraftReviewFunc: func(_, _ string) {},
		PathFunc:           func() string { return path },
	}
}

type testTaskPhase struct {
	runFunc                  func(ctx context.Context) error
	validatePlanHasTasksFunc func() error
}

func (p testTaskPhase) Run(ctx context.Context) error {
	if p.runFunc == nil {
		return nil
	}
	return p.runFunc(ctx)
}

func (p testTaskPhase) ValidatePlanHasTasks() error {
	if p.validatePlanHasTasksFunc == nil {
		return nil
	}
	return p.validatePlanHasTasksFunc()
}

type testReviewPhase struct {
	firstFunc func(ctx context.Context, prefix string) error
	loopFunc  func(ctx context.Context, prefix string) error
}

func (p testReviewPhase) First(ctx context.Context, prefix string) error {
	if p.firstFunc == nil {
		return nil
	}
	return p.firstFunc(ctx, prefix)
}

func (p testReviewPhase) Loop(ctx context.Context, prefix string) error {
	if p.loopFunc == nil {
		return nil
	}
	return p.loopFunc(ctx, prefix)
}

type testExternalReviewPhase struct {
	toolValue   string
	hadFindings bool
	runErr      error
	runFunc     func(ctx context.Context) error
}

func (p testExternalReviewPhase) Label() string {
	if p.toolValue == "" {
		return "codex"
	}
	return p.toolValue
}

func (p testExternalReviewPhase) Enabled() bool { return p.toolValue != "none" }

func (p testExternalReviewPhase) SetResume(int, bool) {}

func (p testExternalReviewPhase) Run(ctx context.Context) (phase.ExternalReviewOutcome, error) {
	if p.runFunc != nil {
		if err := p.runFunc(ctx); err != nil {
			return phase.ExternalReviewOutcome{}, err
		}
	}
	return phase.ExternalReviewOutcome{HadFindings: p.hadFindings}, p.runErr
}

type testFinalizePhase struct {
	runFunc func(ctx context.Context) error
	outcome phase.FinalizeOutcome
}

func (p testFinalizePhase) Run(ctx context.Context) (phase.FinalizeOutcome, error) {
	outcome := p.outcome
	if outcome.Status == "" {
		outcome.Status = phase.FinalizeSkipped
	}
	if p.runFunc == nil {
		return outcome, nil
	}
	return outcome, p.runFunc(ctx)
}

// upToDateFinalizeGit is a FinalizeGit whose branch already contains the base, so the finalize
// phase runs only its validation session and leaves the repository untouched.
type upToDateFinalizeGit struct{}

func (upToDateFinalizeGit) HeadHash() (string, error)            { return "head", nil }
func (upToDateFinalizeGit) CurrentBranch() (string, error)       { return "feature", nil }
func (upToDateFinalizeGit) IsDirty() (bool, error)               { return false, nil }
func (upToDateFinalizeGit) OperationInProgress() (string, error) { return "", nil }
func (upToDateFinalizeGit) FetchContext(context.Context, string, string) (string, error) {
	return "base", nil
}
func (upToDateFinalizeGit) MergeRemoteNoCommitContext(context.Context, string) (gitpkg.MergeResult, error) {
	return gitpkg.MergeResult{State: gitpkg.MergeUpToDate, Target: "base"}, nil
}
func (upToDateFinalizeGit) StageZeroSnapshot() (gitpkg.MergeSnapshot, error) {
	return gitpkg.MergeSnapshot{}, nil
}
func (upToDateFinalizeGit) CommitMergeContext(context.Context, string) error { return nil }
func (upToDateFinalizeGit) CommitParents(string) ([]string, error)           { return nil, nil }
func (upToDateFinalizeGit) ChangedOutside(gitpkg.MergeSnapshot, []string, string) ([]string, error) {
	return nil, nil
}
func (upToDateFinalizeGit) MergeAbortContext(context.Context, gitpkg.MergeSnapshot) error { return nil }
func (upToDateFinalizeGit) RestoreHeadContext(context.Context, string) error              { return nil }
func (upToDateFinalizeGit) AbortCleanMergeContext(context.Context) error                  { return nil }

type testReportPhase struct {
	runFunc func(ctx context.Context, facts string) (string, error)
}

func (p testReportPhase) Run(ctx context.Context, facts string) (string, error) {
	if p.runFunc == nil {
		return "", nil
	}
	return p.runFunc(ctx, facts)
}

type testPlanCreationPhase struct {
	runFunc func(ctx context.Context) error
}

func (p testPlanCreationPhase) Run(ctx context.Context) error {
	if p.runFunc == nil {
		return nil
	}
	return p.runFunc(ctx)
}

func TestRunner_Run_UnknownMode(t *testing.T) {
	log := newRunnerMockLogger("")
	claude := newMockExecutor(nil)
	codex := newMockExecutor(nil)

	r := NewWithExecutors(Config{Mode: "invalid"}, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown mode")
}

func TestRunner_RunFull_NoPlanFile(t *testing.T) {
	log := newRunnerMockLogger("")
	claude := newMockExecutor(nil)
	codex := newMockExecutor(nil)

	r := NewWithExecutors(Config{Mode: ModeFull}, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "plan file required")
}

func TestRunner_NewWithExecutors_NilPhaseHolder(t *testing.T) {
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [x] done"), 0o600))

	log := newRunnerMockLogger("progress.txt")
	task := newMockExecutor([]executor.Result{{Output: "done", Signal: status.Completed}})
	cfg := Config{Mode: ModeTasksOnly, PlanFile: planFile, MaxIterations: 1, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: task}, nil)

	require.NotNil(t, r.phaseHolder)
	require.NoError(t, r.Run(t.Context()))
	assert.Equal(t, status.PhaseTask, r.phaseHolder.Get())
}

func TestRunner_SetGitCheckerPopulatesRunnerAndPhaseDeps(t *testing.T) {
	r := &Runner{}
	checker := &mocks.GitCheckerMock{}

	r.SetGitChecker(checker)

	assert.Equal(t, checker, r.git)
	require.NotNil(t, r.deps)
	assert.Equal(t, checker, r.deps.Git)
}

func TestRunner_RunFull_Success(t *testing.T) {
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	// all tasks complete - no [ ] checkboxes
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [x] done"), 0o600))

	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor([]executor.Result{
		{Output: "task done", Signal: status.Completed},        // task phase completes
		{Output: "review done", Signal: status.ReviewDone},     // first review
		{Output: "review done", Signal: status.ReviewDone},     // pre-codex review loop
		{Output: "fixed issues"},                               // codex eval iter 1 — findings fixed
		{Output: "done", Signal: status.CodexDone},             // codex eval iter 2 — no more findings
		{Output: "review done", Signal: status.ReviewDone},     // post-codex review loop
		{Output: "finalize done", Signal: status.FinalizeDone}, // finalize step
		{Output: "# Report: full run\n\n## Summary\ncomplete"}, // report step
	})
	codex := newMockExecutor([]executor.Result{
		{Output: "found issue in foo.go"}, // codex iteration 1 — finds issues
		{Output: "no issues found"},       // codex iteration 2 — clean
	})

	cfg := Config{
		Mode: ModeFull, PlanFile: planFile, MaxIterations: 50,
		IterationDelayMs: 1, CodexEnabled: true, FinalizeEnabled: true, FinalizeBase: "master", ReportEnabled: true,
		AppConfig: testAppConfig(t),
	}
	var phases []status.Phase
	holder := &status.PhaseHolder{}
	holder.OnChange(func(_, next status.Phase) { phases = append(phases, next) })
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, holder)
	r.SetFinalizeGit(upToDateFinalizeGit{})
	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Len(t, codex.RunCalls(), 2)
	assert.Equal(t, status.PhaseReport, phases[len(phases)-1])
	assert.Contains(t, r.Report(), "# Report: full run")
	assert.Equal(t, FinalizeOutcome{Status: FinalizeUpToDate, Base: "origin/master", BaseSHA: "base"}, r.FinalizeOutcome())
}

func TestRunner_RunFinalizeRecordsOutcome(t *testing.T) {
	blocked := phase.FinalizeOutcome{Status: phase.FinalizeBlocked, Reason: "tests failed", Files: []string{"a.go"},
		Base: "origin/master", BaseSHA: "abc"}
	r := NewWithExecutors(Config{Mode: ModeCodexOnly}, newRunnerMockLogger(""), Executors{Task: newMockExecutor(nil)}, nil)
	assert.Equal(t, FinalizeSkipped, r.FinalizeOutcome().Status, "no finalize before a run")

	r.phases.finalize = testFinalizePhase{outcome: blocked}
	require.NoError(t, r.Run(t.Context()))
	assert.Equal(t, blocked, r.FinalizeOutcome())
	require.NotNil(t, r.record.Finalize)
	assert.Equal(t, blocked, *r.record.Finalize)

	r.phases.finalize = testFinalizePhase{}
	require.NoError(t, r.Run(t.Context()))
	assert.Equal(t, FinalizeSkipped, r.FinalizeOutcome().Status)
	assert.Nil(t, r.record.Finalize, "a skipped finalize leaves no record and clears the previous run's")

	r.phases.finalize = testFinalizePhase{runFunc: func(context.Context) error { return context.Canceled }}
	err := r.Run(t.Context())
	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, err.Error(), "finalize phase")
}

func TestRunner_FactsBaseFollowsFinalizeMerge(t *testing.T) {
	tests := []struct {
		name          string
		defaultBranch string
		outcome       FinalizeOutcome
		want          string
	}{
		{name: "no finalize", defaultBranch: "master", want: "master"},
		{name: "up to date", defaultBranch: "master",
			outcome: FinalizeOutcome{Status: FinalizeUpToDate, Base: "origin/master"}, want: "origin/master"},
		{name: "merged", defaultBranch: "master",
			outcome: FinalizeOutcome{Status: FinalizeMerged, Base: "origin/master"}, want: "origin/master"},
		{name: "resolved from remote-tracking default", defaultBranch: "origin/master",
			outcome: FinalizeOutcome{Status: FinalizeResolved, Base: "origin/master"}, want: "origin/master"},
		{name: "blocked", defaultBranch: "master",
			outcome: FinalizeOutcome{Status: FinalizeBlocked, Base: "origin/master"}, want: "master"},
		{name: "commit diff base", defaultBranch: "abc123",
			outcome: FinalizeOutcome{Status: FinalizeMerged, Base: "origin/master"}, want: "abc123"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &Runner{cfg: Config{DefaultBranch: tc.defaultBranch}, finalizeOutcome: tc.outcome}
			assert.Equal(t, tc.want, r.DiffBase())
		})
	}
}

func TestRunner_RunFull_NoCodexFindings(t *testing.T) {
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [x] done"), 0o600))

	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor([]executor.Result{
		{Output: "task done", Signal: status.Completed},
		{Output: "review done", Signal: status.ReviewDone},  // first review
		{Output: "review done", Signal: status.ReviewDone},  // pre-codex review loop
		{Output: "done", Signal: status.ExternalReviewDone}, // evaluator confirms empty external result
	})
	codex := newMockExecutor([]executor.Result{
		{Output: ""}, // codex finds nothing
	})

	cfg := Config{Mode: ModeFull, PlanFile: planFile, MaxIterations: 50, CodexEnabled: true, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.NoError(t, err)
}

func TestRunner_RunFull_CodexExecutor_ExplicitNoneSkipsExternalReview(t *testing.T) {
	// an explicit external_review_tool=none must skip the external phase even
	// when codex is the primary executor and an external executor was supplied.
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [x] done"), 0o600))

	log := newRunnerMockLogger("progress.txt")
	task := newMockExecutor([]executor.Result{
		{Output: "task done", Signal: status.Completed},    // task phase
		{Output: "review done", Signal: status.ReviewDone}, // first review
		{Output: "review done", Signal: status.ReviewDone}, // pre-codex review loop
	})
	external := newMockExecutor(nil) // must never be called

	appCfg := testAppConfig(t)

	cfg := Config{
		TaskModel:          "codex:gpt-6.2-astra",
		Mode:               ModeFull,
		ExternalReviewTool: "none",
		PlanFile:           planFile,
		MaxIterations:      50,
		CodexEnabled:       true, // explicit ExternalReviewTool="none" wins
		AppConfig:          appCfg,
	}
	r := NewWithExecutors(cfg, log, Executors{Task: task, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolNone, Exec: external}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Len(t, task.RunCalls(), 3, "task executor should run for task phase, first review, and pre-codex review loop")
	assert.Empty(t, external.RunCalls(), "external executor must never be called when ExternalReviewTool=none")
}

func TestRunner_RunReviewOnly_Success(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor([]executor.Result{
		{Output: "review done", Signal: status.ReviewDone}, // first review
		{Output: "review done", Signal: status.ReviewDone}, // pre-codex review loop
		{Output: "fixed issues"},                           // codex eval iter 1 — findings fixed
		{Output: "done", Signal: status.CodexDone},         // codex eval iter 2 — no more findings
		{Output: "review done", Signal: status.ReviewDone}, // post-codex review loop
	})
	codex := newMockExecutor([]executor.Result{
		{Output: "found issue"},     // codex iteration 1
		{Output: "no issues found"}, // codex iteration 2
	})

	cfg := Config{Mode: ModeReview, MaxIterations: 50, IterationDelayMs: 1, CodexEnabled: true, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Len(t, codex.RunCalls(), 2)
}

func TestRunner_RunCodexOnly_Success(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor([]executor.Result{
		{Output: "fixed issues"},                           // codex eval iter 1 — findings fixed
		{Output: "done", Signal: status.CodexDone},         // codex eval iter 2 — no more findings
		{Output: "review done", Signal: status.ReviewDone}, // post-codex review loop
	})
	codex := newMockExecutor([]executor.Result{
		{Output: "found issue"},     // codex iteration 1
		{Output: "no issues found"}, // codex iteration 2
	})

	cfg := Config{Mode: ModeCodexOnly, MaxIterations: 50, IterationDelayMs: 1, CodexEnabled: true, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Len(t, codex.RunCalls(), 2)
}

func TestRunner_RunCodexOnly_NoFindings(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	// An empty reviewer result still requires evaluator confirmation before the
	// post-external review can be skipped.
	claude := newMockExecutor([]executor.Result{{Output: "done", Signal: status.ExternalReviewDone}})
	codex := newMockExecutor([]executor.Result{
		{Output: ""}, // no findings
	})

	cfg := Config{Mode: ModeCodexOnly, MaxIterations: 50, CodexEnabled: true, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Len(t, claude.RunCalls(), 1)
	assertLogContains(t, log, "external review phases completed successfully")
	require.NotEmpty(t, log.PrintSectionCalls())
	assert.Equal(t, "external review (codex)", log.PrintSectionCalls()[0].Section.Label)
}

func TestRunner_MaxExternalIterations_ExplicitLimit(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	// codex loop: 2 iterations (each = codex + claude eval), then post-codex review
	claude := newMockExecutor([]executor.Result{
		{Output: "still issues"},                           // codex eval iter 1 (no CodexDone)
		{Output: "still issues"},                           // codex eval iter 2 (no CodexDone)
		{Output: "review done", Signal: status.ReviewDone}, // post-codex review loop
	})
	codex := newMockExecutor([]executor.Result{
		{Output: "found issue 1"},
		{Output: "found issue 2"},
	})

	cfg := Config{
		Mode: ModeCodexOnly, MaxIterations: 50, IterationDelayMs: 1,
		MaxExternalIterations: 2, CodexEnabled: true, AppConfig: testAppConfig(t),
	}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Len(t, codex.RunCalls(), 2, "codex should be called exactly MaxExternalIterations times")
}

func TestRunner_MaxExternalIterations_DerivedFormula(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	// with MaxIterations=15 and MaxExternalIterations=0 (auto): derived = max(3, 15/5) = 3
	claude := newMockExecutor([]executor.Result{
		{Output: "still issues"},                           // codex eval iter 1
		{Output: "still issues"},                           // codex eval iter 2
		{Output: "still issues"},                           // codex eval iter 3
		{Output: "review done", Signal: status.ReviewDone}, // post-codex review loop
	})
	codex := newMockExecutor([]executor.Result{
		{Output: "found issue 1"},
		{Output: "found issue 2"},
		{Output: "found issue 3"},
	})

	cfg := Config{
		Mode: ModeCodexOnly, MaxIterations: 15, IterationDelayMs: 1,
		MaxExternalIterations: 0, CodexEnabled: true, AppConfig: testAppConfig(t),
	}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Len(t, codex.RunCalls(), 3, "codex should use derived formula: max(3, 15/5) = 3")
}

func TestRunner_CodexDisabled_SkipsCodexPhase(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	// codex disabled → no findings → post-codex review skipped
	claude := newMockExecutor(nil)
	codex := newMockExecutor(nil)

	cfg := Config{Mode: ModeCodexOnly, MaxIterations: 50, CodexEnabled: false, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolNone, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Empty(t, codex.RunCalls(), "codex should not be called when disabled")
}

func TestRunner_RunTasksOnly_Success(t *testing.T) {
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	// all tasks complete - no [ ] checkboxes
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [x] done"), 0o600))

	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor([]executor.Result{
		{Output: "task done", Signal: status.Completed}, // task phase completes
	})
	codex := newMockExecutor(nil)

	cfg := Config{Mode: ModeTasksOnly, PlanFile: planFile, MaxIterations: 50, ReportEnabled: true, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Empty(t, codex.RunCalls(), "codex should not be called in tasks-only mode")
	assert.Len(t, claude.RunCalls(), 1)
	assert.Empty(t, r.Report(), "tasks-only mode must not generate a completion report")
}

func TestRunner_RunTasksOnly_NoPlanFile(t *testing.T) {
	log := newRunnerMockLogger("")
	claude := newMockExecutor(nil)
	codex := newMockExecutor(nil)

	r := NewWithExecutors(Config{Mode: ModeTasksOnly}, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "plan file required")
}

func TestRunner_RunTasksOnly_TaskPhaseError(t *testing.T) {
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [ ] todo"), 0o600))

	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor([]executor.Result{
		{Output: "error", Signal: status.Failed}, // first try
		{Output: "error", Signal: status.Failed}, // retry
	})
	codex := newMockExecutor(nil)

	cfg := Config{Mode: ModeTasksOnly, PlanFile: planFile, MaxIterations: 10, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "FAILED signal")
}

func TestRunner_RunTasksOnly_NoReviews(t *testing.T) {
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [x] done\n### Task 2: second\n- [x] done"), 0o600))

	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor([]executor.Result{
		{Output: "task done", Signal: status.Completed},
	})
	codex := newMockExecutor(nil)

	cfg := Config{
		Mode:          ModeTasksOnly,
		PlanFile:      planFile,
		MaxIterations: 50,
		CodexEnabled:  true, // enabled but should not run in tasks-only mode
		AppConfig:     testAppConfig(t),
	}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.NoError(t, err)
	// verify no review or codex phases ran - only task phase
	assert.Len(t, claude.RunCalls(), 1, "only task phase should run")
	assert.Empty(t, codex.RunCalls(), "codex should not run in tasks-only mode")
}

func TestRunner_CodexPhase_Error(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor([]executor.Result{
		{Output: "review done", Signal: status.ReviewDone}, // first review
		{Output: "review done", Signal: status.ReviewDone}, // pre-codex review loop
	})
	codex := newMockExecutor([]executor.Result{
		{Error: errors.New("codex error")},
	})

	cfg := Config{Mode: ModeReview, MaxIterations: 50, CodexEnabled: true, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "codex")
	assert.Len(t, codex.RunCalls(), 1, "codex should be called once")
}

func TestRunner_ClaudeExecution_Error(t *testing.T) {
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [ ] todo"), 0o600))

	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor([]executor.Result{
		{Error: errors.New("claude error")},
	})
	codex := newMockExecutor(nil)

	cfg := Config{Mode: ModeFull, PlanFile: planFile, MaxIterations: 10, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "claude execution")
}

func TestRunner_RunFull_NoTaskSections(t *testing.T) {
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Overview\n## Goals\n- describe architecture"), 0o600))

	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor(nil)
	codex := newMockExecutor(nil)

	cfg := Config{Mode: ModeFull, PlanFile: planFile, MaxIterations: 10, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no executable task sections")
	assert.Empty(t, claude.RunCalls(), "claude must not be invoked when plan has no task sections")
	assert.Empty(t, codex.RunCalls(), "codex must not be invoked when plan has no task sections")
}

func TestRunner_RunTasksOnly_NoTaskSections(t *testing.T) {
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Overview\n## Goals\n- describe architecture"), 0o600))

	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor(nil)
	codex := newMockExecutor(nil)

	cfg := Config{Mode: ModeTasksOnly, PlanFile: planFile, MaxIterations: 10, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no executable task sections")
	assert.Empty(t, claude.RunCalls(), "claude must not be invoked when plan has no task sections")
}

func TestRunner_BuildCodexPrompt_CompletedDir(t *testing.T) {
	tmpDir := t.TempDir()
	plansDir := filepath.Join(tmpDir, "docs", "plans")
	completedDir := filepath.Join(plansDir, "completed")
	require.NoError(t, os.MkdirAll(completedDir, 0o700))

	// file is in completed/, but config references original path
	originalPath := filepath.Join(plansDir, "plan.md")
	completedPath := filepath.Join(completedDir, "plan.md")
	require.NoError(t, os.WriteFile(completedPath, []byte("# Plan"), 0o600))

	log := newRunnerMockLogger("")
	claude := newMockExecutor(nil)
	codex := newMockExecutor(nil)

	cfg := Config{PlanFile: originalPath, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})

	locator := newPlanLocator(r.cfg)
	prompts := newPromptBuilder(promptBuilderOpts{cfg: r.cfg, log: r.log, locator: locator})
	prompt := prompts.ExternalReviewPrompt(config.ExternalReviewToolCodex, true, "")

	assert.Contains(t, prompt, completedPath)
	assert.NotContains(t, prompt, originalPath)
}

func TestRunner_ErrorPatternMatch_ClaudeInTaskPhase(t *testing.T) {
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [ ] todo"), 0o600))

	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor([]executor.Result{
		{Output: "You've hit your limit", Error: &executor.PatternMatchError{Pattern: "You've hit your limit", HelpCmd: "claude /usage"}},
	})
	codex := newMockExecutor(nil)

	cfg := Config{Mode: ModeFull, PlanFile: planFile, MaxIterations: 10, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.Error(t, err)
	var patternErr *executor.PatternMatchError
	require.ErrorAs(t, err, &patternErr)
	assert.Equal(t, "You've hit your limit", patternErr.Pattern)
	assert.Equal(t, "claude /usage", patternErr.HelpCmd)

	// verify logging
	var foundErrorLog, foundHelpLog bool
	for _, call := range log.PrintCalls() {
		if strings.Contains(call.Format, "error: detected") && strings.Contains(call.Format, "%s output") {
			foundErrorLog = true
		}
		if strings.Contains(call.Format, "for more information") {
			foundHelpLog = true
		}
	}
	assert.True(t, foundErrorLog, "should log error message with detected pattern")
	assert.True(t, foundHelpLog, "should log help command")
}

func TestRunner_LimitPatternMatch_ClaudeInTaskPhase_NoWait(t *testing.T) {
	// verifies that LimitPatternError is handled gracefully by retryPolicy
	// when waitOnLimit == 0, same as PatternMatchError (logs error + help, returns error)
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [ ] todo"), 0o600))

	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor([]executor.Result{
		{Output: "You've hit your limit", Error: &executor.LimitPatternError{Pattern: "You've hit your limit", HelpCmd: "claude /usage"}},
	})
	codex := newMockExecutor(nil)

	cfg := Config{Mode: ModeFull, PlanFile: planFile, MaxIterations: 10, AppConfig: testAppConfig(t)}
	cfg.AppConfig.WaitOnLimit = 0
	cfg.AppConfig.WaitOnLimitSet = true
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.Error(t, err)
	var limitErr *executor.LimitPatternError
	require.ErrorAs(t, err, &limitErr)
	assert.Equal(t, "You've hit your limit", limitErr.Pattern)
	assert.Equal(t, "claude /usage", limitErr.HelpCmd)

	// verify retryPolicy logging
	var foundErrorLog, foundHelpLog bool
	for _, call := range log.PrintCalls() {
		if strings.Contains(call.Format, "error: detected") && strings.Contains(call.Format, "%s output") {
			foundErrorLog = true
		}
		if strings.Contains(call.Format, "for more information") {
			foundHelpLog = true
		}
	}
	assert.True(t, foundErrorLog, "should log error message with detected pattern")
	assert.True(t, foundHelpLog, "should log help command")
}

func TestRunner_CodexAndPostReview_ShortCircuitWhenCodexExecutorDisablesExternal(t *testing.T) {
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [x] done"), 0o600))

	log := newRunnerMockLogger("progress.txt")
	codexTask := newMockExecutor([]executor.Result{
		{Output: "task done", Signal: status.Completed},
		{Output: "review done", Signal: status.ReviewDone},
		{Output: "review done", Signal: status.ReviewDone},
	})

	appCfg := testAppConfig(t)
	cfg := Config{
		TaskModel:          "codex:gpt-6.2-astra",
		Mode:               ModeFull,
		ExternalReviewTool: "none",
		PlanFile:           planFile,
		MaxIterations:      50,
		CodexEnabled:       false,
		AppConfig:          appCfg,
	}
	r := NewWithExecutors(cfg, log, Executors{Task: codexTask}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.NoError(t, err)

	for _, call := range log.PrintSectionCalls() {
		assert.NotContains(t, call.Section.Label, "codex external review",
			"codex executor mode should not print the external review section when external review is disabled")
	}

	var foundDisabledMsg bool
	for _, call := range log.PrintCalls() {
		if strings.Contains(call.Format, "external review disabled") {
			foundDisabledMsg = true
			break
		}
	}
	assert.True(t, foundDisabledMsg, "should log 'external review disabled' message")
}

func TestRunner_CodexAndPostReview_ShortCircuitWhenClaudeModeDisablesExternal(t *testing.T) {
	// the short-circuit at runExternalAndPostReview must fire for claude mode too when
	// external review is disabled — otherwise dashboards briefly show PhaseCodex and an
	// external review section header followed by contradictory log lines.
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [x] done"), 0o600))

	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor([]executor.Result{
		{Output: "task done", Signal: status.Completed},    // task phase
		{Output: "review done", Signal: status.ReviewDone}, // first review
		{Output: "review done", Signal: status.ReviewDone}, // pre-codex review loop
	})
	codex := newMockExecutor(nil)

	holder := &status.PhaseHolder{}
	cfg := Config{
		Mode:          ModeFull,
		PlanFile:      planFile,
		MaxIterations: 50,
		CodexEnabled:  false, // makes the external review phase return tool "none"
		AppConfig:     testAppConfig(t),
	}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolNone, Exec: codex}}}, holder)
	err := r.Run(t.Context())

	require.NoError(t, err)

	for _, call := range log.PrintSectionCalls() {
		assert.NotContains(t, call.Section.Label, "codex external review",
			"claude mode with external review disabled must not print the codex section header")
	}

	var foundDisabledMsg bool
	for _, call := range log.PrintCalls() {
		if strings.Contains(call.Format, "external review disabled") {
			foundDisabledMsg = true
			break
		}
	}
	assert.True(t, foundDisabledMsg, "should log 'external review disabled' message")
}

func TestRunner_Finalize_RunsInReviewOnlyMode(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor([]executor.Result{
		{Output: "review done", Signal: status.ReviewDone}, // first review
		{Output: "review done", Signal: status.ReviewDone}, // pre-codex review loop
		// codex disabled → no findings → post-codex review skipped
		{Output: "finalize done"}, // finalize step
	})
	codex := newMockExecutor(nil)

	cfg := Config{
		Mode:            ModeReview,
		MaxIterations:   50,
		CodexEnabled:    false,
		FinalizeEnabled: true,
		FinalizeBase:    "master",
		AppConfig:       testAppConfig(t),
	}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolNone, Exec: codex}}}, &status.PhaseHolder{})
	r.SetFinalizeGit(upToDateFinalizeGit{})
	err := r.Run(t.Context())

	require.NoError(t, err)
	// verify finalize ran (3 claude calls: first review + pre-codex loop + finalize)
	assert.Len(t, claude.RunCalls(), 3)
}

func TestRunner_Finalize_RunsInCodexOnlyMode(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	claude := newMockExecutor([]executor.Result{
		// codex disabled → no findings → post-codex review skipped
		{Output: "finalize done"}, // finalize step
	})
	codex := newMockExecutor(nil)

	cfg := Config{
		Mode:            ModeCodexOnly,
		MaxIterations:   50,
		CodexEnabled:    false,
		FinalizeEnabled: true,
		FinalizeBase:    "master",
		AppConfig:       testAppConfig(t),
	}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolNone, Exec: codex}}}, &status.PhaseHolder{})
	r.SetFinalizeGit(upToDateFinalizeGit{})
	err := r.Run(t.Context())

	require.NoError(t, err)
	// verify finalize ran (1 claude call: finalize only)
	assert.Len(t, claude.RunCalls(), 1)
}

func TestRunner_Finalize_CodexExecutor_RunsAllPhasesThroughSharedInstance(t *testing.T) {
	// with a codex task_model and no review_model, task / review / finalize all run through a single shared codex
	// executor with MultiAgent=true. pin the call sequence so a future split into
	// distinct instances would regress visibly.
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [x] done"), 0o600))

	log := newRunnerMockLogger("progress.txt")

	// one shared codex mock for task + both reviews + finalize.
	codexExec := newMockExecutor([]executor.Result{
		{Output: "task done", Signal: status.Completed},    // task phase
		{Output: "review done", Signal: status.ReviewDone}, // first review
		{Output: "review done", Signal: status.ReviewDone}, // second review
		{Output: "finalize done"},                          // finalize step
	})

	appCfg := testAppConfig(t)
	cfg := Config{
		TaskModel:          "codex:gpt-6.2-astra",
		Mode:               ModeFull,
		ExternalReviewTool: "none",
		PlanFile:           planFile,
		MaxIterations:      50,
		FinalizeEnabled:    true,
		FinalizeBase:       "master",
		AppConfig:          appCfg,
	}
	r := NewWithExecutors(cfg, log,
		Executors{Task: codexExec, Review: codexExec, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolNone}}},
		&status.PhaseHolder{})
	r.SetFinalizeGit(upToDateFinalizeGit{})
	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Len(t, codexExec.RunCalls(), 4, "shared codex executor must be invoked for task + both reviews + finalize")
}

func TestRunner_CodexExternalOnly_ClaudeFindingsAreHandledByPrimaryCodex(t *testing.T) {
	var calls []string
	primaryResults := []executor.Result{
		{Output: "fixed valid finding"},
		{Output: "no actionable findings", Signal: status.CodexDone},
		{Output: "review done", Signal: status.ReviewDone},
		{Output: "finalize done"},
	}
	primaryIndex := 0
	primaryCodex := &mocks.ExecutorMock{RunFunc: func(_ context.Context, _ string) executor.Result {
		calls = append(calls, "primary-codex")
		result := primaryResults[primaryIndex]
		primaryIndex++
		return result
	}}

	externalResults := []executor.Result{
		{Output: "finding in foo.go"},
		{Output: "no issues found"},
	}
	externalIndex := 0
	externalClaude := &mocks.ExecutorMock{RunFunc: func(_ context.Context, _ string) executor.Result {
		calls = append(calls, "external-claude")
		result := externalResults[externalIndex]
		externalIndex++
		return result
	}}

	appCfg := testAppConfig(t)
	cfg := Config{
		TaskModel: "codex:gpt-6.2-astra",
		Mode:      ModeCodexOnly, MaxIterations: 50, IterationDelayMs: 1,
		CodexEnabled: true, FinalizeEnabled: true, FinalizeBase: "master",
		ExternalReviewTool: config.ExternalReviewToolClaude, AppConfig: appCfg,
	}
	r := NewWithExecutors(cfg, newRunnerMockLogger("progress.txt"), Executors{
		Task: primaryCodex, Review: primaryCodex,
		Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolClaude, Exec: externalClaude}},
	}, &status.PhaseHolder{})

	r.SetFinalizeGit(upToDateFinalizeGit{})
	require.NoError(t, r.Run(t.Context()))
	assert.Equal(t, []string{
		"external-claude", "primary-codex",
		"external-claude", "primary-codex",
		"primary-codex", "primary-codex",
	}, calls, "external Claude only reports findings; primary Codex evaluates, reviews, and finalizes")
	assert.Len(t, externalClaude.RunCalls(), 2)
	assert.Len(t, primaryCodex.RunCalls(), 4)
}

func TestRunner_CodexAndPostReview_PipelineOrder(t *testing.T) {
	tests := []struct {
		name          string
		mode          Mode
		planFile      bool
		claudeResults []executor.Result
		codexResults  []executor.Result
		expClaude     int // expected claude call count
		expCodex      int // expected codex call count
		expPhases     []status.Phase
	}{
		{
			name: "codex-only runs codex then review then finalize",
			mode: ModeCodexOnly,
			claudeResults: []executor.Result{
				{Output: "fixed issues"},                             // codex eval iter 1 — findings fixed
				{Output: "done", Signal: status.CodexDone},           // codex eval iter 2 — no more findings
				{Output: "review done", Signal: status.ReviewDone},   // post-codex review loop
				{Output: "finalize done"},                            // finalize step
				{Output: "# Report: codex only\n\n## Summary\ndone"}, // report step
			},
			codexResults: []executor.Result{
				{Output: "found issue"},     // codex iteration 1
				{Output: "no issues found"}, // codex iteration 2
			},
			expClaude: 5,
			expCodex:  2,
			expPhases: []status.Phase{
				status.PhaseExternalReview,
				status.PhaseExternalEval, status.PhaseExternalReview,
				status.PhaseExternalEval, status.PhaseExternalReview,
				status.PhaseReview, status.PhaseFinalize, status.PhaseReport,
			},
		},
		{
			name: "review-only runs first review then codex then review then finalize",
			mode: ModeReview,
			claudeResults: []executor.Result{
				{Output: "review done", Signal: status.ReviewDone},    // first review
				{Output: "review done", Signal: status.ReviewDone},    // pre-codex review loop
				{Output: "fixed issues"},                              // codex eval iter 1 — findings fixed
				{Output: "done", Signal: status.CodexDone},            // codex eval iter 2 — no more findings
				{Output: "review done", Signal: status.ReviewDone},    // post-codex review loop
				{Output: "finalize done"},                             // finalize step
				{Output: "# Report: review only\n\n## Summary\ndone"}, // report step
			},
			codexResults: []executor.Result{
				{Output: "found issue"},     // codex iteration 1
				{Output: "no issues found"}, // codex iteration 2
			},
			expClaude: 7,
			expCodex:  2,
			// review phase set once at start (covers first review + pre-codex loop),
			// then codex loop (2 iterations), then review, then finalize
			expPhases: []status.Phase{
				status.PhaseReview,
				status.PhaseExternalReview,
				status.PhaseExternalEval, status.PhaseExternalReview,
				status.PhaseExternalEval, status.PhaseExternalReview,
				status.PhaseReview, status.PhaseFinalize, status.PhaseReport,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var phases []status.Phase
			holder := &status.PhaseHolder{}
			holder.OnChange(func(_, newPhase status.Phase) {
				phases = append(phases, newPhase)
			})

			log := newRunnerMockLogger("progress.txt")
			claude := newMockExecutor(tc.claudeResults)
			codex := newMockExecutor(tc.codexResults)

			var planFile string
			if tc.planFile {
				tmpDir := t.TempDir()
				planFile = filepath.Join(tmpDir, "plan.md")
				require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [x] done"), 0o600))
			}

			cfg := Config{
				Mode:             tc.mode,
				PlanFile:         planFile,
				MaxIterations:    50,
				IterationDelayMs: 1,
				CodexEnabled:     true,
				FinalizeEnabled:  true,
				FinalizeBase:     "master",
				ReportEnabled:    true,
				AppConfig:        testAppConfig(t),
			}
			r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, holder)
			r.SetFinalizeGit(upToDateFinalizeGit{})
			err := r.Run(t.Context())

			require.NoError(t, err)
			assert.Len(t, claude.RunCalls(), tc.expClaude)
			assert.Len(t, codex.RunCalls(), tc.expCodex)
			assert.Equal(t, tc.expPhases, phases, "phase transitions should match expected order")
			assert.Contains(t, r.Report(), "# Report:")
		})
	}
}

func TestRunner_ReportRunsAfterFinalizeOnEveryExternalPath(t *testing.T) {
	tests := []struct {
		name      string
		external  testExternalReviewPhase
		wantOrder []string
	}{
		{name: "external disabled", external: testExternalReviewPhase{toolValue: "none"}, wantOrder: []string{"finalize", "report"}},
		{name: "no findings", external: testExternalReviewPhase{toolValue: "codex"}, wantOrder: []string{"external", "finalize", "report"}},
		{name: "findings", external: testExternalReviewPhase{toolValue: "codex", hadFindings: true}, wantOrder: []string{"external", "review", "finalize", "report"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var order []string
			external := tc.external
			external.runFunc = func(context.Context) error {
				order = append(order, "external")
				return nil
			}
			r := NewWithExecutors(Config{Mode: ModeCodexOnly, ReportEnabled: true}, newRunnerMockLogger(""), Executors{Task: newMockExecutor(nil)}, &status.PhaseHolder{})
			r.phases.external = external
			r.phases.review = testReviewPhase{loopFunc: func(context.Context, string) error {
				order = append(order, "review")
				return nil
			}}
			r.phases.finalize = testFinalizePhase{runFunc: func(context.Context) error {
				order = append(order, "finalize")
				return nil
			}}
			r.phases.report = testReportPhase{runFunc: func(_ context.Context, facts string) (string, error) {
				order = append(order, "report")
				assert.Contains(t, facts, "## Metadata")
				return "# Report: ordered\n\n## Summary\ndone", nil
			}}

			require.NoError(t, r.Run(t.Context()))
			assert.Equal(t, tc.wantOrder, order)
			assert.Equal(t, "# Report: ordered\n\n## Summary\ndone", r.Report())
		})
	}
}

func TestRunner_ReportDisabledPreservesExistingSequence(t *testing.T) {
	var phases []status.Phase
	holder := &status.PhaseHolder{}
	holder.OnChange(func(_, next status.Phase) { phases = append(phases, next) })
	r := NewWithExecutors(Config{Mode: ModeCodexOnly, FinalizeEnabled: true}, newRunnerMockLogger(""), Executors{
		Task: newMockExecutor([]executor.Result{{Output: "finalized"}}),
	}, holder)

	require.NoError(t, r.Run(t.Context()))
	assert.Equal(t, []status.Phase{status.PhaseFinalize}, phases)
	assert.Empty(t, r.Report())
}

func TestRunner_ReportModelFailureUsesFactsOnlyFallbackAndSaves(t *testing.T) {
	root := t.TempDir()
	planFile := filepath.Join(root, "20260906-feature.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Feature\n\n## Validation Commands\n- `go test ./...`\n"), 0o600))
	store := &runRecordMemoryStore{}
	r := NewWithExecutors(Config{
		Mode: ModeCodexOnly, PlanFile: planFile, DefaultBranch: "main", ReportEnabled: true,
		AppConfig: testAppConfig(t),
	}, newRunnerMockLogger(""), Executors{Task: newMockExecutor([]executor.Result{{Output: "failed", Signal: status.Failed}})}, &status.PhaseHolder{})
	r.SetRunRecordStore(store)

	require.NoError(t, r.Run(t.Context()))
	report := r.Report()
	assert.Contains(t, report, "# Report:")
	assert.Contains(t, report, "feature")
	assert.Contains(t, report, "_assessment unavailable_")
	assert.Contains(t, report, "go test ./...")
	assert.Equal(t, report, store.record.Report)
}

func TestRunner_ReviewModesExposeReportText(t *testing.T) {
	for _, mode := range []Mode{ModeReview, ModeCodexOnly} {
		t.Run(string(mode), func(t *testing.T) {
			r := NewWithExecutors(Config{Mode: mode, ReportEnabled: true}, newRunnerMockLogger(""), Executors{Task: newMockExecutor(nil)}, &status.PhaseHolder{})
			r.phases.review = testReviewPhase{}
			r.phases.external = testExternalReviewPhase{toolValue: "none"}
			r.phases.finalize = testFinalizePhase{}
			r.phases.report = testReportPhase{runFunc: func(context.Context, string) (string, error) {
				return "preamble\n# Report: " + string(mode) + "\n\n## Summary\ndone\n<<<RALPHEX:ALL_TASKS_DONE>>>", nil
			}}

			require.NoError(t, r.Run(t.Context()))
			assert.Equal(t, "# Report: "+string(mode)+"\n\n## Summary\ndone", r.Report())
		})
	}
}

func TestRunner_ReportUsesReviewExecutorAndFallsBackToTask(t *testing.T) {
	tests := []struct {
		name           string
		separateReview bool
	}{
		{name: "separate review executor", separateReview: true},
		{name: "task executor fallback"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			task := newMockExecutor([]executor.Result{{Output: "# Report: task\n\n## Summary\ndone"}})
			review := newMockExecutor([]executor.Result{{Output: "# Report: review\n\n## Summary\ndone"}})
			execs := Executors{Task: task}
			if tc.separateReview {
				execs.Review = review
			}
			r := NewWithExecutors(Config{Mode: ModeCodexOnly, ReportEnabled: true, AppConfig: testAppConfig(t)}, newRunnerMockLogger(""), execs, &status.PhaseHolder{})

			require.NoError(t, r.Run(t.Context()))
			if tc.separateReview {
				assert.Empty(t, task.RunCalls())
				assert.Len(t, review.RunCalls(), 1)
				assert.Contains(t, r.Report(), "# Report: review")
			} else {
				assert.Len(t, task.RunCalls(), 1)
				assert.Empty(t, review.RunCalls())
				assert.Contains(t, r.Report(), "# Report: task")
			}
		})
	}
}

func TestRunner_CodexAndPostReview_InjectedExternalNoFindingsSkipsPostReview(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	cfg := Config{Mode: ModeCodexOnly, MaxIterations: 50, CodexEnabled: true, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: newMockExecutor(nil)}, &status.PhaseHolder{})

	var reviewCalled, finalizeCalled bool
	r.phases.external = testExternalReviewPhase{toolValue: "codex"}
	r.phases.review = testReviewPhase{loopFunc: func(context.Context, string) error {
		reviewCalled = true
		return nil
	}}
	r.phases.finalize = testFinalizePhase{runFunc: func(context.Context) error {
		finalizeCalled = true
		return nil
	}}

	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.False(t, reviewCalled)
	assert.True(t, finalizeCalled)
}

func TestRunner_ExternalAndPostReview_UsesToolSpecificSectionLabel(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	cfg := Config{Mode: ModeCodexOnly, MaxIterations: 50, CodexEnabled: true, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: newMockExecutor(nil)}, &status.PhaseHolder{})

	r.phases.external = testExternalReviewPhase{toolValue: "custom", runFunc: func(context.Context) error {
		log.PrintSection(status.NewGenericSection("external review (custom)"))
		return nil
	}}
	r.phases.finalize = testFinalizePhase{}

	err := r.Run(t.Context())

	require.NoError(t, err)
	sectionCalls := log.PrintSectionCalls()
	labels := make([]string, 0, len(sectionCalls))
	for _, call := range sectionCalls {
		labels = append(labels, call.Section.Label)
	}
	assert.Contains(t, labels, "external review (custom)")
}

func TestRunner_CodexAndPostReview_InjectedExternalFindingsRunsPostReview(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	cfg := Config{Mode: ModeCodexOnly, MaxIterations: 50, CodexEnabled: true, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: newMockExecutor(nil)}, &status.PhaseHolder{})

	var reviewPrefix string
	var finalizeCalled bool
	r.phases.external = testExternalReviewPhase{toolValue: "codex", hadFindings: true}
	r.phases.review = testReviewPhase{loopFunc: func(_ context.Context, prefix string) error {
		reviewPrefix = prefix
		return nil
	}}
	r.phases.finalize = testFinalizePhase{runFunc: func(context.Context) error {
		finalizeCalled = true
		return nil
	}}

	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Contains(t, reviewPrefix, "fix: address code review findings")
	assert.True(t, finalizeCalled)
}

func TestRunner_SecondReviewerFindingsRunSinglePostReviewAndFinalize(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	cfg := Config{Mode: ModeCodexOnly, MaxIterations: 50, CodexEnabled: true, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: newMockExecutor(nil)}, &status.PhaseHolder{})

	var reviewCalls, finalizeCalls int
	r.phases.external = testExternalReviewPhase{toolValue: "codex → claude", hadFindings: true}
	r.phases.review = testReviewPhase{loopFunc: func(context.Context, string) error {
		reviewCalls++
		return nil
	}}
	r.phases.finalize = testFinalizePhase{runFunc: func(context.Context) error {
		finalizeCalls++
		return nil
	}}

	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Equal(t, 1, reviewCalls)
	assert.Equal(t, 1, finalizeCalls)
}

func TestRunner_EmptyReviewerChainSkipsToFinalize(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	cfg := Config{Mode: ModeCodexOnly, MaxIterations: 50, CodexEnabled: false, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: newMockExecutor(nil)}, &status.PhaseHolder{})

	var reviewCalled, finalizeCalled bool
	r.phases.review = testReviewPhase{loopFunc: func(context.Context, string) error {
		reviewCalled = true
		return nil
	}}
	r.phases.finalize = testFinalizePhase{runFunc: func(context.Context) error {
		finalizeCalled = true
		return nil
	}}

	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.False(t, reviewCalled)
	assert.True(t, finalizeCalled)
}

func TestRunner_CodexAndPostReview_CommitPendingPrefix(t *testing.T) {
	t.Run("prefix applied when external review had findings", func(t *testing.T) {
		log := newRunnerMockLogger("progress.txt")

		var capturedPrompts []string
		claude := &mocks.ExecutorMock{
			RunFunc: func(_ context.Context, prompt string) executor.Result {
				capturedPrompts = append(capturedPrompts, prompt)
				switch len(capturedPrompts) {
				case 1: // codex eval iter 1 — findings fixed
					return executor.Result{Output: "fixed issues"}
				case 2: // codex eval iter 2 — no more findings
					return executor.Result{Output: "done", Signal: status.CodexDone}
				case 3: // post-codex review loop
					return executor.Result{Output: "review done", Signal: status.ReviewDone}
				default:
					return executor.Result{Error: errors.New("unexpected call")}
				}
			},
		}
		codex := newMockExecutor([]executor.Result{
			{Output: "found issue"},     // codex iteration 1
			{Output: "no issues found"}, // codex iteration 2
		})

		cfg := Config{
			Mode: ModeCodexOnly, MaxIterations: 50, IterationDelayMs: 1,
			CodexEnabled: true, AppConfig: testAppConfig(t),
		}
		r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
		err := r.Run(t.Context())

		require.NoError(t, err)
		require.Len(t, capturedPrompts, 3)
		assert.Contains(t, capturedPrompts[2], "IMPORTANT: Before starting the review, run `git status --porcelain`")
		assert.Contains(t, capturedPrompts[2], "fix: address code review findings")
		// the prefix is the seventh commit-instruction site and runs on the no-worktree
		// --review/--external-only paths, so it must carry the same pathspec bound
		// as the six prompts and must not contradict review_second.txt, which forbids the sweep
		assert.Contains(t, capturedPrompts[2], "`git add <paths>`")
		assert.Contains(t, strings.ToLower(capturedPrompts[2]), "do not `git add -a`")
	})

	t.Run("no prefix when external review disabled", func(t *testing.T) {
		log := newRunnerMockLogger("progress.txt")

		// codex disabled → no findings → post-codex review skipped → claude not called
		claude := newMockExecutor(nil)
		codex := newMockExecutor(nil)

		cfg := Config{Mode: ModeCodexOnly, MaxIterations: 50, CodexEnabled: false, AppConfig: testAppConfig(t)}
		r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolNone, Exec: codex}}}, &status.PhaseHolder{})
		err := r.Run(t.Context())

		require.NoError(t, err)
		assert.Empty(t, claude.RunCalls(), "claude should not be called when codex disabled")
	})
}

func TestRunner_PlanModePreservesRejectedPlanSentinel(t *testing.T) {
	r := NewWithExecutors(
		Config{Mode: ModePlan, AppConfig: testAppConfig(t)},
		newRunnerMockLogger("progress.txt"),
		Executors{},
		&status.PhaseHolder{},
	)
	r.phases.planCreation = testPlanCreationPhase{runFunc: func(_ context.Context) error {
		return ErrUserRejectedPlan
	}}

	err := r.Run(t.Context())

	require.Error(t, err)
	assert.Equal(t, ErrUserRejectedPlan, err)
}

func TestRunner_GenAgentsModeRunsOneSession(t *testing.T) {
	appCfg := testAppConfig(t)
	exec := newMockExecutor([]executor.Result{{Output: "wrote agents"}})
	cfg := Config{Mode: ModeGenAgents, ProgressPath: "progress.txt", AppConfig: appCfg}
	r := NewWithExecutors(cfg, newRunnerMockLogger("progress.txt"), Executors{Task: exec}, &status.PhaseHolder{})

	err := r.Run(t.Context())

	require.NoError(t, err)
	require.Len(t, exec.RunCalls(), 1)
	prompt := exec.RunCalls()[0].Prompt
	assert.Contains(t, prompt, ".loopai/agents/")
	assert.Contains(t, prompt, "Progress log: progress.txt")
	assert.NotContains(t, prompt, "{{", "all variables in the embedded gen_agents prompt are expanded")
	assert.NotEmpty(t, appCfg.GenAgentsPrompt)
}

func TestRunner_GenAgentsModeFailurePropagates(t *testing.T) {
	exec := newMockExecutor([]executor.Result{{Output: "nope", Signal: status.Failed}})
	cfg := Config{Mode: ModeGenAgents, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, newRunnerMockLogger("progress.txt"), Executors{Task: exec}, &status.PhaseHolder{})

	err := r.Run(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent generation phase")
}

func TestRunner_SetInputCollector_ReachesConcretePlanPhase(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	exec := newMockExecutor([]executor.Result{
		{Output: `<<<RALPHEX:QUESTION>>>
{"question":"Choose storage","options":["sqlite","postgres"]}
<<<RALPHEX:END>>>`},
		{Signal: status.PlanReady},
	})
	collector := &mocks.InputCollectorMock{
		AskQuestionFunc: func(_ context.Context, question string, options []string) (string, error) {
			assert.Equal(t, "Choose storage", question)
			assert.Equal(t, []string{"sqlite", "postgres"}, options)
			return "sqlite", nil
		},
		AskDraftReviewFunc: func(_ context.Context, _ string, _ string) (string, string, error) {
			return "accept", "", nil
		},
	}

	cfg := Config{Mode: ModePlan, PlanDescription: "create plan", MaxIterations: 5, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{Task: exec}, &status.PhaseHolder{})
	r.SetInputCollector(collector)

	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Len(t, collector.AskQuestionCalls(), 1)
}

func TestRunner_SetPauseHandler_ReachesConcreteTaskPhase(t *testing.T) {
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [ ] todo"), 0o600))

	breakCh := make(chan struct{}, 1)
	pauseCalled := make(chan struct{}, 1)
	exec := &mocks.ExecutorMock{RunFunc: func(ctx context.Context, _ string) executor.Result {
		breakCh <- struct{}{}
		<-ctx.Done()
		return executor.Result{Error: ctx.Err()}
	}}

	cfg := Config{Mode: ModeTasksOnly, PlanFile: planFile, MaxIterations: 5, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, newRunnerMockLogger("progress.txt"), Executors{Task: exec}, &status.PhaseHolder{})
	r.SetBreakCh(breakCh)
	r.SetPauseHandler(func(context.Context) bool {
		pauseCalled <- struct{}{}
		return false
	})

	err := r.Run(t.Context())

	require.ErrorIs(t, err, ErrUserAborted)
	assert.Len(t, pauseCalled, 1)
}

func TestRunner_SleepWithContext_CancelDuringDelay(t *testing.T) {
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [ ] todo"), 0o600))

	// use a long iteration delay to make the difference obvious
	const longDelay = 5000 // 5 seconds

	// executor returns no signal (no completion), so runner will loop and hit sleepWithContext
	var cancel context.CancelFunc
	claude := &mocks.ExecutorMock{RunFunc: func(_ context.Context, _ string) executor.Result {
		cancel()
		return executor.Result{Output: "working on it"}
	}}
	codex := newMockExecutor(nil)
	log := newRunnerMockLogger("progress.txt")

	cfg := Config{
		Mode:             ModeFull,
		PlanFile:         planFile,
		MaxIterations:    50,
		IterationDelayMs: longDelay,
		AppConfig:        testAppConfig(t),
	}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})

	ctx, cancelFunc := context.WithCancel(t.Context())
	cancel = cancelFunc
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("runner did not exit promptly on cancellation")
	}
}

func TestRunner_FullMode_ErrUserAborted_SkipsReview(t *testing.T) {
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [ ] todo"), 0o600))

	log := newRunnerMockLogger("progress.txt")

	claude := newMockExecutor(nil) // should not be called for review
	codex := newMockExecutor(nil)  // should not be called

	cfg := Config{
		Mode: ModeFull, MaxIterations: 50, CodexEnabled: true,
		PlanFile: planFile, AppConfig: testAppConfig(t),
	}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	taskPhase := testTaskPhase{runFunc: func(_ context.Context) error {
		return ErrUserAborted
	}}
	r.phases.task = taskPhase
	r.phases.taskValidator = taskPhase

	err := r.Run(t.Context())
	require.ErrorIs(t, err, ErrUserAborted, "ErrUserAborted should propagate to caller")

	// verify no executor was called (task phase was overridden, review phase skipped)
	assert.Empty(t, claude.RunCalls(), "claude should not run when task phase aborts")
	assert.Empty(t, codex.RunCalls(), "codex should not run when task phase aborts")

	// verify abort log message
	var foundAbort bool
	for _, call := range log.PrintCalls() {
		if strings.Contains(call.Format, "aborted by user") {
			foundAbort = true
			break
		}
	}
	assert.True(t, foundAbort, "should log abort message")
}

func TestRunner_TasksOnly_ErrUserAborted_CleanExit(t *testing.T) {
	tmpDir := t.TempDir()
	planFile := filepath.Join(tmpDir, "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [ ] todo"), 0o600))

	log := newRunnerMockLogger("progress.txt")

	claude := newMockExecutor(nil)
	codex := newMockExecutor(nil)

	cfg := Config{
		Mode: ModeTasksOnly, MaxIterations: 50,
		PlanFile: planFile, AppConfig: testAppConfig(t),
	}
	r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}}, &status.PhaseHolder{})
	taskPhase := testTaskPhase{runFunc: func(_ context.Context) error {
		return ErrUserAborted
	}}
	r.phases.task = taskPhase
	r.phases.taskValidator = taskPhase

	err := r.Run(t.Context())
	require.ErrorIs(t, err, ErrUserAborted, "ErrUserAborted should propagate to caller in tasks-only mode")
}

func TestRunner_ReviewClaude_UsedForReviewPhases(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")

	// task executor should NOT be called in review-only mode
	taskClaude := newMockExecutor(nil)

	// review executor handles all review phases
	reviewClaude := newMockExecutor([]executor.Result{
		{Output: "review done", Signal: status.ReviewDone}, // first review
		{Output: "review done", Signal: status.ReviewDone}, // pre-codex review loop
		{Output: "fixed issues"},                           // codex eval iter 1 — findings fixed
		{Output: "done", Signal: status.CodexDone},         // codex eval iter 2 — no more findings
		{Output: "review done", Signal: status.ReviewDone}, // post-codex review loop
	})
	codex := newMockExecutor([]executor.Result{
		{Output: "found issue"},     // codex iteration 1 — findings trigger eval + post-codex review
		{Output: "no issues found"}, // codex iteration 2 — clean
	})

	cfg := Config{Mode: ModeReview, MaxIterations: 50, IterationDelayMs: 1, CodexEnabled: true, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{
		Task: taskClaude, Review: reviewClaude, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}},
	}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Empty(t, taskClaude.RunCalls(), "task executor should not be called in review-only mode")
	assert.Len(t, reviewClaude.RunCalls(), 5, "review executor should handle all review phases including codex eval")
}

func TestRunner_ReviewClaude_NilFallsBackToTaskExecutor(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")

	// when Review is nil, all review calls should go to Task executor
	claude := newMockExecutor([]executor.Result{
		{Output: "review done", Signal: status.ReviewDone}, // first review
		{Output: "review done", Signal: status.ReviewDone}, // pre-codex review loop
		{Output: "fixed issues"},                           // codex eval iter 1 — findings fixed
		{Output: "done", Signal: status.CodexDone},         // codex eval iter 2 — no more findings
		{Output: "review done", Signal: status.ReviewDone}, // post-codex review loop
	})
	codex := newMockExecutor([]executor.Result{
		{Output: "found issue"},     // codex iteration 1 — findings trigger eval + post-codex review
		{Output: "no issues found"}, // codex iteration 2 — clean
	})

	cfg := Config{Mode: ModeReview, MaxIterations: 50, IterationDelayMs: 1, CodexEnabled: true, AppConfig: testAppConfig(t)}
	r := NewWithExecutors(cfg, log, Executors{
		Task: claude, Review: nil, Externals: []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}},
	}, &status.PhaseHolder{})
	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Len(t, claude.RunCalls(), 5, "task executor should handle all review phases when ReviewClaude is nil")
}

func TestRunner_ReviewPromptIsSharedAcrossExecutors(t *testing.T) {
	// both claude and codex executors read the same ReviewFirstPrompt / ReviewSecondPrompt.
	// per-executor invocation syntax is handled by formatAgentExpansion at expansion time,
	// not by maintaining duplicate prompt files.
	tests := []struct {
		name     string
		executor string
	}{
		{name: "claude executor", executor: config.ExecutorClaude},
		{name: "codex executor", executor: config.ExecutorCodex},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			appCfg := testAppConfig(t)
			appCfg.ReviewFirstPrompt = "FIRST_REVIEW_PROMPT"
			appCfg.ReviewSecondPrompt = "SECOND_REVIEW_PROMPT"

			log := newRunnerMockLogger("progress.txt")
			task := newMockExecutor([]executor.Result{
				{Output: "review done", Signal: status.ReviewDone}, // first review
				{Output: "review done", Signal: status.ReviewDone}, // pre-external review loop
				{Output: "done", Signal: status.CodexDone},         // claude eval (only hit in claude mode)
			})
			cfg := Config{
				Mode: ModeReview, MaxIterations: 50, IterationDelayMs: 1, TaskModel: tc.executor,
				CodexEnabled: tc.executor == config.ExecutorClaude, AppConfig: appCfg,
			}
			r := NewWithExecutors(cfg, log, Executors{Task: task}, &status.PhaseHolder{})
			require.NoError(t, r.Run(t.Context()))

			calls := task.RunCalls()
			require.GreaterOrEqual(t, len(calls), 2, "expected at least 2 review calls")
			assert.Contains(t, calls[0].Prompt, "FIRST_REVIEW_PROMPT", "first review must use shared prompt")
			assert.Contains(t, calls[1].Prompt, "SECOND_REVIEW_PROMPT", "second review must use shared prompt")
		})
	}
}

// testAppConfig loads config with embedded defaults for testing.
func testAppConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load(t.TempDir())
	require.NoError(t, err)
	return cfg
}

// newMockLogger creates a moq-generated logger mock with no-op implementations.
func newMockLogger() *mocks.LoggerMock {
	return &mocks.LoggerMock{
		PrintFunc:          func(_ string, _ ...any) {},
		PrintRawFunc:       func(_ string, _ ...any) {},
		PrintSectionFunc:   func(_ status.Section) {},
		PrintAlignedFunc:   func(_ string) {},
		LogQuestionFunc:    func(_ string, _ []string) {},
		LogAnswerFunc:      func(_ string) {},
		LogDraftReviewFunc: func(_, _ string) {},
		PathFunc:           func() string { return "" },
	}
}

func assertLogContains(t *testing.T, log *mocks.LoggerMock, text string) {
	t.Helper()
	for _, call := range log.PrintCalls() {
		if strings.Contains(call.Format, text) {
			return
		}
	}
	t.Fatalf("expected log containing %q, got %#v", text, log.PrintCalls())
}

func TestToPhaseConfig_CarriesEachPhaseProvider(t *testing.T) {
	tests := []struct {
		name        string
		taskModel   string
		reviewModel string
		wantTask    string
		wantReview  string
	}{
		{name: "unset specs default to claude", wantTask: "claude", wantReview: "claude"},
		{name: "review inherits the task provider", taskModel: "codex:gpt-6.2-astra", wantTask: "codex", wantReview: "codex"},
		{name: "codex task with claude review", taskModel: "codex:gpt-6.2-astra:medium", reviewModel: "claude:opus:high",
			wantTask: "codex", wantReview: "claude"},
		{name: "claude task with codex review", taskModel: "claude:opus", reviewModel: "codex::high",
			wantTask: "claude", wantReview: "codex"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := toPhaseConfig(Config{TaskModel: tt.taskModel, ReviewModel: tt.reviewModel})
			assert.Equal(t, tt.wantTask, got.TaskProvider)
			assert.Equal(t, tt.wantReview, got.ReviewProvider)
		})
	}
}

func TestRunner_PostReviewSkipNamesTheReviewProvider(t *testing.T) {
	for _, tc := range []struct {
		name        string
		taskModel   string
		reviewModel string
		want        string
	}{
		{name: "claude review under a codex task", taskModel: "codex:gpt-6.2-astra", reviewModel: "claude:opus", want: "claude"},
		{name: "codex review under a claude task", taskModel: "claude:opus", reviewModel: "codex:gpt-6.2-astra", want: "codex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Mode: ModeReview, PlanFile: "plan.md", TaskModel: tc.taskModel, ReviewModel: tc.reviewModel}
			r, _, external, _ := newCheckpointRunner(cfg, &checkpointMemoryStore{}, &checkpointGit{head: "abc1234", branch: "feature", contains: true})
			external.run = func(context.Context) (phase.ExternalReviewOutcome, error) { return phase.ExternalReviewOutcome{}, nil }

			require.NoError(t, r.Run(t.Context()))
			calls := r.log.(*mocks.LoggerMock).PrintCalls()
			lines := make([]string, 0, len(calls))
			for _, call := range calls {
				lines = append(lines, fmt.Sprintf(call.Format, call.Args...))
			}
			assert.Contains(t, lines, "external review found no issues, skipping post-reviewers "+tc.want+" review")
		})
	}
}

// cadenceRun is a full-mode run over a two-task plan whose task sessions tick one task each and
// move HEAD, so per-task review blocks see a distinct start commit for every task.
type cadenceRun struct {
	runner       *Runner
	log          *mocks.LoggerMock
	store        *checkpointMemoryStore
	codexPrompts []string
	claudeLast   string // the last prompt the task/review executor received
	claudeAll    []string
	records      *runRecordMemoryStore // set for the leftover options
	codexPhases  []status.Phase
	taskPhases   []status.Phase
	stageSaves   [][]ReviewStage // saved stages observed at each codex call
	saveCounts   []int           // checkpoint saves observed at each codex call
}

type cadenceRunOpts struct {
	cadence   string
	mode      Mode
	noGit     bool
	externals bool
	codexErr  error
	leftover  bool // the first per-task block ends with uncommitted fixes
	// an earlier invocation's per-task block left uncommitted fixes recorded in the run record
	storedLeftover bool
	// stageGit receives the sessions' edits: each task session writes 10 code lines and the first
	// per-task evaluator 3 test lines; the caller wires it into the runner
	stageGit *stageLinesGit
}

func newCadenceRun(t *testing.T, opts cadenceRunOpts) *cadenceRun {
	t.Helper()
	planFile := filepath.Join(t.TempDir(), "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [ ] one\n### Task 2: second\n- [ ] two\n"), 0o600))

	run := &cadenceRun{log: newRunnerMockLogger("progress.txt"), store: &checkpointMemoryStore{}}
	git := &checkpointGit{head: "h1", branch: "feature", diff: "clean"}
	holder := &status.PhaseHolder{}
	tick := func(from, to, head string, last bool) func() executor.Result {
		return func() executor.Result {
			run.taskPhases = append(run.taskPhases, holder.Get())
			opts.stageGit.edit("pkg/task.go", 10)
			data, err := os.ReadFile(planFile) //nolint:gosec // test-owned temp path
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(planFile, []byte(strings.Replace(string(data), from, to, 1)), 0o600))
			git.mu.Lock()
			git.head = head
			git.mu.Unlock()
			if last {
				return executor.Result{Output: "done", Signal: status.Completed}
			}
			return executor.Result{Output: "task done"}
		}
	}
	evalDone := func() executor.Result { return executor.Result{Output: "done", Signal: status.CodexDone} }
	// the first per-task evaluator commits its fixes, moving HEAD past the task's own commit, or
	// leaves them uncommitted, changing the diff fingerprint
	firstBlockEval := func() executor.Result {
		git.mu.Lock()
		if opts.leftover {
			git.diff = "dirty"
		} else {
			git.head = "h2r"
		}
		git.mu.Unlock()
		opts.stageGit.edit("pkg/fix_test.go", 3)
		return evalDone()
	}
	reviewDone := func() executor.Result { return executor.Result{Output: "review done", Signal: status.ReviewDone} }
	mode := opts.mode
	if mode == "" {
		mode = ModeFull
	}
	perTask := opts.externals && opts.cadence == config.ReviewCadenceTask && mode == ModeFull && !opts.noGit
	steps := []func() executor.Result{tick("- [ ] one", "- [x] one", "h2", false)}
	if perTask {
		steps = append(steps, firstBlockEval)
	}
	steps = append(steps, tick("- [ ] two", "- [x] two", "h3", true))
	if perTask {
		steps = append(steps, evalDone)
	}
	if mode == ModeFull {
		steps = append(steps, reviewDone, reviewDone)
		if opts.externals {
			steps = append(steps, evalDone)
		}
		if (perTask && opts.leftover) || opts.storedLeftover {
			steps = append(steps, reviewDone)
		}
	}
	claude := &mocks.ExecutorMock{RunFunc: func(_ context.Context, prompt string) executor.Result {
		run.claudeLast = prompt
		run.claudeAll = append(run.claudeAll, prompt)
		if len(steps) == 0 {
			return executor.Result{Error: errors.New("no more mock results")}
		}
		step := steps[0]
		steps = steps[1:]
		return step()
	}}
	codex := &mocks.ExecutorMock{RunFunc: func(_ context.Context, prompt string) executor.Result {
		run.codexPrompts = append(run.codexPrompts, prompt)
		run.codexPhases = append(run.codexPhases, holder.Get())
		run.store.mu.Lock()
		run.stageSaves = append(run.stageSaves, slices.Clone(run.store.cp.Stages))
		run.saveCounts = append(run.saveCounts, len(run.store.saves))
		run.store.mu.Unlock()
		if opts.codexErr != nil {
			return executor.Result{Error: opts.codexErr}
		}
		return executor.Result{Output: "no issues found"}
	}}

	cfg := Config{
		Mode: mode, PlanFile: planFile, MaxIterations: 10, IterationDelayMs: 1, CodexEnabled: true,
		DefaultBranch: "master", ReviewCadence: opts.cadence, AppConfig: testAppConfig(t),
	}
	execs := Executors{Task: claude}
	if opts.externals {
		execs.Externals = []ExternalReviewer{{Tool: config.ExternalReviewToolCodex, Exec: codex}}
		cfg.ExternalReviewTool = config.ExternalReviewToolCodex
	}
	run.runner = NewWithExecutors(cfg, run.log, execs, holder)
	if !opts.noGit {
		run.runner.SetGitChecker(git)
		run.runner.SetReviewCheckpoints(run.store)
	}
	switch {
	case opts.storedLeftover:
		run.records = &runRecordMemoryStore{found: true, record: RunRecord{
			Version: runRecordVersion, Branch: "feature", PendingReviewFixes: true,
		}}
		run.runner.SetRunRecordStore(run.records)
	case opts.leftover:
		run.records = &runRecordMemoryStore{}
		run.runner.SetRunRecordStore(run.records)
	}
	return run
}

func (c *cadenceRun) printed() []string {
	lines := make([]string, 0, len(c.log.PrintCalls()))
	for _, call := range c.log.PrintCalls() {
		lines = append(lines, fmt.Sprintf(call.Format, call.Args...))
	}
	return lines
}

func TestRunner_ReviewCadenceEndReviewsOnlyAfterInternalReview(t *testing.T) {
	for _, cadence := range []string{"", config.ReviewCadenceEnd} {
		t.Run("cadence "+cadence, func(t *testing.T) {
			run := newCadenceRun(t, cadenceRunOpts{cadence: cadence, externals: true})
			require.NoError(t, run.runner.Run(t.Context()))

			require.Len(t, run.codexPrompts, 1)
			assert.Contains(t, run.codexPrompts[0], "git diff master...HEAD")
			assert.NotContains(t, run.codexPrompts[0], "Review scope:")
			require.Len(t, run.stageSaves, 1)
			require.Len(t, run.stageSaves[0], 1, "the internal review saved its stage before the external review")
			assert.Equal(t, reviewStageInternal, run.stageSaves[0][0].Stage)
			for _, line := range run.printed() {
				assert.NotContains(t, line, "review cadence")
			}
		})
	}
}

func TestRunner_ReviewCadenceTaskReviewsEveryTaskThenTheBranch(t *testing.T) {
	run := newCadenceRun(t, cadenceRunOpts{cadence: config.ReviewCadenceTask, externals: true})
	require.NoError(t, run.runner.Run(t.Context()))

	require.Len(t, run.codexPrompts, 3)
	assert.Contains(t, run.codexPrompts[0], "git diff h1...HEAD")
	assert.Contains(t, run.codexPrompts[0], "starting with task section 1")
	assert.Contains(t, run.codexPrompts[1], "git diff h2r...HEAD", "task 2's base follows the first block's fix commit")
	assert.Contains(t, run.codexPrompts[1], "starting with task section 2")
	assert.Contains(t, run.codexPrompts[2], "git diff master...HEAD", "the final block reviews the whole branch")
	assert.NotContains(t, run.codexPrompts[2], "Review scope:")

	assert.Equal(t, []status.Phase{status.PhaseExternalReview, status.PhaseExternalReview, status.PhaseExternalReview}, run.codexPhases)
	assert.Equal(t, []status.Phase{status.PhaseTask, status.PhaseTask}, run.taskPhases, "the phase returns to task after each block")

	// per-task blocks save no checkpoint; the final block's codex call sees only the internal stage
	assert.Equal(t, []int{0, 0, 1}, run.saveCounts)
	require.Len(t, run.stageSaves, 3)
	assert.Empty(t, run.stageSaves[0])
	assert.Empty(t, run.stageSaves[1])
	require.Len(t, run.stageSaves[2], 1)
	assert.Equal(t, reviewStageInternal, run.stageSaves[2][0].Stage)
	var externalSaves int
	for _, cp := range run.store.saves {
		for _, stage := range cp.Stages {
			if stage.Stage == reviewStageExternal {
				externalSaves++
			}
		}
	}
	assert.Equal(t, 1, externalSaves, "only the final block saves the external stage")

	printed := run.printed()
	assert.Contains(t, printed, "review cadence: external review after task 1")
	assert.Contains(t, printed, "review cadence: external review after task 2")
	assert.False(t, run.runner.perTaskReview)
}

func TestRunner_ReviewCadenceTaskLeftoversRunPostReview(t *testing.T) {
	run := newCadenceRun(t, cadenceRunOpts{cadence: config.ReviewCadenceTask, externals: true, leftover: true})
	require.NoError(t, run.runner.Run(t.Context()))

	// the first per-task block left uncommitted fixes, so the final block's first review commits them
	// before anything reads <base>...HEAD, and the post-review loop still runs as a backstop
	assert.Contains(t, run.printed(), "review cadence: external review after task 1 left uncommitted changes, the final review block commits them")
	assert.NotContains(t, run.printed(), "review cadence: external review after task 2 left uncommitted changes, the final review block commits them")
	require.Len(t, run.claudeAll, 8)
	assert.True(t, strings.HasPrefix(run.claudeAll[4], "IMPORTANT: Before starting the review, run `git status --porcelain`"))
	assert.Contains(t, run.claudeAll[4], "uncommitted changes from earlier phases of this run (a task session interrupted")
	assert.NotContains(t, run.claudeAll[5], "IMPORTANT: Before starting the review", "the pre-external loop carries no prefix")
	assert.Contains(t, run.claudeLast, "Before starting the review, run `git status --porcelain`")
	for _, line := range run.printed() {
		assert.NotContains(t, line, "skipping post-")
	}

	// the post-review loop committed them, so the obligation is cleared in memory and on disk
	assert.False(t, run.runner.perTaskLeftovers)
	assert.True(t, run.records.found)
	assert.False(t, run.records.record.PendingReviewFixes)
}

func TestRunner_ReviewCadenceTaskStoredLeftoversRunPostReview(t *testing.T) {
	run := newCadenceRun(t, cadenceRunOpts{cadence: config.ReviewCadenceTask, externals: true, storedLeftover: true})
	require.NoError(t, run.runner.Run(t.Context()))

	// no block of this invocation left fixes, but the stopped earlier one did, so post-review still runs
	assert.Contains(t, run.claudeLast, "Before starting the review, run `git status --porcelain`")
	for _, line := range run.printed() {
		assert.NotContains(t, line, "skipping post-")
	}
	assert.False(t, run.runner.perTaskLeftovers)
	assert.False(t, run.records.record.PendingReviewFixes, "a later invocation must not owe the post-review again")
}

func TestRunner_ReviewCadenceTaskBlockErrorFailsTaskPhase(t *testing.T) {
	run := newCadenceRun(t, cadenceRunOpts{cadence: config.ReviewCadenceTask, externals: true, codexErr: errors.New("reviewer crashed")})
	err := run.runner.Run(t.Context())

	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "task phase: after task 1: codex loop: "), err.Error())
	assert.Contains(t, err.Error(), "reviewer crashed")
	require.Len(t, run.codexPrompts, 1)
	assert.Equal(t, status.PhaseTask, run.runner.phaseHolder.Get())
}

func TestRunner_ReviewCadenceTaskWithoutHook(t *testing.T) {
	tests := []struct {
		name      string
		opts      cadenceRunOpts
		wantCodex int
		wantLog   string
	}{
		{name: "empty chain installs no hook", opts: cadenceRunOpts{cadence: config.ReviewCadenceTask, noGit: true}},
		{name: "tasks-only installs no hook", opts: cadenceRunOpts{cadence: config.ReviewCadenceTask, externals: true, mode: ModeTasksOnly}},
		{
			name: "unknown HEAD skips the block", opts: cadenceRunOpts{cadence: config.ReviewCadenceTask, externals: true, noGit: true},
			wantCodex: 1, wantLog: "review cadence: HEAD before task 1 is unknown, skipping its external review",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			run := newCadenceRun(t, tc.opts)
			require.NoError(t, run.runner.Run(t.Context()))

			assert.Len(t, run.codexPrompts, tc.wantCodex)
			printed := run.printed()
			if tc.wantLog != "" {
				assert.Contains(t, printed, tc.wantLog)
				return
			}
			for _, line := range printed {
				assert.NotContains(t, line, "review cadence")
			}
		})
	}
}

func TestRunner_ReviewCadenceTaskSumsStageSegments(t *testing.T) {
	g := newStageLinesGit()
	run := newCadenceRun(t, cadenceRunOpts{cadence: config.ReviewCadenceTask, externals: true, stageGit: g})
	run.runner.cfg.ReportEnabled = true // the stage table is measured only for a report
	run.runner.phases.report = testReportPhase{}
	run.runner.SetStageGit(g)
	require.NoError(t, run.runner.Run(t.Context()))

	require.Len(t, run.codexPrompts, 3, "two per-task blocks and the final block")
	// both task segments sum into one tasks entry and both reviewer blocks into one reviewer entry;
	// the final block found nothing, so no post-review stage opened
	assert.Equal(t, []StageChange{
		{Stage: stageTasks, Code: 20},
		{Stage: config.ExternalReviewToolCodex + ":", Tests: 3},
		{Stage: stageInternalReview},
	}, run.runner.record.Stages)
	assert.Nil(t, run.runner.record.StageCursor)
	// tasks, reviewer, tasks, reviewer, tasks (deferred reopen), internal review, reviewer, close
	assert.Len(t, g.trees, 8)
}

func TestRunner_StageCappedReviewerKeepsItsUncommittedFixes(t *testing.T) {
	g := newStageLinesGit()
	claude := stageStepExecutor(t, g, []stageStep{
		{result: executor.Result{Output: "still issues"}, path: "pkg/fix.go", lines: 4},      // eval 1, uncommitted
		{result: executor.Result{Output: "still issues"}, path: "pkg/fix_test.go", lines: 6}, // eval 2, cap reached
		{result: executor.Result{Output: "review done", Signal: status.ReviewDone}},          // post-review commits only
	})
	codex := newMockExecutor([]executor.Result{{Output: "found issue 1"}, {Output: "found issue 2"}})
	cfg := Config{
		Mode: ModeCodexOnly, MaxIterations: 50, IterationDelayMs: 1, MaxExternalIterations: 2,
		CodexEnabled: true, ReportEnabled: true, AppConfig: testAppConfig(t),
	}
	r := NewWithExecutors(cfg, newRunnerMockLogger("progress.txt"), Executors{Task: claude, Externals: []ExternalReviewer{
		{Tool: config.ExternalReviewToolCodex, ModelSpec: "gpt-6-astra:xhigh", Exec: codex},
	}}, &status.PhaseHolder{})
	r.SetStageGit(g)

	require.NoError(t, r.Run(t.Context()))

	require.Len(t, r.record.External, 1)
	assert.Equal(t, "max_iterations", r.record.External[0].EndedBy)
	// the post-review loop commits the reviewer's leftovers, which changes no working-tree line,
	// so the lines stay in the reviewer's row instead of moving to post-review
	assert.Equal(t, []StageChange{
		{Stage: "codex:gpt-6-astra:xhigh", Code: 4, Tests: 6},
		{Stage: stagePostReview},
	}, r.record.Stages)
}

func TestRunner_StageSkippedByCheckpointOpensNothing(t *testing.T) {
	r, review, external, _ := newCheckpointRunner(Config{Mode: ModeFull, PlanFile: "plan.md", ReportEnabled: true}, nil, nil)
	r.phases.report = testReportPhase{}
	g := newStageLinesGit()
	r.SetStageGit(g)
	r.resume = reviewResume{skipInternal: true, completedReviewers: 1, hadFindings: true, skipPostReview: true}
	external.run = func(context.Context) (phase.ExternalReviewOutcome, error) {
		return phase.ExternalReviewOutcome{HadFindings: true}, nil
	}
	r.openStage(t.Context(), stageTasks)
	g.edit("pkg/a.go", 7)

	require.NoError(t, r.runInternalReview(t.Context()))
	require.NoError(t, r.runExternalAndPostReview(t.Context()))

	assert.Zero(t, review.first, "the checkpoint skipped the internal review")
	assert.Empty(t, review.loops, "the checkpoint skipped the post-review")
	assert.Equal(t, []StageChange{{Stage: stageTasks, Code: 7}}, r.record.Stages,
		"stages a checkpoint skips open no entry; the open stage runs until finalize closes it")
	assert.Nil(t, r.record.StageCursor)
}

type recordingScope struct{ calls []string }

func (s *recordingScope) SetReviewScope(diffBase, scope string) {
	s.calls = append(s.calls, "set "+diffBase+" "+scope)
}
func (s *recordingScope) ClearReviewScope() { s.calls = append(s.calls, "clear") }

func TestRunner_AfterTaskReviewRestoresStateOnError(t *testing.T) {
	r, _, external, _ := newCheckpointRunner(Config{Mode: ModeFull, PlanFile: "plan.md"}, nil, nil)
	scope := &recordingScope{}
	r.reviewScope = scope
	r.resume = reviewResume{completedReviewers: 1, hadFindings: true}
	external.run = func(context.Context) (phase.ExternalReviewOutcome, error) {
		assert.True(t, r.perTaskReview)
		assert.Zero(t, external.completed, "a per-task block starts the chain from the first reviewer")
		assert.False(t, external.hadFindings)
		assert.Equal(t, status.PhaseExternalReview, r.phaseHolder.Get())
		return phase.ExternalReviewOutcome{}, errors.New("boom")
	}

	err := r.afterTaskReview(t.Context(), 3, "abc123")

	require.EqualError(t, err, "reviewers loop: boom")
	assert.Equal(t, []string{"set abc123 " + reviewScopeForTask(3, "plan.md"), "clear"}, scope.calls)
	assert.False(t, r.perTaskReview)
	assert.Equal(t, status.PhaseTask, r.phaseHolder.Get())
	assert.Equal(t, 1, external.completed, "the final block's resume state is re-applied")
	assert.True(t, external.hadFindings)
}

func TestRunner_AfterTaskReviewErrorKeepsLeftovers(t *testing.T) {
	git := &checkpointGit{head: "abc1234", branch: "feature", diff: "clean"}
	r, _, external, _ := newCheckpointRunner(Config{Mode: ModeFull, PlanFile: "plan.md"}, nil, git)
	external.run = func(context.Context) (phase.ExternalReviewOutcome, error) {
		git.diff = "dirty"
		return phase.ExternalReviewOutcome{}, context.Canceled
	}

	err := r.afterTaskReview(t.Context(), 2, "abc123")

	// the evaluator edited files before the block was canceled; a resumed run skips the completed
	// task, so the obligation to commit that work is recorded before the error returns
	require.ErrorIs(t, err, context.Canceled)
	assert.True(t, r.perTaskLeftovers)
	assertLogContains(t, r.log.(*mocks.LoggerMock), "external review after task %d left uncommitted changes")
}

// stageLinesGit models a working tree as per-path line counts: a snapshot freezes the current
// counts as a tree, and numstat reports each path's growth as additions and shrinkage as deletions.
type stageLinesGit struct {
	mu    sync.Mutex
	files map[string]int
	trees []map[string]int
}

func newStageLinesGit() *stageLinesGit { return &stageLinesGit{files: map[string]int{}} }

// edit changes a path's line count in the working tree; a nil stub ignores it.
func (g *stageLinesGit) edit(path string, lines int) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.files[path] += lines
}

func (g *stageLinesGit) ResolveDiffBaseContext(_ context.Context, base string) (string, error) {
	return base, nil
}

// the stub's branch matches its base, so no baseline is recorded
func (g *stageLinesGit) DiffStatsContext(context.Context, string) (gitpkg.DiffStats, error) {
	return gitpkg.DiffStats{}, nil
}

func (g *stageLinesGit) DiffNameStatusContext(context.Context, string) ([]gitpkg.FileChange, error) {
	return nil, nil
}

func (g *stageLinesGit) Root() string { return "" }

func (g *stageLinesGit) WorkingTreeSnapshotContext(context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.trees = append(g.trees, maps.Clone(g.files))
	return fmt.Sprintf("tree-%d", len(g.trees)-1), nil
}

func (g *stageLinesGit) TreeNumstatContext(_ context.Context, from, to string) ([]gitpkg.FileStat, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var fromIdx, toIdx int
	if _, err := fmt.Sscanf(from, "tree-%d", &fromIdx); err != nil || fromIdx >= len(g.trees) {
		return nil, fmt.Errorf("unknown tree %q", from)
	}
	if _, err := fmt.Sscanf(to, "tree-%d", &toIdx); err != nil || toIdx >= len(g.trees) {
		return nil, fmt.Errorf("unknown tree %q", to)
	}
	before, after := g.trees[fromIdx], g.trees[toIdx]
	union := maps.Clone(before)
	maps.Copy(union, after)
	paths := slices.Sorted(maps.Keys(union))
	var stats []gitpkg.FileStat
	for _, p := range paths {
		switch delta := after[p] - before[p]; {
		case delta > 0:
			stats = append(stats, gitpkg.FileStat{Path: p, Additions: delta})
		case delta < 0:
			stats = append(stats, gitpkg.FileStat{Path: p, Deletions: -delta})
		}
	}
	return stats, nil
}

// stageStep is one scripted executor session: its result and the lines it writes before returning.
type stageStep struct {
	result executor.Result
	path   string
	lines  int
}

func stageStepExecutor(t *testing.T, g *stageLinesGit, steps []stageStep) *mocks.ExecutorMock {
	t.Helper()
	var mu sync.Mutex
	return &mocks.ExecutorMock{RunFunc: func(context.Context, string) executor.Result {
		mu.Lock()
		defer mu.Unlock()
		if len(steps) == 0 {
			return executor.Result{Error: errors.New("no more mock results")}
		}
		step := steps[0]
		steps = steps[1:]
		if step.path != "" {
			g.edit(step.path, step.lines)
		}
		return step.result
	}}
}

func TestRunner_StageSequencePerMode(t *testing.T) {
	const reviewerKey = "codex:gpt-6-astra:high"
	reviewDone := executor.Result{Output: "review done", Signal: status.ReviewDone}
	evalFixed := executor.Result{Output: "fixed issues"}
	evalDone := executor.Result{Output: "done", Signal: status.CodexDone}
	finalized := executor.Result{Output: "finalize done", Signal: status.FinalizeDone}
	report := executor.Result{Output: "# Report: stages\n\n## Summary\ndone"}
	// the shared tail: external evaluation fixes 3 lines, the post-review adds 2 doc lines, and
	// finalize's validation session writes 50 lines that belong to no stage
	externalTail := []stageStep{
		{result: evalFixed, path: "pkg/fix.go", lines: 3},
		{result: evalDone},
		{result: reviewDone, path: "README.md", lines: 2},
		{result: finalized, path: "pkg/base.go", lines: 50},
		{result: report},
	}
	externalStages := []StageChange{{Stage: reviewerKey, Code: 3}, {Stage: stagePostReview, Docs: 2}}

	tests := []struct {
		name      string
		mode      Mode
		steps     []stageStep
		reviewers int // expected codex calls
		want      []StageChange
	}{
		{
			name: "full", mode: ModeFull, reviewers: 2,
			steps: append([]stageStep{
				{result: executor.Result{Output: "task done", Signal: status.Completed}, path: "pkg/a.go", lines: 10},
				{result: reviewDone, path: "pkg/a_test.go", lines: 4},
				{result: reviewDone, path: "pkg/a_test.go", lines: 1},
			}, externalTail...),
			want: append([]StageChange{{Stage: stageTasks, Code: 10}, {Stage: stageInternalReview, Tests: 5}}, externalStages...),
		},
		{
			name: "review only", mode: ModeReview, reviewers: 2,
			steps: append([]stageStep{
				{result: reviewDone, path: "pkg/a_test.go", lines: 4},
				{result: reviewDone},
			}, externalTail...),
			want: append([]StageChange{{Stage: stageInternalReview, Tests: 4}}, externalStages...),
		},
		{
			name: "external only", mode: ModeCodexOnly, reviewers: 2,
			steps: externalTail,
			want:  externalStages,
		},
		{
			name: "tasks only opens no stage", mode: ModeTasksOnly,
			steps: []stageStep{{result: executor.Result{Output: "task done", Signal: status.Completed}, path: "pkg/a.go", lines: 10}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			planFile := filepath.Join(t.TempDir(), "plan.md")
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [x] done"), 0o600))
			g := newStageLinesGit()
			claude := stageStepExecutor(t, g, tc.steps)
			codex := newMockExecutor([]executor.Result{{Output: "found issue"}, {Output: "no issues found"}})
			cfg := Config{
				Mode: tc.mode, PlanFile: planFile, MaxIterations: 50, IterationDelayMs: 1, CodexEnabled: true,
				FinalizeEnabled: true, FinalizeBase: "master", ReportEnabled: true, AppConfig: testAppConfig(t),
			}
			r := NewWithExecutors(cfg, newRunnerMockLogger("progress.txt"), Executors{Task: claude, Externals: []ExternalReviewer{
				{Tool: config.ExternalReviewToolCodex, ModelSpec: "gpt-6-astra:high", Exec: codex},
			}}, &status.PhaseHolder{})
			r.SetFinalizeGit(upToDateFinalizeGit{})
			r.SetStageGit(g)

			require.NoError(t, r.Run(t.Context()))

			require.EqualError(t, claude.RunFunc(t.Context(), "").Error, "no more mock results", "every scripted session ran")
			assert.Len(t, codex.RunCalls(), tc.reviewers)
			assert.Equal(t, tc.want, r.record.Stages)
			assert.Nil(t, r.record.StageCursor, "finalize closes the open stage")
		})
	}
}

func TestRunner_StageGitFailureLeavesRunOutcome(t *testing.T) {
	steps := []stageStep{
		{result: executor.Result{Output: "task done", Signal: status.Completed}},
		{result: executor.Result{Output: "review done", Signal: status.ReviewDone}},
		{result: executor.Result{Output: "review done", Signal: status.ReviewDone}},
		{result: executor.Result{Output: "fixed issues"}},
		{result: executor.Result{Output: "done", Signal: status.CodexDone}},
		{result: executor.Result{Output: "review done", Signal: status.ReviewDone}},
		{result: executor.Result{Output: "finalize done", Signal: status.FinalizeDone}},
		{result: executor.Result{Output: "# Report: stages\n\n## Summary\ndone\n\n## Change scope\nsome files"}},
	}
	failing := map[string]*stageGitStub{
		"every snapshot fails": {snapErrs: map[int]error{
			1: errors.New("write-tree failed"), 2: errors.New("write-tree failed"), 3: errors.New("write-tree failed"),
			4: errors.New("write-tree failed"), 5: errors.New("write-tree failed"),
		}},
		"every numstat fails": {numstatErr: errors.New("bad object")},
	}
	for name, g := range failing {
		t.Run(name, func(t *testing.T) {
			planFile := filepath.Join(t.TempDir(), "plan.md")
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n\n## Overview\nShip it.\n\n## Implementation Steps\n\n### Task 1: first\n- [x] done"), 0o600))
			claude := stageStepExecutor(t, nil, steps)
			codex := newMockExecutor([]executor.Result{{Output: "found issue"}, {Output: "no issues found"}})
			cfg := Config{
				Mode: ModeFull, PlanFile: planFile, MaxIterations: 50, IterationDelayMs: 1, CodexEnabled: true,
				FinalizeEnabled: true, FinalizeBase: "master", ReportEnabled: true, AppConfig: testAppConfig(t),
			}
			log := newRunnerMockLogger("progress.txt")
			r := NewWithExecutors(cfg, log, Executors{Task: claude, Externals: []ExternalReviewer{
				{Tool: config.ExternalReviewToolCodex, ModelSpec: "gpt-6-astra:high", Exec: codex},
			}}, &status.PhaseHolder{})
			r.SetFinalizeGit(upToDateFinalizeGit{})
			r.SetStageGit(g)

			require.NoError(t, r.Run(t.Context()), "a stage measurement failure never fails the run")

			require.EqualError(t, claude.RunFunc(t.Context(), "").Error, "no more mock results", "every scripted session ran")
			assert.Len(t, codex.RunCalls(), 2)
			assert.Equal(t, FinalizeUpToDate, r.FinalizeOutcome().Status)
			require.NotEmpty(t, r.record.Stages)
			for _, stage := range r.record.Stages {
				assert.True(t, stage.Partial, "stage %q must be marked partial", stage.Stage)
			}
			assert.Contains(t, r.Report(), "## Summary\n**Task (from the plan):**\n\n> Ship it.\n\n**Result:**\n\ndone")
			assert.Contains(t, r.Report(), "| tasks (partial) |")
			assert.Equal(t, 1, countStageFailures(log), "the failure is logged once per run")
		})
	}
}
