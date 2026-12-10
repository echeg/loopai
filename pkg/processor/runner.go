// Package processor provides the main orchestration loop for loopai execution.
package processor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/umputun/ralphex/pkg/config"
	"github.com/umputun/ralphex/pkg/executor"
	"github.com/umputun/ralphex/pkg/limits"
	"github.com/umputun/ralphex/pkg/processor/phase"
	"github.com/umputun/ralphex/pkg/status"
)

// DefaultIterationDelay is the pause between iterations to allow system to settle.
const DefaultIterationDelay = 2 * time.Second

// Mode represents the execution mode.
type Mode string

const (
	ModeFull      Mode = "full"       // full execution: tasks + internal and external reviews + finalize
	ModeReview    Mode = "review"     // skip tasks, run full review pipeline
	ModeCodexOnly Mode = "codex-only" // skip tasks and first review, start at external review
	ModeTasksOnly Mode = "tasks-only" // run only task phase, skip all reviews
	ModePlan      Mode = "plan"       // interactive plan creation mode
	ModeGenAgents Mode = "gen-agents" // one-session generation of project-specific review agents
)

// Config holds runner configuration.
type Config struct {
	PlanFile              string                      // path to plan file (required for full mode)
	PlanDescription       string                      // plan description for interactive plan creation mode
	ProgressPath          string                      // path to progress file
	Mode                  Mode                        // execution mode
	MaxIterations         int                         // maximum iterations for task phase
	MaxExternalIterations int                         // override external review iteration limit (0 = auto)
	ReviewPatience        int                         // terminate external review after N unchanged rounds (0 = disabled)
	Debug                 bool                        // enable debug output
	NoColor               bool                        // disable color output
	IterationDelayMs      int                         // delay between iterations in milliseconds
	TaskRetryCount        int                         // number of times to retry failed tasks
	TaskModel             string                      // provider[:model[:effort]] spec for task execution (empty = claude with CLI defaults)
	ReviewModel           string                      // provider[:model[:effort]] spec for the review block; empty inherits TaskModel whole
	CodexEnabled          bool                        // backward-compatible gate for automatic external review
	ExternalReviewTool    string                      // concrete resolved provider; never auto when supplied by the CLI layer
	ExternalReviewModel   string                      // resolved external provider model
	ExternalReviewEffort  string                      // resolved external provider effort
	ExternalReviewers     []config.ReviewerSpec       // ordered resolved reviewer chain; empty uses the legacy fields above
	FinalizeEnabled       bool                        // whether the finalize base sync runs (finalize != none, and the last plan of a chain)
	FinalizeBase          string                      // base branch the finalize sync merges from origin
	ReportEnabled         bool                        // whether completion report generation is enabled
	ReviewCadence         string                      // end or task; task runs the external chain after every completed task in full mode
	DefaultBranch         string                      // default branch name (detected from repo)
	AppConfig             *config.Config              // full application config (for executors and prompts)
	LimitRecovery         limits.Recovery             // optional provider-specific limit recovery
	CommandTimingHandler  func(string, time.Duration) // optional callback for completed shell commands
	UsageHandler          func(SessionUsage)          // optional callback for each finished session that reported usage
}

// SessionUsage is the usage one finished provider session reported, with the provider that ran it
// and the pipeline phase it ran in.
type SessionUsage struct {
	Provider string         // provider name, such as claude, codex, or custom
	Phase    status.Phase   // phase the session ran in; empty when no phase was set
	Usage    executor.Usage // the session's token counts and cost
}

func toPhaseConfig(c Config) phase.Config {
	return phase.Config{
		PlanDescription:       c.PlanDescription,
		MaxIterations:         c.MaxIterations,
		MaxExternalIterations: c.MaxExternalIterations,
		ReviewPatience:        c.ReviewPatience,
		FinalizeEnabled:       c.FinalizeEnabled,
		FinalizeBase:          c.FinalizeBase,
		ReportEnabled:         c.ReportEnabled,
		TaskProvider:          c.taskProvider(),
		ReviewProvider:        c.reviewProvider(),
		AppConfig:             c.AppConfig,
	}
}

//go:generate moq -out mocks/executor.go -pkg mocks -skip-ensure -fmt goimports . Executor
//go:generate moq -out mocks/logger.go -pkg mocks -skip-ensure -fmt goimports . Logger
//go:generate moq -out mocks/input_collector.go -pkg mocks -skip-ensure -fmt goimports . InputCollector
//go:generate moq -out mocks/git_checker.go -pkg mocks -skip-ensure -fmt goimports . GitChecker

// Executor runs CLI commands and returns results.
type Executor interface {
	Run(ctx context.Context, prompt string) executor.Result
}

// Logger provides logging functionality.
type Logger interface {
	Print(format string, args ...any)
	PrintRaw(format string, args ...any)
	PrintSection(section status.Section)
	PrintAligned(text string)
	LogQuestion(question string, options []string)
	LogAnswer(answer string)
	LogDraftReview(action string, feedback string)
	Path() string
}

// InputCollector provides interactive input collection for plan creation.
type InputCollector interface {
	AskQuestion(ctx context.Context, question string, options []string) (string, error)
	AskDraftReview(ctx context.Context, question string, planContent string) (action string, feedback string, err error)
}

// GitChecker provides git state inspection for the review loop.
type GitChecker interface {
	HeadHash() (string, error)
	DiffFingerprint() (string, error)
	IsDirtyAll() (bool, error)
	ContainsRevisionContext(ctx context.Context, revision string) (bool, error)
	CurrentBranch() (string, error)
}

// ExternalReviewer is the shared runtime reviewer type used by the processor
// factory and external-review phase.
type ExternalReviewer = phase.ExternalReviewer

// Executors groups the executor dependencies for the Runner.
// Role-named: Task is used for the task phase, Review for review phases (nil = use Task),
// and Externals contains the ordered external-review chain.
type Executors struct {
	Task      Executor
	Review    Executor // optional: separate executor for review phases (nil = use Task)
	Externals []ExternalReviewer
}

// Runner orchestrates the execution loop.
type Runner struct {
	cfg                 Config
	log                 Logger
	phaseHolder         *status.PhaseHolder
	deps                *phase.Deps
	git                 GitChecker
	checkpoints         ReviewCheckpointStore
	recordStore         RunRecordStore
	factsSource         RunFactsSource
	stageGit            StageGit
	stageSourceRoot     string        // root of the invoking checkout when the run executes in a linked worktree
	stageTimeout        time.Duration // overrides stageSnapshotTimeout when positive
	stageFailureLogged  bool
	record              RunRecord
	loadedRecord        bool
	currentTasks        TaskRunRecord
	currentExternal     []ExternalReviewerRecord // this invocation's per-task external blocks
	invocationStarted   time.Time
	timingsSource       func() (map[string]time.Duration, time.Duration, int)
	priorPhaseDurations map[string]Duration
	priorValidation     ValidationRunRecord
	recorder            *runRecorder
	resumeReady         bool
	resume              reviewResume
	phases              runnerPhases
	finalizeOutcome     FinalizeOutcome
	reviewScope         reviewScoper
	perTaskReview       bool // a per-task external block is running; its reviewers save no checkpoint stage
	perTaskLeftovers    bool // a per-task block left uncommitted fixes or an interrupted task its uncommitted work; the final block commits them. persisted in the run record
}

// FinalizeOutcome describes the finalize base sync; see phase.FinalizeOutcome.
type FinalizeOutcome = phase.FinalizeOutcome

// finalize statuses reported by Runner.FinalizeOutcome.
const (
	FinalizeSkipped  = phase.FinalizeSkipped
	FinalizeUpToDate = phase.FinalizeUpToDate
	FinalizeMerged   = phase.FinalizeMerged
	FinalizeResolved = phase.FinalizeResolved
	FinalizeBlocked  = phase.FinalizeBlocked
)

// FinalizeGit performs the repository operations of the finalize base sync; see phase.FinalizeGit.
type FinalizeGit = phase.FinalizeGit

type taskPhaseRunner interface {
	Run(ctx context.Context) error
}

type taskPlanValidator interface {
	ValidatePlanHasTasks() error
}

type reviewPhaseRunner interface {
	First(ctx context.Context, prefix string) error
	Loop(ctx context.Context, prefix string) error
}

type externalReviewPhaseRunner interface {
	Enabled() bool
	Label() string
	SetResume(completed int, hadFindings bool)
	Run(ctx context.Context) (phase.ExternalReviewOutcome, error)
}

// reviewScoper narrows the shared prompt builder's external prompts to one task.
type reviewScoper interface {
	SetReviewScope(diffBase, scope string)
	ClearReviewScope()
}

type finalizePhaseRunner interface {
	Run(ctx context.Context) (phase.FinalizeOutcome, error)
}

type reportPhaseRunner interface {
	Run(ctx context.Context, facts string) (string, error)
}

type planCreationPhaseRunner interface {
	Run(ctx context.Context) error
}

type genAgentsPhaseRunner interface {
	Run(ctx context.Context) error
}

type runnerPhases struct {
	task          taskPhaseRunner
	taskValidator taskPlanValidator
	review        reviewPhaseRunner
	external      externalReviewPhaseRunner
	finalize      finalizePhaseRunner
	report        reportPhaseRunner
	planCreation  planCreationPhaseRunner
	genAgents     genAgentsPhaseRunner
}

// New creates a new Runner with the given configuration and shared phase holder.
// If codex is enabled but the binary is not found in PATH, it is automatically disabled with a warning.
func New(cfg Config, log Logger, holder *status.PhaseHolder) *Runner {
	factory := &executorFactory{}
	resolvedCfg, execs := factory.Build(cfg, log)
	return NewWithExecutors(resolvedCfg, log, execs, holder)
}

// NewWithExecutors creates a new Runner with custom executors (for testing).
func NewWithExecutors(cfg Config, log Logger, execs Executors, holder *status.PhaseHolder) *Runner {
	if holder == nil {
		holder = &status.PhaseHolder{}
	}

	// determine iteration delay from config or default
	iterDelay := DefaultIterationDelay
	if cfg.IterationDelayMs > 0 {
		iterDelay = time.Duration(cfg.IterationDelayMs) * time.Millisecond
	}

	// determine task retry count from config
	// appConfig.TaskRetryCountSet means user explicitly set it (even to 0 for no retries)
	retryCount := 1
	if cfg.AppConfig != nil && cfg.AppConfig.TaskRetryCountSet {
		retryCount = cfg.TaskRetryCount
	} else if cfg.TaskRetryCount > 0 {
		retryCount = cfg.TaskRetryCount
	}

	// determine wait-on-limit duration from config
	var waitOnLimit time.Duration
	if cfg.AppConfig != nil {
		waitOnLimit = cfg.AppConfig.WaitOnLimit
	}

	// if no separate review executor, use the same as task executor
	review := execs.Review
	if review == nil {
		review = execs.Task
	}

	locator := newPlanLocator(cfg)
	policy := newRetryPolicy(retryPolicyOpts{
		cfg: cfg, log: log, waitOnLimit: waitOnLimit, phaseHolder: holder, recovery: cfg.LimitRecovery,
	})
	prompts := newPromptBuilder(promptBuilderOpts{cfg: cfg, log: log, locator: locator})
	phaseCfg := toPhaseConfig(cfg)
	deps := &phase.Deps{}
	breaks := phase.NewBreakController(deps)
	git := phase.NewGitState(deps, log)
	reviewPhase := phase.NewReviewPhase(phase.ReviewPhaseOpts{
		Cfg: phaseCfg, Log: log, Exec: review, Policy: policy, Prompts: prompts,
		Git: git, Deps: deps, PhaseHolder: holder, IterationDelay: iterDelay,
	})
	reviewers := make([]phase.ExternalReviewer, 0, len(execs.Externals))
	for _, reviewer := range execs.Externals {
		if reviewer.Tool != "" && reviewer.Tool != config.ExternalReviewToolNone {
			reviewers = append(reviewers, reviewer)
		}
	}
	var runner *Runner
	externalPhase := phase.NewExternalReviewPhase(phase.ExternalReviewPhaseOpts{
		Cfg: phaseCfg, Log: log, Reviewers: reviewers, Review: review,
		Policy: policy, Prompts: prompts, Breaks: breaks, Git: git, Deps: deps, PhaseHolder: holder, IterationDelay: iterDelay,
		OnReviewerStart: func(ctx context.Context, reviewer phase.ExternalReviewer, _ string) {
			runner.openStage(ctx, reviewer.Key())
		},
		OnReviewerDone: func(ctx context.Context, done phase.ReviewerCompletion) error {
			return runner.onReviewerDone(ctx, done)
		},
	})
	// the per-task external block runs only in full mode: tasks-only runs no reviews at all
	var afterTask func(ctx context.Context, taskNum int, headBefore string) error
	var uncommittedTask func(taskNum int)
	if cfg.Mode == ModeFull && cfg.ReviewCadence == config.ReviewCadenceTask && externalPhase.Enabled() {
		afterTask = func(ctx context.Context, taskNum int, headBefore string) error {
			return runner.afterTaskReview(ctx, taskNum, headBefore)
		}
		uncommittedTask = func(int) { runner.setPendingReviewFixes(true) }
	}
	taskPhase := phase.NewTaskPhase(phase.TaskPhaseOpts{
		Cfg: phaseCfg, Log: log, Exec: execs.Task, Policy: policy, Prompts: prompts,
		Locator: locator, Deps: deps, Breaks: breaks, IterationDelay: iterDelay, RetryCount: retryCount,
		AfterTask: afterTask, UncommittedTask: uncommittedTask,
	})
	finalizePhase := phase.NewFinalizePhase(phase.FinalizePhaseOpts{
		Cfg: phaseCfg, Log: log, Exec: review, Policy: policy, Prompts: prompts, Deps: deps, PhaseHolder: holder,
	})
	reportPhase := phase.NewReportPhase(phase.ReportPhaseOpts{
		Cfg: phaseCfg, Log: log, Exec: review, Policy: policy, Prompts: prompts, PhaseHolder: holder,
	})
	planCreationPhase := phase.NewPlanCreationPhase(phase.PlanCreationPhaseOpts{
		Cfg: phaseCfg, Log: log, Exec: execs.Task, Policy: policy, Prompts: prompts,
		Deps: deps, PhaseHolder: holder, IterationDelay: iterDelay,
	})
	genAgentsPhase := phase.NewGenAgentsPhase(phase.GenAgentsPhaseOpts{
		Cfg: phaseCfg, Log: log, Exec: execs.Task, Policy: policy, Prompts: prompts, PhaseHolder: holder,
	})
	phases := runnerPhases{
		task: taskPhase, taskValidator: taskPhase, review: reviewPhase,
		external: externalPhase, finalize: finalizePhase, report: reportPhase, planCreation: planCreationPhase,
		genAgents: genAgentsPhase,
	}

	runner = &Runner{
		cfg:         cfg,
		log:         log,
		phaseHolder: holder,
		deps:        deps,
		phases:      phases,
		reviewScope: prompts,
	}
	runner.recorder = &runRecorder{runner: runner}
	deps.Recorder = runner.recorder
	return runner
}

// SetInputCollector sets the input collector for plan creation mode.
func (r *Runner) SetInputCollector(c InputCollector) {
	if r.deps == nil {
		r.deps = &phase.Deps{}
	}
	r.deps.InputCollector = c
}

// SetGitChecker sets the git checker for no-commit detection in review loops.
func (r *Runner) SetGitChecker(g GitChecker) {
	if r.deps == nil {
		r.deps = &phase.Deps{}
	}
	r.git = g
	r.deps.Git = g
}

// SetFinalizeGit sets the repository the finalize base sync merges into: the run's own checkout.
func (r *Runner) SetFinalizeGit(g FinalizeGit) {
	if r.deps == nil {
		r.deps = &phase.Deps{}
	}
	r.deps.FinalizeGit = g
}

// SetReviewCheckpoints configures durable review-stage checkpoint storage.
func (r *Runner) SetReviewCheckpoints(store ReviewCheckpointStore) {
	r.checkpoints = store
}

// SetRunRecordStore configures durable completion-report event storage.
func (r *Runner) SetRunRecordStore(store RunRecordStore) {
	r.recordStore = store
}

// SetBreakCh sets the break channel for manual termination of review and task loops.
// each value sent on the channel triggers one break event (repeatable, not close-based).
func (r *Runner) SetBreakCh(ch <-chan struct{}) {
	if r.deps == nil {
		r.deps = &phase.Deps{}
	}
	r.deps.BreakCh = ch
}

// SetPauseHandler sets the callback invoked when a break signal is received during task iteration.
// the handler should prompt the user and return true to resume or false to abort.
// if nil, break during task phase returns ErrUserAborted immediately.
func (r *Runner) SetPauseHandler(fn func(ctx context.Context) bool) {
	if r.deps == nil {
		r.deps = &phase.Deps{}
	}
	r.deps.PauseHandler = fn
}

// Run executes the main loop based on configured mode.
func (r *Runner) Run(ctx context.Context) error {
	r.finalizeOutcome = FinalizeOutcome{}
	r.prepareReviewResume(ctx)
	r.startRunRecord()
	defer r.finishRunRecord()

	switch r.cfg.Mode {
	case ModeFull:
		return r.runFull(ctx)
	case ModeReview:
		return r.runReviewOnly(ctx)
	case ModeCodexOnly:
		return r.runCodexOnly(ctx)
	case ModeTasksOnly:
		return r.runTasksOnly(ctx)
	case ModePlan:
		if err := r.phases.planCreation.Run(ctx); err != nil {
			if errors.Is(err, ErrUserRejectedPlan) {
				return ErrUserRejectedPlan
			}
			return fmt.Errorf("plan creation phase: %w", err)
		}
		return nil
	case ModeGenAgents:
		if err := r.phases.genAgents.Run(ctx); err != nil {
			return fmt.Errorf("agent generation phase: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("unknown mode: %s", r.cfg.Mode)
	}
}

// runFull executes the complete pipeline: tasks → internal review → external review → post-review → finalize.
func (r *Runner) runFull(ctx context.Context) error {
	if r.cfg.PlanFile == "" {
		return errors.New("plan file required for full mode")
	}
	if err := r.phases.taskValidator.ValidatePlanHasTasks(); err != nil {
		return fmt.Errorf("validate task plan: %w", err)
	}

	var headBeforeTask string
	var headBeforeTaskErr error
	if r.git != nil {
		headBeforeTask, headBeforeTaskErr = r.git.HeadHash()
	}
	reviewInvalidated := r.markReviewTaskStarted(headBeforeTask, headBeforeTaskErr)

	// phase 1: task execution
	r.phaseHolder.Set(status.PhaseTask)
	r.log.PrintRaw("starting task execution phase\n")

	r.openStage(ctx, stageTasks)
	if err := r.phases.task.Run(ctx); err != nil {
		r.invalidateReviewAfterTask(headBeforeTask, headBeforeTaskErr, reviewInvalidated)
		if errors.Is(err, ErrUserAborted) {
			r.log.Print("task phase aborted by user")
			return ErrUserAborted
		}
		return fmt.Errorf("task phase: %w", err)
	}

	r.resume = r.reviewResumeAfterTask(ctx, headBeforeTask, headBeforeTaskErr, reviewInvalidated)

	// phase 2: first review pass - address ALL findings
	if err := r.runInternalReview(ctx); err != nil {
		return err
	}

	// phase 2.5+3: external review → post-external review → finalize
	if err := r.runExternalAndPostReview(ctx); err != nil {
		return err
	}

	r.log.Print("all phases completed successfully")
	return nil
}

// afterTaskReview runs the external reviewer chain against one completed task under
// review_cadence = task. the diff base is the HEAD the task started from, so the reviewers see that
// task alone. the block saves no review checkpoint stage; the final whole-branch block repeats it.
func (r *Runner) afterTaskReview(ctx context.Context, taskNum int, headBefore string) error {
	if headBefore == "" {
		r.log.Print("review cadence: HEAD before task %d is unknown, skipping its external review", taskNum)
		return nil
	}
	r.log.Print("review cadence: external review after task %d", taskNum)

	r.perTaskReview = true
	r.reviewScope.SetReviewScope(headBefore, reviewScopeForTask(taskNum, r.cfg.PlanFile))
	r.phases.external.SetResume(0, false)
	r.phaseHolder.Set(status.PhaseExternalReview)
	defer func() {
		r.phaseHolder.Set(status.PhaseTask)
		r.reviewScope.ClearReviewScope()
		r.perTaskReview = false
		r.phases.external.SetResume(r.resume.completedReviewers, r.resume.hadFindings)
		// the next task segment starts here, so the reviewer rows end where the block ends
		r.openStage(ctx, stageTasks)
	}()

	before := r.diffFingerprint()
	_, err := r.phases.external.Run(ctx)
	// the evaluation prompts commit only on EXTERNAL_REVIEW_DONE, so a loop that ended by stalemate,
	// the iteration cap, or a break leaves its fixes uncommitted, and so does one that failed or was
	// canceled mid-evaluation. no later task or reviewer stages them, and a resumed run skips the
	// completed task, so the obligation is persisted before any error returns: the final block's first
	// review commits them and its post-review loop runs as a backstop.
	if after := r.diffFingerprint(); before != "" && after != "" && after != before {
		r.setPendingReviewFixes(true)
		r.log.Print("review cadence: external review after task %d left uncommitted changes, the final review block commits them", taskNum)
	}
	if err != nil {
		return fmt.Errorf("%s loop: %w", r.phases.external.Label(), err)
	}
	return nil
}

// setPendingReviewFixes sets whether the final block owes a commit of uncommitted per-task work and
// persists it in the run record.
func (r *Runner) setPendingReviewFixes(pending bool) {
	r.perTaskLeftovers = pending
	r.recorder.SetPendingReviewFixes(pending)
}

// leftoverCommitPrefix tells a review session to commit uncommitted work that the phases named by
// from left behind before it starts reviewing, through a pathspec stage rather than a sweep.
func leftoverCommitPrefix(from, message string) string {
	return "IMPORTANT: Before starting the review, run `git status --porcelain`. " +
		"If there are uncommitted changes from " + from + ", stage them with " +
		"`git add <paths>` over the files those phases created, modified, or deleted, " +
		"and commit with message: `" + message + "`. " +
		"Do NOT `git add -A`: `--review` and `--external-only` create no " +
		"worktree and run in the user's own checkout, where a dirty tree is allowed and never " +
		"gated, and without --worktree a run resumed on its own feature branch skips branch " +
		"creation and the clean-tree gate with it, so a sweep commits their unrelated work " +
		"in progress.\n" +
		"Then continue with the sequence below.\n\n"
}

// diffFingerprint returns the uncommitted-changes fingerprint, or "" when it is unavailable.
func (r *Runner) diffFingerprint() string {
	if r.git == nil {
		return ""
	}
	fp, err := r.git.DiffFingerprint()
	if err != nil {
		r.log.Print("warning: failed to get diff fingerprint: %v", err)
		return ""
	}
	return fp
}

// runReviewOnly executes only the review pipeline: review → external review → review.
func (r *Runner) runReviewOnly(ctx context.Context) error {
	if err := r.runInternalReview(ctx); err != nil {
		return err
	}

	// phase 2+3: external review → post-external review → finalize
	if err := r.runExternalAndPostReview(ctx); err != nil {
		return err
	}

	r.log.Print("review phases completed successfully")
	return nil
}

// runCodexOnly executes only the external-review pipeline: external review → review → finalize.
func (r *Runner) runCodexOnly(ctx context.Context) error {
	if err := r.runExternalAndPostReview(ctx); err != nil {
		return err
	}

	r.log.Print("external review phases completed successfully")
	return nil
}

// runExternalAndPostReview runs the shared external-review → post-review → finalize pipeline.
// used by runFull, runReviewOnly, and runCodexOnly to avoid duplicating this sequence.
func (r *Runner) runExternalAndPostReview(ctx context.Context) error {
	if !r.phases.external.Enabled() {
		r.log.Print("external review disabled, skipping...")
		if err := r.runFinalize(ctx); err != nil {
			return err
		}
		if err := r.runReport(ctx); err != nil {
			return err
		}
		r.clearReviewCheckpoint("")
		return nil
	}

	r.phaseHolder.Set(status.PhaseExternalReview)
	label := r.phases.external.Label()

	r.phases.external.SetResume(r.resume.completedReviewers, r.resume.hadFindings)
	outcome, err := r.phases.external.Run(ctx)
	if err != nil {
		return fmt.Errorf("%s loop: %w", label, err)
	}

	if !outcome.HadFindings && !r.perTaskLeftovers {
		r.log.Print("external review found no issues, skipping post-%s %s review", label, r.cfg.reviewProvider())
		if err := r.runFinalize(ctx); err != nil {
			return err
		}
		if err := r.runReport(ctx); err != nil {
			return err
		}
		r.clearReviewCheckpoint("")
		return nil
	}

	r.phaseHolder.Set(status.PhaseReview)

	commitPrefix := leftoverCommitPrefix("previous review phases", "fix: address code review findings")
	if r.resume.skipPostReview {
		r.log.Print("review checkpoint: post-review completed in an earlier run, skipping")
	} else {
		r.openStage(ctx, stagePostReview)
		if err := r.phases.review.Loop(ctx, commitPrefix); err != nil {
			return fmt.Errorf("post-external review loop: %w", err)
		}
		r.saveReviewStage(ctx, ReviewStage{Stage: reviewStagePostReview})
	}
	if r.perTaskLeftovers {
		// the post-review loop committed what the per-task cadence left behind; a later invocation
		// on this branch must not run it again for work that is already committed
		r.setPendingReviewFixes(false)
	}

	if err := r.runFinalize(ctx); err != nil {
		return err
	}
	if err := r.runReport(ctx); err != nil {
		return err
	}
	r.clearReviewCheckpoint("")
	return nil
}

// runFinalize runs the finalize base sync and records its outcome. Only context cancellation
// fails the run; a rejected sync is a blocked outcome the caller reports.
func (r *Runner) runFinalize(ctx context.Context) error {
	// the base merged by finalize is not this run's work, so it belongs to no stage
	r.closeStage(ctx)
	outcome, err := r.phases.finalize.Run(ctx)
	if err != nil {
		return fmt.Errorf("finalize phase: %w", err)
	}
	r.finalizeOutcome = outcome
	if outcome.Status == FinalizeSkipped {
		return nil
	}
	record := func(rec *RunRecord) {
		recorded := outcome
		recorded.Files = slices.Clone(outcome.Files)
		rec.Finalize = &recorded
	}
	if r.recorder == nil {
		record(&r.record)
		return nil
	}
	r.recorder.update(record)
	return nil
}

// FinalizeOutcome returns the finalize base sync result of the latest run. Its status is
// FinalizeSkipped when finalize is off, the mode has no review pipeline, or the run stopped
// before finalize.
func (r *Runner) FinalizeOutcome() FinalizeOutcome {
	if r.finalizeOutcome.Status == "" {
		return FinalizeOutcome{Status: FinalizeSkipped}
	}
	return r.finalizeOutcome
}

func (r *Runner) runReport(ctx context.Context) error {
	if !r.cfg.ReportEnabled {
		return nil
	}

	facts := r.collectRunFacts(ctx)
	reportRecord := r.reportRunRecord()
	output, err := r.phases.report.Run(ctx, renderRunFacts(reportRecord, facts))
	if err != nil {
		return fmt.Errorf("report phase: %w", err)
	}
	report, ok := extractReport(output)
	if !ok {
		report = factsOnlyReport(reportRecord, facts)
	}
	report = r.addReportBlocks(report, reportRecord, facts)

	if r.recorder == nil {
		r.record.Report = report
		return nil
	}
	r.recorder.mu.Lock()
	r.record.Report = report
	record := cloneRunRecord(r.record)
	r.recorder.mu.Unlock()
	r.recorder.save(record)
	return nil
}

// Report returns the completion report generated by the latest run. It is empty
// when report generation is disabled or the selected mode does not run reviews.
func (r *Runner) Report() string {
	if r.recorder == nil {
		return r.record.Report
	}
	r.recorder.mu.Lock()
	defer r.recorder.mu.Unlock()
	return r.record.Report
}

func (r *Runner) runInternalReview(ctx context.Context) error {
	if r.resume.skipInternal {
		r.log.Print("review checkpoint: internal review completed in an earlier run, skipping")
		return nil
	}
	prefix := ""
	if r.perTaskLeftovers {
		// the reviewers read <base>...HEAD, so work the per-task cadence left uncommitted is
		// committed first; otherwise neither this review nor the external chain would see it
		prefix = leftoverCommitPrefix("earlier phases of this run (a task session interrupted before "+
			"its commit, or a per-task external review block)", "fix: commit work left by earlier phases")
	}
	r.openStage(ctx, stageInternalReview)
	if err := r.phases.review.First(ctx, prefix); err != nil {
		return fmt.Errorf("first review: %w", err)
	}
	if err := r.phases.review.Loop(ctx, ""); err != nil {
		return fmt.Errorf("pre-external review loop: %w", err)
	}
	r.saveReviewStage(ctx, ReviewStage{Stage: reviewStageInternal})
	return nil
}

// runTasksOnly executes only task phase, skipping all reviews and report generation.
func (r *Runner) runTasksOnly(ctx context.Context) error {
	if r.cfg.PlanFile == "" {
		return errors.New("plan file required for tasks-only mode")
	}
	if err := r.phases.taskValidator.ValidatePlanHasTasks(); err != nil {
		return fmt.Errorf("validate task plan: %w", err)
	}

	r.phaseHolder.Set(status.PhaseTask)
	r.log.PrintRaw("starting task execution phase\n")
	var headBeforeTask string
	var headBeforeTaskErr error
	if r.git != nil {
		headBeforeTask, headBeforeTaskErr = r.git.HeadHash()
	}
	reviewInvalidated := r.markReviewTaskStarted(headBeforeTask, headBeforeTaskErr)

	if err := r.phases.task.Run(ctx); err != nil {
		r.invalidateReviewAfterTask(headBeforeTask, headBeforeTaskErr, reviewInvalidated)
		if errors.Is(err, ErrUserAborted) {
			r.log.Print("task phase aborted by user")
			return ErrUserAborted
		}
		return fmt.Errorf("task phase: %w", err)
	}
	r.invalidateReviewAfterTask(headBeforeTask, headBeforeTaskErr, reviewInvalidated)

	r.log.Print("task execution completed successfully")
	return nil
}

// ErrUserAborted is a sentinel error returned when the user aborts or declines to resume after a break
// signal (Ctrl+\). it is propagated as a non-nil error so that callers (including mode entrypoints) can
// detect it and treat it as a clean user-initiated exit, avoiding further review/finalize steps.
var ErrUserAborted = phase.ErrUserAborted

// ErrUserRejectedPlan is returned when user rejects the plan draft.
var ErrUserRejectedPlan = phase.ErrUserRejectedPlan
