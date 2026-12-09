package phase

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/umputun/ralphex/pkg/config"
	"github.com/umputun/ralphex/pkg/status"
)

// ExternalReviewOutcome reports whether external review found issues.
type ExternalReviewOutcome struct {
	HadFindings bool
}

const (
	externalReviewEndedByDone          = "done"
	externalReviewEndedByStalemate     = "stalemate"
	externalReviewEndedByMaxIterations = "max_iterations"
)

// ExternalReviewer pairs an external-review provider with its read-only executor.
type ExternalReviewer struct {
	Tool        string
	ModelSpec   string
	DisplayName string
	Exec        Executor
}

// Key identifies the reviewer in run records and stage measurements: provider and model spec.
func (r ExternalReviewer) Key() string {
	return r.Tool + ":" + r.ModelSpec
}

// ReviewerCompletion describes a reviewer that completed its review loop.
type ReviewerCompletion struct {
	Index       int
	Reviewer    ExternalReviewer
	Label       string
	HadFindings bool
	EndedBy     string
	Duration    time.Duration
}

// ExternalReviewPhase runs provider-aware external review loops.
type ExternalReviewPhase struct {
	cfg             Config
	log             ExternalReviewLogger
	reviewers       []ExternalReviewer
	review          Executor
	policy          Policy
	prompts         ExternalReviewPrompts
	breaks          *BreakController
	git             *GitState
	deps            *Deps
	phaseHolder     *status.PhaseHolder
	iterationDelay  time.Duration
	onReviewerStart func(ctx context.Context, reviewer ExternalReviewer, label string)
	onReviewerDone  func(ctx context.Context, done ReviewerCompletion) error
	resumeCompleted int
	resumeFindings  bool
}

// ExternalReviewPhaseOpts contains dependencies for ExternalReviewPhase.
type ExternalReviewPhaseOpts struct {
	Cfg            Config
	Log            ExternalReviewLogger
	Reviewers      []ExternalReviewer
	Review         Executor
	Policy         Policy
	Prompts        ExternalReviewPrompts
	Breaks         *BreakController
	Git            *GitState
	Deps           *Deps
	PhaseHolder    *status.PhaseHolder
	IterationDelay time.Duration
	// OnReviewerStart runs right before a reviewer's loop starts; it is not called for a reviewer
	// skipped because an earlier run completed it.
	OnReviewerStart func(ctx context.Context, reviewer ExternalReviewer, label string)
	OnReviewerDone  func(ctx context.Context, done ReviewerCompletion) error
}

// NewExternalReviewPhase creates an external review phase engine.
func NewExternalReviewPhase(opts ExternalReviewPhaseOpts) *ExternalReviewPhase {
	return &ExternalReviewPhase{
		cfg: opts.Cfg, log: opts.Log, reviewers: opts.Reviewers,
		review: opts.Review, policy: opts.Policy, prompts: opts.Prompts, breaks: opts.Breaks,
		git: opts.Git, deps: opts.Deps, phaseHolder: opts.PhaseHolder, iterationDelay: opts.IterationDelay,
		onReviewerStart: opts.OnReviewerStart, onReviewerDone: opts.OnReviewerDone,
	}
}

// Enabled reports whether at least one external reviewer is configured.
func (p *ExternalReviewPhase) Enabled() bool { return len(p.reviewers) > 0 }

// SetResume configures Run to skip reviewers completed in an earlier run and
// preserve whether those reviewers found issues.
func (p *ExternalReviewPhase) SetResume(completed int, hadFindings bool) {
	p.resumeCompleted = max(completed, 0)
	p.resumeFindings = hadFindings
}

// Label returns reviewer names in execution order. A one-reviewer phase keeps
// the legacy provider-only label; chains include model details when available.
func (p *ExternalReviewPhase) Label() string {
	labels := make([]string, 0, len(p.reviewers))
	for _, reviewer := range p.reviewers {
		labels = append(labels, p.reviewerLabel(reviewer))
	}
	return strings.Join(labels, " → ")
}

func (p *ExternalReviewPhase) reviewerLabel(reviewer ExternalReviewer) string {
	if len(p.reviewers) > 1 && reviewer.DisplayName != "" {
		return reviewer.DisplayName
	}
	return reviewer.Tool
}

// Run executes the configured external review loop and reports whether fixes need post-review.
func (p *ExternalReviewPhase) Run(ctx context.Context) (ExternalReviewOutcome, error) {
	if !p.Enabled() {
		p.log.Print("external review disabled, skipping...")
		return ExternalReviewOutcome{}, nil
	}

	outcome := ExternalReviewOutcome{HadFindings: p.resumeFindings}
	for index, reviewer := range p.reviewers {
		label := p.reviewerLabel(reviewer)
		if index < p.resumeCompleted {
			p.log.PrintSection(status.NewGenericSection("external review (" + label + ") - skipped, completed in an earlier run"))
			continue
		}
		if reviewer.Exec == nil {
			if reviewer.Tool == config.ExternalReviewToolCustom {
				return outcome, errors.New("custom review script not configured")
			}
			return outcome, fmt.Errorf("%s review executor not configured", label)
		}
		p.log.PrintSection(status.NewGenericSection("external review (" + label + ")"))
		if p.onReviewerStart != nil {
			p.onReviewerStart(ctx, reviewer, label)
		}
		started := time.Now()
		reviewerOutcome, interrupted, endedBy, err := p.runLoop(ctx, reviewer, label)
		duration := time.Since(started)
		outcome.HadFindings = outcome.HadFindings || reviewerOutcome.HadFindings
		if err != nil {
			return outcome, err
		}
		if interrupted {
			return outcome, nil
		}
		done := ReviewerCompletion{
			Index: index, Reviewer: reviewer, Label: label, Duration: duration,
			HadFindings: reviewerOutcome.HadFindings, EndedBy: endedBy,
		}
		if p.deps != nil && p.deps.Recorder != nil {
			p.deps.Recorder.ExternalDone(done)
		}
		if p.onReviewerDone != nil {
			if err := p.onReviewerDone(ctx, done); err != nil {
				return outcome, fmt.Errorf("external review completion hook for %s: %w", label, err)
			}
		}
	}
	return outcome, nil
}

func (p *ExternalReviewPhase) showSummary(toolName, output string) {
	summary := output
	if idx := strings.Index(summary, "```"); idx > 0 {
		summary = summary[:idx]
	}
	if runes := []rune(summary); len(runes) > maxExternalSummaryLen {
		summary = string(runes[:maxExternalSummaryLen]) + "..."
	}

	summary = strings.TrimSpace(summary)
	if summary == "" {
		return
	}

	p.log.Print("%s findings:", toolName)
	for line := range strings.SplitSeq(summary, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		p.log.PrintAligned("  " + line)
	}
}

func (p *ExternalReviewPhase) runLoop(ctx context.Context, reviewer ExternalReviewer, label string) (ExternalReviewOutcome, bool, string, error) {
	outcome := ExternalReviewOutcome{}
	loopCtx, loopCancel := p.breaks.context(ctx)
	defer loopCancel()

	var evaluatorResponse string
	firstCompleted := false
	stalemate := newStalemateState(p.cfg, p.log)

	for i := 1; i <= p.maxIterations(); i++ {
		result, err := p.runIteration(loopCtx, externalReviewIterationOpts{
			parent:            ctx,
			tool:              reviewer.Tool,
			label:             label,
			exec:              reviewer.Exec,
			iteration:         i,
			firstCompleted:    firstCompleted,
			evaluatorResponse: evaluatorResponse,
		})
		if p.deps != nil && p.deps.Recorder != nil && err == nil {
			p.deps.Recorder.ExternalIteration(i, p.reviewerKey(reviewer), label, result.reviewerOutput, result.evaluatorResponse)
		}
		if err != nil {
			if errors.Is(err, errExternalReviewBreak) {
				return outcome, true, "", nil
			}
			return outcome, false, "", err
		}

		if result.firstCompleted {
			firstCompleted = true
			evaluatorResponse = result.evaluatorResponse
		}
		if result.hadFindings {
			outcome.HadFindings = true
			if stalemate.Update(result.before, p.git.snapshot()) {
				return outcome, false, externalReviewEndedByStalemate, nil
			}
		}

		switch result.action {
		case externalReviewContinue:
			// fall through to the sleep before the next iteration below
		case externalReviewStop:
			return outcome, false, externalReviewEndedByDone, nil
		case externalReviewRetry:
			continue
		}

		if err := p.sleepBeforeNext(loopCtx, ctx); err != nil {
			if errors.Is(err, errExternalReviewBreak) {
				return outcome, true, "", nil
			}
			return outcome, false, "", err
		}
	}

	p.log.Print("max %s iterations reached, continuing to next phase...", label)
	return outcome, false, externalReviewEndedByMaxIterations, nil
}

type externalReviewIterationAction int

const (
	externalReviewContinue externalReviewIterationAction = iota
	externalReviewRetry
	externalReviewStop
)

type externalReviewIterationOpts struct {
	parent            context.Context
	tool              string
	label             string
	exec              Executor
	iteration         int
	firstCompleted    bool
	evaluatorResponse string
}

type externalReviewIterationResult struct {
	action            externalReviewIterationAction
	before            gitSnapshot
	reviewerOutput    string
	evaluatorResponse string
	firstCompleted    bool
	hadFindings       bool
}

func (p *ExternalReviewPhase) runIteration(ctx context.Context, opts externalReviewIterationOpts) (externalReviewIterationResult, error) {
	if err := p.checkLoopDone(ctx, opts.parent, opts.label); err != nil {
		return externalReviewIterationResult{}, err
	}

	if p.phaseHolder != nil {
		p.phaseHolder.Set(status.PhaseExternalReview)
	}
	p.log.PrintSection(status.NewExternalReviewIterationSection(opts.label, opts.iteration))

	reviewExecResult := p.runReviewTool(ctx, opts.tool, opts.exec, p.prompts.ExternalReviewPrompt(opts.tool, !opts.firstCompleted, opts.evaluatorResponse))
	reviewResult := reviewExecResult.Result
	if reviewResult.Error != nil {
		if err := p.handleExecutorError(ctx, opts.parent, opts.tool, reviewResult.Error); err != nil {
			return externalReviewIterationResult{}, err
		}
		// handleExecutorError always returns non-nil for a non-nil error, so this
		// fall-through is intentionally unreachable; kept defensive against future changes.
	}

	if reviewExecResult.TimedOut {
		p.log.Print("%s review session timed out, retrying on next iteration...", opts.label)
		return externalReviewIterationResult{action: externalReviewRetry, reviewerOutput: reviewResult.Output}, nil
	}

	// Empty output is still evaluated: the evaluator prompt explicitly treats it
	// as a clean result and owns the completion signal. Skipping evaluation here
	// would let a truncated reviewer response terminate the loop silently.
	if opts.tool == config.ExternalReviewToolCodex {
		p.showSummary(opts.label, reviewResult.Output)
	}

	before := p.snapshotBeforeEval()
	evalExecResult, err := p.runEvaluation(ctx, opts.parent, opts.tool, opts.label, reviewResult.Output)
	if err != nil {
		return externalReviewIterationResult{}, err
	}

	if evalExecResult.TimedOut {
		p.log.Print("%s eval session timed out, retrying %s iteration...", p.cfg.reviewExecutorName(), opts.label)
		return externalReviewIterationResult{
			action: externalReviewRetry, reviewerOutput: reviewResult.Output,
			evaluatorResponse: evalExecResult.Result.Output,
		}, nil
	}

	evalResult := evalExecResult.Result
	result := externalReviewIterationResult{
		before: before, reviewerOutput: reviewResult.Output,
		evaluatorResponse: evalResult.Output, firstCompleted: true,
	}
	if IsExternalReviewDone(evalResult.Signal) {
		p.log.Print("%s review complete - no more findings", opts.label)
		result.action = externalReviewStop
		return result, nil
	}

	result.hadFindings = true
	return result, nil
}

func (p *ExternalReviewPhase) reviewerKey(reviewer ExternalReviewer) string {
	return reviewer.Key()
}

var errExternalReviewBreak = errors.New("external review interrupted by manual break")

func (p *ExternalReviewPhase) checkLoopDone(loopCtx, parent context.Context, tool string) error {
	select {
	case <-loopCtx.Done():
		if p.breaks.isBreak(loopCtx, parent) {
			p.log.Print("manual break requested, external review terminated early")
			return errExternalReviewBreak
		}
		return fmt.Errorf("%s loop: %w", tool, parent.Err())
	default:
		return nil
	}
}

func (p *ExternalReviewPhase) handleExecutorError(loopCtx, parent context.Context, tool string, err error) error {
	if p.breaks.isBreak(loopCtx, parent) {
		p.log.Print("manual break requested, external review terminated early")
		return errExternalReviewBreak
	}
	if patternErr := p.policy.HandlePatternMatchError(err, tool); patternErr != nil {
		return fmt.Errorf("%s pattern handling: %w", tool, patternErr)
	}
	return fmt.Errorf("%s execution: %w", tool, err)
}

func (p *ExternalReviewPhase) snapshotBeforeEval() gitSnapshot {
	if p.cfg.ReviewPatience <= 0 {
		return gitSnapshot{}
	}
	return p.git.snapshot()
}

func (p *ExternalReviewPhase) runEvaluation(
	loopCtx, parent context.Context, reviewer, reviewerLabel, output string,
) (ExecutionResult, error) {
	evaluator := p.cfg.reviewExecutorName()
	if p.phaseHolder != nil {
		p.phaseHolder.Set(status.PhaseExternalEval)
	}
	p.log.PrintSection(status.NewExternalEvaluationSection(evaluator, reviewerLabel))
	result := p.policy.Run(loopCtx, p.review.Run, p.prompts.ExternalEvaluationPrompt(reviewer, output), evaluator)
	if p.phaseHolder != nil {
		p.phaseHolder.Set(status.PhaseExternalReview)
	}

	if result.Result.Error == nil {
		return result, nil
	}
	if err := p.handleExecutorError(loopCtx, parent, evaluator, result.Result.Error); err != nil {
		return ExecutionResult{}, err
	}
	return result, nil
}

func (p *ExternalReviewPhase) sleepBeforeNext(loopCtx, parent context.Context) error {
	if err := p.policy.Sleep(loopCtx, p.iterationDelay); err != nil {
		if p.breaks.isBreak(loopCtx, parent) {
			p.log.Print("manual break requested, external review terminated early")
			return errExternalReviewBreak
		}
		return fmt.Errorf("interrupted: %w", err)
	}
	return nil
}

func (p *ExternalReviewPhase) maxIterations() int {
	maxIterations := max(minExternalReviewIterations, p.cfg.MaxIterations/externalIterationDivisor)
	if p.cfg.MaxExternalIterations > 0 {
		maxIterations = p.cfg.MaxExternalIterations
	}
	return maxIterations
}

func (p *ExternalReviewPhase) runReviewTool(ctx context.Context, tool string, exec Executor, prompt string) ExecutionResult {
	return p.policy.Run(ctx, exec.Run, prompt, tool)
}
