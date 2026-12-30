package processor

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/ralphex/pkg/executor"
	"github.com/umputun/ralphex/pkg/limits"
	"github.com/umputun/ralphex/pkg/status"
)

func TestExecutionPolicy_RunReturnsPerCallTimeoutState(t *testing.T) {
	log := newMockLogger()
	appCfg := testAppConfig(t)
	appCfg.SessionTimeout = 20 * time.Millisecond
	appCfg.SessionTimeoutSet = true
	policy := newRetryPolicy(retryPolicyOpts{cfg: Config{AppConfig: appCfg}, log: log})

	blockingRun := func(ctx context.Context, _ string) executor.Result {
		<-ctx.Done()
		return executor.Result{Error: ctx.Err(), Signal: status.Completed}
	}
	result := policy.Run(t.Context(), blockingRun, "prompt", "claude")
	require.NoError(t, result.Result.Error)
	assert.Empty(t, result.Result.Signal)
	assert.True(t, result.TimedOut)

	successRun := func(_ context.Context, _ string) executor.Result {
		return executor.Result{Output: "ok", Signal: status.Completed}
	}
	result = policy.Run(t.Context(), successRun, "prompt", "claude")
	require.NoError(t, result.Result.Error)
	assert.Equal(t, "ok", result.Result.Output)
	assert.False(t, result.TimedOut)
}

type fakeLimitRecovery struct {
	snapshots int
	recovers  int
	result    limits.RecoveryResult
	err       error
}

func (f *fakeLimitRecovery) Snapshot(context.Context) limits.Snapshot {
	f.snapshots++
	return limits.Snapshot{Generation: 7, Account: 1, Total: 3}
}

func (f *fakeLimitRecovery) Recover(_ context.Context, _ limits.Snapshot, _ time.Duration) (limits.RecoveryResult, error) {
	f.recovers++
	return f.result, f.err
}

func TestExecutionPolicy_RunRecoversClaudeLimitWithAccountSwitch(t *testing.T) {
	recovery := &fakeLimitRecovery{result: limits.RecoveryResult{
		Recovered: true, Switched: true, From: 1, To: 2, RetryAfter: time.Millisecond,
	}}
	policy := newRetryPolicy(retryPolicyOpts{
		log: newMockLogger(), waitOnLimit: time.Hour, recovery: recovery,
	})
	calls := 0
	result := policy.Run(t.Context(), func(context.Context, string) executor.Result {
		calls++
		if calls == 1 {
			return executor.Result{Error: &executor.LimitPatternError{Pattern: "limit"}}
		}
		return executor.Result{Output: "ok"}
	}, "prompt", "claude")

	require.NoError(t, result.Result.Error)
	assert.Equal(t, 2, calls)
	assert.Equal(t, 2, recovery.snapshots, "each Claude attempt captures the shared generation")
	assert.Equal(t, 1, recovery.recovers)
}

func TestExecutionPolicy_RunDoesNotRecoverCodexLimit(t *testing.T) {
	recovery := &fakeLimitRecovery{result: limits.RecoveryResult{Recovered: true}}
	policy := newRetryPolicy(retryPolicyOpts{
		log: newMockLogger(), waitOnLimit: time.Millisecond, recovery: recovery,
	})
	calls := 0
	result := policy.Run(t.Context(), func(context.Context, string) executor.Result {
		calls++
		if calls == 1 {
			return executor.Result{Error: &executor.LimitPatternError{Pattern: "limit"}}
		}
		return executor.Result{Output: "ok"}
	}, "prompt", "codex")

	require.NoError(t, result.Result.Error)
	assert.Zero(t, recovery.snapshots)
	assert.Zero(t, recovery.recovers)
}

func TestExecutionPolicy_RunWaitZeroDisablesAccountRecovery(t *testing.T) {
	recovery := &fakeLimitRecovery{result: limits.RecoveryResult{Recovered: true}}
	policy := newRetryPolicy(retryPolicyOpts{log: newMockLogger(), recovery: recovery})
	result := policy.Run(t.Context(), func(context.Context, string) executor.Result {
		return executor.Result{Error: &executor.LimitPatternError{Pattern: "limit"}}
	}, "prompt", "claude")

	require.Error(t, result.Result.Error)
	assert.Equal(t, 1, recovery.snapshots)
	assert.Zero(t, recovery.recovers, "--wait 0 remains fail-fast")
}

func TestExecutionPolicy_RunRetriesLimitErrors(t *testing.T) {
	log := newMockLogger()
	holder := &status.PhaseHolder{}
	holder.Set(status.PhaseReview)
	var phases []status.Phase
	holder.OnChange(func(_, cur status.Phase) { phases = append(phases, cur) })
	policy := newRetryPolicy(retryPolicyOpts{
		log: log, waitOnLimit: time.Millisecond, phaseHolder: holder,
	})

	calls := 0
	run := func(_ context.Context, _ string) executor.Result {
		calls++
		if calls == 1 {
			return executor.Result{Error: &executor.LimitPatternError{Pattern: "limit", HelpCmd: "usage"}}
		}
		return executor.Result{Output: "done"}
	}

	result := policy.Run(t.Context(), run, "prompt", "claude")
	require.NoError(t, result.Result.Error)
	assert.Equal(t, "done", result.Result.Output)
	assert.Equal(t, 2, calls)

	var logged bool
	for _, call := range log.PrintCalls() {
		if strings.Contains(call.Format, "rate limit detected") {
			logged = true
		}
	}
	assert.True(t, logged)
	assert.Equal(t, []status.Phase{status.PhaseLimitWait, status.PhaseReview}, phases)
	assert.Equal(t, status.PhaseReview, holder.Get())
}

func TestExecutionPolicy_RunWithLimitRetryRetryOnLimitError(t *testing.T) {
	log := newMockLogger()
	policy := newRetryPolicy(retryPolicyOpts{log: log, waitOnLimit: 10 * time.Millisecond})

	callCount := 0
	run := func(_ context.Context, _ string) executor.Result {
		callCount++
		if callCount == 1 {
			return executor.Result{Error: &executor.LimitPatternError{Pattern: "You've hit your limit", HelpCmd: "claude /usage"}}
		}
		return executor.Result{Output: "success", Signal: status.Completed}
	}

	result := policy.Run(t.Context(), run, "test prompt", "claude")

	require.NoError(t, result.Result.Error)
	assert.Equal(t, "success", result.Result.Output)
	assert.Equal(t, 2, callCount)
	assertLogContains(t, log, "rate limit detected")
}

func TestExecutionPolicy_RunMapsRetryPatternToTimedOut(t *testing.T) {
	log := newMockLogger()
	policy := newRetryPolicy(retryPolicyOpts{log: log})

	result := policy.Run(t.Context(), func(_ context.Context, _ string) executor.Result {
		// stale signal must be cleared so downstream phases see a timeout, not completion
		return executor.Result{Signal: "COMPLETED", Error: &executor.RetryPatternError{Pattern: "FYA_TRANSIENT_TIMEOUT"}}
	}, "test prompt", "claude")

	require.NoError(t, result.Result.Error)
	assert.True(t, result.TimedOut)
	assert.Empty(t, result.Result.Signal, "signal must be cleared on retry-pattern mapping")
	assertLogContains(t, log, "transient %s error detected")
}

func TestExecutionPolicy_RunUsesTypedDiagnosticsNotNarration(t *testing.T) {
	const (
		limitPhrase = "You've hit your session limit"
		retryPhrase = "API Error: 529"
	)

	tests := []struct {
		name         string
		results      []executor.Result
		wantCalls    int
		wantTimedOut bool
		wantSignal   string
		wantOutput   string
		wantLog      string
		waitOnLimit  time.Duration
	}{
		{
			name: "trusted limit diagnostic waits and retries",
			results: []executor.Result{
				{
					DiagnosticText: limitPhrase,
					Error:          &executor.LimitPatternError{Pattern: limitPhrase, HelpCmd: "claude /usage"},
				},
				{Output: "completed after waiting", Signal: status.Completed},
			},
			wantCalls:   2,
			wantSignal:  status.Completed,
			wantOutput:  "completed after waiting",
			wantLog:     "rate limit detected",
			waitOnLimit: time.Millisecond,
		},
		{
			name: "quoted limit narration does not wait",
			results: []executor.Result{{
				Output: "documentation quotes " + limitPhrase,
				Signal: status.Completed,
			}},
			wantCalls:   1,
			wantSignal:  status.Completed,
			wantOutput:  "documentation quotes " + limitPhrase,
			waitOnLimit: time.Millisecond,
		},
		{
			name: "trusted retry diagnostic maps to one phase retry",
			results: []executor.Result{{
				DiagnosticText: retryPhrase,
				Signal:         status.Completed,
				Error:          &executor.RetryPatternError{Pattern: retryPhrase},
			}},
			wantCalls:    1,
			wantTimedOut: true,
			wantLog:      "transient %s error detected",
		},
		{
			name: "quoted retry narration does not request a phase retry",
			results: []executor.Result{{
				Output: "documentation quotes " + retryPhrase,
				Signal: status.Completed,
			}},
			wantCalls:  1,
			wantSignal: status.Completed,
			wantOutput: "documentation quotes " + retryPhrase,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := newMockLogger()
			policy := newRetryPolicy(retryPolicyOpts{log: log, waitOnLimit: tt.waitOnLimit})
			calls := 0
			run := func(_ context.Context, _ string) executor.Result {
				result := tt.results[calls]
				calls++
				return result
			}

			result := policy.Run(t.Context(), run, "test prompt", "claude")

			require.NoError(t, result.Result.Error)
			assert.Equal(t, tt.wantCalls, calls)
			assert.Equal(t, tt.wantTimedOut, result.TimedOut)
			assert.Equal(t, tt.wantSignal, result.Result.Signal)
			assert.Equal(t, tt.wantOutput, result.Result.Output)
			if tt.wantLog != "" {
				assertLogContains(t, log, tt.wantLog)
			} else {
				for _, call := range log.PrintCalls() {
					assert.NotContains(t, call.Format, "rate limit detected")
					assert.NotContains(t, call.Format, "transient %s error detected")
				}
			}
		})
	}
}

func TestExecutionPolicy_RunWithLimitRetryNoRetryWhenWaitZero(t *testing.T) {
	policy := newRetryPolicy(retryPolicyOpts{log: newMockLogger()})

	callCount := 0
	run := func(_ context.Context, _ string) executor.Result {
		callCount++
		return executor.Result{Error: &executor.LimitPatternError{Pattern: "You've hit your limit", HelpCmd: "claude /usage"}}
	}

	result := policy.Run(t.Context(), run, "test prompt", "claude")

	require.Error(t, result.Result.Error)
	var limitErr *executor.LimitPatternError
	require.ErrorAs(t, result.Result.Error, &limitErr)
	assert.Equal(t, "You've hit your limit", limitErr.Pattern)
	assert.Equal(t, 1, callCount)
}

func TestExecutionPolicy_RunWithLimitRetryContextCancelledDuringWait(t *testing.T) {
	holder := &status.PhaseHolder{}
	holder.Set(status.PhaseTask)
	policy := newRetryPolicy(retryPolicyOpts{
		log: newMockLogger(), waitOnLimit: 10 * time.Second, phaseHolder: holder,
	})
	ctx, cancel := context.WithCancel(t.Context())

	callCount := 0
	run := func(_ context.Context, _ string) executor.Result {
		callCount++
		cancel()
		return executor.Result{Error: &executor.LimitPatternError{Pattern: "limit hit", HelpCmd: "claude /usage"}}
	}

	result := policy.Run(ctx, run, "test prompt", "claude")

	require.Error(t, result.Result.Error)
	require.ErrorIs(t, result.Result.Error, context.Canceled)
	assert.Equal(t, 1, callCount)
	assert.Equal(t, status.PhaseTask, holder.Get(), "cancellation must restore the active phase")
}

func TestFormatLimitWait(t *testing.T) {
	tests := []struct {
		wait time.Duration
		want string
	}{
		{wait: 10 * time.Minute, want: "10m"},
		{wait: 2 * time.Hour, want: "2h"},
		{wait: 90 * time.Minute, want: "90m"},
		{wait: 90 * time.Second, want: "1m30s"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, formatLimitWait(tt.wait))
	}
}

func TestExecutionPolicy_RunWithLimitRetryPatternMatchErrorNotRetried(t *testing.T) {
	policy := newRetryPolicy(retryPolicyOpts{log: newMockLogger(), waitOnLimit: 10 * time.Millisecond})

	callCount := 0
	run := func(_ context.Context, _ string) executor.Result {
		callCount++
		return executor.Result{Error: &executor.PatternMatchError{Pattern: "API Error", HelpCmd: "claude /usage"}}
	}

	result := policy.Run(t.Context(), run, "test prompt", "claude")

	require.Error(t, result.Result.Error)
	var patternErr *executor.PatternMatchError
	require.ErrorAs(t, result.Result.Error, &patternErr)
	assert.Equal(t, "API Error", patternErr.Pattern)
	assert.Equal(t, 1, callCount)
}

func TestExecutionPolicy_RunWithLimitRetryMultipleRetries(t *testing.T) {
	policy := newRetryPolicy(retryPolicyOpts{log: newMockLogger(), waitOnLimit: time.Millisecond})

	callCount := 0
	run := func(_ context.Context, _ string) executor.Result {
		callCount++
		if callCount <= 3 {
			return executor.Result{Error: &executor.LimitPatternError{Pattern: "rate limit", HelpCmd: "claude /usage"}}
		}
		return executor.Result{Output: "finally done"}
	}

	result := policy.Run(t.Context(), run, "test prompt", "claude")

	require.NoError(t, result.Result.Error)
	assert.Equal(t, "finally done", result.Result.Output)
	assert.Equal(t, 4, callCount)
}

func TestExecutionPolicy_RunWithLimitRetryNoErrorPassesThrough(t *testing.T) {
	policy := newRetryPolicy(retryPolicyOpts{log: newMockLogger(), waitOnLimit: time.Hour})

	callCount := 0
	run := func(_ context.Context, _ string) executor.Result {
		callCount++
		return executor.Result{Output: "success", Signal: status.Completed}
	}

	result := policy.Run(t.Context(), run, "test prompt", "claude")

	require.NoError(t, result.Result.Error)
	assert.Equal(t, "success", result.Result.Output)
	assert.Equal(t, status.Completed, result.Result.Signal)
	assert.Equal(t, 1, callCount)
}

func TestExecutionPolicy_SessionTimeoutBlockingExecutor(t *testing.T) {
	log := newMockLogger()
	appCfg := testAppConfig(t)
	appCfg.SessionTimeout = 50 * time.Millisecond
	appCfg.SessionTimeoutSet = true
	policy := newRetryPolicy(retryPolicyOpts{cfg: Config{AppConfig: appCfg}, log: log})

	run := func(ctx context.Context, _ string) executor.Result {
		<-ctx.Done()
		return executor.Result{Error: ctx.Err()}
	}

	start := time.Now()
	result := policy.runWithSessionTimeout(t.Context(), run, "test prompt", "claude")
	elapsed := time.Since(start)

	assert.Less(t, elapsed, 500*time.Millisecond)
	require.NoError(t, result.Result.Error)
	assert.True(t, result.TimedOut)
	assertLogContains(t, log, "session timed out")
}

func TestExecutionPolicy_SessionTimeoutZeroDoesNotAddDeadline(t *testing.T) {
	log := newMockLogger()
	appCfg := testAppConfig(t)
	policy := newRetryPolicy(retryPolicyOpts{cfg: Config{AppConfig: appCfg}, log: log})

	var hasDeadline bool
	run := func(ctx context.Context, _ string) executor.Result {
		_, hasDeadline = ctx.Deadline()
		return executor.Result{Output: "success", Signal: status.Completed}
	}

	result := policy.runWithSessionTimeout(t.Context(), run, "test prompt", "claude")

	require.NoError(t, result.Result.Error)
	assert.Equal(t, "success", result.Result.Output)
	assert.False(t, hasDeadline)
	for _, call := range log.PrintCalls() {
		assert.NotContains(t, call.Format, "session timed out")
	}
}

func TestExecutionPolicy_SessionTimeoutParentCancelNotMisidentified(t *testing.T) {
	log := newMockLogger()
	appCfg := testAppConfig(t)
	appCfg.SessionTimeout = 10 * time.Second
	appCfg.SessionTimeoutSet = true
	policy := newRetryPolicy(retryPolicyOpts{cfg: Config{AppConfig: appCfg}, log: log})
	ctx, cancel := context.WithCancel(t.Context())

	run := func(runCtx context.Context, _ string) executor.Result {
		cancel()
		<-runCtx.Done()
		return executor.Result{Error: runCtx.Err()}
	}

	result := policy.runWithSessionTimeout(ctx, run, "test prompt", "claude")

	require.Error(t, result.Result.Error)
	assert.False(t, result.TimedOut)
	for _, call := range log.PrintCalls() {
		assert.NotContains(t, call.Format, "session timed out")
	}
}

func TestExecutionPolicy_SessionTimeoutIntegrationWithLimitRetry(t *testing.T) {
	appCfg := testAppConfig(t)
	appCfg.SessionTimeout = 50 * time.Millisecond
	appCfg.SessionTimeoutSet = true
	policy := newRetryPolicy(retryPolicyOpts{cfg: Config{AppConfig: appCfg}, log: newMockLogger()})

	run := func(ctx context.Context, _ string) executor.Result {
		<-ctx.Done()
		return executor.Result{Error: ctx.Err()}
	}

	result := policy.Run(t.Context(), run, "test prompt", "claude")

	require.NoError(t, result.Result.Error)
	assert.True(t, result.TimedOut)
}

func TestExecutionPolicy_SessionTimeoutGatedByPhaseProvidersAndToolName(t *testing.T) {
	tests := []struct {
		name        string
		taskModel   string
		reviewModel string
		toolName    string
		wantApplied bool
	}{
		{name: "claude phases, claude tool", toolName: "claude", wantApplied: true},
		{name: "claude phases, codex external review", toolName: "codex", wantApplied: false},
		{name: "claude phases, custom external review", toolName: "custom", wantApplied: false},
		{name: "codex phases, claude tool", taskModel: "codex:gpt-6.3-astra", toolName: "claude", wantApplied: true},
		{name: "codex phases, codex tool", taskModel: "codex:gpt-6.3-astra", toolName: "codex", wantApplied: true},
		{name: "codex phases, custom external review", taskModel: "codex:gpt-6.3-astra", toolName: "custom", wantApplied: true},
		{name: "codex task with claude review, codex tool", taskModel: "codex:gpt-6.3-astra", reviewModel: "claude:opus",
			toolName: "codex", wantApplied: true},
		{name: "claude task with codex review, codex tool", taskModel: "claude:opus", reviewModel: "codex:gpt-6.3-astra",
			toolName: "codex", wantApplied: true},
		{name: "claude task with codex review, custom external review", taskModel: "claude:opus", reviewModel: "codex:gpt-6.3-astra",
			toolName: "custom", wantApplied: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			appCfg := testAppConfig(t)
			appCfg.SessionTimeout = 50 * time.Millisecond
			appCfg.SessionTimeoutSet = true
			cfg := Config{TaskModel: tt.taskModel, ReviewModel: tt.reviewModel, AppConfig: appCfg}
			policy := newRetryPolicy(retryPolicyOpts{cfg: cfg, log: newMockLogger()})

			var hasDeadline bool
			run := func(ctx context.Context, _ string) executor.Result {
				_, hasDeadline = ctx.Deadline()
				return executor.Result{Output: "done", Signal: status.ReviewDone}
			}

			result := policy.runWithSessionTimeout(t.Context(), run, "test prompt", tt.toolName)

			require.NoError(t, result.Result.Error)
			assert.Equal(t, "done", result.Result.Output)
			assert.Equal(t, tt.wantApplied, hasDeadline)
		})
	}
}

func TestExecutionPolicy_ExternalReviewBypassPreservesIdleTimeoutDiagnostic(t *testing.T) {
	tests := []struct {
		name     string
		toolName string
	}{
		{name: "codex external review", toolName: "codex"},
		{name: "custom external review", toolName: "custom"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := newMockLogger()
			appCfg := testAppConfig(t)
			appCfg.SessionTimeout = 50 * time.Millisecond
			appCfg.SessionTimeoutSet = true
			policy := newRetryPolicy(retryPolicyOpts{cfg: Config{TaskModel: "claude:opus", AppConfig: appCfg}, log: log})

			var hadDeadline bool
			run := func(ctx context.Context, _ string) executor.Result {
				_, hadDeadline = ctx.Deadline()
				return executor.Result{Output: "partial output", IdleTimedOut: true}
			}

			result := policy.runWithSessionTimeout(t.Context(), run, "test prompt", tt.toolName)

			assert.False(t, hadDeadline)
			assert.True(t, result.Result.IdleTimedOut)
			assertLogContains(t, log, "idle timed out")
		})
	}
}

func TestExecutionPolicy_SessionTimeoutClearsSignalOnTimeout(t *testing.T) {
	appCfg := testAppConfig(t)
	appCfg.SessionTimeout = 50 * time.Millisecond
	appCfg.SessionTimeoutSet = true
	policy := newRetryPolicy(retryPolicyOpts{cfg: Config{AppConfig: appCfg}, log: newMockLogger()})

	run := func(ctx context.Context, _ string) executor.Result {
		<-ctx.Done()
		return executor.Result{Output: "partial output", Signal: status.Completed, Error: ctx.Err()}
	}

	result := policy.runWithSessionTimeout(t.Context(), run, "test prompt", "claude")

	require.NoError(t, result.Result.Error)
	assert.Empty(t, result.Result.Signal)
	assert.True(t, result.TimedOut)
}

func TestExecutionPolicy_RunReportsUsageOfEverySession(t *testing.T) {
	holder := &status.PhaseHolder{}
	holder.Set(status.PhaseTask)
	var got []SessionUsage
	policy := newRetryPolicy(retryPolicyOpts{
		cfg: Config{UsageHandler: func(u SessionUsage) { got = append(got, u) }},
		log: newMockLogger(), waitOnLimit: time.Millisecond, phaseHolder: holder,
	})

	calls := 0
	run := func(_ context.Context, _ string) executor.Result {
		calls++
		if calls == 1 {
			return executor.Result{Error: &executor.LimitPatternError{Pattern: "limit", HelpCmd: "usage"},
				Usage: &executor.Usage{Model: "opus", InputTokens: 10, OutputTokens: 1}}
		}
		return executor.Result{Output: "ok", Signal: status.Completed,
			Usage: &executor.Usage{Model: "opus", InputTokens: 20, OutputTokens: 2}}
	}

	result := policy.Run(t.Context(), run, "prompt", "claude")
	require.NoError(t, result.Result.Error)
	assert.Equal(t, 2, calls)
	assert.Equal(t, []SessionUsage{
		{Provider: "claude", Phase: status.PhaseTask, Usage: executor.Usage{Model: "opus", InputTokens: 10, OutputTokens: 1}},
		{Provider: "claude", Phase: status.PhaseTask, Usage: executor.Usage{Model: "opus", InputTokens: 20, OutputTokens: 2}},
	}, got)
	assert.Equal(t, status.PhaseTask, holder.Get(), "limit wait restores the phase")
}

func TestExecutionPolicy_RunWithSessionTimeoutReportsUsage(t *testing.T) {
	cost := 0.42
	usage := &executor.Usage{Model: "gpt-6.3-astra", InputTokens: 100, CachedInputTokens: 40,
		CacheWriteInputTokens: 5, OutputTokens: 7, CostUSD: &cost}

	tests := []struct {
		name     string
		timeout  time.Duration
		holder   bool
		run      func(ctx context.Context, _ string) executor.Result
		want     []SessionUsage
		timedOut bool
	}{
		{
			name: "session with usage", holder: true,
			run: func(context.Context, string) executor.Result {
				return executor.Result{Output: "ok", Signal: status.Completed, Usage: usage}
			},
			want: []SessionUsage{{Provider: "codex", Phase: status.PhaseReview, Usage: *usage}},
		},
		{
			name: "session without usage", holder: true,
			run: func(context.Context, string) executor.Result {
				return executor.Result{Output: "ok", Signal: status.Completed}
			},
		},
		{
			name: "session error still reports usage", holder: true,
			run: func(context.Context, string) executor.Result {
				return executor.Result{Error: &executor.PatternMatchError{Pattern: "boom"}, Usage: usage}
			},
			want: []SessionUsage{{Provider: "codex", Phase: status.PhaseReview, Usage: *usage}},
		},
		{
			name: "usage after the session timeout fired", timeout: 20 * time.Millisecond, holder: true,
			run: func(ctx context.Context, _ string) executor.Result {
				<-ctx.Done()
				return executor.Result{Error: ctx.Err(), Usage: usage}
			},
			want:     []SessionUsage{{Provider: "codex", Phase: status.PhaseReview, Usage: *usage}},
			timedOut: true,
		},
		{
			name: "no phase holder leaves the phase empty",
			run: func(context.Context, string) executor.Result {
				return executor.Result{Output: "ok", Usage: usage}
			},
			want: []SessionUsage{{Provider: "codex", Usage: *usage}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			appCfg := testAppConfig(t)
			if tt.timeout > 0 {
				appCfg.SessionTimeout = tt.timeout
				appCfg.SessionTimeoutSet = true
			}
			var holder *status.PhaseHolder
			if tt.holder {
				holder = &status.PhaseHolder{}
				holder.Set(status.PhaseReview)
			}
			var got []SessionUsage
			// codex runs the task phase, so a codex session gets the session timeout too
			policy := newRetryPolicy(retryPolicyOpts{
				cfg: Config{AppConfig: appCfg, TaskModel: "codex", UsageHandler: func(u SessionUsage) {
					got = append(got, u)
				}},
				log: newMockLogger(), phaseHolder: holder,
			})

			result := policy.runWithSessionTimeout(t.Context(), tt.run, "prompt", "codex")
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.timedOut, result.TimedOut)
		})
	}
}

func TestExecutionPolicy_NilUsageHandlerIgnoresUsage(t *testing.T) {
	policy := newRetryPolicy(retryPolicyOpts{log: newMockLogger()})
	run := func(context.Context, string) executor.Result {
		return executor.Result{Output: "ok", Usage: &executor.Usage{InputTokens: 1}}
	}
	result := policy.runWithSessionTimeout(t.Context(), run, "prompt", "claude")
	require.NoError(t, result.Result.Error)
	assert.Equal(t, int64(1), result.Result.Usage.InputTokens)
}

func TestExecutionPolicy_StalledSessionIsTimedOutWithItsReason(t *testing.T) {
	log := newMockLogger()
	policy := newRetryPolicy(retryPolicyOpts{cfg: Config{TaskModel: "claude:opus", AppConfig: testAppConfig(t)}, log: log})
	calls := 0
	run := func(context.Context, string) executor.Result {
		calls++
		return executor.Result{StallReason: "reasoning is looping"}
	}

	result := policy.Run(t.Context(), run, "test prompt", "codex")

	require.NoError(t, result.Result.Error)
	assert.True(t, result.TimedOut, "the phase starts a fresh session after a timeout")
	assert.Equal(t, 1, calls)
	lines := make([]string, 0, len(log.PrintCalls()))
	for _, call := range log.PrintCalls() {
		lines = append(lines, fmt.Sprintf(call.Format, call.Args...))
	}
	assert.Contains(t, lines, "warning: codex session stopped: reasoning is looping")
}
