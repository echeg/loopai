package processor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/ralphex/pkg/config"
	"github.com/umputun/ralphex/pkg/executor"
	"github.com/umputun/ralphex/pkg/processor/mocks"
	"github.com/umputun/ralphex/pkg/status"
)

func TestRunner_TaskRetryCountUsesConfig(t *testing.T) {
	tests := []struct {
		name          string
		retryCount    int
		expectedCalls int
	}{
		{name: "default retry count", retryCount: 0, expectedCalls: 2},
		{name: "custom retry count", retryCount: 3, expectedCalls: 4},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			planFile := filepath.Join(t.TempDir(), "plan.md")
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [ ] todo"), 0o600))

			results := make([]executor.Result, tc.expectedCalls)
			for i := range results {
				results[i] = executor.Result{Output: "failed", Signal: status.Failed}
			}
			task := newMockExecutor(results)
			appCfg := testAppConfig(t)
			appCfg.TaskRetryCountSet = false
			cfg := Config{
				Mode: ModeTasksOnly, PlanFile: planFile, MaxIterations: 10, IterationDelayMs: 1,
				TaskRetryCount: tc.retryCount, AppConfig: appCfg,
			}
			r := NewWithExecutors(cfg, newRunnerMockLogger(""), Executors{Task: task}, &status.PhaseHolder{})

			err := r.Run(t.Context())

			require.Error(t, err)
			assert.Contains(t, err.Error(), "FAILED signal")
			assert.Len(t, task.RunCalls(), tc.expectedCalls)
		})
	}
}

func TestRunner_New_CodexNotInstalled_AutoDisables(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")

	appCfg := testAppConfig(t)
	appCfg.CodexCommand = "/nonexistent/path/to/codex" // command that doesn't exist

	cfg := Config{
		Mode:          ModeCodexOnly,
		MaxIterations: 50,
		CodexEnabled:  true,
		AppConfig:     appCfg,
	}

	// use New (not NewWithExecutors) to trigger LookPath check
	r := New(cfg, log, &status.PhaseHolder{})

	// verify warning was logged with error details
	var foundWarning bool
	for _, call := range log.PrintCalls() {
		// format includes %v for error, so check format string
		if strings.Contains(call.Format, "codex not found") && strings.Contains(call.Format, "%v") {
			foundWarning = true
			break
		}
	}
	assert.True(t, foundWarning, "should log warning about codex not found with error details")

	// verify runner was created (auto-disable happens at construction time)
	assert.NotNil(t, r, "runner should be created even when codex not found")
}

func TestRunner_New_CodexNotInstalled_CustomReviewStillWorks(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")

	appCfg := testAppConfig(t)
	appCfg.CodexCommand = "/nonexistent/path/to/codex" // command that doesn't exist
	appCfg.CustomReviewScript = "/path/to/script.sh"

	cfg := Config{
		Mode:               ModeCodexOnly,
		ExternalReviewTool: "custom",
		MaxIterations:      50,
		CodexEnabled:       true,
		AppConfig:          appCfg,
	}

	// use New (not NewWithExecutors) to trigger LookPath check
	r := New(cfg, log, &status.PhaseHolder{})

	// verify NO warning was logged (custom reviews don't need codex binary)
	var foundWarning bool
	for _, call := range log.PrintCalls() {
		if strings.Contains(call.Format, "codex not found") {
			foundWarning = true
			break
		}
	}
	assert.False(t, foundWarning, "should NOT log warning about codex when using custom external review")

	// verify runner was created
	assert.NotNil(t, r, "runner should be created")
}

func TestRunner_New_CodexNotInstalled_NoneReviewStillWorks(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")

	appCfg := testAppConfig(t)
	appCfg.CodexCommand = "/nonexistent/path/to/codex" // command that doesn't exist

	cfg := Config{
		Mode:               ModeCodexOnly,
		ExternalReviewTool: "none",
		MaxIterations:      50,
		CodexEnabled:       true,
		AppConfig:          appCfg,
	}

	// use New (not NewWithExecutors) to trigger LookPath check
	r := New(cfg, log, &status.PhaseHolder{})

	// verify NO warning was logged (no external review means no codex needed)
	var foundWarning bool
	for _, call := range log.PrintCalls() {
		if strings.Contains(call.Format, "codex not found") {
			foundWarning = true
			break
		}
	}
	assert.False(t, foundWarning, "should NOT log warning about codex when external review is disabled")

	// verify runner was created
	assert.NotNil(t, r, "runner should be created")
}

func TestConfig_PhaseSpecs(t *testing.T) {
	claude := config.ProviderSpec{Provider: config.ExternalReviewToolClaude}
	tests := []struct {
		name                   string
		taskModel, reviewModel string
		wantTask, wantReview   config.ProviderSpec
	}{
		{name: "unset task means claude defaults", wantTask: claude, wantReview: claude},
		{name: "review inherits task whole", taskModel: "codex:gpt-6.3-astra:medium",
			wantTask:   config.ProviderSpec{Provider: "codex", Model: "gpt-6.3-astra", Effort: "medium"},
			wantReview: config.ProviderSpec{Provider: "codex", Model: "gpt-6.3-astra", Effort: "medium"}},
		{name: "review keeps its own provider", taskModel: "codex:gpt-6.3-astra:medium", reviewModel: "claude:opus:high",
			wantTask:   config.ProviderSpec{Provider: "codex", Model: "gpt-6.3-astra", Effort: "medium"},
			wantReview: config.ProviderSpec{Provider: "claude", Model: "opus", Effort: "high"}},
		{name: "review provider over unset task", reviewModel: "codex::low",
			wantTask: claude, wantReview: config.ProviderSpec{Provider: "codex", Effort: "low"}},
		{name: "invalid specs fall back", taskModel: "opus:high", reviewModel: "custom",
			wantTask: claude, wantReview: claude},
		{name: "invalid review spec falls back to the task spec, not to claude", taskModel: "codex:x", reviewModel: "custom",
			wantTask:   config.ProviderSpec{Provider: "codex", Model: "x"},
			wantReview: config.ProviderSpec{Provider: "codex", Model: "x"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{TaskModel: tc.taskModel, ReviewModel: tc.reviewModel}
			assert.Equal(t, tc.wantTask, cfg.taskSpec())
			assert.Equal(t, tc.wantReview, cfg.reviewSpec())
		})
	}
}

func TestResolveModelEffort(t *testing.T) {
	tests := []struct {
		name       string
		spec       config.ProviderSpec
		wantModel  string
		wantEffort string
		wantMax    bool
	}{
		{name: "empty codex spec leaves codex defaults", spec: config.ProviderSpec{Provider: "codex"}},
		{name: "codex model and effort", spec: config.ProviderSpec{Provider: "codex", Model: "gpt-5.6", Effort: "high"},
			wantModel: "gpt-5.6", wantEffort: "high"},
		{name: "codex effort only", spec: config.ProviderSpec{Provider: "codex", Effort: "low"}, wantEffort: "low"},
		{name: "codex max dropped", spec: config.ProviderSpec{Provider: "codex", Model: "gpt-5.6", Effort: "max"},
			wantModel: "gpt-5.6", wantMax: true},
		{name: "codex max case-insensitive", spec: config.ProviderSpec{Provider: "codex", Effort: "MAX"}, wantMax: true},
		{name: "claude keeps max", spec: config.ProviderSpec{Provider: "claude", Model: "opus", Effort: "max"},
			wantModel: "opus", wantEffort: "max"},
		{name: "claude has no loopai-side default", spec: config.ProviderSpec{Provider: "claude"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model, effort, maxDropped := ResolveModelEffort(tc.spec)
			assert.Equal(t, tc.wantModel, model)
			assert.Equal(t, tc.wantEffort, effort)
			assert.Equal(t, tc.wantMax, maxDropped)
		})
	}
}

func TestResolveExternalReviewerModelEffort(t *testing.T) {
	tests := []struct {
		name, provider, spec  string
		wantModel, wantEffort string
		wantMax               bool
	}{
		{name: "claude defaults", provider: config.ExternalReviewToolClaude, wantModel: "opus", wantEffort: "xhigh"},
		{name: "claude overrides", provider: config.ExternalReviewToolClaude, spec: "fable:max", wantModel: "fable", wantEffort: "max"},
		{name: "claude effort only keeps default model", provider: config.ExternalReviewToolClaude, spec: ":high", wantModel: "opus", wantEffort: "high"},
		{name: "codex defaults", provider: config.ExternalReviewToolCodex, wantModel: "gpt-6.3-astra", wantEffort: "high"},
		{name: "codex explicit", provider: config.ExternalReviewToolCodex, spec: "gpt-5.6:xhigh", wantModel: "gpt-5.6", wantEffort: "xhigh"},
		{name: "codex effort only keeps default model", provider: config.ExternalReviewToolCodex, spec: ":medium", wantModel: "gpt-6.3-astra", wantEffort: "medium"},
		{name: "codex model only keeps default effort", provider: config.ExternalReviewToolCodex, spec: "gpt-5.6", wantModel: "gpt-5.6", wantEffort: "high"},
		{name: "codex max dropped to default effort", provider: config.ExternalReviewToolCodex, spec: "gpt-5.6:max", wantModel: "gpt-5.6", wantEffort: "high", wantMax: true},
		{name: "custom has no model", provider: config.ExternalReviewToolCustom},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model, effort, maxDropped := ResolveExternalReviewerModelEffort(tc.provider, tc.spec)
			assert.Equal(t, tc.wantModel, model)
			assert.Equal(t, tc.wantEffort, effort)
			assert.Equal(t, tc.wantMax, maxDropped)
		})
	}
}

// phaseSpecFor returns the bare provider spec that selects executor as the task provider.
func phaseSpecFor(executorName string) string {
	if executorName == config.ExecutorCodex {
		return config.ExternalReviewToolCodex
	}
	return config.ExternalReviewToolClaude
}

func TestExecutorFactory_PerPhaseProviders(t *testing.T) {
	newAppCfg := func(t *testing.T) *config.Config {
		appCfg := testAppConfig(t)
		appCfg.IdleTimeout = 3 * time.Minute
		appCfg.PassClaudeMd = true
		appCfg.ClaudeCommand = "claude-wrapper"
		return appCfg
	}

	t.Run("codex task with claude review", func(t *testing.T) {
		setIsolatedHome(t)
		cfg := Config{Mode: ModeFull, TaskModel: "codex:gpt-6.3-astra:medium", ReviewModel: "claude:opus:high", AppConfig: newAppCfg(t)}
		_, execs := (&executorFactory{}).Build(cfg, newRunnerMockLogger(""))

		taskExec, ok := execs.Task.(*executor.CodexExecutor)
		require.True(t, ok, "task slot must hold a codex executor")
		assert.Equal(t, [2]string{"gpt-6.3-astra", "medium"}, [2]string{taskExec.Model, taskExec.ReasoningEffort})
		assert.Equal(t, "danger-full-access", taskExec.Sandbox)
		assert.True(t, taskExec.MultiAgent)

		reviewExec, ok := execs.Review.(*executor.ClaudeExecutor)
		require.True(t, ok, "review slot must hold a claude executor")
		assert.Equal(t, [2]string{"opus", "high"}, [2]string{reviewExec.Model, reviewExec.Effort})
		assert.False(t, reviewExec.ExternalReview, "the review executor writes fixes and must not run under the external-review policy")
		assert.Equal(t, "claude-wrapper", reviewExec.Command)
		assert.Equal(t, 3*time.Minute, reviewExec.IdleTimeout)
	})

	t.Run("claude task with codex review is write-capable", func(t *testing.T) {
		setIsolatedHome(t)
		cfg := Config{Mode: ModeFull, TaskModel: "claude:opus:high", ReviewModel: "codex:gpt-6.3-astra:high", AppConfig: newAppCfg(t)}
		_, execs := (&executorFactory{}).Build(cfg, newRunnerMockLogger(""))

		taskExec, ok := execs.Task.(*executor.ClaudeExecutor)
		require.True(t, ok, "task slot must hold a claude executor")
		assert.Equal(t, [2]string{"opus", "high"}, [2]string{taskExec.Model, taskExec.Effort})

		reviewExec, ok := execs.Review.(*executor.CodexExecutor)
		require.True(t, ok, "review slot must hold a codex executor")
		assert.Equal(t, [2]string{"gpt-6.3-astra", "high"}, [2]string{reviewExec.Model, reviewExec.ReasoningEffort})
		assert.False(t, reviewExec.ForceReadOnly, "the review executor must not be the read-only external reviewer")
		assert.NotEqual(t, "read-only", reviewExec.Sandbox)
		assert.Equal(t, "danger-full-access", reviewExec.Sandbox)
		assert.True(t, reviewExec.MultiAgent, "codex review must be able to spawn the review agents")
		assert.True(t, reviewExec.PassClaudeMd)
		assert.Equal(t, 3*time.Minute, reviewExec.IdleTimeout)
	})

	t.Run("codex review honors an explicit sandbox", func(t *testing.T) {
		appCfg := newAppCfg(t)
		appCfg.CodexSandbox = "workspace-write"
		appCfg.CodexSandboxSet = true
		cfg := Config{Mode: ModeFull, TaskModel: "claude", ReviewModel: "codex", AppConfig: appCfg}
		_, execs := (&executorFactory{}).Build(cfg, newRunnerMockLogger(""))

		reviewExec, ok := execs.Review.(*executor.CodexExecutor)
		require.True(t, ok)
		assert.Equal(t, "workspace-write", reviewExec.Sandbox)
		assert.False(t, reviewExec.ForceReadOnly)
	})

	// describe reports an executor's provider, model, and effort, so a review slot built from the
	// task spec by mistake fails even when both slots hold separate objects
	describe := func(e Executor) [3]string {
		switch exec := e.(type) {
		case *executor.CodexExecutor:
			return [3]string{"codex", exec.Model, exec.ReasoningEffort}
		case *executor.ClaudeExecutor:
			return [3]string{"claude", exec.Model, exec.Effort}
		default:
			return [3]string{}
		}
	}
	tests := []struct {
		name, taskModel, reviewModel string
		wantReview                   [3]string // zero when the review slot is shared
	}{
		{name: "same codex spec shares the task executor", taskModel: "codex:gpt-6.3-astra:high", reviewModel: "codex:gpt-6.3-astra:high"},
		{name: "same claude spec shares the task executor", taskModel: "claude:opus:high", reviewModel: "claude:opus:high"},
		{name: "provider defaults on both sides still differ by provider", taskModel: "claude", reviewModel: "codex",
			wantReview: [3]string{"codex", "", ""}},
		{name: "same model name under another provider is a separate executor", taskModel: "claude:shared:high",
			reviewModel: "codex:shared:high", wantReview: [3]string{"codex", "shared", "high"}},
		{name: "same provider, different effort", taskModel: "codex:gpt-6.3-astra:medium", reviewModel: "codex:gpt-6.3-astra:high",
			wantReview: [3]string{"codex", "gpt-6.3-astra", "high"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Mode: ModeFull, TaskModel: tc.taskModel, ReviewModel: tc.reviewModel, AppConfig: testAppConfig(t)}
			_, execs := (&executorFactory{}).Build(cfg, newRunnerMockLogger(""))
			if tc.wantReview == [3]string{} {
				assert.Nil(t, execs.Review, "review slot stays nil so the task executor handles review")
				return
			}
			require.NotNil(t, execs.Review)
			assert.Equal(t, tc.wantReview, describe(execs.Review))
		})
	}
}

func TestExecutorFactory_CodexReviewPhaseGivesExternalCodexIdleTimeout(t *testing.T) {
	appCfg := testAppConfig(t)
	appCfg.IdleTimeout = 3 * time.Minute
	cfg := Config{
		Mode: ModeReview, TaskModel: "claude", ReviewModel: "codex", AppConfig: appCfg,
		ExternalReviewers: []config.ReviewerSpec{{Provider: config.ExternalReviewToolCodex}},
	}

	_, execs := (&executorFactory{}).Build(cfg, newRunnerMockLogger(""))

	externalExec, ok := externalExecutor(t, execs).(*executor.CodexExecutor)
	require.True(t, ok)
	assert.Equal(t, 3*time.Minute, externalExec.IdleTimeout, "codex runs a first-class phase, so its idle guarantee covers the reviewer")
	assert.True(t, externalExec.ForceReadOnly)
}

func effectiveReviewExecutor(execs Executors) Executor {
	if execs.Review != nil {
		return execs.Review
	}
	return execs.Task
}

func externalExecutor(t *testing.T, execs Executors) Executor {
	t.Helper()
	require.NotEmpty(t, execs.Externals)
	return execs.Externals[0].Exec
}

func TestRunner_New_ModelEffortWiring(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")

	tests := []struct {
		name         string
		taskModel    string
		reviewModel  string
		wantTask     [2]string // {model, effort}
		wantReview   [2]string
		sameExecutor bool // true when review falls back to task executor
	}{
		{name: "empty specs", taskModel: "", reviewModel: "", wantTask: [2]string{"", ""}, wantReview: [2]string{"", ""}, sameExecutor: true},
		{name: "task model only, review empty", taskModel: "claude:opus", reviewModel: "", wantTask: [2]string{"opus", ""}, wantReview: [2]string{"opus", ""}, sameExecutor: true},
		{name: "task model with effort, review empty", taskModel: "claude:opus:high", reviewModel: "", wantTask: [2]string{"opus", "high"}, wantReview: [2]string{"opus", "high"}, sameExecutor: true},
		{name: "effort only, review empty", taskModel: "claude::medium", reviewModel: "", wantTask: [2]string{"", "medium"}, wantReview: [2]string{"", "medium"}, sameExecutor: true},
		{name: "trailing colon equivalent to plain model", taskModel: "claude:opus", reviewModel: "claude:opus:", wantTask: [2]string{"opus", ""}, wantReview: [2]string{"opus", ""}, sameExecutor: true},
		{name: "same model different effort — separate executor", taskModel: "claude:opus", reviewModel: "claude:opus:high", wantTask: [2]string{"opus", ""}, wantReview: [2]string{"opus", "high"}, sameExecutor: false},
		{name: "different model and effort — separate executor", taskModel: "claude:opus:high", reviewModel: "claude:sonnet:medium", wantTask: [2]string{"opus", "high"}, wantReview: [2]string{"sonnet", "medium"}, sameExecutor: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{
				Mode:          ModeReview,
				MaxIterations: 50,
				CodexEnabled:  false,
				TaskModel:     tc.taskModel,
				ReviewModel:   tc.reviewModel,
				AppConfig:     testAppConfig(t),
			}
			_, execs := (&executorFactory{}).Build(cfg, log)

			taskExec, ok := execs.Task.(*executor.ClaudeExecutor)
			require.True(t, ok, "task executor should be *executor.ClaudeExecutor")
			assert.Equal(t, tc.wantTask[0], taskExec.Model, "task model")
			assert.Equal(t, tc.wantTask[1], taskExec.Effort, "task effort")

			reviewExec, ok := effectiveReviewExecutor(execs).(*executor.ClaudeExecutor)
			require.True(t, ok, "review executor should be *executor.ClaudeExecutor")
			assert.Equal(t, tc.wantReview[0], reviewExec.Model, "review model")
			assert.Equal(t, tc.wantReview[1], reviewExec.Effort, "review effort")

			if tc.sameExecutor {
				assert.Same(t, taskExec, reviewExec, "review executor should be the same instance as task executor when specs equivalent")
			} else {
				assert.NotSame(t, taskExec, reviewExec, "review executor should be a distinct instance when specs differ")
			}
		})
	}
}

func TestRunner_New_CodexModelEffortWiring(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")

	tests := []struct {
		name         string
		taskModel    string
		reviewModel  string
		wantTask     [2]string // {model, effort}
		wantReview   [2]string
		sameExecutor bool
	}{
		{name: "empty specs leave codex defaults", taskModel: "codex", reviewModel: "", wantTask: [2]string{"", ""}, wantReview: [2]string{"", ""}, sameExecutor: true},
		{name: "task model only", taskModel: "codex:gpt-5.6", reviewModel: "", wantTask: [2]string{"gpt-5.6", ""}, wantReview: [2]string{"gpt-5.6", ""}, sameExecutor: true},
		{name: "task model with effort", taskModel: "codex:gpt-5.6:high", reviewModel: "", wantTask: [2]string{"gpt-5.6", "high"}, wantReview: [2]string{"gpt-5.6", "high"}, sameExecutor: true},
		{name: "effort only leaves model to codex", taskModel: "codex::low", reviewModel: "", wantTask: [2]string{"", "low"}, wantReview: [2]string{"", "low"}, sameExecutor: true},
		{name: "review model differs in effort — separate executor", taskModel: "codex:gpt-5.6", reviewModel: "codex:gpt-5.6:low", wantTask: [2]string{"gpt-5.6", ""}, wantReview: [2]string{"gpt-5.6", "low"}, sameExecutor: false},
		{name: "review model differs in model — separate executor", taskModel: "codex:gpt-5.6:high", reviewModel: "codex:gpt-5.5:low", wantTask: [2]string{"gpt-5.6", "high"}, wantReview: [2]string{"gpt-5.5", "low"}, sameExecutor: false},
		{name: "review model only leaves task to codex", taskModel: "codex", reviewModel: "codex:gpt-5.6:low", wantTask: [2]string{"", ""}, wantReview: [2]string{"gpt-5.6", "low"}, sameExecutor: false},
		{name: "dropped max resolves equal — shared executor", taskModel: "codex:gpt-5.6", reviewModel: "codex:gpt-5.6:max", wantTask: [2]string{"gpt-5.6", ""}, wantReview: [2]string{"gpt-5.6", ""}, sameExecutor: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{
				Mode:          ModeReview,
				MaxIterations: 50,
				TaskModel:     tc.taskModel,
				ReviewModel:   tc.reviewModel,
				AppConfig:     testAppConfig(t),
			}
			_, execs := (&executorFactory{}).Build(cfg, log)

			taskExec, ok := execs.Task.(*executor.CodexExecutor)
			require.True(t, ok, "task executor should be *executor.CodexExecutor")
			assert.Equal(t, tc.wantTask[0], taskExec.Model, "task model")
			assert.Equal(t, tc.wantTask[1], taskExec.ReasoningEffort, "task effort")

			reviewExec, ok := effectiveReviewExecutor(execs).(*executor.CodexExecutor)
			require.True(t, ok, "review executor should be *executor.CodexExecutor")
			assert.Equal(t, tc.wantReview[0], reviewExec.Model, "review model")
			assert.Equal(t, tc.wantReview[1], reviewExec.ReasoningEffort, "review effort")

			if tc.sameExecutor {
				assert.Same(t, taskExec, reviewExec, "review executor should be the same instance when specs equivalent")
			} else {
				assert.NotSame(t, taskExec, reviewExec, "review executor should be a distinct instance when specs differ")
			}
		})
	}
}

func TestRunner_New_ExecutorRouting(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")
	holder := &status.PhaseHolder{}

	tests := []struct {
		name     string
		primary  string
		external string
	}{
		{name: "claude primary with codex external", primary: config.ExecutorClaude, external: config.ExternalReviewToolCodex},
		{name: "claude primary with claude external", primary: config.ExecutorClaude, external: config.ExternalReviewToolClaude},
		{name: "claude primary with custom external", primary: config.ExecutorClaude, external: config.ExternalReviewToolCustom},
		{name: "claude primary with no external", primary: config.ExecutorClaude, external: config.ExternalReviewToolNone},
		{name: "codex primary with claude external", primary: config.ExecutorCodex, external: config.ExternalReviewToolClaude},
		{name: "codex primary with codex external", primary: config.ExecutorCodex, external: config.ExternalReviewToolCodex},
		{name: "codex primary with custom external", primary: config.ExecutorCodex, external: config.ExternalReviewToolCustom},
		{name: "codex primary with no external", primary: config.ExecutorCodex, external: config.ExternalReviewToolNone},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			appCfg := testAppConfig(t)
			appCfg.CustomReviewScript = "/path/to/custom-review"
			appCfg.ClaudeCommand = "claude-wrapper"
			appCfg.ClaudeArgs = "--wrapper-arg --output-format stream-json"
			appCfg.ClaudeArgsSet = true
			appCfg.ClaudeErrorPatterns = []string{"claude-error"}
			appCfg.ClaudeLimitPatterns = []string{"claude-limit"}
			appCfg.ClaudeRetryPatterns = []string{"claude-retry"}
			appCfg.PreserveAnthropicAPIKey = true
			appCfg.IdleTimeout = 3 * time.Minute

			cfg := Config{
				Mode:               ModeReview,
				MaxIterations:      50,
				CodexEnabled:       tc.external != config.ExternalReviewToolNone,
				ExternalReviewTool: tc.external,
				TaskModel:          phaseSpecFor(tc.primary),
				AppConfig:          appCfg,
			}
			_, execs := (&executorFactory{}).Build(cfg, log)

			switch tc.primary {
			case config.ExecutorCodex:
				taskExec, ok := execs.Task.(*executor.CodexExecutor)
				require.True(t, ok)
				assert.Equal(t, "danger-full-access", taskExec.Sandbox)
				_, ok = effectiveReviewExecutor(execs).(*executor.CodexExecutor)
				assert.True(t, ok, "codex primary must retain review/fix ownership")
			case config.ExecutorClaude:
				_, ok := execs.Task.(*executor.ClaudeExecutor)
				require.True(t, ok)
				_, ok = effectiveReviewExecutor(execs).(*executor.ClaudeExecutor)
				assert.True(t, ok, "claude primary must retain review/fix ownership")
			}

			switch tc.external {
			case config.ExternalReviewToolClaude:
				externalExec, ok := externalExecutor(t, execs).(*executor.ClaudeExecutor)
				require.True(t, ok)
				assert.True(t, externalExec.ExternalReview)
				assert.Equal(t, "opus", externalExec.Model)
				assert.Equal(t, "xhigh", externalExec.Effort)
				assert.Equal(t, "claude-wrapper", externalExec.Command)
				assert.Equal(t, "--wrapper-arg --output-format stream-json", externalExec.Args)
				assert.True(t, externalExec.ArgsSet)
				assert.Equal(t, []string{"claude-error"}, externalExec.ErrorPatterns)
				assert.Equal(t, []string{"claude-limit"}, externalExec.LimitPatterns)
				assert.Equal(t, []string{"claude-retry"}, externalExec.RetryPatterns)
				assert.True(t, externalExec.PreserveAPIKey)
				assert.Equal(t, 3*time.Minute, externalExec.IdleTimeout)
			case config.ExternalReviewToolCodex:
				externalExec, ok := externalExecutor(t, execs).(*executor.CodexExecutor)
				require.True(t, ok)
				assert.Equal(t, "read-only", externalExec.Sandbox)
				assert.True(t, externalExec.ForceReadOnly)
				assert.False(t, externalExec.MultiAgent)
				assert.False(t, externalExec.PassClaudeMd)
				if tc.primary == config.ExecutorCodex {
					assert.Equal(t, 3*time.Minute, externalExec.IdleTimeout)
				} else {
					assert.Zero(t, externalExec.IdleTimeout)
				}
			case config.ExternalReviewToolCustom:
				customExec, ok := externalExecutor(t, execs).(*executor.CustomExecutor)
				require.True(t, ok)
				assert.Equal(t, "/path/to/custom-review", customExec.Script)
			case config.ExternalReviewToolNone:
				assert.Empty(t, execs.Externals)
			}
		})
	}

	t.Run("codex task provider respects explicit sandbox config", func(t *testing.T) {
		appCfg := testAppConfig(t)
		appCfg.CodexSandbox = "workspace-write"
		appCfg.CodexSandboxSet = true
		cfg := Config{Mode: ModeReview, MaxIterations: 50, CodexEnabled: false, TaskModel: "codex", AppConfig: appCfg}
		_, execs := (&executorFactory{}).Build(cfg, log)

		taskExec, ok := execs.Task.(*executor.CodexExecutor)
		require.True(t, ok, "task executor should be *executor.CodexExecutor when Executor=codex")
		assert.Equal(t, "workspace-write", taskExec.Sandbox)

		reviewExec, ok := effectiveReviewExecutor(execs).(*executor.CodexExecutor)
		require.True(t, ok, "review executor should be *executor.CodexExecutor when Executor=codex")
		assert.Equal(t, "workspace-write", reviewExec.Sandbox)
	})

	t.Run("external codex stays read-only when primary sandbox is writable", func(t *testing.T) {
		appCfg := testAppConfig(t)
		appCfg.CodexSandbox = "workspace-write"
		appCfg.CodexSandboxSet = true
		cfg := Config{
			Mode: ModeReview, MaxIterations: 50, CodexEnabled: true,
			ExternalReviewTool: config.ExternalReviewToolCodex,
			TaskModel:          "codex",
			AppConfig:          appCfg,
		}
		_, execs := (&executorFactory{}).Build(cfg, log)

		taskExec, ok := execs.Task.(*executor.CodexExecutor)
		require.True(t, ok)
		assert.Equal(t, "workspace-write", taskExec.Sandbox)
		externalExec, ok := externalExecutor(t, execs).(*executor.CodexExecutor)
		require.True(t, ok)
		assert.Equal(t, "read-only", externalExec.Sandbox)
		assert.True(t, externalExec.ForceReadOnly)
	})

	t.Run("zero-value Executors literal constructs usable runner", func(t *testing.T) {
		cfg := Config{Mode: ModeReview, AppConfig: testAppConfig(t)}
		r := NewWithExecutors(cfg, log, Executors{}, holder)
		require.NotNil(t, r)
	})
}

func TestRunner_New_ExternalModelEffortIsIndependent(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")

	t.Run("codex external override does not change claude primary", func(t *testing.T) {
		appCfg := testAppConfig(t)
		cfg := Config{
			Mode: ModeReview, MaxIterations: 50, CodexEnabled: true,
			TaskModel: "claude:sonnet:medium", ReviewModel: "claude:opus:high",
			ExternalReviewTool:  config.ExternalReviewToolCodex,
			ExternalReviewModel: "gpt-external", ExternalReviewEffort: "low", AppConfig: appCfg,
		}

		_, execs := (&executorFactory{}).Build(cfg, log)
		taskExec := execs.Task.(*executor.ClaudeExecutor)
		reviewExec := effectiveReviewExecutor(execs).(*executor.ClaudeExecutor)
		externalExec := externalExecutor(t, execs).(*executor.CodexExecutor)
		assert.Equal(t, [2]string{"sonnet", "medium"}, [2]string{taskExec.Model, taskExec.Effort})
		assert.Equal(t, [2]string{"opus", "high"}, [2]string{reviewExec.Model, reviewExec.Effort})
		assert.Equal(t, [2]string{"gpt-external", "low"}, [2]string{externalExec.Model, externalExec.ReasoningEffort})
	})

	t.Run("claude external override does not change codex primary", func(t *testing.T) {
		appCfg := testAppConfig(t)
		cfg := Config{
			Mode: ModeReview, MaxIterations: 50, CodexEnabled: true,
			TaskModel: "codex:gpt-primary:high", ReviewModel: "codex:gpt-review:medium",
			ExternalReviewTool:  config.ExternalReviewToolClaude,
			ExternalReviewModel: "sonnet", ExternalReviewEffort: "max", AppConfig: appCfg,
		}

		_, execs := (&executorFactory{}).Build(cfg, log)
		taskExec := execs.Task.(*executor.CodexExecutor)
		reviewExec := effectiveReviewExecutor(execs).(*executor.CodexExecutor)
		externalExec := externalExecutor(t, execs).(*executor.ClaudeExecutor)
		assert.Equal(t, [2]string{"gpt-primary", "high"}, [2]string{taskExec.Model, taskExec.ReasoningEffort})
		assert.Equal(t, [2]string{"gpt-review", "medium"}, [2]string{reviewExec.Model, reviewExec.ReasoningEffort})
		assert.Equal(t, [2]string{"sonnet", "max"}, [2]string{externalExec.Model, externalExec.Effort})
	})

	t.Run("codex external empty spec takes the codex reviewer default", func(t *testing.T) {
		appCfg := testAppConfig(t)
		cfg := Config{
			Mode: ModeReview, MaxIterations: 50, CodexEnabled: true,
			ExternalReviewTool: config.ExternalReviewToolCodex,
			AppConfig:          appCfg,
		}

		_, execs := (&executorFactory{}).Build(cfg, log)
		externalExec := externalExecutor(t, execs).(*executor.CodexExecutor)
		assert.Equal(t, [2]string{"gpt-6.3-astra", "high"}, [2]string{externalExec.Model, externalExec.ReasoningEffort})
	})
}

func TestExecutorFactory_ExternalReviewerChain(t *testing.T) {
	log := newRunnerMockLogger("progress.txt")

	t.Run("two providers preserve order and settings", func(t *testing.T) {
		appCfg := testAppConfig(t)
		cfg := Config{
			Mode: ModeReview, AppConfig: appCfg,
			ExternalReviewers: []config.ReviewerSpec{
				{Provider: config.ExternalReviewToolCodex, ModelSpec: "gpt-chain:xhigh"},
				{Provider: config.ExternalReviewToolClaude, ModelSpec: "fable:max"},
			},
		}

		_, execs := (&executorFactory{}).Build(cfg, log)

		require.Len(t, execs.Externals, 2)
		assert.Equal(t, config.ExternalReviewToolCodex, execs.Externals[0].Tool)
		assert.Equal(t, "codex (gpt-chain:xhigh)", execs.Externals[0].DisplayName)
		codexExec, ok := execs.Externals[0].Exec.(*executor.CodexExecutor)
		require.True(t, ok)
		assert.Equal(t, "gpt-chain", codexExec.Model)
		assert.Equal(t, "xhigh", codexExec.ReasoningEffort)
		assert.Equal(t, "read-only", codexExec.Sandbox)
		assert.True(t, codexExec.ForceReadOnly)

		assert.Equal(t, config.ExternalReviewToolClaude, execs.Externals[1].Tool)
		assert.Equal(t, "claude (fable:max)", execs.Externals[1].DisplayName)
		claudeExec, ok := execs.Externals[1].Exec.(*executor.ClaudeExecutor)
		require.True(t, ok)
		assert.Equal(t, "fable", claudeExec.Model)
		assert.Equal(t, "max", claudeExec.Effort)
		assert.True(t, claudeExec.ExternalReview)
	})

	t.Run("duplicate provider gets distinct executors", func(t *testing.T) {
		cfg := Config{
			Mode: ModeReview, AppConfig: testAppConfig(t),
			ExternalReviewers: []config.ReviewerSpec{
				{Provider: config.ExternalReviewToolClaude, ModelSpec: "opus:xhigh"},
				{Provider: config.ExternalReviewToolClaude, ModelSpec: "fable:max"},
			},
		}

		_, execs := (&executorFactory{}).Build(cfg, log)

		require.Len(t, execs.Externals, 2)
		assert.Equal(t, "claude (opus:xhigh)", execs.Externals[0].DisplayName)
		assert.Equal(t, "claude (fable:max)", execs.Externals[1].DisplayName)
		first := execs.Externals[0].Exec.(*executor.ClaudeExecutor)
		second := execs.Externals[1].Exec.(*executor.ClaudeExecutor)
		assert.NotSame(t, first, second)
		assert.Equal(t, [2]string{"opus", "xhigh"}, [2]string{first.Model, first.Effort})
		assert.Equal(t, [2]string{"fable", "max"}, [2]string{second.Model, second.Effort})
	})

	t.Run("custom entry builds custom executor", func(t *testing.T) {
		appCfg := testAppConfig(t)
		appCfg.CustomReviewScript = "/path/to/custom-review"
		cfg := Config{
			Mode: ModeReview, AppConfig: appCfg,
			ExternalReviewers: []config.ReviewerSpec{{Provider: config.ExternalReviewToolCustom}},
		}

		_, execs := (&executorFactory{}).Build(cfg, log)

		require.Len(t, execs.Externals, 1)
		assert.Equal(t, config.ExternalReviewToolCustom, execs.Externals[0].Tool)
		customExec, ok := execs.Externals[0].Exec.(*executor.CustomExecutor)
		require.True(t, ok)
		assert.Equal(t, "/path/to/custom-review", customExec.Script)
	})
}

func TestExecutorFactory_LegacyExternalFallbackParity(t *testing.T) {
	appCfg := testAppConfig(t)
	legacy := Config{
		Mode: ModeReview, CodexEnabled: true,
		ExternalReviewTool:  config.ExternalReviewToolCodex,
		ExternalReviewModel: "gpt-review", ExternalReviewEffort: "xhigh", AppConfig: appCfg,
	}
	chain := legacy
	chain.ExternalReviewers = []config.ReviewerSpec{{
		Provider: config.ExternalReviewToolCodex, ModelSpec: "gpt-review:xhigh",
	}}

	_, legacyExecs := (&executorFactory{}).Build(legacy, newRunnerMockLogger("progress.txt"))
	_, chainExecs := (&executorFactory{}).Build(chain, newRunnerMockLogger("progress.txt"))

	require.Len(t, legacyExecs.Externals, 1)
	require.Len(t, chainExecs.Externals, 1)
	legacyExec := legacyExecs.Externals[0].Exec.(*executor.CodexExecutor)
	chainExec := chainExecs.Externals[0].Exec.(*executor.CodexExecutor)
	assert.Equal(t, chainExec.Model, legacyExec.Model)
	assert.Equal(t, chainExec.ReasoningEffort, legacyExec.ReasoningEffort)
	assert.Equal(t, chainExec.Sandbox, legacyExec.Sandbox)
	assert.Equal(t, chainExec.ForceReadOnly, legacyExec.ForceReadOnly)
}

// the CLI spells an empty resolved chain as none; --external-only bypasses codex_enabled, so an
// empty tool there is auto and would build a reviewer for a chain the user explicitly emptied
func TestExecutorFactory_ExternalOnlyEmptyChain(t *testing.T) {
	appCfg := testAppConfig(t)
	exe, err := os.Executable()
	require.NoError(t, err)
	appCfg.ClaudeCommand, appCfg.CodexCommand = exe, exe // resolvable on every platform, so auto is not downgraded

	t.Run("none builds no reviewer", func(t *testing.T) {
		cfg := Config{Mode: ModeCodexOnly, ExternalReviewTool: config.ExternalReviewToolNone, AppConfig: appCfg}
		_, execs := (&executorFactory{}).Build(cfg, newRunnerMockLogger("progress.txt"))
		assert.Empty(t, execs.Externals)
	})

	t.Run("empty tool still auto-selects", func(t *testing.T) {
		cfg := Config{Mode: ModeCodexOnly, AppConfig: appCfg}
		_, execs := (&executorFactory{}).Build(cfg, newRunnerMockLogger("progress.txt"))
		require.Len(t, execs.Externals, 1)
		assert.Equal(t, config.ExternalReviewToolCodex, execs.Externals[0].Tool)
	})
}

func TestExecutorFactory_LegacyAutoMissingBinaryDowngrades(t *testing.T) {
	appCfg := testAppConfig(t)
	appCfg.CodexCommand = "/nonexistent/path/to/codex"
	cfg := Config{Mode: ModeReview, CodexEnabled: true, AppConfig: appCfg}
	log := newRunnerMockLogger("progress.txt")

	resolved, execs := (&executorFactory{}).Build(cfg, log)

	assert.Empty(t, execs.Externals)
	assert.False(t, resolved.CodexEnabled)
	assert.Equal(t, config.ExternalReviewToolNone, resolved.ExternalReviewTool)
	assertLogContains(t, log, "codex not found")
}

func TestRunner_New_AutoExternalRouting(t *testing.T) {
	availableCommand, err := os.Executable()
	require.NoError(t, err)

	tests := []struct {
		name         string
		mode         Mode
		taskModel    string
		reviewModel  string
		wantExternal any
	}{
		{name: "claude phases auto-select codex", mode: ModeReview, taskModel: phaseSpecFor(config.ExecutorClaude),
			wantExternal: &executor.CodexExecutor{}},
		{name: "codex phases auto-select claude", mode: ModeReview, taskModel: phaseSpecFor(config.ExecutorCodex),
			wantExternal: &executor.ClaudeExecutor{}},
		// the review-only modes run no task phase, so the reviewer differs from the review provider
		{name: "review mode differs from the claude review provider", mode: ModeReview, taskModel: "codex:gpt-6.3-astra",
			reviewModel: "claude:opus", wantExternal: &executor.CodexExecutor{}},
		{name: "external only differs from the codex review provider", mode: ModeCodexOnly, taskModel: "claude:opus",
			reviewModel: "codex:gpt-6.3-astra", wantExternal: &executor.ClaudeExecutor{}},
		{name: "full mode differs from the codex task provider", mode: ModeFull, taskModel: "codex:gpt-6.3-astra",
			reviewModel: "claude:opus", wantExternal: &executor.ClaudeExecutor{}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			appCfg := testAppConfig(t)
			appCfg.CodexCommand = availableCommand
			appCfg.ClaudeCommand = availableCommand
			cfg := Config{Mode: tc.mode, MaxIterations: 50, CodexEnabled: true, TaskModel: tc.taskModel,
				ReviewModel: tc.reviewModel, AppConfig: appCfg}

			_, execs := (&executorFactory{}).Build(cfg, newRunnerMockLogger("progress.txt"))
			switch tc.wantExternal.(type) {
			case *executor.CodexExecutor:
				_, ok := externalExecutor(t, execs).(*executor.CodexExecutor)
				assert.True(t, ok)
			case *executor.ClaudeExecutor:
				_, ok := externalExecutor(t, execs).(*executor.ClaudeExecutor)
				assert.True(t, ok)
			}
		})
	}
}

// newCapturingLogger returns a logger mock that captures every Print invocation
// into the returned slice pointer. used by tests asserting hint emission.
func newCapturingLogger(captured *[]string) *mocks.LoggerMock {
	return &mocks.LoggerMock{
		PrintFunc: func(format string, args ...any) {
			*captured = append(*captured, fmt.Sprintf(format, args...))
		},
		PrintRawFunc:       func(_ string, _ ...any) {},
		PrintSectionFunc:   func(_ status.Section) {},
		PrintAlignedFunc:   func(_ string) {},
		LogQuestionFunc:    func(_ string, _ []string) {},
		LogAnswerFunc:      func(_ string) {},
		LogDraftReviewFunc: func(_, _ string) {},
		PathFunc:           func() string { return "" },
	}
}

// setIsolatedHome points the home-directory env vars at an empty temp dir and
// resets the hint sync.Once so each subtest can exercise the first-emit path
// without leaking state. covers both Unix (HOME) and Windows (USERPROFILE /
// HOMEDRIVE+HOMEPATH) since os.UserHomeDir() reads different vars per platform —
// the test-safety rule forbids touching the real ~/.config/loopai/.
func setIsolatedHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOMEDRIVE", "")
	t.Setenv("HOMEPATH", "")
	claudeMdHintOnce = sync.Once{}
	return home
}

func TestRunner_New_PassClaudeMd_PropagatesToCodexExecutor(t *testing.T) {
	setIsolatedHome(t)
	log := newRunnerMockLogger("")

	appCfg := testAppConfig(t)
	appCfg.PassClaudeMd = true
	cfg := Config{Mode: ModeReview, MaxIterations: 50, CodexEnabled: false, TaskModel: "codex", AppConfig: appCfg}

	_, execs := (&executorFactory{}).Build(cfg, log)
	codexExec, ok := execs.Task.(*executor.CodexExecutor)
	require.True(t, ok, "task executor should be *executor.CodexExecutor when Executor=codex")
	assert.True(t, codexExec.PassClaudeMd, "PassClaudeMd should propagate from cfg.AppConfig to CodexExecutor")
}

func TestRunner_New_PassClaudeMdFalse_DoesNotSetField(t *testing.T) {
	setIsolatedHome(t)
	log := newRunnerMockLogger("")

	appCfg := testAppConfig(t)
	appCfg.PassClaudeMd = false
	cfg := Config{Mode: ModeReview, MaxIterations: 50, CodexEnabled: false, TaskModel: "codex", AppConfig: appCfg}

	_, execs := (&executorFactory{}).Build(cfg, log)
	codexExec, ok := execs.Task.(*executor.CodexExecutor)
	require.True(t, ok, "task executor should be *executor.CodexExecutor when Executor=codex")
	assert.False(t, codexExec.PassClaudeMd, "PassClaudeMd should be false when cfg disabled")
}

func TestRunner_New_CodexExecutor_TaskAndReviewShareInstance(t *testing.T) {
	// with a codex task_model and no review_model, task and review use the SAME codex executor instance with
	// MultiAgent=true. enabling multi_agent for every phase means any prompt
	// (task, review, finalize) can use {{agent:...}} expansions if customized,
	// without paying for two separate codex configurations.
	setIsolatedHome(t)
	log := newRunnerMockLogger("")

	cfg := Config{Mode: ModeReview, MaxIterations: 50, CodexEnabled: false, TaskModel: "codex", AppConfig: testAppConfig(t)}

	_, execs := (&executorFactory{}).Build(cfg, log)

	taskExec, ok := execs.Task.(*executor.CodexExecutor)
	require.True(t, ok, "task executor should be *executor.CodexExecutor when Executor=codex")
	reviewExec, ok := effectiveReviewExecutor(execs).(*executor.CodexExecutor)
	require.True(t, ok, "review executor should be *executor.CodexExecutor when Executor=codex")

	assert.Same(t, taskExec, reviewExec, "task and review must be the same shared codex instance")
	assert.True(t, taskExec.MultiAgent, "codex executor must have MultiAgent=true so any phase can spawn sub-agents")
}

func TestRunner_ClaudeMdSetupHint_EmitsOnce(t *testing.T) {
	home := setIsolatedHome(t)

	// arrange: ~/.claude/CLAUDE.md exists, ~/.codex/AGENTS.md does not
	claudeDir := filepath.Join(home, ".claude")
	require.NoError(t, os.MkdirAll(claudeDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "CLAUDE.md"), []byte("user CLAUDE.md\n"), 0o600))

	var captured []string
	log := newCapturingLogger(&captured)

	// emit twice; only the first call should record output
	maybeEmitClaudeMdSetupHint(log)
	maybeEmitClaudeMdSetupHint(log)

	require.Len(t, captured, 1, "hint should emit exactly once")
	assert.Contains(t, captured[0], "~/.claude/CLAUDE.md exists but ~/.codex/AGENTS.md does not")
	assert.Contains(t, captured[0], "ln -s ~/.claude/CLAUDE.md ~/.codex/AGENTS.md")
}

func TestRunner_ClaudeMdSetupHint_SkippedWhenCodexAgentsMdExists(t *testing.T) {
	home := setIsolatedHome(t)

	claudeDir := filepath.Join(home, ".claude")
	require.NoError(t, os.MkdirAll(claudeDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "CLAUDE.md"), []byte("user CLAUDE.md\n"), 0o600))

	codexDir := filepath.Join(home, ".codex")
	require.NoError(t, os.MkdirAll(codexDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(codexDir, "AGENTS.md"), []byte("user AGENTS.md\n"), 0o600))

	var captured []string
	log := newCapturingLogger(&captured)
	maybeEmitClaudeMdSetupHint(log)

	assert.Empty(t, captured, "hint must not emit when ~/.codex/AGENTS.md already exists")
}

func TestRunner_ClaudeMdSetupHint_SkippedWhenClaudeMdMissing(t *testing.T) {
	setIsolatedHome(t)

	var captured []string
	log := newCapturingLogger(&captured)
	maybeEmitClaudeMdSetupHint(log)

	assert.Empty(t, captured, "hint must not emit when ~/.claude/CLAUDE.md does not exist")
}

func TestRunner_ClaudeMdSetupHint_NotFiredWhenExecutorIsNotCodex(t *testing.T) {
	home := setIsolatedHome(t)

	claudeDir := filepath.Join(home, ".claude")
	require.NoError(t, os.MkdirAll(claudeDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "CLAUDE.md"), []byte("user CLAUDE.md\n"), 0o600))

	var captured []string
	log := newCapturingLogger(&captured)
	holder := &status.PhaseHolder{}

	// claude executor with PassClaudeMd=true should NOT fire hint (gated by Executor=codex)
	appCfg := testAppConfig(t)
	appCfg.PassClaudeMd = true
	cfg := Config{Mode: ModeReview, MaxIterations: 50, CodexEnabled: false, TaskModel: "claude", AppConfig: appCfg}

	_ = New(cfg, log, holder)
	assert.Empty(t, captured, "hint must not fire when Executor is not codex")
}

func TestRunner_ClaudeMdSetupHint_FiredForCodexReviewPhase(t *testing.T) {
	home := setIsolatedHome(t)

	claudeDir := filepath.Join(home, ".claude")
	require.NoError(t, os.MkdirAll(claudeDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "CLAUDE.md"), []byte("user CLAUDE.md\n"), 0o600))

	var captured []string
	appCfg := testAppConfig(t)
	appCfg.PassClaudeMd = true
	cfg := Config{Mode: ModeReview, TaskModel: "claude", ReviewModel: "codex", AppConfig: appCfg}

	_ = New(cfg, newCapturingLogger(&captured), &status.PhaseHolder{})
	require.Len(t, captured, 1, "a codex review phase reads AGENTS.md too")
	assert.Contains(t, captured[0], "ln -s ~/.claude/CLAUDE.md ~/.codex/AGENTS.md")
}

func TestRunner_ClaudeMdSetupHint_NotFiredWhenPassClaudeMdFalse(t *testing.T) {
	home := setIsolatedHome(t)

	claudeDir := filepath.Join(home, ".claude")
	require.NoError(t, os.MkdirAll(claudeDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "CLAUDE.md"), []byte("user CLAUDE.md\n"), 0o600))

	var captured []string
	log := newCapturingLogger(&captured)
	holder := &status.PhaseHolder{}

	appCfg := testAppConfig(t)
	appCfg.PassClaudeMd = false
	cfg := Config{Mode: ModeReview, MaxIterations: 50, CodexEnabled: false, TaskModel: "codex", AppConfig: appCfg}

	_ = New(cfg, log, holder)
	assert.Empty(t, captured, "hint must not fire when PassClaudeMd is false")
}

func TestRunner_ClaudeMdSetupHint_FiredOnceAcrossMultipleRunnerConstructions(t *testing.T) {
	home := setIsolatedHome(t)

	claudeDir := filepath.Join(home, ".claude")
	require.NoError(t, os.MkdirAll(claudeDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "CLAUDE.md"), []byte("user CLAUDE.md\n"), 0o600))

	var captured []string
	log := newCapturingLogger(&captured)
	holder := &status.PhaseHolder{}

	appCfg := testAppConfig(t)
	appCfg.PassClaudeMd = true
	cfg := Config{Mode: ModeReview, MaxIterations: 50, CodexEnabled: false, TaskModel: "codex", AppConfig: appCfg}

	// build two runners back to back; hint should emit on the first only
	_ = New(cfg, log, holder)
	_ = New(cfg, log, holder)

	require.Len(t, captured, 1, "hint must emit once per process across multiple runner constructions")
	assert.Contains(t, captured[0], "ln -s ~/.claude/CLAUDE.md ~/.codex/AGENTS.md")
}

func TestExecutorFactory_DisablesScheduleWakeupForNativeClaudeOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		app  *config.Config
		want bool
	}{
		{"defaults", nil, true},
		{"native", &config.Config{ClaudeCommand: "claude"}, true},
		{"absolute path", &config.Config{ClaudeCommand: filepath.Join(t.TempDir(), "claude")}, true},
		{"wrapper", &config.Config{ClaudeCommand: "custom-claude"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{AppConfig: tc.app, TaskModel: "claude:sonnet", ReviewModel: "claude:opus",
				ExternalReviewers: []config.ReviewerSpec{{Provider: config.ExternalReviewToolClaude}}}
			_, execs := (&executorFactory{}).Build(cfg, newRunnerMockLogger("progress.txt"))
			for _, e := range []Executor{execs.Task, execs.Review, externalExecutor(t, execs)} {
				assert.Equal(t, tc.want, e.(*executor.ClaudeExecutor).DenyScheduleWakeup)
			}
		})
	}
}

func TestExecutorFactory_WiresCommandTimingHandlerToClaudeAndCodex(t *testing.T) {
	var calls atomic.Int32
	handler := func(string, time.Duration) { calls.Add(1) }
	appCfg := testAppConfig(t)
	cfg := Config{
		AppConfig:            appCfg,
		TaskModel:            "claude:sonnet:high",
		ReviewModel:          "claude:opus:xhigh",
		CommandTimingHandler: handler,
		ExternalReviewers: []config.ReviewerSpec{
			{Provider: config.ExternalReviewToolClaude},
			{Provider: config.ExternalReviewToolCodex},
		},
	}

	_, execs := (&executorFactory{}).Build(cfg, newRunnerMockLogger("progress.txt"))
	execs.Task.(*executor.ClaudeExecutor).CommandTimingHandler("task", time.Second)
	execs.Review.(*executor.ClaudeExecutor).CommandTimingHandler("review", time.Second)
	execs.Externals[0].Exec.(*executor.ClaudeExecutor).CommandTimingHandler("external claude", time.Second)
	execs.Externals[1].Exec.(*executor.CodexExecutor).CommandTimingHandler("external codex", time.Second)
	assert.Equal(t, int32(4), calls.Load())

	cfg.TaskModel, cfg.ReviewModel = "codex:gpt-5.6:high", "codex:gpt-5.6:xhigh"
	_, execs = (&executorFactory{}).Build(cfg, newRunnerMockLogger("progress.txt"))
	execs.Task.(*executor.CodexExecutor).CommandTimingHandler("codex task", time.Second)
	execs.Review.(*executor.CodexExecutor).CommandTimingHandler("codex review", time.Second)
	assert.Equal(t, int32(6), calls.Load())
}

func TestRunner_WaitOnLimit_RetriesLimitFromConfig(t *testing.T) {
	planFile := filepath.Join(t.TempDir(), "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [x] done"), 0o600))

	appCfg := testAppConfig(t)
	appCfg.WaitOnLimit = time.Millisecond
	appCfg.WaitOnLimitSet = true
	task := newMockExecutor([]executor.Result{
		{Error: &executor.LimitPatternError{Pattern: "limit", HelpCmd: "usage"}},
		{Output: "task done", Signal: status.Completed},
	})
	cfg := Config{Mode: ModeTasksOnly, PlanFile: planFile, MaxIterations: 10, AppConfig: appCfg}
	r := NewWithExecutors(cfg, newRunnerMockLogger(""), Executors{Task: task}, &status.PhaseHolder{})

	err := r.Run(t.Context())

	require.NoError(t, err)
	assert.Len(t, task.RunCalls(), 2)
}

func TestRunner_WaitOnLimit_ZeroReturnsLimitError(t *testing.T) {
	planFile := filepath.Join(t.TempDir(), "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n### Task 1: first\n- [ ] todo"), 0o600))

	appCfg := testAppConfig(t)
	appCfg.TaskRetryCountSet = false
	appCfg.WaitOnLimit = 0
	appCfg.WaitOnLimitSet = true
	task := newMockExecutor([]executor.Result{{Error: &executor.LimitPatternError{Pattern: "limit", HelpCmd: "usage"}}})
	cfg := Config{Mode: ModeTasksOnly, PlanFile: planFile, MaxIterations: 10, AppConfig: appCfg}
	r := NewWithExecutors(cfg, newRunnerMockLogger(""), Executors{Task: task}, &status.PhaseHolder{})

	err := r.Run(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "pattern handling")
	assert.Len(t, task.RunCalls(), 1)
}

func TestExecutorFactory_Build_CodexArgs(t *testing.T) {
	tests := []struct {
		name      string
		primary   string
		codexArgs string
	}{
		{name: "first-class codex", primary: config.ExecutorCodex, codexArgs: `-c service_tier="default"`},
		{name: "external codex review under claude primary", primary: config.ExecutorClaude, codexArgs: `-c service_tier="default"`},
		{name: "unset leaves extras empty", primary: config.ExecutorCodex},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			appCfg := testAppConfig(t)
			appCfg.CodexArgs = tc.codexArgs

			cfg := Config{
				Mode:               ModeReview,
				MaxIterations:      50,
				CodexEnabled:       true,
				ExternalReviewTool: config.ExternalReviewToolCodex,
				TaskModel:          phaseSpecFor(tc.primary),
				AppConfig:          appCfg,
			}
			_, execs := (&executorFactory{}).Build(cfg, newMockLogger())

			// the external codex reviewer exists in both primaries and must carry the extras
			externalExec, ok := externalExecutor(t, execs).(*executor.CodexExecutor)
			require.True(t, ok)
			assert.Equal(t, tc.codexArgs, externalExec.ExtraArgs)

			if tc.primary == config.ExecutorCodex {
				taskExec, ok := execs.Task.(*executor.CodexExecutor)
				require.True(t, ok)
				assert.Equal(t, tc.codexArgs, taskExec.ExtraArgs, "codex task executor carries the extras")
			}
		})
	}
}

func TestExecutorFactory_CodexReasoningTimeoutCoversEveryCodexExecutor(t *testing.T) {
	appCfg := testAppConfig(t)
	appCfg.CodexReasoningTimeout = 7 * time.Minute
	reviewers := []config.ReviewerSpec{{Provider: config.ExternalReviewToolCodex}}

	t.Run("external reviewer under claude phases", func(t *testing.T) {
		cfg := Config{Mode: ModeFull, TaskModel: "claude", AppConfig: appCfg, ExternalReviewers: reviewers}
		_, execs := (&executorFactory{}).Build(cfg, newRunnerMockLogger(""))
		externalExec, ok := externalExecutor(t, execs).(*executor.CodexExecutor)
		require.True(t, ok)
		assert.Equal(t, 7*time.Minute, externalExec.ReasoningTimeout)
		assert.Zero(t, externalExec.IdleTimeout)
	})

	t.Run("codex phase", func(t *testing.T) {
		cfg := Config{Mode: ModeFull, TaskModel: "codex", AppConfig: appCfg}
		_, execs := (&executorFactory{}).Build(cfg, newRunnerMockLogger(""))
		taskExec, ok := execs.Task.(*executor.CodexExecutor)
		require.True(t, ok)
		assert.Equal(t, 7*time.Minute, taskExec.ReasoningTimeout)
	})
}
