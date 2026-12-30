package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockCodexRunner implements CodexRunner for testing.
type mockCodexRunner struct {
	runFunc func(ctx context.Context, name string, args ...string) (CodexStreams, func() error, error)
}

func (m *mockCodexRunner) Run(ctx context.Context, name string, args ...string) (CodexStreams, func() error, error) {
	return m.runFunc(ctx, name, args...)
}

// mockStreams creates CodexStreams from stderr and stdout content.
func mockStreams(stderr, stdout string) CodexStreams {
	return CodexStreams{
		Stderr: strings.NewReader(stderr),
		Stdout: strings.NewReader(stdout),
	}
}

// mockWait returns a wait function that returns nil.
func mockWait() func() error {
	return func() error { return nil }
}

// mockWaitError returns a wait function that returns the given error.
func mockWaitError(err error) func() error {
	return func() error { return err }
}

func TestExecCodexRunner_childEnv(t *testing.T) {
	tests := []struct {
		name              string
		stripAnthropicKey bool
		env               []string
		want              []string
	}{
		{
			name:              "codex phase executor strips ANTHROPIC_API_KEY and CLAUDECODE",
			stripAnthropicKey: true,
			env:               []string{"PATH=/usr/bin", "CLAUDECODE=1", "ANTHROPIC_API_KEY=secret", "HOME=/home/user"},
			want:              []string{"PATH=/usr/bin", "HOME=/home/user"},
		},
		{
			name:              "external codex review (claude mode) preserves ANTHROPIC_API_KEY",
			stripAnthropicKey: false,
			env:               []string{"PATH=/usr/bin", "CLAUDECODE=1", "ANTHROPIC_API_KEY=secret", "HOME=/home/user"},
			want:              []string{"PATH=/usr/bin", "ANTHROPIC_API_KEY=secret", "HOME=/home/user"},
		},
		{
			name:              "CLAUDECODE always stripped regardless of mode",
			stripAnthropicKey: false,
			env:               []string{"PATH=/usr/bin", "CLAUDECODE=1", "HOME=/home/user"},
			want:              []string{"PATH=/usr/bin", "HOME=/home/user"},
		},
		{
			name:              "does not match partial keys like ANTHROPIC_API_KEY_OLD when stripping",
			stripAnthropicKey: true,
			env:               []string{"ANTHROPIC_API_KEY_OLD=old", "ANTHROPIC_API_KEY=new", "CLAUDECODE=1"},
			want:              []string{"ANTHROPIC_API_KEY_OLD=old"},
		},
		{
			name:              "passes through other keys unchanged",
			stripAnthropicKey: true,
			env:               []string{"OPENAI_API_KEY=ok", "FOO=bar"},
			want:              []string{"OPENAI_API_KEY=ok", "FOO=bar"},
		},
		{
			name:              "every Claude Code session marker stripped regardless of mode",
			stripAnthropicKey: false,
			env: []string{
				"PATH=/usr/bin", "CLAUDECODE=1", "CLAUDE_CODE_ENTRYPOINT=cli",
				"CLAUDE_CODE_EXECPATH=/usr/bin/claude", "CLAUDE_CODE_SESSION_ID=abc",
				"CLAUDE_CODE_CHILD_SESSION=1", "CLAUDE_CODE_BRIDGE_SESSION_ID=def",
				"CLAUDE_CODE_MESSAGING_SOCKET=/tmp/sock", "CLAUDE_CODE_MESSAGING_TOKEN=tok",
				"CLAUDE_PID=123", "CLAUDE_EFFORT=high", "HOME=/home/user",
			},
			want: []string{"PATH=/usr/bin", "HOME=/home/user"},
		},
		{
			name:              "keeps user-set CLAUDE_CODE_ config vars",
			stripAnthropicKey: true,
			env: []string{
				"CLAUDE_CODE_USE_BEDROCK=1", "CLAUDE_CODE_MAX_OUTPUT_TOKENS=8192",
				"CLAUDE_CONFIG_DIR=/custom/config", "CLAUDE_CODE_SESSION_ID=abc",
			},
			want: []string{
				"CLAUDE_CODE_USE_BEDROCK=1", "CLAUDE_CODE_MAX_OUTPUT_TOKENS=8192",
				"CLAUDE_CONFIG_DIR=/custom/config",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &execCodexRunner{stripAnthropicKey: tc.stripAnthropicKey}
			got := r.childEnv(tc.env)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCodexExecutor_Run_Success(t *testing.T) {
	// stdout contains the actual response (captured in Result.Output)
	// stderr contains progress info (streamed to OutputHandler)
	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			stderr := "--------\nmodel: gpt-5\n--------\n**Analyzing...**\n"
			stdout := "Analysis complete: no issues found.\n<<<RALPHEX:CODEX_REVIEW_DONE>>>"
			return mockStreams(stderr, stdout), mockWait(), nil
		},
	}
	e := &CodexExecutor{runner: mock}

	result := e.Run(context.Background(), "analyze code")

	require.NoError(t, result.Error)
	assert.Contains(t, result.Output, "Analysis complete")
	assert.Equal(t, "<<<RALPHEX:CODEX_REVIEW_DONE>>>", result.Signal)
}

func TestCodexExecutor_Run_FinalizeSignals(t *testing.T) {
	tests := []struct {
		name       string
		stdout     string
		wantSignal string
	}{
		{name: "done", stdout: "merge resolved, validation passed\n<<<RALPHEX:FINALIZE_DONE>>>", wantSignal: "<<<RALPHEX:FINALIZE_DONE>>>"},
		{name: "blocked", stdout: "<<<RALPHEX:FINALIZE_BLOCKED>>>\nmake test failed", wantSignal: "<<<RALPHEX:FINALIZE_BLOCKED>>>"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := &mockCodexRunner{
				runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
					return mockStreams("--------\nmodel: gpt-5\n--------\n", tc.stdout), mockWait(), nil
				},
			}
			e := &CodexExecutor{runner: mock}

			result := e.Run(context.Background(), "finalize prompt")

			require.NoError(t, result.Error)
			assert.Equal(t, tc.wantSignal, result.Signal)
		})
	}
}

func TestCodexExecutor_Run_StreamsStderr(t *testing.T) {
	// header block (workdir/model/sandbox/session-id) is now suppressed to
	// match the claude executor; only bold summaries flow through stderr.
	// session id is still captured internally for the rollout tailer (covered
	// by TestCodexExecutor_processStderr_emitsSessionID).
	stderr := `--------
OpenAI Codex v1.2.3
model: gpt-5
workdir: /tmp/test
sandbox: read-only
--------
Some thinking noise
**Summary: Found 2 issues**
More thinking
**Details: processing...**
Even more noise`

	stdout := `Final response from codex.
<<<RALPHEX:CODEX_REVIEW_DONE>>>`

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams(stderr, stdout), mockWait(), nil
		},
	}

	var streamedLines []string
	e := &CodexExecutor{
		runner:        mock,
		OutputHandler: func(text string) { streamedLines = append(streamedLines, strings.TrimSuffix(text, "\n")) },
	}

	result := e.Run(context.Background(), "analyze code")

	require.NoError(t, result.Error)

	// on this first run, codex's resolved config (model/sandbox/effort) leaks
	// through the header block so the user knows what codex actually picked.
	// other header lines (separators, OpenAI banner, workdir) stay hidden.
	assert.NotContains(t, streamedLines, "--------", "separator must not appear")
	assert.Contains(t, streamedLines, "model: gpt-5", "first-run model: line should leak")
	assert.Contains(t, streamedLines, "sandbox: read-only", "first-run sandbox: line should leak")
	for _, hidden := range []string{"OpenAI Codex v1.2.3", "workdir: /tmp/test"} {
		assert.NotContains(t, streamedLines, hidden, "header line %q must be hidden", hidden)
	}

	// stderr reasoning/bold summaries are NOT forwarded — reasoning titles come
	// from the rollout file instead (see formatRolloutEvent), so skill/tool markdown
	// codex echoes onto the same stream cannot leak.
	assert.NotContains(t, streamedLines, "Summary: Found 2 issues", "stderr bold summary must not be forwarded")
	assert.NotContains(t, streamedLines, "Details: processing...", "stderr bold summary must not be forwarded")

	// verify non-bold post-header noise is filtered
	for _, line := range streamedLines {
		assert.NotContains(t, line, "Some thinking noise", "thinking noise should be filtered")
		assert.NotContains(t, line, "More thinking", "noise should be filtered")
		assert.NotContains(t, line, "Even more noise", "noise should be filtered")
	}

	// verify Result.Output contains stdout (the actual response)
	assert.Contains(t, result.Output, "Final response from codex")
	assert.Equal(t, "<<<RALPHEX:CODEX_REVIEW_DONE>>>", result.Signal)
}

func TestCodexExecutor_Run_StdoutIsResult(t *testing.T) {
	// verify that Result.Output contains stdout content, not stderr
	stderr := "--------\nheader\n--------\n**progress**\nthinking noise\n"
	stdout := "This is the actual answer from codex."

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams(stderr, stdout), mockWait(), nil
		},
	}

	e := &CodexExecutor{runner: mock}
	result := e.Run(context.Background(), "analyze code")

	require.NoError(t, result.Error)
	assert.Equal(t, stdout, result.Output, "Result.Output should be stdout content")
	assert.NotContains(t, result.Output, "progress", "stderr content should not be in Result.Output")
	assert.NotContains(t, result.Output, "thinking noise", "stderr content should not be in Result.Output")
}

func TestCodexExecutor_Run_StartError(t *testing.T) {
	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return CodexStreams{}, nil, errors.New("command not found")
		},
	}
	e := &CodexExecutor{runner: mock}

	result := e.Run(context.Background(), "analyze code")

	require.Error(t, result.Error)
	assert.Contains(t, result.Error.Error(), "start codex")
	assert.Contains(t, result.Error.Error(), "command not found")
}

func TestCodexExecutor_Run_WaitError(t *testing.T) {
	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams("", "partial output"), mockWaitError(errors.New("exit 1")), nil
		},
	}
	e := &CodexExecutor{runner: mock}

	result := e.Run(context.Background(), "analyze code")

	require.Error(t, result.Error)
	assert.Contains(t, result.Error.Error(), "codex exited with error")
	assert.Equal(t, "partial output", result.Output)
}

func TestCodexExecutor_Run_WaitErrorWithStderr(t *testing.T) {
	// stderr content should appear in the error message when codex exits non-zero
	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			stderr := "--------\nworkdir: /tmp/test\n--------\nError: authentication failed\nPlease check your API key"
			return mockStreams(stderr, ""), mockWaitError(errors.New("exit status 1")), nil
		},
	}
	e := &CodexExecutor{runner: mock}

	result := e.Run(context.Background(), "analyze code")

	require.Error(t, result.Error)
	assert.Contains(t, result.Error.Error(), "codex exited with error")
	assert.Contains(t, result.Error.Error(), "exit status 1")
	assert.Contains(t, result.Error.Error(), "stderr:")
	assert.Contains(t, result.Error.Error(), "authentication failed")
}

func TestCodexExecutor_Run_ContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams("", ""), mockWaitError(context.Canceled), nil
		},
	}
	e := &CodexExecutor{runner: mock}

	result := e.Run(ctx, "analyze code")

	require.ErrorIs(t, result.Error, context.Canceled)
}

func TestCodexExecutor_Run_DefaultSettings(t *testing.T) {
	var capturedArgs []string
	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, name string, args ...string) (CodexStreams, func() error, error) {
			capturedArgs = args
			return mockStreams("", "result"), mockWait(), nil
		},
	}
	e := &CodexExecutor{runner: mock}

	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error)

	// verify default settings: model and reasoning effort must NOT be set on the codex CLI
	// when ralphex config does not specify them — codex inherits from ~/.codex/config.toml
	argsStr := strings.Join(capturedArgs, " ")
	assert.NotContains(t, argsStr, "-c model=", "model must not be passed when not explicitly configured")
	assert.NotContains(t, argsStr, "model_reasoning_effort=", "reasoning effort must not be passed when not explicitly configured")
	assert.NotContains(t, argsStr, "stream_idle_timeout_ms", "no custom provider in config.toml, so no timeout override")
	assert.Contains(t, argsStr, "--sandbox read-only")
	assert.NotContains(t, argsStr, "--dangerously-bypass-approvals-and-sandbox",
		"sandbox bypass must not be emitted for read-only mode")

	// prompt must not appear in CLI args (passed via stdin to avoid Windows 8191-char limit)
	assert.NotContains(t, capturedArgs, "test prompt", "prompt should be passed via stdin, not as CLI arg")
}

func TestCodexExecutor_Run_DangerFullAccessBypassesSandbox(t *testing.T) {
	t.Run("codex phase executor emits bypass flag", func(t *testing.T) {
		// MultiAgent=true is the codex phase executor signal (set by buildCodexExecutor).
		// danger-full-access requires the bypass flag for unattended runs.
		var capturedArgs []string
		mock := &mockCodexRunner{
			runFunc: func(_ context.Context, _ string, args ...string) (CodexStreams, func() error, error) {
				capturedArgs = args
				return mockStreams("", "result"), mockWait(), nil
			},
		}
		e := &CodexExecutor{runner: mock, Sandbox: "danger-full-access", MultiAgent: true}

		result := e.Run(context.Background(), "test prompt")

		require.NoError(t, result.Error)
		argsStr := strings.Join(capturedArgs, " ")
		assert.Contains(t, argsStr, "--dangerously-bypass-approvals-and-sandbox")
		assert.Contains(t, argsStr, "--sandbox danger-full-access")
	})

	t.Run("non-multi-agent danger-full-access omits bypass flag", func(t *testing.T) {
		var capturedArgs []string
		mock := &mockCodexRunner{
			runFunc: func(_ context.Context, _ string, args ...string) (CodexStreams, func() error, error) {
				capturedArgs = args
				return mockStreams("", "result"), mockWait(), nil
			},
		}
		e := &CodexExecutor{runner: mock, Sandbox: "danger-full-access"}

		result := e.Run(context.Background(), "test prompt")

		require.NoError(t, result.Error)
		argsStr := strings.Join(capturedArgs, " ")
		assert.NotContains(t, argsStr, "--dangerously-bypass-approvals-and-sandbox",
			"external codex review must keep master semantics — no bypass flag")
		assert.Contains(t, argsStr, "--sandbox danger-full-access")
	})
}

func TestCodexExecutor_Run_ForceReadOnly(t *testing.T) {
	var capturedArgs []string
	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, args ...string) (CodexStreams, func() error, error) {
			capturedArgs = args
			return mockStreams("", "result"), mockWait(), nil
		},
	}
	e := &CodexExecutor{
		runner:        mock,
		Sandbox:       "danger-full-access",
		ForceReadOnly: true,
	}

	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error)
	argsStr := strings.Join(capturedArgs, " ")
	assert.Contains(t, argsStr, "--sandbox read-only")
	assert.NotContains(t, argsStr, "--sandbox danger-full-access")
	assert.NotContains(t, argsStr, "--dangerously-bypass-approvals-and-sandbox")
}

func TestCodexExecutor_Run_WindowsReviewerSandbox(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	tests := []struct {
		name          string
		targetOS      string
		forceReadOnly bool
		sandbox       string
		extraArgs     string
		wantOverride  bool
		wantExtras    []string
	}{
		{name: "Windows reviewer", targetOS: "windows", forceReadOnly: true, wantOverride: true},
		{name: "Linux reviewer unchanged", targetOS: "linux", forceReadOnly: true},
		{name: "macOS reviewer unchanged", targetOS: "darwin", forceReadOnly: true},
		{name: "Windows phase default unchanged", targetOS: "windows"},
		{name: "Windows phase read-only unchanged", targetOS: "windows", sandbox: "read-only"},
		{name: "Windows phase workspace-write unchanged", targetOS: "windows", sandbox: "workspace-write"},
		{name: "Windows phase danger-full-access unchanged", targetOS: "windows", sandbox: "danger-full-access"},
		{name: "default OS follows runtime", forceReadOnly: true, wantOverride: runtime.GOOS == "windows"},
		{
			name: "Windows reviewer user override wins", targetOS: "windows", forceReadOnly: true,
			sandbox: "danger-full-access", extraArgs: `-c windows.sandbox="elevated" --color never`,
			wantOverride: true, wantExtras: []string{"-c", "windows.sandbox=elevated", "--color", "never"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedArgs []string
			e := &CodexExecutor{
				targetOS: tt.targetOS, ForceReadOnly: tt.forceReadOnly, Sandbox: tt.sandbox,
				MultiAgent: !tt.forceReadOnly, PassClaudeMd: !tt.forceReadOnly,
				Model: "test-model", ReasoningEffort: "high", ProjectDoc: "DOC.md", ExtraArgs: tt.extraArgs,
				runner: &mockCodexRunner{
					runFunc: func(_ context.Context, _ string, args ...string) (CodexStreams, func() error, error) {
						capturedArgs = args
						return mockStreams("", "result"), mockWait(), nil
					},
				},
			}
			require.NoError(t, e.Run(context.Background(), "prompt").Error)

			// Compare the complete invocation to pin unchanged platforms and phase modes,
			// and require the Windows override after every loopai setting but before extras.
			want := []string{"exec"}
			if !tt.forceReadOnly {
				want = append(want, "-c", "features.multi_agent=true",
					"-c", `agents.reviewer.description="general code review specialist; behavior driven by the task argument"`,
					"-c", `project_doc_fallback_filenames=["CLAUDE.md"]`)
			}
			sandbox := tt.sandbox
			if tt.forceReadOnly || sandbox == "" {
				sandbox = "read-only"
			}
			if sandbox == "danger-full-access" {
				want = append(want, "--dangerously-bypass-approvals-and-sandbox")
			}
			want = append(want, "--sandbox", sandbox, "-c", `model="test-model"`,
				"-c", "model_reasoning_effort=high", "-c", `project_doc="DOC.md"`)
			if tt.wantOverride {
				want = append(want, "-c", `windows.sandbox="unelevated"`)
			}
			want = append(want, tt.wantExtras...)
			assert.Equal(t, want, capturedArgs)
		})
	}
}

func TestCodexExecutor_Run_CustomSettings(t *testing.T) {
	var capturedCmd string
	var capturedArgs []string
	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, name string, args ...string) (CodexStreams, func() error, error) {
			capturedCmd = name
			capturedArgs = args
			return mockStreams("", "result"), mockWait(), nil
		},
	}
	e := &CodexExecutor{
		runner:          mock,
		Command:         "custom-codex",
		Model:           "gpt-4o",
		ReasoningEffort: "medium",
		TimeoutMs:       1000,
		Sandbox:         "off",
		ProjectDoc:      "/path/to/doc.md",
	}

	result := e.Run(context.Background(), "test")

	require.NoError(t, result.Error)
	assert.Equal(t, "custom-codex", capturedCmd)

	// verify custom settings
	assert.Equal(t, "exec", capturedArgs[0])
	assert.True(t, slices.Contains(capturedArgs, `model="gpt-4o"`), "expected model setting in args: %v", capturedArgs)

	argsStr := strings.Join(capturedArgs, " ")
	assert.Contains(t, argsStr, "model_reasoning_effort=medium")
	assert.NotContains(t, argsStr, "stream_idle_timeout_ms", "no custom provider in config.toml, so no timeout override")
	assert.Contains(t, argsStr, "--sandbox off")
	assert.Contains(t, argsStr, `project_doc="/path/to/doc.md"`)
	assert.NotContains(t, argsStr, "--dangerously-bypass-approvals-and-sandbox",
		"sandbox bypass must only fire for danger-full-access mode")

	// prompt must not appear in CLI args (passed via stdin to avoid Windows 8191-char limit)
	assert.NotContains(t, capturedArgs, "test", "prompt should be passed via stdin, not as CLI arg")
}

func TestCodexExecutor_shouldDisplay_headerBlock(t *testing.T) {
	// the startup banner (separators + workdir/model/session-id lines) is
	// intentionally suppressed to match claude executor and avoid repeating
	// the same config block per task/review iteration. only bold summaries
	// outside the header block flow through to OutputHandler.
	e := &CodexExecutor{}

	tests := []struct {
		name       string
		lines      []string
		wantHidden []string
	}{
		{
			name: "header block between separators suppressed",
			lines: []string{
				"--------",
				"OpenAI Codex v1.2.3",
				"model: gpt-5",
				"workdir: /tmp/test",
				"--------",
				"noise after header",
			},
			wantHidden: []string{"--------", "OpenAI Codex v1.2.3", "model: gpt-5", "workdir: /tmp/test", "noise after header"},
		},
		{
			name: "trailing separators also suppressed",
			lines: []string{
				"--------",
				"header content",
				"--------",
				"--------",
				"more content",
			},
			wantHidden: []string{"--------", "header content", "more content"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := &codexFilterState{}
			var shown []string
			for _, line := range tc.lines {
				if ok, out := e.shouldDisplay(line, state); ok {
					shown = append(shown, out)
				}
			}
			assert.Empty(t, shown, "header block must produce no displayed output")
			for _, notWant := range tc.wantHidden {
				assert.NotContains(t, shown, notWant, "expected hidden: %s", notWant)
			}
		})
	}
}

func TestCodexExecutor_shouldDisplay_stderrReasoningSuppressed(t *testing.T) {
	// stderr reasoning/bold lines are never forwarded — reasoning titles come from
	// the rollout instead (see formatRolloutEvent). this includes fully-bold skill
	// headers that codex echoes verbatim and that are shape-identical to real
	// reasoning titles ("**Detect stale base:**"), which a text-shape filter cannot
	// separate.
	e := &CodexExecutor{}

	tests := []struct {
		name  string
		line  string
		state *codexFilterState
	}{
		{"fully-bold reasoning-shaped title", "**Summary: Found issues**", &codexFilterState{headerCount: 2}},
		{"fully-bold before header ends", "**Progress...**", &codexFilterState{headerCount: 0}},
		{"non-bold noise", "Some random noise", &codexFilterState{headerCount: 2}},
		{"skill header fully bold with colon", "**Detect stale base:**", &codexFilterState{headerCount: 2}},
		{"skill header PR metadata", "**PR metadata**", &codexFilterState{headerCount: 2}},
		{"skill markdown bold-prefix + trailing", "**THINK HARD** about every review point:", &codexFilterState{headerCount: 2}},
		{"skill Problem line", "**Problem**: Silent failures, bugs go unnoticed", &codexFilterState{headerCount: 2}},
		{"raw skill heading echoed", "If current repo matches PR repo -> create worktree manually:", &codexFilterState{headerCount: 2}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ok, out := e.shouldDisplay(tc.line, tc.state)
			assert.False(t, ok, "stderr line must not be forwarded")
			assert.Empty(t, out)
		})
	}
}

func TestCodexExecutor_shouldDisplay_emptyAndWhitespace(t *testing.T) {
	e := &CodexExecutor{}
	state := &codexFilterState{headerCount: 1}

	tests := []struct {
		line   string
		wantOk bool
	}{
		{"", false},
		{"   ", false},
		{"\t", false},
		{"\n", false},
	}

	for i, tc := range tests {
		t.Run(fmt.Sprintf("whitespace_case_%d", i), func(t *testing.T) {
			ok, _ := e.shouldDisplay(tc.line, state)
			assert.Equal(t, tc.wantOk, ok)
		})
	}
}

func TestCodexExecutor_stripBold(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"no bold", "plain text", "plain text"},
		{"single bold", "**bold** text", "bold text"},
		{"multiple bold", "**one** and **two**", "one and two"},
		{"nested in text", "before **middle** after", "before middle after"},
		{"unclosed bold", "**unclosed text", "**unclosed text"},
		{"empty bold", "**** empty", " empty"},
	}

	e := &CodexExecutor{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := e.stripBold(tc.input)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCodexExecutor_Run_NoOutputHandler(t *testing.T) {
	// verify run works without output handler
	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams("**progress**", "actual output"), mockWait(), nil
		},
	}

	e := &CodexExecutor{runner: mock, OutputHandler: nil}
	result := e.Run(context.Background(), "analyze code")

	require.NoError(t, result.Error)
	assert.Equal(t, "actual output", result.Output)
}

func TestCodexExecutor_processStderr_contextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	// create a reader that provides one line, then context is canceled
	pr, pw := io.Pipe()

	go func() {
		_, _ = pw.Write([]byte("line 1\n"))
		cancel()
		_, _ = pw.Write([]byte("line 2\n"))
		pw.Close()
	}()

	e := &CodexExecutor{}
	res := e.processStderr(ctx, pr, stderrStreamOpts{})

	// should return context.Canceled or nil (depending on timing)
	if res.err != nil {
		assert.ErrorIs(t, res.err, context.Canceled)
	}
}

// TestRunnerOutputProcess is a subprocess fixture for the codex and custom runners.
func TestRunnerOutputProcess(t *testing.T) {
	if os.Getenv("LOOPAI_TEST_RUNNER_OUTPUT") != "1" {
		return
	}
	fmt.Println("hello")
	os.Exit(0)
}

func TestExecCodexRunner_Run(t *testing.T) {
	// test the real runner with a simple command
	runner := &execCodexRunner{}

	// use the test binary so no platform-specific shell executable is required.
	t.Setenv("LOOPAI_TEST_RUNNER_OUTPUT", "1")
	exe, err := os.Executable()
	require.NoError(t, err)
	streams, wait, err := runner.Run(context.Background(), exe, "-test.run=^TestRunnerOutputProcess$")

	require.NoError(t, err)
	require.NotNil(t, streams.Stdout)
	require.NotNil(t, streams.Stderr)
	require.NotNil(t, wait)

	// read stdout
	data, readErr := io.ReadAll(streams.Stdout)
	require.NoError(t, readErr)
	assert.Contains(t, string(data), "hello")

	// wait should complete successfully
	err = wait()
	require.NoError(t, err)
}

func TestExecCodexRunner_Run_Stdin(t *testing.T) {
	// test that stdin is piped to the child process (prompt via stdin for Windows compat)
	prompt := "hello from stdin"
	runner := &execCodexRunner{stdin: strings.NewReader(prompt)}

	// the helper echoes stdin without depending on a platform-specific cat command.
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	exe, err := os.Executable()
	require.NoError(t, err)
	streams, wait, err := runner.Run(context.Background(), exe, "-test.run=^TestHelperProcess$")

	require.NoError(t, err)
	require.NotNil(t, streams.Stdout)

	data, readErr := io.ReadAll(streams.Stdout)
	require.NoError(t, readErr)
	assert.Equal(t, prompt, string(data))

	err = wait()
	require.NoError(t, err)
}

func TestExecCodexRunner_Run_CommandNotFound(t *testing.T) {
	runner := &execCodexRunner{}

	// use a command that doesn't exist
	streams, wait, err := runner.Run(context.Background(), "nonexistent-command-12345")

	// should fail at start or wait
	if err != nil {
		assert.Contains(t, err.Error(), "start command")
	} else {
		// if start succeeded, wait should fail
		assert.NotNil(t, streams.Stdout)
		err = wait()
		assert.Error(t, err)
	}
}

func TestCodexExecutor_readStdout(t *testing.T) {
	e := &CodexExecutor{}

	content := "This is the stdout content\nWith multiple lines\n"
	result, err := e.readStdout(strings.NewReader(content))

	require.NoError(t, err)
	assert.Equal(t, content, result)
}

// failingReader is a reader that always returns an error.
type failingReader struct {
	err error
}

func (r *failingReader) Read(_ []byte) (int, error) {
	return 0, r.err
}

func TestCodexExecutor_processStderr_readError(t *testing.T) {
	e := &CodexExecutor{}
	errReader := &failingReader{err: errors.New("read failed")}

	res := e.processStderr(context.Background(), errReader, stderrStreamOpts{})

	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "read stderr")
}

func TestCodexExecutor_processStderr_lastLines(t *testing.T) {
	tests := []struct {
		name      string
		stderr    string
		wantLines []string
	}{
		{"more than 5 lines keeps last 5", "line1\nline2\nline3\nline4\nline5\nline6\nline7\n",
			[]string{"line3", "line4", "line5", "line6", "line7"}},
		{"fewer than 5 lines keeps all", "line1\nline2\n", []string{"line1", "line2"}},
		{"empty stderr", "", nil},
		{"long lines truncated to 256 runes", strings.Repeat("x", 500) + "\n",
			[]string{strings.Repeat("x", 256) + "..."}},
		{"preserves leading whitespace", "  indented line\n\t\ttabbed line\n",
			[]string{"  indented line", "\t\ttabbed line"}},
		{"truncates by runes not bytes", strings.Repeat("ж", 300) + "\n",
			[]string{strings.Repeat("ж", 256) + "..."}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := &CodexExecutor{}
			res := e.processStderr(context.Background(), strings.NewReader(tc.stderr), stderrStreamOpts{})
			require.NoError(t, res.err)
			assert.Equal(t, tc.wantLines, res.lastLines)
		})
	}
}

func TestCodexExecutor_readStdout_error(t *testing.T) {
	e := &CodexExecutor{}
	errReader := &failingReader{err: errors.New("read failed")}

	_, err := e.readStdout(errReader)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "read stdout")
}

func TestCodexExecutor_Run_ErrorPriority(t *testing.T) {
	// stderr error should take priority over wait error
	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return CodexStreams{
				Stderr: &failingReader{err: errors.New("stderr failed")},
				Stdout: strings.NewReader("output"),
			}, mockWaitError(errors.New("wait failed")), nil
		},
	}
	e := &CodexExecutor{runner: mock}

	result := e.Run(context.Background(), "test")

	require.Error(t, result.Error)
	assert.Contains(t, result.Error.Error(), "stderr")
}

func TestCodexExecutor_finalError(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name      string
		ctx       context.Context
		stderrRes stderrResult
		stdoutErr error
		waitErr   error
		wantNil   bool
		wantSubs  []string
	}{
		{name: "all nil", ctx: context.Background(), wantNil: true},
		{
			name:      "cancellation wins over closed stdout",
			ctx:       canceledCtx,
			stdoutErr: os.ErrClosed,
			waitErr:   errors.New("killed"),
			wantSubs:  []string{"context canceled"},
		},
		{
			name:      "cancellation wins over closed stderr",
			ctx:       canceledCtx,
			stderrRes: stderrResult{err: os.ErrClosed},
			wantSubs:  []string{"context canceled"},
		},
		{
			name:      "stderr error wins over stdout and wait",
			ctx:       context.Background(),
			stderrRes: stderrResult{err: errors.New("stderr boom")},
			stdoutErr: errors.New("stdout boom"),
			waitErr:   errors.New("wait boom"),
			wantSubs:  []string{"stderr boom"},
		},
		{
			name:      "canceled stderr error falls through to stdout error",
			ctx:       context.Background(),
			stderrRes: stderrResult{err: context.Canceled},
			stdoutErr: errors.New("stdout boom"),
			wantSubs:  []string{"stdout boom"},
		},
		{
			name:      "stdout error returned when no stderr error",
			ctx:       context.Background(),
			stdoutErr: errors.New("stdout boom"),
			wantSubs:  []string{"stdout boom"},
		},
		{
			name:     "wait error without stderr tail",
			ctx:      context.Background(),
			waitErr:  errors.New("exit status 1"),
			wantSubs: []string{"codex exited with error", "exit status 1"},
		},
		{
			name:      "wait error with stderr tail includes last lines",
			ctx:       context.Background(),
			stderrRes: stderrResult{lastLines: []string{"line a", "line b"}},
			waitErr:   errors.New("exit status 1"),
			wantSubs:  []string{"codex exited with error", "exit status 1", "stderr:", "line a", "line b"},
		},
		{
			name:     "wait error with canceled context reports context error",
			ctx:      canceledCtx,
			waitErr:  errors.New("killed"),
			wantSubs: []string{"context error"},
		},
	}

	e := &CodexExecutor{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := e.finalError(tc.ctx, tc.stderrRes, tc.stdoutErr, tc.waitErr)
			if tc.wantNil {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, sub := range tc.wantSubs {
				assert.Contains(t, err.Error(), sub)
			}
		})
	}
}

func TestCodexExecutor_processStderr_largeLines(t *testing.T) {
	// test that stderr lines of arbitrary length are handled without limit

	tests := []struct {
		name string
		size int
	}{
		{"100KB line", 100 * 1024},
		{"1MB line", 1024 * 1024},
		{"65MB line (exceeds old scanner limit)", 65 * 1024 * 1024},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.size >= 65*1024*1024 && testing.Short() {
				t.Skip("skipping 65MB allocation in short mode")
			}
			// a single very large stderr line must be read without a scanner-buffer
			// overflow. stderr display is header-only now, so the read is verified
			// through the error-context tail (which captures a truncated copy) rather
			// than the display path.
			largeContent := strings.Repeat("x", tc.size)
			stderr := largeContent + "\n"

			e := &CodexExecutor{}
			res := e.processStderr(context.Background(), strings.NewReader(stderr), stderrStreamOpts{})

			require.NoError(t, res.err, "should handle %d byte line without error", tc.size)
			require.Len(t, res.lastLines, 1, "the large line should reach the error-context tail")
			assert.True(t, strings.HasPrefix(res.lastLines[0], "xxxx"), "tail should hold the large line")
			assert.True(t, strings.HasSuffix(res.lastLines[0], "..."), "large line should be truncated in the tail")
		})
	}
}

func TestCodexExecutor_Run_largeOutput(t *testing.T) {
	// test end-to-end with large stderr and stdout: a huge stderr line must not
	// crash or truncate-error the run, and large stdout must be captured in full.
	// stderr reasoning/bold is no longer displayed, so only stdout capture and
	// clean completion are asserted.
	largeStderr := strings.Repeat("x", 200*1024) // 200KB
	largeStdout := strings.Repeat("y", 500*1024) // 500KB

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams(largeStderr+"\n", largeStdout), mockWait(), nil
		},
	}

	e := &CodexExecutor{runner: mock}
	result := e.Run(context.Background(), "test")

	require.NoError(t, result.Error)
	assert.Equal(t, largeStdout, result.Output, "stdout should be fully captured")
}

func TestCodexExecutor_Run_ErrorPattern(t *testing.T) {
	exitErr := errors.New("exit status 1")
	tests := []struct {
		name        string
		stdout      string
		patterns    []string
		waitErr     error
		wantError   bool
		wantPattern string
		wantHelpCmd string
		wantOutput  string
	}{
		{
			name: "no patterns configured, exit error only", stdout: "Rate limit exceeded",
			patterns: nil, waitErr: exitErr, wantOutput: "Rate limit exceeded",
			wantError: true,
		},
		{
			name: "pattern not matched, exit error only", stdout: "Analysis complete: no issues found",
			patterns: []string{"rate limit", "quota exceeded"}, waitErr: exitErr,
			wantOutput: "Analysis complete: no issues found", wantError: true,
		},
		{
			name: "pattern matched on non-zero exit", stdout: "Error: Rate limit exceeded, please try again later",
			patterns: []string{"rate limit"}, waitErr: exitErr, wantError: true,
			wantPattern: "rate limit", wantHelpCmd: "codex /status",
			wantOutput: "Error: Rate limit exceeded, please try again later",
		},
		{
			name: "case insensitive match", stdout: "QUOTA EXCEEDED for your account",
			patterns: []string{"quota exceeded"}, waitErr: exitErr, wantError: true,
			wantPattern: "quota exceeded", wantHelpCmd: "codex /status",
			wantOutput: "QUOTA EXCEEDED for your account",
		},
		{
			name: "first matching pattern returned", stdout: "rate limit and quota exceeded",
			patterns: []string{"rate limit", "quota exceeded"}, waitErr: exitErr, wantError: true,
			wantPattern: "rate limit", wantHelpCmd: "codex /status",
			wantOutput: "rate limit and quota exceeded",
		},
		{
			name: "pattern ignored on clean exit", stdout: "found Rate limit handling issue in code",
			patterns: []string{"rate limit"}, waitErr: nil,
			wantError: false, wantOutput: "found Rate limit handling issue in code",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			waitFn := mockWait()
			if tc.waitErr != nil {
				waitFn = mockWaitError(tc.waitErr)
			}
			mock := &mockCodexRunner{
				runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
					return mockStreams("", tc.stdout), waitFn, nil
				},
			}
			e := &CodexExecutor{
				runner:        mock,
				ErrorPatterns: tc.patterns,
			}

			result := e.Run(context.Background(), "analyze code")

			assert.Equal(t, tc.wantOutput, result.Output)
			assert.Empty(t, result.DiagnosticText,
				"Claude diagnostic provenance must not change Codex result semantics")

			if tc.wantError {
				require.Error(t, result.Error)
				if tc.wantPattern != "" {
					var patternErr *PatternMatchError
					require.ErrorAs(t, result.Error, &patternErr)
					assert.Equal(t, tc.wantPattern, patternErr.Pattern)
					assert.Equal(t, tc.wantHelpCmd, patternErr.HelpCmd)
				}
			} else {
				require.NoError(t, result.Error)
			}
		})
	}
}

func TestCodexExecutor_Run_ErrorPattern_WithSignal(t *testing.T) {
	// error pattern should still be detected even when output contains a signal (non-zero exit)
	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			stdout := "Rate limit exceeded <<<RALPHEX:CODEX_REVIEW_DONE>>>"
			return mockStreams("", stdout), mockWaitError(errors.New("exit status 1")), nil
		},
	}
	e := &CodexExecutor{
		runner:        mock,
		ErrorPatterns: []string{"rate limit"},
	}

	result := e.Run(context.Background(), "analyze code")

	// should have error due to pattern match
	require.Error(t, result.Error)
	var patternErr *PatternMatchError
	require.ErrorAs(t, result.Error, &patternErr)
	assert.Equal(t, "rate limit", patternErr.Pattern)
	assert.Equal(t, "codex /status", patternErr.HelpCmd)

	// should preserve output and signal
	assert.Contains(t, result.Output, "Rate limit exceeded")
	assert.Equal(t, "<<<RALPHEX:CODEX_REVIEW_DONE>>>", result.Signal)
}

func TestCodexExecutor_Run_LimitPattern(t *testing.T) {
	exitErr := errors.New("exit status 1")
	tests := []struct {
		name        string
		stdout      string
		limitPat    []string
		errorPat    []string
		waitErr     error
		wantLimit   bool
		wantError   bool
		wantPattern string
	}{
		{
			name: "limit pattern matched", stdout: "Rate limit exceeded",
			limitPat: []string{"rate limit"}, errorPat: nil, waitErr: exitErr,
			wantLimit: true, wantPattern: "rate limit",
		},
		{
			name: "limit takes precedence over error", stdout: "Rate limit exceeded",
			limitPat: []string{"rate limit"}, errorPat: []string{"rate limit"}, waitErr: exitErr,
			wantLimit: true, wantPattern: "rate limit",
		},
		{
			name: "error pattern when limit does not match", stdout: "quota exceeded for account",
			limitPat: []string{"rate limit"}, errorPat: []string{"quota exceeded"}, waitErr: exitErr,
			wantError: true, wantPattern: "quota exceeded",
		},
		{
			name: "no pattern match, exit error only", stdout: "Analysis complete",
			limitPat: []string{"rate limit"}, errorPat: []string{"quota exceeded"}, waitErr: exitErr,
			wantError: true, // error from exit code, not pattern
		},
		{
			name: "patterns ignored on clean exit", stdout: "Rate limit handling code reviewed",
			limitPat: []string{"rate limit"}, errorPat: []string{"quota exceeded"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			waitFn := mockWait()
			if tc.waitErr != nil {
				waitFn = mockWaitError(tc.waitErr)
			}
			mock := &mockCodexRunner{
				runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
					return mockStreams("", tc.stdout), waitFn, nil
				},
			}
			e := &CodexExecutor{
				runner:        mock,
				LimitPatterns: tc.limitPat,
				ErrorPatterns: tc.errorPat,
			}

			result := e.Run(context.Background(), "analyze code")

			switch {
			case tc.wantLimit:
				require.Error(t, result.Error)
				var limitErr *LimitPatternError
				require.ErrorAs(t, result.Error, &limitErr)
				assert.Equal(t, tc.wantPattern, limitErr.Pattern)
				assert.Equal(t, "codex /status", limitErr.HelpCmd)
			case tc.wantError:
				require.Error(t, result.Error)
				if tc.wantPattern != "" {
					var patternErr *PatternMatchError
					require.ErrorAs(t, result.Error, &patternErr)
					assert.Equal(t, tc.wantPattern, patternErr.Pattern)
				}
			default:
				require.NoError(t, result.Error)
			}
		})
	}
}

func TestCodexExecutor_Run_LimitPattern_ContextCanceled(t *testing.T) {
	// context cancellation must not be masked by pattern matching
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams("", "Rate limit exceeded"), mockWaitError(context.Canceled), nil
		},
	}
	e := &CodexExecutor{
		runner:        mock,
		LimitPatterns: []string{"rate limit"},
		ErrorPatterns: []string{"rate limit"},
	}

	result := e.Run(ctx, "analyze code")

	require.ErrorIs(t, result.Error, context.Canceled, "cancellation must not be masked by pattern match")
	var limitErr *LimitPatternError
	assert.NotErrorAs(t, result.Error, &limitErr, "should not return LimitPatternError on cancellation")
	var patternErr *PatternMatchError
	assert.NotErrorAs(t, result.Error, &patternErr, "should not return PatternMatchError on cancellation")
}

func TestCodexExecutor_Run_LimitPattern_StderrMatch(t *testing.T) {
	// codex emits OpenAI/ChatGPT plan-quota errors to stderr while stdout is empty.
	// pattern check must scan stderr too, otherwise --wait can never fire.
	exitErr := errors.New("exit status 1")
	stderr := "--------\nworkdir: /tmp/test\n--------\nworking...\n" +
		"ERROR: You've hit your usage limit. Upgrade to Pro to purchase more credits.\n"

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams(stderr, ""), mockWaitError(exitErr), nil
		},
	}
	e := &CodexExecutor{
		runner:        mock,
		LimitPatterns: []string{"You've hit your usage limit"},
	}

	result := e.Run(context.Background(), "analyze code")

	require.Error(t, result.Error)
	var limitErr *LimitPatternError
	require.ErrorAs(t, result.Error, &limitErr, "limit message in stderr must be detected")
	assert.Equal(t, "You've hit your usage limit", limitErr.Pattern)
	assert.Equal(t, "codex /status", limitErr.HelpCmd)
	assert.Empty(t, result.Output, "stderr-only match must not leak stderr content into Result.Output")
}

func TestCodexExecutor_Run_LimitPattern_SpendCap(t *testing.T) {
	// observed 2026-09-13: a workspace spend cap ends the session with this stderr and no
	// stdout. the line carries codex's ERROR: prefix, so the gate admits it, and the default
	// codex_limit_patterns list must name it, otherwise the run fails instead of waiting.
	exitErr := errors.New("exit status 1")
	stderr := "hook: UserPromptSubmit Completed\nhook: UserPromptSubmit Completed\n" +
		"ERROR: You hit your spend cap set by the owner of your workspace. Ask an owner to increase your spend cap to continue.\n" +
		"ERROR: You hit your spend cap set by the owner of your workspace. Ask an owner to increase your spend cap to continue.\n"

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams(stderr, ""), mockWaitError(exitErr), nil
		},
	}
	e := &CodexExecutor{
		runner: mock,
		LimitPatterns: []string{"Rate limit exceeded", "rate limit reached", "429 Too Many Requests", "quota exceeded",
			"insufficient_quota", "You've hit your usage limit", "is at capacity", "You hit your spend cap"},
	}

	result := e.Run(context.Background(), "evaluate findings")

	var limitErr *LimitPatternError
	require.ErrorAs(t, result.Error, &limitErr, "spend cap must be a waitable limit, not a hard failure")
	assert.Equal(t, "You hit your spend cap", limitErr.Pattern)
}

func TestCodexExecutor_Run_ErrorPattern_StderrMatch(t *testing.T) {
	// error pattern that appears only in stderr (e.g., auth failures) must be detected
	exitErr := errors.New("exit status 1")
	stderr := "--------\nworkdir: /tmp/test\n--------\n" +
		"Error: authentication failed, please log in again"

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams(stderr, ""), mockWaitError(exitErr), nil
		},
	}
	e := &CodexExecutor{
		runner:        mock,
		ErrorPatterns: []string{"authentication failed"},
	}

	result := e.Run(context.Background(), "analyze code")

	require.Error(t, result.Error)
	var patternErr *PatternMatchError
	require.ErrorAs(t, result.Error, &patternErr, "error pattern in stderr must be detected")
	assert.Equal(t, "authentication failed", patternErr.Pattern)
	assert.Empty(t, result.Output, "stderr-only match must not leak stderr content into Result.Output")
}

func TestCodexExecutor_Run_LimitPattern_StderrIgnoredOnCleanExit(t *testing.T) {
	// stderr containing the pattern must be ignored when codex exits cleanly,
	// to avoid false positives from analysis text that mentions limit phrases.
	// the stderr line below would be matched on a non-zero exit (verified by
	// TestCodexExecutor_Run_LimitPattern_StderrMatch), so a clean-exit pass here
	// proves the guard at codex.go gates pattern detection on finalErr != nil.
	stderr := "--------\nworkdir: /tmp/test\n--------\n" +
		"ERROR: You've hit your usage limit (in code under review)\n"

	tests := []struct {
		name          string
		limitPat      []string
		errorPat      []string
		stdoutContent string
	}{
		{name: "limit pattern only", limitPat: []string{"You've hit your usage limit"}, stdoutContent: "Analysis complete"},
		{name: "error pattern only", errorPat: []string{"You've hit your usage limit"}, stdoutContent: "Analysis complete"},
		{name: "both patterns", limitPat: []string{"You've hit your usage limit"}, errorPat: []string{"You've hit your usage limit"}, stdoutContent: "Analysis complete"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := &mockCodexRunner{
				runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
					return mockStreams(stderr, tc.stdoutContent), mockWait(), nil
				},
			}
			e := &CodexExecutor{
				runner:        mock,
				LimitPatterns: tc.limitPat,
				ErrorPatterns: tc.errorPat,
			}

			result := e.Run(context.Background(), "analyze code")
			require.NoError(t, result.Error, "patterns in stderr must not trigger on clean exit")
		})
	}
}

func TestCodexExecutor_Run_LimitPattern_EvictionResistant(t *testing.T) {
	// the limit message followed by many trailing stderr lines must still be
	// detected: pattern scanning is live (per-line) so the 5-line tail buffer
	// used for human-readable error context cannot evict the match.
	exitErr := errors.New("exit status 1")
	var sb strings.Builder
	sb.WriteString("--------\nworkdir: /tmp/test\n--------\n")
	sb.WriteString("ERROR: You've hit your usage limit. Upgrade to Pro.\n")
	for i := range 20 {
		fmt.Fprintf(&sb, "trailing chatter line %d\n", i)
	}

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams(sb.String(), ""), mockWaitError(exitErr), nil
		},
	}
	e := &CodexExecutor{
		runner:        mock,
		LimitPatterns: []string{"You've hit your usage limit"},
	}

	result := e.Run(context.Background(), "analyze code")

	require.Error(t, result.Error)
	var limitErr *LimitPatternError
	require.ErrorAs(t, result.Error, &limitErr,
		"limit message must survive eviction by trailing stderr chatter (live per-line scan)")
	assert.Equal(t, "You've hit your usage limit", limitErr.Pattern)
}

func TestCodexExecutor_Run_LimitPattern_TruncationResistant(t *testing.T) {
	// a single stderr error line longer than the 256-rune cap used for
	// error-context truncation must still be matched: pattern scanning runs
	// on the raw, untruncated line before tail capture/truncation.
	exitErr := errors.New("exit status 1")
	padding := strings.Repeat("x", 300)
	stderr := "--------\nworkdir: /tmp/test\n--------\n" +
		"ERROR: " + padding + " You've hit your usage limit\n"

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams(stderr, ""), mockWaitError(exitErr), nil
		},
	}
	e := &CodexExecutor{
		runner:        mock,
		LimitPatterns: []string{"You've hit your usage limit"},
	}

	result := e.Run(context.Background(), "analyze code")

	require.Error(t, result.Error)
	var limitErr *LimitPatternError
	require.ErrorAs(t, result.Error, &limitErr,
		"limit message past the 256-rune line cap must still be detected (scan before truncation)")
	assert.Equal(t, "You've hit your usage limit", limitErr.Pattern)
}

func TestCodexExecutor_Run_StderrChatterIgnoredWithoutErrorPrefix(t *testing.T) {
	// progress chatter on stderr (header banners, bold summaries, model thinking)
	// must NOT trigger pattern matches even when it contains the configured pattern
	// strings — only CLI-error-prefixed lines are scanned. with empty stdout this
	// test exercises the gate in isolation: removing isCodexErrorLine would make
	// stderr.limitMatch / stderr.errorMatch fire and the assertion would fail.
	exitErr := errors.New("exit status 1")
	stderr := "--------\nworkdir: /tmp/test\n--------\n" +
		"**Reviewing rate limit handling code...**\n" +
		"the code mentions quota exceeded behavior in passing\n"

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams(stderr, ""), mockWaitError(exitErr), nil
		},
	}
	e := &CodexExecutor{
		runner:        mock,
		LimitPatterns: []string{"rate limit"},
		ErrorPatterns: []string{"quota exceeded"},
	}

	result := e.Run(context.Background(), "analyze code")

	require.Error(t, result.Error, "non-zero exit must surface")
	// neither stderr line has an error/fatal/panic prefix, so the gate must
	// suppress both pattern matches; the surviving error is the wrapped wait error.
	var limitErr *LimitPatternError
	require.NotErrorAs(t, result.Error, &limitErr,
		"stderr chatter without error prefix must not produce LimitPatternError")
	var patternErr *PatternMatchError
	require.NotErrorAs(t, result.Error, &patternErr,
		"stderr chatter without error prefix must not produce PatternMatchError")
	assert.Contains(t, result.Error.Error(), "codex exited with error")
}

func TestCodexExecutor_Run_StdoutLimitBeatsStderrChatter(t *testing.T) {
	// when stdout has an authoritative LimitPattern match AND stderr has chatter
	// that mentions the same pattern (no error prefix), stdout wins — and the
	// stderr chatter contributes nothing because the gate suppresses it.
	exitErr := errors.New("exit status 1")
	stderr := "--------\nworkdir: /tmp/test\n--------\n" +
		"**Reviewing rate limit handling code...**\n"
	stdout := "Rate limit detected in handler.go:42\n<<<RALPHEX:CODEX_REVIEW_DONE>>>"

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams(stderr, stdout), mockWaitError(exitErr), nil
		},
	}
	e := &CodexExecutor{
		runner:        mock,
		LimitPatterns: []string{"rate limit"},
	}

	result := e.Run(context.Background(), "analyze code")

	require.Error(t, result.Error)
	var limitErr *LimitPatternError
	require.ErrorAs(t, result.Error, &limitErr,
		"stdout LimitPattern must match — stderr chatter is suppressed by the gate")
	assert.Equal(t, "rate limit", limitErr.Pattern)
}

func TestCodexExecutor_Run_StderrLimitBeatsStdoutError(t *testing.T) {
	// when stderr has a CLI-error-prefixed limit match (real quota diagnostic) AND
	// stdout matches a configured ErrorPattern, stderr limit must win — otherwise a
	// real OpenAI quota hit gets downgraded to a non-retryable PatternMatchError and
	// --wait can never retry. the prefix gate in processStderr already prevents
	// benign stderr text from firing, so a stderr.limitMatch is trustworthy.
	exitErr := errors.New("exit status 1")
	stderr := "ERROR: You've hit your usage limit\n" // real CLI quota diagnostic
	stdout := "Authentication failed for user\n"     // partial response with ErrorPattern hit

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams(stderr, stdout), mockWaitError(exitErr), nil
		},
	}
	e := &CodexExecutor{
		runner:        mock,
		LimitPatterns: []string{"You've hit your usage limit"},
		ErrorPatterns: []string{"Authentication failed"},
	}

	result := e.Run(context.Background(), "analyze code")

	require.Error(t, result.Error)
	var limitErr *LimitPatternError
	require.ErrorAs(t, result.Error, &limitErr,
		"stderr limit (CLI quota diagnostic) must trump stdout error pattern so --wait can retry")
	assert.Equal(t, "You've hit your usage limit", limitErr.Pattern)
	var patternErr *PatternMatchError
	assert.NotErrorAs(t, result.Error, &patternErr,
		"must not downgrade to PatternMatchError when a real stderr quota diagnostic fires")
}

func TestCodexExecutor_Run_StdoutLimitBeatsStderrError(t *testing.T) {
	// stdout limit match (intentional, in actual response) trumps stderr error match.
	// limit-class wins across both sources before any error-class match, but within
	// the same class stdout wins over stderr.
	exitErr := errors.New("exit status 1")
	stderr := "ERROR: server error during request\n"
	stdout := "ratelimit detected in handler\n"

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams(stderr, stdout), mockWaitError(exitErr), nil
		},
	}
	e := &CodexExecutor{
		runner:        mock,
		LimitPatterns: []string{"ratelimit"},
		ErrorPatterns: []string{"server error"},
	}

	result := e.Run(context.Background(), "analyze code")

	require.Error(t, result.Error)
	var limitErr *LimitPatternError
	require.ErrorAs(t, result.Error, &limitErr,
		"stdout limit pattern must beat stderr error pattern (limit class wins, stdout source wins within class)")
	assert.Equal(t, "ratelimit", limitErr.Pattern)
}

func TestCodexExecutor_Run_LimitPattern_StderrPriority(t *testing.T) {
	// when both limit and error patterns match on stderr, limit must win
	exitErr := errors.New("exit status 1")
	stderr := "--------\nworkdir: /tmp/test\n--------\n" +
		"ERROR: rate limit + quota exceeded\n"

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams(stderr, ""), mockWaitError(exitErr), nil
		},
	}
	e := &CodexExecutor{
		runner:        mock,
		LimitPatterns: []string{"rate limit"},
		ErrorPatterns: []string{"quota exceeded"},
	}

	result := e.Run(context.Background(), "analyze code")

	require.Error(t, result.Error)
	var limitErr *LimitPatternError
	require.ErrorAs(t, result.Error, &limitErr, "limit pattern must take priority over error pattern on stderr path")
	assert.Equal(t, "rate limit", limitErr.Pattern)
}

func TestCodexExecutor_Run_LimitPattern_StderrCancellation(t *testing.T) {
	// context cancellation must not be masked by a stderr-only pattern match
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	stderr := "ERROR: You've hit your usage limit\n"

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams(stderr, ""), mockWaitError(context.Canceled), nil
		},
	}
	e := &CodexExecutor{
		runner:        mock,
		LimitPatterns: []string{"You've hit your usage limit"},
		ErrorPatterns: []string{"You've hit your usage limit"},
	}

	result := e.Run(ctx, "analyze code")

	require.ErrorIs(t, result.Error, context.Canceled, "cancellation must not be masked by stderr pattern match")
	var limitErr *LimitPatternError
	assert.NotErrorAs(t, result.Error, &limitErr)
	var patternErr *PatternMatchError
	assert.NotErrorAs(t, result.Error, &patternErr)
}

func TestIsCodexErrorLine(t *testing.T) {
	tests := []struct {
		name string
		line string
		want bool
	}{
		{"ERROR prefix", "ERROR: You've hit your usage limit", true},
		{"Error prefix mixed case", "Error: authentication failed", true},
		{"error prefix lower", "error: something went wrong", true},
		{"FATAL prefix", "FATAL: cannot continue", true},
		{"panic prefix", "panic: nil pointer", true},
		{"leading whitespace then ERROR", "  ERROR: indented", true},
		{"empty", "", false},
		{"whitespace only", "   ", false},
		{"bold summary", "**Reviewing rate limit handling**", false},
		{"separator", "--------", false},
		{"prose mentioning error", "the code logs an error: foo", false},
		{"prose mentioning rate limit", "rate limit handling looks fine", false},
		{"header", "workdir: /tmp/test", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isCodexErrorLine(tc.line))
		})
	}
}

func TestCodexExecutor_configOverrides(t *testing.T) {
	reviewerDesc := fmt.Sprintf("agents.%s.description=%q", CodexReviewerAgentName, codexReviewerDescription)
	const fallbackArg = `project_doc_fallback_filenames=["CLAUDE.md"]`

	tests := []struct {
		name string
		exec *CodexExecutor
		want []string
	}{
		{
			name: "no flags produce no overrides",
			exec: &CodexExecutor{},
			want: nil,
		},
		{
			name: "MultiAgent only adds feature flag and reviewer registration",
			exec: &CodexExecutor{MultiAgent: true},
			want: []string{"-c", "features.multi_agent=true", "-c", reviewerDesc},
		},
		{
			name: "PassClaudeMd only adds project_doc_fallback_filenames",
			exec: &CodexExecutor{PassClaudeMd: true},
			want: []string{"-c", fallbackArg},
		},
		{
			name: "both flags emit all overrides with multi-agent first",
			exec: &CodexExecutor{MultiAgent: true, PassClaudeMd: true},
			want: []string{"-c", "features.multi_agent=true", "-c", reviewerDesc, "-c", fallbackArg},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.exec.configOverrides())
		})
	}
}

func TestCodexExecutor_configOverrides_reviewerPairsWithMultiAgent(t *testing.T) {
	// agent registration is meaningless without features.multi_agent=true,
	// so PassClaudeMd alone must NOT emit any agents.reviewer override.
	e := CodexExecutor{PassClaudeMd: true}
	args := e.configOverrides()
	joined := strings.Join(args, " ")
	assert.NotContains(t, joined, "agents.reviewer", "reviewer agent must only be registered alongside multi_agent")
	assert.NotContains(t, joined, "features.multi_agent", "multi_agent flag must not appear when only fallback is set")
}

func TestCodexExecutor_Run_SplicesMultiAgentArgs(t *testing.T) {
	var capturedArgs []string
	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, args ...string) (CodexStreams, func() error, error) {
			capturedArgs = args
			return mockStreams("", "result"), mockWait(), nil
		},
	}
	e := &CodexExecutor{runner: mock, MultiAgent: true}

	result := e.Run(context.Background(), "test prompt")
	require.NoError(t, result.Error)

	require.NotEmpty(t, capturedArgs)
	assert.Equal(t, "exec", capturedArgs[0], "exec must be first arg")
	// multi-agent overrides splice right after exec, before --sandbox
	require.GreaterOrEqual(t, len(capturedArgs), 5)
	assert.Equal(t, "-c", capturedArgs[1])
	assert.Equal(t, "features.multi_agent=true", capturedArgs[2])
	assert.Equal(t, "-c", capturedArgs[3])
	expectedReviewerDesc := fmt.Sprintf("agents.%s.description=%q", CodexReviewerAgentName, codexReviewerDescription)
	assert.Equal(t, expectedReviewerDesc, capturedArgs[4], "exact reviewer description literal")
	assert.Contains(t, strings.Join(capturedArgs, " "), "--sandbox read-only", "default sandbox still emitted")
}

func TestCodexExecutor_Run_SplicesFallbackArgs(t *testing.T) {
	var capturedArgs []string
	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, args ...string) (CodexStreams, func() error, error) {
			capturedArgs = args
			return mockStreams("", "result"), mockWait(), nil
		},
	}
	e := &CodexExecutor{runner: mock, PassClaudeMd: true}

	result := e.Run(context.Background(), "test prompt")
	require.NoError(t, result.Error)

	argsStr := strings.Join(capturedArgs, " ")
	assert.Contains(t, argsStr, `project_doc_fallback_filenames=["CLAUDE.md"]`)
	assert.NotContains(t, argsStr, "features.multi_agent", "no multi_agent flag when only fallback is set")
}

func TestCodexExecutor_Run_NoOverridesByDefault(t *testing.T) {
	var capturedArgs []string
	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, args ...string) (CodexStreams, func() error, error) {
			capturedArgs = args
			return mockStreams("", "result"), mockWait(), nil
		},
	}
	e := &CodexExecutor{runner: mock}

	result := e.Run(context.Background(), "test prompt")
	require.NoError(t, result.Error)

	argsStr := strings.Join(capturedArgs, " ")
	assert.NotContains(t, argsStr, "features.multi_agent")
	assert.NotContains(t, argsStr, "agents.reviewer")
	assert.NotContains(t, argsStr, "project_doc_fallback_filenames")
}

func TestCodexExecutor_Run_IdleTimeoutFires(t *testing.T) {
	// idle timeout fires when stderr emits one line then goes silent and stdout produces no further output
	stderrPipeR, stderrPipeW := io.Pipe()
	stdoutPipeR, stdoutPipeW := io.Pipe()

	mock := &mockCodexRunner{
		runFunc: func(ctx context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			go func() {
				defer stderrPipeW.Close()
				defer stdoutPipeW.Close()
				_, _ = stderrPipeW.Write([]byte("--------\nworking...\n"))
				<-ctx.Done() // wait for idle timeout to cancel context
			}()
			return CodexStreams{Stderr: stderrPipeR, Stdout: stdoutPipeR}, func() error {
				<-ctx.Done()
				return errors.New("signal: killed")
			}, nil
		},
	}

	e := &CodexExecutor{runner: mock, IdleTimeout: 100 * time.Millisecond}
	result := e.Run(context.Background(), "analyze code")

	require.NoError(t, result.Error, "idle timeout should not produce an error")
	assert.True(t, result.IdleTimedOut, "IdleTimedOut should be set when idle timeout fires")
}

func TestCodexExecutor_Run_IdleTimeoutResetsOnStderrLines(t *testing.T) {
	stderrPipeR, stderrPipeW := io.Pipe()

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			go func() {
				defer stderrPipeW.Close()
				for range 5 {
					_, _ = stderrPipeW.Write([]byte("--------\n"))
					time.Sleep(50 * time.Millisecond)
				}
			}()
			return CodexStreams{Stderr: stderrPipeR, Stdout: strings.NewReader("final answer")},
				func() error { return nil }, nil
		},
	}

	// 10x margin between writer sleep (50ms) and IdleTimeout (500ms): tight 2x margins
	// cause spurious "idle timed out" failures on loaded CI runners.
	e := &CodexExecutor{runner: mock, IdleTimeout: 500 * time.Millisecond}
	result := e.Run(context.Background(), "analyze code")

	require.NoError(t, result.Error)
	assert.False(t, result.IdleTimedOut, "IdleTimedOut should be false when stderr keeps emitting")
	assert.Equal(t, "final answer", result.Output)
}

func TestCodexExecutor_Run_IdleTimeoutResetsOnStdoutChunks(t *testing.T) {
	stdoutPipeR, stdoutPipeW := io.Pipe()
	done := make(chan struct{})

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			go func() {
				defer close(done)
				defer stdoutPipeW.Close()
				for _, chunk := range []string{"one", " two", " three", " four"} {
					_, _ = stdoutPipeW.Write([]byte(chunk))
					time.Sleep(50 * time.Millisecond)
				}
			}()
			return CodexStreams{Stderr: strings.NewReader(""), Stdout: stdoutPipeR}, func() error {
				<-done
				return nil
			}, nil
		},
	}

	// 10x margin between writer sleep (50ms) and IdleTimeout (500ms): tight 2x margins
	// cause spurious "idle timed out" failures on loaded CI runners.
	e := &CodexExecutor{runner: mock, IdleTimeout: 500 * time.Millisecond}
	result := e.Run(context.Background(), "analyze code")

	require.NoError(t, result.Error)
	assert.False(t, result.IdleTimedOut, "IdleTimedOut should be false when stdout keeps emitting")
	assert.Equal(t, "one two three four", result.Output)
}

func TestCodexExecutor_Run_IdleTimeoutDisabledWhenZero(t *testing.T) {
	// default behavior: IdleTimeout=0 means no idle timeout, runs normally
	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams("", "done"), mockWait(), nil
		},
	}
	e := &CodexExecutor{runner: mock} // IdleTimeout is zero (default)

	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error)
	assert.Equal(t, "done", result.Output)
	assert.Zero(t, e.IdleTimeout)
	assert.False(t, result.IdleTimedOut, "IdleTimedOut should be false when idle timeout is disabled")
}

func TestCodexExecutor_Run_IdleTimeoutDetectsLimitPattern(t *testing.T) {
	// when idle timeout fires after a stderr quota diagnostic, the limit pattern
	// must be detected so runWithLimitRetry can wait-and-retry.
	stderrPipeR, stderrPipeW := io.Pipe()

	mock := &mockCodexRunner{
		runFunc: func(ctx context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			go func() {
				defer stderrPipeW.Close()
				_, _ = stderrPipeW.Write([]byte("ERROR: You've hit your usage limit\n"))
				<-ctx.Done()
			}()
			return CodexStreams{Stderr: stderrPipeR, Stdout: strings.NewReader("")}, func() error {
				<-ctx.Done()
				return errors.New("signal: killed")
			}, nil
		},
	}

	e := &CodexExecutor{
		runner:        mock,
		IdleTimeout:   100 * time.Millisecond,
		LimitPatterns: []string{"You've hit your usage limit"},
	}
	result := e.Run(context.Background(), "analyze code")

	var limitErr *LimitPatternError
	require.ErrorAs(t, result.Error, &limitErr, "should return LimitPatternError")
	assert.Equal(t, "You've hit your usage limit", limitErr.Pattern)
	assert.Equal(t, "codex /status", limitErr.HelpCmd)
	assert.False(t, result.IdleTimedOut, "IdleTimedOut should not be set when pattern matched")
}

func TestCodexExecutor_Run_NoFalsePositiveOnLongStreamingOutput(t *testing.T) {
	// regression: long streaming codex output that mentions rate-limit phrases in
	// reasoning text (without the error:/fatal:/panic: prefix) must NOT trigger
	// a pattern match. the isCodexErrorLine gate in scanLineForPatterns enforces
	// this, but verify it still holds across many lines of streaming output.
	stderrLines := make([]string, 0, 3+200*2)
	stderrLines = append(stderrLines, "--------", "workdir: /tmp/test", "--------")
	// 200 lines of progress chatter that legitimately mention "rate limit" in code-review reasoning
	for i := range 200 {
		stderrLines = append(stderrLines,
			fmt.Sprintf("**Reviewing rate limit handler at line %d**", i),
			fmt.Sprintf("checking whether quota exceeded path is reachable from handler %d", i),
		)
	}
	stderr := strings.Join(stderrLines, "\n") + "\n"
	stdout := "Analysis complete: no real rate-limit hits.\n"

	mock := &mockCodexRunner{
		runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			return mockStreams(stderr, stdout), mockWait(), nil
		},
	}
	e := &CodexExecutor{
		runner:        mock,
		LimitPatterns: []string{"rate limit", "quota exceeded"},
		ErrorPatterns: []string{"rate limit", "quota exceeded"},
	}

	result := e.Run(context.Background(), "review code")

	require.NoError(t, result.Error,
		"non-prefixed stderr chatter mentioning rate-limit phrases must not trigger pattern match")
	var limitErr *LimitPatternError
	assert.NotErrorAs(t, result.Error, &limitErr)
	var patternErr *PatternMatchError
	assert.NotErrorAs(t, result.Error, &patternErr)
	assert.Contains(t, result.Output, "Analysis complete")
}

func TestTouchReader_Read(t *testing.T) {
	t.Run("non-empty read calls touch", func(t *testing.T) {
		var touched int
		r := &touchReader{r: strings.NewReader("hello"), touch: func() { touched++ }}
		buf := make([]byte, 5)
		n, err := r.Read(buf)
		require.NoError(t, err)
		assert.Equal(t, 5, n)
		assert.Equal(t, 1, touched, "touch must be called once for a non-empty read")
	})

	t.Run("zero-byte read does not call touch", func(t *testing.T) {
		// EOF on an empty reader returns (0, io.EOF); touch must not fire
		var touched int
		r := &touchReader{r: strings.NewReader(""), touch: func() { touched++ }}
		buf := make([]byte, 8)
		n, err := r.Read(buf)
		require.ErrorIs(t, err, io.EOF)
		assert.Zero(t, n)
		assert.Zero(t, touched, "touch must NOT be called when n == 0")
	})

	t.Run("error after partial read still calls touch", func(t *testing.T) {
		// io.MultiReader returns partial then EOF; touch must fire for the partial read
		var touched int
		r := &touchReader{r: strings.NewReader("ab"), touch: func() { touched++ }}
		buf := make([]byte, 4)
		n, _ := r.Read(buf)
		assert.Equal(t, 2, n)
		assert.Equal(t, 1, touched, "non-zero n must trigger touch even when accompanied by error")
	})

	t.Run("nil touch is safe", func(t *testing.T) {
		r := &touchReader{r: strings.NewReader("data"), touch: nil}
		buf := make([]byte, 4)
		n, err := r.Read(buf)
		require.NoError(t, err)
		assert.Equal(t, 4, n)
	})
}

func TestCodexExecutor_extractSessionID(t *testing.T) {
	e := &CodexExecutor{}
	tests := []struct {
		name string
		line string
		want string
	}{
		{name: "header line", line: "[26-05-18 10:40:06] session id: 019e3bbe-9788-79f1-b668-6c5790788775", want: "019e3bbe-9788-79f1-b668-6c5790788775"},
		{name: "bare prefix", line: "session id: 019e3bbe-9788-79f1-b668-6c5790788775", want: "019e3bbe-9788-79f1-b668-6c5790788775"},
		{name: "uppercase Session ID", line: "Session ID: 019E3BBE-9788-79F1-B668-6C5790788775", want: "019E3BBE-9788-79F1-B668-6C5790788775"},
		{name: "no match", line: "[26-05-18 10:40:06] model: gpt-5.5", want: ""},
		{name: "malformed uuid", line: "session id: not-a-uuid", want: ""},
		{name: "empty", line: "", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, e.extractSessionID(tc.line))
		})
	}
}

func TestCodexExecutor_processRolloutLine_Rendering(t *testing.T) {
	tests := []struct {
		name   string
		line   string
		render bool
		want   string
	}{
		{
			name:   "assistant message renders text",
			line:   `{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello world"}]}}`,
			render: true,
			want:   "hello world",
		},
		{
			name:   "child assistant message is suppressed",
			line:   `{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"child reply"}]}}`,
			render: false,
			want:   "",
		},
		{
			name: "user message dropped",
			line: `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"output_text","text":"prompt body"}]}}`,
			want: "",
		},
		{
			name:   "assistant multi-block joins with newline",
			line:   `{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"first"},{"type":"output_text","text":"second"}]}}`,
			render: true,
			want:   "first\nsecond",
		},
		{
			name: "exec_command skipped",
			line: `{"type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"git status --short\"}"}}`,
			want: "",
		},
		{
			name: "spawn_agent skipped",
			line: `{"type":"response_item","payload":{"type":"function_call","name":"spawn_agent","arguments":"{\"agent_type\":\"reviewer\",\"message\":\"qa-expert: review the diff\"}"}}`,
			want: "",
		},
		{
			name:   "reasoning summary renders stripped title",
			render: true,
			line:   `{"type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"**Inspecting diff and go.mod changes**"}]}}`,
			want:   "Inspecting diff and go.mod changes",
		},
		{
			name:   "reasoning multi-summary joins with newline",
			render: true,
			line:   `{"type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"**First**"},{"type":"summary_text","text":"**Second**"}]}}`,
			want:   "First\nSecond",
		},
		{
			name:   "reasoning summary keeps only the first line (title), drops trailing paragraph",
			render: true,
			line:   `{"type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"**Reviewing the diff**\n\nThen a long paragraph of reasoning body that must not be forwarded."}]}}`,
			want:   "Reviewing the diff",
		},
		{name: "empty reasoning summary dropped", line: `{"type":"response_item","payload":{"type":"reasoning","summary":[]}}`, want: ""},
		{name: "custom_tool_call_output skipped", line: `{"type":"response_item","payload":{"type":"custom_tool_call_output","output":"**Detect stale base:**"}}`, want: ""},
		{name: "function_call_output skipped", line: `{"type":"response_item","payload":{"type":"function_call_output","output":"ok"}}`, want: ""},
		{name: "session_meta skipped", line: `{"type":"session_meta","payload":{}}`, want: ""},
		{name: "turn_context skipped", line: `{"type":"turn_context","payload":{}}`, want: ""},
		{name: "event_msg skipped", line: `{"type":"event_msg","payload":{}}`, want: ""},
		{name: "malformed json", line: `not json`, want: ""},
		{name: "empty line", line: ``, want: ""},
		{name: "whitespace only", line: `   `, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			e := &CodexExecutor{OutputHandler: func(output string) { got = output }}
			e.processRolloutLine([]byte(tc.line), newCodexTimingState(), time.Now, tc.render, rolloutSinks{})
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCodexExecutor_trackRolloutCommandTiming(t *testing.T) {
	var captured []struct {
		command  string
		duration time.Duration
	}
	e := &CodexExecutor{CommandTimingHandler: func(command string, d time.Duration) {
		captured = append(captured, struct {
			command  string
			duration time.Duration
		}{command: command, duration: d})
	}}
	state := newCodexTimingState()
	now := func() time.Time { return time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC) }

	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"go test ./... -count=1\",\"workdir\":\"/tmp/project\"}","call_id":"call-one"}}`,
		`{"timestamp":"2026-08-07T09:00:01Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"make lint\"}","call_id":"call-two"}}`,
		`{"timestamp":"2026-08-07T09:00:03.5Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call-two","output":"ok"}}`,
		`{"timestamp":"2026-08-07T09:00:05Z","type":"response_item","payload":{"type":"function_call_output","call_id":"unknown","output":"ignored"}}`,
		`{"timestamp":"2026-08-07T09:00:08Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call-one","output":"ok"}}`,
		`{"timestamp":"2026-08-07T09:00:09Z","type":"response_item","payload":{"type":"function_call","name":"spawn_agent","arguments":"{\"message\":\"review\"}","call_id":"call-agent"}}`,
		`{"timestamp":"2026-08-07T09:00:10Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"go test ./pkg/plan\"}","call_id":"call-unclosed"}}`,
	}
	for _, fixture := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(fixture))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, now)
	}

	require.Len(t, captured, 2)
	assert.Equal(t, "make lint", captured[0].command)
	assert.Equal(t, 2500*time.Millisecond, captured[0].duration)
	assert.Equal(t, "go test ./... -count=1", captured[1].command)
	assert.Equal(t, 8*time.Second, captured[1].duration)
	assert.Contains(t, state.starts, "call-unclosed", "unclosed calls remain pending and emit nothing")
}

func TestCodexExecutor_trackRolloutCommandTiming_usesArrivalFallback(t *testing.T) {
	clock := []time.Time{
		time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC),
		time.Date(2026, 8, 7, 12, 0, 4, 0, time.UTC),
	}
	var got time.Duration
	e := &CodexExecutor{CommandTimingHandler: func(_ string, d time.Duration) { got = d }}
	state := newCodexTimingState()
	now := func() time.Time {
		current := clock[0]
		clock = clock[1:]
		return current
	}

	for _, line := range []string{
		`{"type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"make test\"}","call_id":"call-one"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"call-one","output":"ok"}}`,
	} {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, now)
	}

	assert.Equal(t, 4*time.Second, got)
}

func TestCodexExecutor_trackRolloutCommandTiming_CustomExecWaitsForSessionExit(t *testing.T) {
	var captured []struct {
		command  string
		duration time.Duration
	}
	e := &CodexExecutor{CommandTimingHandler: func(command string, d time.Duration) {
		captured = append(captured, struct {
			command  string
			duration time.Duration
		}{command: command, duration: d})
	}}
	state := newCodexTimingState()
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"start","input":"const r = await tools.exec_command({cmd:\"make test\",yield_time_ms:1000}); text(JSON.stringify(r));"}}`,
		`{"timestamp":"2026-08-07T09:00:01Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"start","output":[{"type":"input_text","text":"Script completed\n"},{"type":"input_text","text":"{\"session_id\":42,\"output\":\"\"}"}]}}`,
		`{"timestamp":"2026-08-07T09:00:02Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"poll","input":"const r = await tools.write_stdin({\"session_id\":42,chars:\"\"}); text(JSON.stringify(r));"}}`,
		`{"timestamp":"2026-08-07T09:00:03Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"poll","output":"Script running with cell ID 7"}}`,
		`{"timestamp":"2026-08-07T09:00:04Z","type":"response_item","payload":{"type":"function_call","name":"wait","call_id":"wait","arguments":"{\"cell_id\":7}"}}`,
		`{"timestamp":"2026-08-07T09:00:05Z","type":"response_item","payload":{"type":"function_call_output","call_id":"wait","output":[{"type":"input_text","text":"Script completed\n"},{"type":"input_text","text":"{\"exit_code\":0,\"output\":\"ok\"}"}]}}`,
	}
	for index, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
		switch index {
		case 0:
			assert.Contains(t, state.starts, "start")
		case 1:
			assert.Contains(t, state.sessions, "42")
		case 2:
			assert.Contains(t, state.continuations, "poll")
		case 3:
			assert.Contains(t, state.cells, "7")
		case 4:
			assert.Contains(t, state.waits, "wait")
		}
	}

	require.Len(t, captured, 1)
	assert.Equal(t, "make test", captured[0].command)
	assert.Equal(t, 5*time.Second, captured[0].duration)
	assert.Empty(t, state.sessions)
}

func TestCodexExecutor_trackRolloutCommandTiming_CustomExecTracksEveryNestedCommand(t *testing.T) {
	var captured []struct {
		command  string
		duration time.Duration
	}
	e := &CodexExecutor{CommandTimingHandler: func(command string, d time.Duration) {
		captured = append(captured, struct {
			command  string
			duration time.Duration
		}{command: command, duration: d})
	}}
	state := newCodexTimingState()
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"batch","input":"const r = await Promise.all([tools.exec_command({cmd:\"make test\"}), tools.exec_command({\"cmd\":\"make lint\"})]); r.forEach((x,i) => text(JSON.stringify({index:i+1,...x})));"}}`,
		`{"timestamp":"2026-08-07T09:00:04Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"batch","output":[{"type":"input_text","text":"Script completed"},{"type":"input_text","text":"{\"index\":1,\"exit_code\":0,\"wall_time_seconds\":2,\"output\":\"ok\"}"},{"type":"input_text","text":"{\"index\":2,\"exit_code\":0,\"wall_time_seconds\":3.5,\"output\":\"ok\"}"}]}}`,
	}
	for _, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Equal(t, []struct {
		command  string
		duration time.Duration
	}{
		{command: "make test", duration: 2 * time.Second},
		{command: "make lint", duration: 3500 * time.Millisecond},
	}, captured)
	assert.Empty(t, state.starts)
}

func TestCodexExecutor_trackRolloutCommandTiming_CustomExecTracksSequentialAwaitedCommands(t *testing.T) {
	var captured []struct {
		command  string
		duration time.Duration
	}
	e := &CodexExecutor{CommandTimingHandler: func(command string, d time.Duration) {
		captured = append(captured, struct {
			command  string
			duration time.Duration
		}{command: command, duration: d})
	}}
	state := newCodexTimingState()
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"sequential","input":"const test = await tools.exec_command({cmd:\"make test\"}); text(JSON.stringify({index:1,...test})); const lint = await tools.exec_command({cmd:\"make lint\"}); text(JSON.stringify({index:2,...lint}));"}}`,
		`{"timestamp":"2026-08-07T09:00:04Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"sequential","output":[{"type":"input_text","text":"{\"index\":1,\"exit_code\":0,\"wall_time_seconds\":2,\"output\":\"ok\"}"},{"type":"input_text","text":"{\"index\":2,\"exit_code\":0,\"wall_time_seconds\":3.5,\"output\":\"ok\"}"}]}}`,
	}
	for _, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Equal(t, []struct {
		command  string
		duration time.Duration
	}{
		{command: "make test", duration: 2 * time.Second},
		{command: "make lint", duration: 3500 * time.Millisecond},
	}, captured)
	assert.Empty(t, state.starts)
}

func TestCodexExecutor_trackRolloutCommandTiming_CustomExecTracksSingleArrayBatchOutput(t *testing.T) {
	var captured []struct {
		command  string
		duration time.Duration
	}
	e := &CodexExecutor{CommandTimingHandler: func(command string, d time.Duration) {
		captured = append(captured, struct {
			command  string
			duration time.Duration
		}{command: command, duration: d})
	}}
	state := newCodexTimingState()
	for _, line := range []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"batch","input":"const results = await Promise.all([tools.exec_command({cmd:\"make test\"}), tools.exec_command({cmd:\"make lint\"})]); text(JSON.stringify(results));"}}`,
		`{"timestamp":"2026-08-07T09:00:04Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"batch","output":[{"type":"input_text","text":"Script completed"},{"type":"input_text","text":"[{\"exit_code\":0,\"wall_time_seconds\":2},{\"exit_code\":0,\"wall_time_seconds\":3.5}]"}]}}`,
	} {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Equal(t, []struct {
		command  string
		duration time.Duration
	}{
		{command: "make test", duration: 2 * time.Second},
		{command: "make lint", duration: 3500 * time.Millisecond},
	}, captured)
}

func TestCodexExecutor_trackRolloutCommandTiming_UnrelatedJSONStringifyIsNotCompletionProof(t *testing.T) {
	var captured []time.Duration
	e := &CodexExecutor{CommandTimingHandler: func(_ string, d time.Duration) { captured = append(captured, d) }}
	state := newCodexTimingState()
	for _, line := range []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"start","input":"const r = await tools.exec_command({cmd:\"make test\",yield_time_ms:250}); text(JSON.stringify({exit_code:0,wall_time_seconds:3600}));"}}`,
		`{"timestamp":"2026-08-07T09:00:00.4Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"start","output":"{\"exit_code\":0,\"wall_time_seconds\":3600}"}}`,
	} {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Empty(t, captured)
	assert.Len(t, state.unproven, 1)
}

func TestCodexExecutor_trackRolloutCommandTiming_CustomExecTracksDestructuredAwait(t *testing.T) {
	var captured []struct {
		command  string
		duration time.Duration
	}
	e := &CodexExecutor{CommandTimingHandler: func(command string, d time.Duration) {
		captured = append(captured, struct {
			command  string
			duration time.Duration
		}{command: command, duration: d})
	}}
	state := newCodexTimingState()
	for _, line := range []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"destructured","input":"let{output,...rest}=await tools.exec_command({cmd:\"make test\"});text(rest);text(output);"}}`,
		`{"timestamp":"2026-08-07T09:00:02Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"destructured","output":[{"type":"input_text","text":"{\"exit_code\":0,\"wall_time_seconds\":1.5}"},{"type":"input_text","text":"ok"}]}}`,
	} {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Equal(t, []struct {
		command  string
		duration time.Duration
	}{{command: "make test", duration: 1500 * time.Millisecond}}, captured)
	assert.Empty(t, state.starts)
}

func TestCodexExecutor_trackRolloutCommandTiming_CustomExecTracksMappedArgumentObjects(t *testing.T) {
	var captured []struct {
		command  string
		duration time.Duration
	}
	e := &CodexExecutor{CommandTimingHandler: func(command string, d time.Duration) {
		captured = append(captured, struct {
			command  string
			duration time.Duration
		}{command: command, duration: d})
	}}
	state := newCodexTimingState()
	input := `const cmds = [
		["tests", {"cmd":"make test","yield_time_ms":30000}],
		["check", {"cmd":"make lint","yield_time_ms":30000}]
	];
	const rs = await Promise.all(cmds.map(async ([name,args]) => [name, await tools.exec_command(args)]));
	for (const [name,r] of rs) { text(` + "`${name}\\n${JSON.stringify(r)}\\n`" + `); }`
	for index, payload := range []rolloutPayload{
		{Type: "custom_tool_call", Name: "exec", CallID: "batch", Input: input},
		{Type: "custom_tool_call_output", CallID: "batch", Output: json.RawMessage(`[
			{"type":"input_text","text":"tests\n{\"exit_code\":0,\"wall_time_seconds\":2,\"output\":\"ok\"}\n"},
			{"type":"input_text","text":"check\n{\"exit_code\":0,\"wall_time_seconds\":3.5,\"output\":\"ok\"}\n"}
		]`)},
	} {
		e.trackRolloutCommandTiming(rolloutEvent{Timestamp: fmt.Sprintf("2026-08-07T09:00:0%dZ", index*4)}, payload, state, time.Now)
	}

	assert.Equal(t, []struct {
		command  string
		duration time.Duration
	}{
		{command: "make test", duration: 2 * time.Second},
		{command: "make lint", duration: 3500 * time.Millisecond},
	}, captured)
	assert.Empty(t, state.starts)
}

func TestCodexExecutor_trackRolloutCommandTiming_CustomExecTracksMappedObjectArgumentLists(t *testing.T) {
	tests := []struct {
		name     string
		callback string
	}{
		{name: "object destructuring", callback: `async ({name,args}) => tools.exec_command(args)`},
		{name: "member access", callback: `async job => tools.exec_command(job.args)`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var captured []struct {
				command  string
				duration time.Duration
			}
			e := &CodexExecutor{CommandTimingHandler: func(command string, d time.Duration) {
				captured = append(captured, struct {
					command  string
					duration time.Duration
				}{command: command, duration: d})
			}}
			state := newCodexTimingState()
			input := `const jobs = [
				{name:"tests",args:{cmd:"make test",yield_time_ms:30000}},
				{name:"lint",args:{cmd:"make lint",yield_time_ms:30000}}
			]; const rs = await Promise.all(jobs.map(` + tt.callback + `));
			rs.forEach((r,i) => text(JSON.stringify({index:i+1,...r})));`
			for index, payload := range []rolloutPayload{
				{Type: "custom_tool_call", Name: "exec", CallID: "batch", Input: input},
				{Type: "custom_tool_call_output", CallID: "batch", Output: json.RawMessage(`[
					{"type":"input_text","text":"{\"index\":1,\"exit_code\":0,\"wall_time_seconds\":2}"},
					{"type":"input_text","text":"{\"index\":2,\"exit_code\":0,\"wall_time_seconds\":3.5}"}
				]`)},
			} {
				e.trackRolloutCommandTiming(rolloutEvent{Timestamp: fmt.Sprintf("2026-08-07T09:00:0%dZ", index*4)}, payload, state, time.Now)
			}

			assert.Equal(t, []struct {
				command  string
				duration time.Duration
			}{
				{command: "make test", duration: 2 * time.Second},
				{command: "make lint", duration: 3500 * time.Millisecond},
			}, captured)
			assert.Empty(t, state.starts)
		})
	}
}

func TestCodexExecutor_trackRolloutCommandTiming_CustomExecTracksMappedCommandLists(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{
			name:  "string list",
			input: `const commands = ["make test", "make lint"]; const results = await Promise.all(commands.map(cmd => tools.exec_command({cmd}))); results.forEach((x,i) => text(JSON.stringify({index:i+1,...x})));`,
		},
		{
			name:  "tuple list with destructured callback",
			input: `const commands = [["test", "make test"], ["lint", "make lint"]]; const results = await Promise.all(commands.map(([, cmd]) => tools.exec_command({cmd}))); results.forEach((x,i) => text(JSON.stringify({index:i+1,...x})));`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var captured []struct {
				command  string
				duration time.Duration
			}
			e := &CodexExecutor{CommandTimingHandler: func(command string, d time.Duration) {
				captured = append(captured, struct {
					command  string
					duration time.Duration
				}{command: command, duration: d})
			}}
			state := newCodexTimingState()
			fixtures := []rolloutPayload{
				{Type: "custom_tool_call", Name: "exec", CallID: "batch", Input: tt.input},
				{Type: "custom_tool_call_output", CallID: "batch", Output: json.RawMessage(`[
					{"type":"input_text","text":"{\"index\":1,\"exit_code\":0,\"wall_time_seconds\":2}"},
					{"type":"input_text","text":"{\"index\":2,\"exit_code\":0,\"wall_time_seconds\":3.5}"}
				]`)},
			}
			for index, payload := range fixtures {
				e.trackRolloutCommandTiming(rolloutEvent{Timestamp: fmt.Sprintf("2026-08-07T09:00:0%dZ", index*4)}, payload, state, time.Now)
			}

			assert.Equal(t, []struct {
				command  string
				duration time.Duration
			}{
				{command: "make test", duration: 2 * time.Second},
				{command: "make lint", duration: 3500 * time.Millisecond},
			}, captured)
			assert.Empty(t, state.starts)
		})
	}
}

func TestCodexExecutor_trackRolloutCommandTiming_CustomExecTracksMixedDirectAndMappedCommands(t *testing.T) {
	var captured []struct {
		command  string
		duration time.Duration
	}
	e := &CodexExecutor{CommandTimingHandler: func(command string, d time.Duration) {
		captured = append(captured, struct {
			command  string
			duration time.Duration
		}{command: command, duration: d})
	}}
	state := newCodexTimingState()
	input := `const direct = await tools.exec_command({cmd:"make fmt"});
		const commands = ["make test", "make lint"];
		const mapped = await Promise.all(commands.map(cmd => tools.exec_command({cmd})));
		text(JSON.stringify({index:1,...direct}));
		mapped.forEach((r,i) => text(JSON.stringify({index:i+2,...r})));`
	for index, payload := range []rolloutPayload{
		{Type: "custom_tool_call", Name: "exec", CallID: "mixed", Input: input},
		{Type: "custom_tool_call_output", CallID: "mixed", Output: json.RawMessage(`[
			{"type":"input_text","text":"{\"index\":1,\"exit_code\":0,\"wall_time_seconds\":1}"},
			{"type":"input_text","text":"{\"index\":2,\"exit_code\":0,\"wall_time_seconds\":2}"},
			{"type":"input_text","text":"{\"index\":3,\"exit_code\":0,\"wall_time_seconds\":3}"}
		]`)},
	} {
		e.trackRolloutCommandTiming(rolloutEvent{Timestamp: fmt.Sprintf("2026-08-07T09:00:0%dZ", index*4)}, payload, state, time.Now)
	}

	assert.Equal(t, []struct {
		command  string
		duration time.Duration
	}{
		{command: "make fmt", duration: time.Second},
		{command: "make test", duration: 2 * time.Second},
		{command: "make lint", duration: 3 * time.Second},
	}, captured)
	assert.Empty(t, state.starts)
}

func TestCodexExecutor_trackRolloutCommandTiming_BatchWithoutPerCommandDurationsIsSilent(t *testing.T) {
	var captured []string
	e := &CodexExecutor{CommandTimingHandler: func(command string, _ time.Duration) {
		captured = append(captured, command)
	}}
	state := newCodexTimingState()
	for _, line := range []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"batch","input":"const r = await Promise.all([tools.exec_command({cmd:\"make test\"}),tools.exec_command({cmd:\"make lint\"})]); r.forEach((x,i)=>text(JSON.stringify({index:i+1,...x})));"}}`,
		`{"timestamp":"2026-08-07T09:00:04Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"batch","output":[{"type":"input_text","text":"{\"index\":1,\"exit_code\":0}"},{"type":"input_text","text":"{\"index\":2,\"exit_code\":0}"}]}}`,
	} {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Empty(t, captured)
}

func TestCodexExecutor_trackRolloutCommandTiming_MappedRawOutputsAreSilent(t *testing.T) {
	var captured []string
	e := &CodexExecutor{CommandTimingHandler: func(command string, _ time.Duration) {
		captured = append(captured, command)
	}}
	state := newCodexTimingState()
	input := `const cmds = [["tests", "make test"], ["lint", "make lint"]];
		const res = await Promise.all(cmds.map(async ([label, cmd]) => {
			const r = await tools.exec_command({cmd, yield_time_ms:30000});
			return ` + "`===== ${label} =====\\n${r.output}`" + `;
		}));
		res.forEach(text);`
	for index, payload := range []rolloutPayload{
		{Type: "custom_tool_call", Name: "exec", CallID: "batch", Input: input},
		{Type: "custom_tool_call_output", CallID: "batch", Output: json.RawMessage(`[
			{"type":"input_text","text":"===== tests =====\nok"},
			{"type":"input_text","text":"===== lint =====\nok"}
		]`)},
	} {
		e.trackRolloutCommandTiming(rolloutEvent{Timestamp: fmt.Sprintf("2026-08-07T09:00:0%dZ", index*4)}, payload, state, time.Now)
	}

	assert.Empty(t, captured)
}

func TestCodexExecutor_trackRolloutCommandTiming_BatchedOuterCellWaitsForCompletion(t *testing.T) {
	var captured []string
	e := &CodexExecutor{CommandTimingHandler: func(command string, _ time.Duration) {
		captured = append(captured, command)
	}}
	state := newCodexTimingState()
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"batch","input":"const r = await Promise.all([tools.exec_command({cmd:\"make test\"}),tools.exec_command({cmd:\"make lint\"})]); r.forEach((x,i)=>text(JSON.stringify({index:i+1,...x})));"}}`,
		`{"timestamp":"2026-08-07T09:00:10Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"batch","output":"Script running with cell ID 7"}}`,
		`{"timestamp":"2026-08-07T09:00:11Z","type":"response_item","payload":{"type":"function_call","name":"wait","call_id":"wait","arguments":"{\"cell_id\":\"7\"}"}}`,
		`{"timestamp":"2026-08-07T09:00:15Z","type":"response_item","payload":{"type":"function_call_output","call_id":"wait","output":[{"type":"input_text","text":"{\"index\":1,\"exit_code\":0,\"wall_time_seconds\":12}"},{"type":"input_text","text":"{\"index\":2,\"exit_code\":0,\"wall_time_seconds\":14}"}]}}`,
	}
	for index, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
		if index == 1 {
			assert.Empty(t, captured)
			assert.Len(t, state.cells["7"], 2)
		}
	}

	assert.Equal(t, []string{"make test", "make lint"}, captured)
	assert.Empty(t, state.cells)
	assert.Empty(t, state.waits)
}

func TestCodexExecutor_trackRolloutCommandTiming_CustomExecRequiresCompletionProof(t *testing.T) {
	var captured []string
	e := &CodexExecutor{CommandTimingHandler: func(command string, _ time.Duration) {
		captured = append(captured, command)
	}}
	state := newCodexTimingState()
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"start","input":"const r = await tools.exec_command({cmd:\"make test\",yield_time_ms:250}); text(r.output);"}}`,
		`{"timestamp":"2026-08-07T09:00:00.4Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"start","output":[{"type":"input_text","text":"Script completed\nWall time 0.4 seconds\nOutput:\n"},{"type":"input_text","text":""}]}}`,
	}
	for _, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Empty(t, captured, "an output-only custom tool result does not prove that the nested process completed")
	assert.Empty(t, state.starts)
	assert.Len(t, state.unproven, 1)
}

func TestCodexExecutor_trackRolloutCommandTiming_ExplicitSessionProofSurvivesDelayedPoll(t *testing.T) {
	var captured []struct {
		command  string
		duration time.Duration
	}
	e := &CodexExecutor{CommandTimingHandler: func(command string, duration time.Duration) {
		captured = append(captured, struct {
			command  string
			duration time.Duration
		}{command: command, duration: duration})
	}}
	state := newCodexTimingState()
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"start","input":"const r = await tools.exec_command({cmd:\"make test\",yield_time_ms:1000}); text(r.output); if (r.session_id) text(` + "`SESSION_ID=${r.session_id}`" + `);"}}`,
		`{"timestamp":"2026-08-07T09:00:01Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"start","output":[{"type":"input_text","text":"Script completed\nWall time 1.0 seconds\nOutput:\n"},{"type":"input_text","text":""},{"type":"input_text","text":"SESSION_ID=19633"}]}}`,
		`{"timestamp":"2026-08-07T09:01:40Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"poll","input":"const r = await tools.write_stdin({session_id:19633,yield_time_ms:30000}); text(r.output);"}}`,
		`{"timestamp":"2026-08-07T09:01:41Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"poll","output":[{"type":"input_text","text":"Script completed\nWall time 1.0 seconds\nOutput:\n"},{"type":"input_text","text":"ok"}]}}`,
	}
	for index, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
		if index == 1 {
			assert.Empty(t, state.unproven)
			assert.Contains(t, state.sessions, "19633")
		}
	}

	assert.Equal(t, []struct {
		command  string
		duration time.Duration
	}{{command: "make test", duration: 101 * time.Second}}, captured)
	assert.Empty(t, state.sessions)
}

func TestCodexExecutor_trackRolloutCommandTiming_SessionProofCannotComeFromStdout(t *testing.T) {
	e := &CodexExecutor{CommandTimingHandler: func(string, time.Duration) { t.Fatal("unexpected timing") }}
	tests := []struct {
		name  string
		input string
		out   json.RawMessage
	}{
		{
			name:  "declared marker omitted",
			input: `const r = await tools.exec_command({cmd:"make test",yield_time_ms:250}); text(r.output); if (r.session_id) text(` + "`SESSION_ID=${r.session_id}`" + `);`,
			out:   json.RawMessage(`[{"text":"Script completed\nWall time 0.4 seconds\nOutput:\n"},{"text":"SESSION_ID=42"}]`),
		},
		{
			name:  "marker emission not declared",
			input: `const r = await tools.exec_command({cmd:"make test",yield_time_ms:250}); text(r.output);`,
			out:   json.RawMessage(`[{"text":"Script completed\nWall time 0.4 seconds\nOutput:\n"},{"text":""},{"text":"SESSION_ID=42"}]`),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := newCodexTimingState()
			e.trackCustomToolCall(rolloutPayload{Name: "exec", CallID: "start", Input: tt.input}, time.Now(), state, time.Now)
			e.trackToolOutput(rolloutPayload{CallID: "start", Output: tt.out}, time.Now().Add(time.Second), state, time.Now)

			assert.Empty(t, state.sessions)
			assert.Len(t, state.unproven, 1)
		})
	}
}

func TestCodexExecutor_trackRolloutCommandTiming_RawJSONStdoutIsNotCompletionProof(t *testing.T) {
	var captured []string
	e := &CodexExecutor{CommandTimingHandler: func(command string, _ time.Duration) {
		captured = append(captured, command)
	}}
	state := newCodexTimingState()
	for _, line := range []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"start","input":"const r = await tools.exec_command({cmd:\"make test\",yield_time_ms:250}); text(r.output);"}}`,
		`{"timestamp":"2026-08-07T09:00:00.4Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"start","output":[{"type":"input_text","text":"Script completed\nWall time 0.4 seconds\nOutput:\n"},{"type":"input_text","text":"{\"exit_code\":0}"}]}}`,
	} {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Empty(t, captured)
	assert.Len(t, state.unproven, 1)
}

func TestCodexExecutor_trackRolloutCommandTiming_IgnoresUnawaitedAndConditionalCalls(t *testing.T) {
	var captured []string
	e := &CodexExecutor{CommandTimingHandler: func(command string, _ time.Duration) {
		captured = append(captured, command)
	}}
	for _, input := range []string{
		`tools.exec_command({cmd:"make test"}); text("done");`,
		`if (false) { const r = await tools.exec_command({cmd:"make test"}); text(r.output); }`,
		`if (false) { text("skip"); const r = await tools.exec_command({cmd:"make test"}); text(r.output); }`,
		`const commands = ["make test"]; if (false) { const r = await Promise.all(commands.map(cmd => tools.exec_command({cmd}))); text(JSON.stringify(r)); }`,
		`const r = await Promise.all([false && tools.exec_command({cmd:"make test"})]); text(JSON.stringify(r));`,
	} {
		state := newCodexTimingState()
		e.trackCustomToolCall(rolloutPayload{Name: "exec", CallID: "start", Input: input}, time.Now(), state, time.Now)
		e.trackToolOutput(rolloutPayload{CallID: "start", Output: json.RawMessage(`"Script completed"`)}, time.Now().Add(time.Second), state, time.Now)
		assert.Empty(t, state.starts)
	}
	assert.Empty(t, captured)
}

func TestCustomExecCallIsAwaited_AcceptsStraightLinePromiseDestructuring(t *testing.T) {
	input := `const [test, lint] = await Promise.all([tools.exec_command({cmd:"make test"}),tools.exec_command({cmd:"make lint"})]);`
	calls := customStaticExecCalls(input)
	require.Len(t, calls, 2)

	assert.True(t, customExecCallIsAwaited(input, calls[0].start))
	assert.True(t, customExecCallIsAwaited(input, calls[1].start))
}

func TestCustomExecCallIsAwaited_AcceptsSemicolonFreeStatements(t *testing.T) {
	input := "const cwd = \"/repo\"\nconst r = await tools.exec_command({cmd:\"make test\", workdir:cwd})\ntext(r.output)\ntext(`SESSION_ID=${r.session_id}`)"
	calls := customStaticExecCalls(input)
	require.Len(t, calls, 1)

	assert.True(t, customExecCallIsAwaited(input, calls[0].start))
	assert.Equal(t, 2, customSessionProofBlock(input, calls[0].start))
}

func TestCodexExecutor_trackCustomToolCall_DoesNotReadPropertiesPastCallBoundary(t *testing.T) {
	e := &CodexExecutor{CommandTimingHandler: func(string, time.Duration) { t.Fatal("unexpected timing") }}
	state := newCodexTimingState()
	state.sessions["42"] = codexPendingCommand{
		start:     codexCommandStart{command: "make test"},
		sessionID: "42",
	}

	e.trackCustomToolCall(rolloutPayload{
		Name:   "exec",
		CallID: "exec",
		Input:  `const r = await tools.exec_command({workdir:"/repo"}); const metadata = {cmd:"make test"}; text(r.output);`,
	}, time.Now(), state, time.Now)
	e.trackCustomToolCall(rolloutPayload{
		Name:   "exec",
		CallID: "poll",
		Input:  `const r = await tools.write_stdin({chars:""}); const metadata = {session_id:42}; text(r.output);`,
	}, time.Now(), state, time.Now)

	assert.NotContains(t, state.starts, "exec")
	assert.NotContains(t, state.continuations, "poll")
}

func TestCodexExecutor_trackRolloutCommandTiming_SemicolonFreeCustomExec(t *testing.T) {
	var captured []string
	e := &CodexExecutor{CommandTimingHandler: func(command string, _ time.Duration) {
		captured = append(captured, command)
	}}
	started := time.Date(2026, 8, 7, 9, 0, 0, 0, time.UTC)
	state := newCodexTimingState()
	e.trackCustomToolCall(rolloutPayload{
		Name:   "exec",
		CallID: "start",
		Input:  "const cwd = \"/repo\"\nconst r = await tools.exec_command({cmd:\"make test\", workdir:cwd})\ntext(r.output)",
	}, started, state, func() time.Time { return started })
	e.trackToolOutput(rolloutPayload{
		CallID: "start",
		Output: json.RawMessage(`[{"text":"{\"exit_code\":0,\"wall_time_seconds\":1}"}]`),
	}, started.Add(time.Second), state, func() time.Time { return started.Add(time.Second) })

	assert.Equal(t, []string{"make test"}, captured)
}

func TestCodexExecutor_trackRolloutCommandTiming_CustomExecInfersCompletionBeforeYield(t *testing.T) {
	var captured []struct {
		command  string
		duration time.Duration
	}
	e := &CodexExecutor{CommandTimingHandler: func(command string, duration time.Duration) {
		captured = append(captured, struct {
			command  string
			duration time.Duration
		}{command: command, duration: duration})
	}}
	state := newCodexTimingState()
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"start","input":"const r = await tools.exec_command({cmd:\"make test\"}); text(r.output);"}}`,
		`{"timestamp":"2026-08-07T09:00:00.4Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"start","output":[{"type":"input_text","text":"Script completed\nWall time 0.4 seconds\nOutput:\n"},{"type":"input_text","text":"ok"}]}}`,
	}
	for _, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Equal(t, []struct {
		command  string
		duration time.Duration
	}{{command: "make test", duration: 400 * time.Millisecond}}, captured)
	assert.Empty(t, state.unproven)
}

func TestCodexExecutor_trackRolloutCommandTiming_ExecYieldMaximumRequiresCompletionProof(t *testing.T) {
	var captured []string
	e := &CodexExecutor{CommandTimingHandler: func(command string, _ time.Duration) {
		captured = append(captured, command)
	}}
	state := newCodexTimingState()
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"start","input":"const r = await tools.exec_command({cmd:\"make test\",yield_time_ms:100000}); text(r.output);"}}`,
		`{"timestamp":"2026-08-07T09:00:30Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"start","output":"Script completed\nWall time 30 seconds\nOutput:\n"}}`,
	}
	for _, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Empty(t, captured)
	assert.Len(t, state.unproven, 1)
}

func TestCodexExecutor_trackRolloutCommandTiming_UnprovenExecAttachesToContinuation(t *testing.T) {
	var captured []struct {
		command  string
		duration time.Duration
	}
	e := &CodexExecutor{CommandTimingHandler: func(command string, duration time.Duration) {
		captured = append(captured, struct {
			command  string
			duration time.Duration
		}{command: command, duration: duration})
	}}
	state := newCodexTimingState()
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"start","input":"const r = await tools.exec_command({cmd:\"make test\",yield_time_ms:250}); text(r.output);"}}`,
		`{"timestamp":"2026-08-07T09:00:00.4Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"start","output":"Script completed\nWall time 0.4 seconds\nOutput:\n"}}`,
		`{"timestamp":"2026-08-07T09:00:01Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"poll","input":"const r = await tools.write_stdin({session_id:42}); text(JSON.stringify(r));"}}`,
		`{"timestamp":"2026-08-07T09:00:03Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"poll","output":"{\"session_id\":42,\"exit_code\":0,\"output\":\"ok\"}"}}`,
	}
	for _, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Equal(t, []struct {
		command  string
		duration time.Duration
	}{{command: "make test", duration: 3 * time.Second}}, captured)
	assert.Empty(t, state.unproven)
	assert.Empty(t, state.sessions)
}

func TestCodexExecutor_trackRolloutCommandTiming_RawContinuationUsesDefaultEmptyPollYield(t *testing.T) {
	var captured []struct {
		command  string
		duration time.Duration
	}
	e := &CodexExecutor{CommandTimingHandler: func(command string, duration time.Duration) {
		captured = append(captured, struct {
			command  string
			duration time.Duration
		}{command: command, duration: duration})
	}}
	state := newCodexTimingState()
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"start","input":"const r = await tools.exec_command({cmd:\"make test\",yield_time_ms:250}); text(r.output);"}}`,
		`{"timestamp":"2026-08-07T09:00:00.4Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"start","output":"Script completed\nWall time 0.4 seconds\nOutput:\n"}}`,
		`{"timestamp":"2026-08-07T09:00:01Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"poll","input":"const r = await tools.write_stdin({session_id:42}); text(r.output);"}}`,
		`{"timestamp":"2026-08-07T09:00:05Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"poll","output":"ok"}}`,
	}
	for _, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Equal(t, []struct {
		command  string
		duration time.Duration
	}{{command: "make test", duration: 5 * time.Second}}, captured)
	assert.Empty(t, state.unproven)
	assert.Empty(t, state.sessions)
}

func TestCodexExecutor_trackRolloutCommandTiming_RawContinuationUsesExplicitEmptyPollYield(t *testing.T) {
	var captured []struct {
		command  string
		duration time.Duration
	}
	e := &CodexExecutor{CommandTimingHandler: func(command string, duration time.Duration) {
		captured = append(captured, struct {
			command  string
			duration time.Duration
		}{command: command, duration: duration})
	}}
	state := newCodexTimingState()
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"start","input":"const r = await tools.exec_command({cmd:\"make test\",yield_time_ms:250}); text(r.output);"}}`,
		`{"timestamp":"2026-08-07T09:00:00.4Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"start","output":"Script completed\nWall time 0.4 seconds\nOutput:\n"}}`,
		`{"timestamp":"2026-08-07T09:00:01Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"poll","input":"const r = await tools.write_stdin({session_id:42,yield_time_ms:30000}); text(r.output);"}}`,
		`{"timestamp":"2026-08-07T09:00:21Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"poll","output":"ok"}}`,
	}
	for _, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Equal(t, []struct {
		command  string
		duration time.Duration
	}{{command: "make test", duration: 21 * time.Second}}, captured)
	assert.Empty(t, state.unproven)
	assert.Empty(t, state.sessions)
}

func TestCodexExecutor_trackRolloutCommandTiming_RawContinuationProofSurvivesOuterWait(t *testing.T) {
	var captured []struct {
		command  string
		duration time.Duration
	}
	e := &CodexExecutor{CommandTimingHandler: func(command string, duration time.Duration) {
		captured = append(captured, struct {
			command  string
			duration time.Duration
		}{command: command, duration: duration})
	}}
	state := newCodexTimingState()
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"start","input":"const r = await tools.exec_command({cmd:\"make test\",yield_time_ms:250}); text(r.output);"}}`,
		`{"timestamp":"2026-08-07T09:00:00.4Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"start","output":"Script completed\nWall time 0.4 seconds\nOutput:\n"}}`,
		`{"timestamp":"2026-08-07T09:00:01Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"poll","input":"const r = await tools.write_stdin({session_id:42,yield_time_ms:30000}); text(r.output);"}}`,
		`{"timestamp":"2026-08-07T09:00:03Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"poll","output":"Script running with cell ID 7"}}`,
		`{"timestamp":"2026-08-07T09:00:04Z","type":"response_item","payload":{"type":"function_call","name":"wait","call_id":"wait","arguments":"{\"cell_id\":7}"}}`,
		`{"timestamp":"2026-08-07T09:00:05Z","type":"response_item","payload":{"type":"function_call_output","call_id":"wait","output":"ok"}}`,
	}
	for _, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Equal(t, []struct {
		command  string
		duration time.Duration
	}{{command: "make test", duration: 5 * time.Second}}, captured)
	assert.Empty(t, state.cells)
	assert.Empty(t, state.waits)
	assert.Empty(t, state.sessions)
}

func TestCodexExecutor_trackRolloutCommandTiming_MixedContinuationPreservesBatchIndexes(t *testing.T) {
	var captured []string
	e := &CodexExecutor{CommandTimingHandler: func(command string, _ time.Duration) {
		captured = append(captured, command)
	}}
	started := time.Date(2026, 8, 7, 9, 0, 0, 0, time.UTC)
	state := newCodexTimingState()
	state.sessions["42"] = codexPendingCommand{
		start:         codexCommandStart{command: "make test", eventTime: started, arrival: started},
		sessionID:     "42",
		requiresProof: true,
	}

	e.trackCustomToolCall(rolloutPayload{
		Name:   "exec",
		CallID: "poll",
		Input:  `const r = await Promise.all([tools.write_stdin({session_id:99}),tools.write_stdin({session_id:42})]); r.forEach((x,i)=>text(JSON.stringify({index:i+1,...x})));`,
	}, started.Add(time.Second), state, func() time.Time { return started.Add(time.Second) })
	e.trackToolOutput(rolloutPayload{
		CallID: "poll",
		Output: json.RawMessage(`[{"text":"{\"index\":1,\"session_id\":99}"},{"text":"{\"index\":2,\"exit_code\":0}"}]`),
	}, started.Add(5*time.Second), state, func() time.Time { return started.Add(5 * time.Second) })

	assert.Equal(t, []string{"make test"}, captured)
	assert.NotContains(t, state.sessions, "99")
	assert.NotContains(t, state.sessions, "42")
}

func TestCodexExecutor_trackRolloutCommandTiming_StaleUnprovenExecDoesNotAttach(t *testing.T) {
	var captured []string
	e := &CodexExecutor{CommandTimingHandler: func(command string, _ time.Duration) {
		captured = append(captured, command)
	}}
	state := newCodexTimingState()
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"start","input":"const r = await tools.exec_command({cmd:\"make test\",yield_time_ms:250}); text(r.output);"}}`,
		`{"timestamp":"2026-08-07T09:00:00.4Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"start","output":"Script completed"}}`,
		`{"timestamp":"2026-08-07T09:10:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"poll","input":"const r = await tools.write_stdin({session_id:42}); text(JSON.stringify(r));"}}`,
		`{"timestamp":"2026-08-07T09:10:01Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"poll","output":"{\"exit_code\":0}"}}`,
	}
	for _, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Empty(t, captured)
	assert.Empty(t, state.unproven)
	assert.Empty(t, state.continuations)
}

func TestCodexExecutor_trackRolloutCommandTiming_StaleUnprovenExecPreservesKnownContinuation(t *testing.T) {
	var captured []string
	e := &CodexExecutor{CommandTimingHandler: func(command string, _ time.Duration) {
		captured = append(captured, command)
	}}
	state := newCodexTimingState()
	state.sessions["41"] = codexPendingCommand{
		start:         codexCommandStart{command: "make test", eventTime: time.Date(2026, 8, 7, 9, 0, 0, 0, time.UTC)},
		sessionID:     "41",
		requiresProof: true,
	}
	state.unproven = []codexPendingCommand{{
		start:             codexCommandStart{command: "make lint"},
		unprovenEventTime: time.Date(2026, 8, 7, 9, 0, 0, 0, time.UTC),
		unprovenArrival:   time.Date(2026, 8, 7, 9, 0, 0, 0, time.UTC),
	}}
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:01:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"poll","input":"const results = await Promise.all([tools.write_stdin({session_id:41}), tools.write_stdin({session_id:42})]); results.forEach((x,i)=>text(JSON.stringify({index:i+1,...x})));"}}`,
		`{"timestamp":"2026-08-07T09:01:01Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"poll","output":"{\"index\":1,\"exit_code\":0}"}}`,
	}
	for _, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, func() time.Time {
			return time.Date(2026, 8, 7, 9, 1, 0, 0, time.UTC)
		})
	}

	assert.Equal(t, []string{"make test"}, captured)
	assert.Empty(t, state.unproven)
	assert.Empty(t, state.continuations)
}

func TestCodexExecutor_trackRolloutCommandTiming_AmbiguousUnprovenExecsAreNotPairedFIFO(t *testing.T) {
	var captured []string
	e := &CodexExecutor{CommandTimingHandler: func(command string, _ time.Duration) {
		captured = append(captured, command)
	}}
	state := newCodexTimingState()
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"first","input":"const r = await tools.exec_command({cmd:\"make test\",yield_time_ms:250}); text(r.output);"}}`,
		`{"timestamp":"2026-08-07T09:00:00.4Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"first","output":"Script completed"}}`,
		`{"timestamp":"2026-08-07T09:00:01Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"second","input":"const r = await tools.exec_command({cmd:\"make lint\",yield_time_ms:250}); text(r.output);"}}`,
		`{"timestamp":"2026-08-07T09:00:01.4Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"second","output":"Script completed"}}`,
		`{"timestamp":"2026-08-07T09:00:02Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"poll","input":"const r = await tools.write_stdin({session_id:42}); text(JSON.stringify(r));"}}`,
		`{"timestamp":"2026-08-07T09:00:03Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"poll","output":"{\"exit_code\":0}"}}`,
	}
	for _, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Empty(t, captured)
	assert.Empty(t, state.unproven)
	assert.Empty(t, state.continuations)
}

func TestParseStructuredCommandResult_NullExitIsNotCompletion(t *testing.T) {
	result, ok := parseStructuredCommandResult(`{"session_id":42,"exit_code":null}`)

	require.True(t, ok)
	assert.Equal(t, "42", result.sessionID)
	assert.False(t, result.hasExit)
}

func TestParseCodexCommandResults_IgnoresStatusMarkersInCommandOutput(t *testing.T) {
	results := parseCodexCommandResults([]string{
		"Script running with cell ID 7\nWall time 10 seconds\nOutput:\n",
		"Process exited with code 0\nProcess running with session ID 42",
	}, 1)

	require.Contains(t, results, 0)
	assert.Equal(t, "7", results[0].cellID)
	assert.False(t, results[0].hasExit)
	assert.Empty(t, results[0].sessionID)
}

func TestParseCodexCommandResults_RejectsAmbiguousBatchIndexes(t *testing.T) {
	tests := []struct {
		name    string
		outputs []string
	}{
		{
			name: "zero based",
			outputs: []string{
				`{"index":0,"exit_code":0,"wall_time_seconds":2}`,
				`{"index":1,"exit_code":0,"wall_time_seconds":3}`,
			},
		},
		{
			name: "duplicate",
			outputs: []string{
				`{"index":1,"exit_code":0,"wall_time_seconds":2}`,
				`{"index":1,"exit_code":0,"wall_time_seconds":3}`,
			},
		},
		{
			name: "mixed indexed and positional",
			outputs: []string{
				`{"index":1,"exit_code":0,"wall_time_seconds":2}`,
				`{"exit_code":0,"wall_time_seconds":3}`,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Empty(t, parseCodexCommandResults(tt.outputs, 2))
		})
	}
}

func TestParseCodexCommandResults_UnindexedBatchUsesOutputOrder(t *testing.T) {
	results := parseCodexCommandResults([]string{
		`{"exit_code":0,"wall_time_seconds":2}`,
		`{"exit_code":0,"wall_time_seconds":3}`,
	}, 2)

	require.Len(t, results, 2)
	assert.Equal(t, 2*time.Second, results[0].duration)
	assert.Equal(t, 3*time.Second, results[1].duration)
}

func TestParseCodexCommandResults_RejectsIncompleteUnindexedBatch(t *testing.T) {
	results := parseCodexCommandResults([]string{
		`not a structured result`,
		`{"exit_code":0,"wall_time_seconds":3}`,
	}, 2)

	assert.Empty(t, results)
}

func TestCustomExecYieldAfter_QuotedKeys(t *testing.T) {
	tests := []struct {
		name string
		call string
		want time.Duration
	}{
		{name: "double quoted literal", call: `{"yield_time_ms": 250}`, want: 250 * time.Millisecond},
		{name: "single quoted literal", call: `{'yield_time_ms': 250}`, want: 250 * time.Millisecond},
		{name: "bare literal", call: `{yield_time_ms: 250}`, want: 250 * time.Millisecond},
		{name: "literal clamps minimum", call: `{yield_time_ms: 1}`, want: 250 * time.Millisecond},
		{name: "literal clamps maximum", call: `{yield_time_ms: 100000}`, want: 30 * time.Second},
		{name: "double quoted dynamic", call: `{"yield_time_ms": someVar}`, want: 0},
		{name: "single quoted dynamic", call: `{'yield_time_ms': someVar}`, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, customExecYieldAfter(tt.call))
		})
	}
}

func TestWriteStdinYieldAfter_DefaultsAndClamps(t *testing.T) {
	tests := []struct {
		name string
		call string
		want time.Duration
	}{
		{name: "omitted chars is empty poll", call: `tools.write_stdin({session_id:42})`, want: 5 * time.Second},
		{name: "empty chars uses minimum poll", call: `tools.write_stdin({session_id:42,chars:"",yield_time_ms:1000})`, want: 5 * time.Second},
		{name: "empty chars uses configured poll", call: `tools.write_stdin({session_id:42,chars:"",yield_time_ms:30000})`, want: 30 * time.Second},
		{name: "empty chars clamps maximum", call: `tools.write_stdin({session_id:42,chars:"",yield_time_ms:400000})`, want: 300 * time.Second},
		{name: "nonempty chars uses default", call: `tools.write_stdin({session_id:42,chars:"x"})`, want: 250 * time.Millisecond},
		{name: "nonempty chars clamps maximum", call: `tools.write_stdin({session_id:42,chars:"x",yield_time_ms:100000})`, want: 30 * time.Second},
		{name: "dynamic chars is unknown", call: `tools.write_stdin({session_id:42,chars:input})`, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, customWriteStdinYieldAfter(tt.call))
		})
	}

	assert.Equal(t, 5*time.Second, functionCallYieldAfter(`{"session_id":42}`))
	assert.Equal(t, 250*time.Millisecond, functionCallYieldAfter(`{"session_id":42,"chars":"x"}`))
}

func TestParseTextCommandResult_UsesOnlyUnambiguousStatusEnvelope(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   codexCommandResult
		ok     bool
	}{
		{
			name:   "terminal status ignores final output",
			output: "Script completed\nWall time 2 seconds\nProcess exited with code 0\nFinal output:\nProcess running with session ID 42",
			want:   codexCommandResult{hasExit: true},
			ok:     true,
		},
		{
			name:   "raw command output is not status",
			output: "test says Process exited with code 0",
			ok:     false,
		},
		{
			name:   "conflicting status markers are rejected",
			output: "Script running with cell ID 7\nProcess exited with code 0\nOutput:\n",
			ok:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseTextCommandResult(tt.output)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCodexExecutor_trackRolloutCommandTiming_BatchedYieldedCommandsCompleteIndependently(t *testing.T) {
	var captured []struct {
		command  string
		duration time.Duration
	}
	e := &CodexExecutor{CommandTimingHandler: func(command string, duration time.Duration) {
		captured = append(captured, struct {
			command  string
			duration time.Duration
		}{command: command, duration: duration})
	}}
	state := newCodexTimingState()
	fixtures := []string{
		`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"start","input":"const r = await Promise.all([tools.exec_command({cmd:\"make test\"}),tools.exec_command({cmd:\"make lint\"})]); r.forEach((x,i)=>text(JSON.stringify({index:i+1,...x})));"}}`,
		`{"timestamp":"2026-08-07T09:00:01Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"start","output":[{"type":"input_text","text":"{\"index\":1,\"session_id\":42,\"output\":\"\"}"},{"type":"input_text","text":"{\"index\":2,\"session_id\":84,\"output\":\"\"}"}]}}`,
		`{"timestamp":"2026-08-07T09:00:02Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"poll-both","input":"const r = await Promise.all([tools.write_stdin({session_id:42}),tools.write_stdin({session_id:84})]); r.forEach((x,i)=>text(JSON.stringify({index:i+1,...x})));"}}`,
		`{"timestamp":"2026-08-07T09:00:05Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"poll-both","output":[{"type":"input_text","text":"{\"index\":1,\"session_id\":42,\"output\":\"\"}"},{"type":"input_text","text":"{\"index\":2,\"exit_code\":0,\"output\":\"ok\"}"}]}}`,
		`{"timestamp":"2026-08-07T09:00:06Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"poll-one","input":"const r = await tools.write_stdin({session_id:42}); text(JSON.stringify(r));"}}`,
		`{"timestamp":"2026-08-07T09:00:08Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"poll-one","output":"{\"exit_code\":0,\"output\":\"ok\"}"}}`,
	}
	for _, line := range fixtures {
		ev, payload, ok := parseRolloutRecord([]byte(line))
		require.True(t, ok)
		e.trackRolloutCommandTiming(ev, payload, state, time.Now)
	}

	assert.Equal(t, []struct {
		command  string
		duration time.Duration
	}{
		{command: "make lint", duration: 5 * time.Second},
		{command: "make test", duration: 8 * time.Second},
	}, captured)
	assert.Empty(t, state.sessions)
}

func TestCodexExecutor_trackRolloutCommandTiming_MappedWriteStdinBatchCompletesYieldedCommands(t *testing.T) {
	tests := []struct {
		name     string
		callback string
	}{
		{name: "shorthand session id", callback: `session_id => tools.write_stdin({session_id,chars:"",yield_time_ms:30000})`},
		{name: "aliased session id", callback: `sid => tools.write_stdin({session_id:sid,chars:"",yield_time_ms:30000})`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var captured []struct {
				command  string
				duration time.Duration
			}
			e := &CodexExecutor{CommandTimingHandler: func(command string, duration time.Duration) {
				captured = append(captured, struct {
					command  string
					duration time.Duration
				}{command: command, duration: duration})
			}}
			state := newCodexTimingState()
			fixtures := []rolloutPayload{
				{Type: "custom_tool_call", Name: "exec", CallID: "start", Input: `const r = await Promise.all([tools.exec_command({cmd:"make test"}),tools.exec_command({cmd:"make lint"})]); r.forEach((x,i)=>text(JSON.stringify({index:i+1,...x})));`},
				{Type: "custom_tool_call_output", CallID: "start", Output: json.RawMessage(`[
					{"type":"input_text","text":"{\"index\":1,\"session_id\":42,\"output\":\"\"}"},
					{"type":"input_text","text":"{\"index\":2,\"session_id\":84,\"output\":\"\"}"}
				]`)},
				{Type: "custom_tool_call", Name: "exec", CallID: "poll", Input: `const ids=[42,84]; const rs=await Promise.all(ids.map(` + tt.callback + `)); rs.forEach((r,i)=>text(JSON.stringify({index:i+1,...r})));`},
				{Type: "custom_tool_call_output", CallID: "poll", Output: json.RawMessage(`[
					{"type":"input_text","text":"{\"index\":1,\"exit_code\":0,\"output\":\"ok\"}"},
					{"type":"input_text","text":"{\"index\":2,\"exit_code\":0,\"output\":\"ok\"}"
				]`)},
			}
			for index, payload := range fixtures {
				e.trackRolloutCommandTiming(rolloutEvent{Timestamp: fmt.Sprintf("2026-08-07T09:00:0%dZ", index*2)}, payload, state, time.Now)
			}

			assert.Equal(t, []struct {
				command  string
				duration time.Duration
			}{
				{command: "make test", duration: 6 * time.Second},
				{command: "make lint", duration: 6 * time.Second},
			}, captured)
			assert.Empty(t, state.sessions)
		})
	}
}

func TestCodexExecutor_trackRolloutCommandTiming_CustomExecStringLiterals(t *testing.T) {
	var captured []string
	e := &CodexExecutor{CommandTimingHandler: func(command string, _ time.Duration) {
		captured = append(captured, command)
	}}
	state := newCodexTimingState()
	input := "const r = await Promise.all([tools.exec_command({cmd:'make test'}),tools.exec_command({cmd:`make lint\\n--fix`})]); r.forEach((x,i)=>text(JSON.stringify({index:i+1,...x})));"
	e.trackCustomToolCall(rolloutPayload{Type: "custom_tool_call", Name: "exec", CallID: "batch", Input: input}, time.Time{}, state, time.Now)
	e.trackToolOutput(rolloutPayload{
		Type:   "custom_tool_call_output",
		CallID: "batch",
		Output: json.RawMessage(`[{"text":"{\"index\":1,\"exit_code\":0,\"wall_time_seconds\":1}"},{"text":"{\"index\":2,\"exit_code\":0,\"wall_time_seconds\":2}"}]`),
	}, time.Time{}, state, time.Now)

	assert.Equal(t, []string{"make test", "make lint\n--fix"}, captured)
}

func TestCodexExecutor_trackRolloutCommandTiming_InvalidNativeTimestampsUseArrival(t *testing.T) {
	tests := []struct {
		name        string
		startStamp  string
		finishStamp string
	}{
		{name: "reversed", startStamp: "2026-08-07T09:00:10Z", finishStamp: "2026-08-07T09:00:05Z"},
		{name: "missing finish", startStamp: "2026-08-07T09:00:00Z"},
		{name: "malformed start", startStamp: "not-a-time", finishStamp: "2026-08-07T09:00:05Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := []time.Time{time.Unix(10, 0), time.Unix(14, 0)}
			var got time.Duration
			e := &CodexExecutor{CommandTimingHandler: func(_ string, d time.Duration) { got = d }}
			state := newCodexTimingState()
			now := func() time.Time {
				result := clock[0]
				clock = clock[1:]
				return result
			}
			fixtures := []string{
				fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"make test\"}","call_id":"call-one"}}`, tt.startStamp),
				fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"function_call_output","call_id":"call-one","output":"ok"}}`, tt.finishStamp),
			}
			for _, line := range fixtures {
				ev, payload, ok := parseRolloutRecord([]byte(line))
				require.True(t, ok)
				e.trackRolloutCommandTiming(ev, payload, state, now)
			}
			assert.Equal(t, 4*time.Second, got)
		})
	}
}

func TestCodexExecutor_trackRolloutCommandTiming_nilHandlerPreservesRendering(t *testing.T) {
	var got string
	e := &CodexExecutor{OutputHandler: func(output string) { got = output }}
	line := []byte(`{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"unchanged"}]}}`)

	assert.NotPanics(t, func() {
		e.processRolloutLine(line, newCodexTimingState(), time.Now, true, rolloutSinks{})
	})
	assert.Equal(t, "unchanged", got)
}

func TestCodexExecutor_CallbacksAreSerialized(t *testing.T) {
	var active atomic.Int32
	var maximum atomic.Int32
	handler := func() {
		current := active.Add(1)
		for {
			previous := maximum.Load()
			if current <= previous || maximum.CompareAndSwap(previous, current) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		active.Add(-1)
	}
	e := &CodexExecutor{
		OutputHandler:        func(string) { handler() },
		CommandTimingHandler: func(string, time.Duration) { handler() },
	}

	var wg sync.WaitGroup
	for index := range 100 {
		wg.Go(func() {
			if index%2 == 0 {
				e.emitOutput("output")
				return
			}
			e.emitCommandTimingHandler("command", time.Second)
		})
	}
	wg.Wait()

	assert.Equal(t, int32(1), maximum.Load())
}

func TestCodexExecutor_findRolloutFile_UsesCodexHome(t *testing.T) {
	home := t.TempDir()
	codexHome := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", codexHome)
	sessionID := "019e3bbe-9788-79f1-b668-codexhome0001"
	dir := filepath.Join(codexHome, "sessions", "2026", "08", "07")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	want := filepath.Join(dir, "rollout-2026-08-07T09-00-00-"+sessionID+".jsonl")
	require.NoError(t, os.WriteFile(want, nil, 0o600))

	assert.Equal(t, want, (&CodexExecutor{}).findRolloutFile(t.Context(), sessionID))
}

func TestCodexExecutor_tailRolloutFile_streamsAssistantMessages(t *testing.T) {
	// craft a fake rollout file matching codex's path scheme so findRolloutFile
	// can resolve it via the same glob the real runtime uses.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	sessionID := "019e3bbe-9788-79f1-b668-deadbeefcafe"
	dir := filepath.Join(home, ".codex", "sessions", "2026", "05", "18")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	path := filepath.Join(dir, "rollout-2026-05-18T10-40-06-"+sessionID+".jsonl")
	f, err := os.Create(path) //nolint:gosec // test temp file
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	// OutputHandler is called from the tailer goroutine, so guard the test-side
	// slice with a mutex; otherwise -race flags concurrent slice appends.
	var (
		capturedMu sync.Mutex
		captured   []string
	)
	snapshot := func() []string {
		capturedMu.Lock()
		defer capturedMu.Unlock()
		out := make([]string, len(captured))
		copy(out, captured)
		return out
	}
	e := &CodexExecutor{OutputHandler: func(text string) {
		capturedMu.Lock()
		captured = append(captured, text)
		capturedMu.Unlock()
	}}

	// pre-write some events, then start tailer, then append more — verifies
	// both initial-drain and follow-on append behavior.
	preEvents := []string{
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"first reply"}]}}`,
		`{"type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"**Inspecting the diff**"}]}}`,
	}
	for _, ev := range preEvents {
		_, writeErr := f.WriteString(ev + "\n")
		require.NoError(t, writeErr)
	}

	ctx, cancel := context.WithCancel(context.Background())
	tailDone := make(chan struct{})
	go func() {
		defer close(tailDone)
		e.tailRolloutFile(ctx, sessionID, nil, rolloutSinks{})
	}()

	// wait briefly for initial drain (assistant text + reasoning title)
	deadline := time.Now().Add(2 * time.Second)
	for len(snapshot()) < 2 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}

	// append a late event after the tailer has started
	_, err = f.WriteString(`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"late reply after first read"}]}}` + "\n")
	require.NoError(t, err)

	// give the tailer a poll cycle to pick it up
	deadline = time.Now().Add(2 * time.Second)
	for len(snapshot()) < 3 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}

	cancel()
	<-tailDone

	final := snapshot()
	require.GreaterOrEqual(t, len(final), 3, "expected at least 3 emissions, got %v", final)
	assert.Contains(t, final[0], "first reply")
	assert.Contains(t, final[1], "Inspecting the diff", "reasoning title streams from the rollout, stripped of **")
	assert.Contains(t, final[2], "late reply after first read")
}

func TestCodexExecutor_tailRolloutFile_tracksCommandsWithoutOutputHandler(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	sessionID := "019e3bbe-9788-79f1-b668-feedfacecafe"
	dir := filepath.Join(home, ".codex", "sessions", "2026", "08", "07")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	path := filepath.Join(dir, "rollout-2026-08-07T09-00-00-"+sessionID+".jsonl")
	fixtures := `{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"make test\"}","call_id":"call-one"}}` + "\n" +
		`{"timestamp":"2026-08-07T09:00:06Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call-one","output":"ok"}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(fixtures), 0o600))

	timing := make(chan time.Duration, 1)
	e := &CodexExecutor{CommandTimingHandler: func(command string, d time.Duration) {
		assert.Equal(t, "make test", command)
		timing <- d
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.tailRolloutFile(ctx, sessionID, nil, rolloutSinks{})
	}()

	select {
	case got := <-timing:
		assert.Equal(t, 6*time.Second, got)
	case <-time.After(2 * time.Second):
		t.Fatal("timing handler was not called")
	}
	cancel()
	<-done
}

func TestCodexExecutor_tailRolloutFile_ProcessesUnterminatedFinalRecordOnCancel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	sessionID := "019e3bbe-9788-79f1-b668-acde00000001"
	dir := filepath.Join(home, ".codex", "sessions", "2026", "08", "07")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	path := filepath.Join(dir, "rollout-2026-08-07T09-00-00-"+sessionID+".jsonl")
	fixtures := `{"timestamp":"2026-08-07T09:00:00Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"make test\"}","call_id":"call-one"}}` + "\n" +
		`{"timestamp":"2026-08-07T09:00:06Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call-one","output":"ok"}}`
	require.NoError(t, os.WriteFile(path, []byte(fixtures), 0o600))

	timing := make(chan time.Duration, 1)
	e := &CodexExecutor{CommandTimingHandler: func(_ string, d time.Duration) { timing <- d }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.tailRolloutFile(ctx, sessionID, nil, rolloutSinks{})
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done

	select {
	case got := <-timing:
		assert.Equal(t, 6*time.Second, got)
	default:
		t.Fatal("unterminated final rollout record was not processed")
	}
}

func TestCodexExecutor_tailRolloutFile_TracksChildSessionCustomExec(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	sessionID := "019e3bbe-9788-79f1-b668-acde00000002"
	childID := "019e3bbe-9788-79f1-b668-acde00000003"
	dir := filepath.Join(home, ".codex", "sessions", "2026", "08", "07")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	rootPath := filepath.Join(dir, "rollout-2026-08-07T09-00-00-"+sessionID+".jsonl")
	require.NoError(t, os.WriteFile(rootPath, []byte(`{"type":"session_meta","payload":{"session_id":"`+sessionID+`","source":"exec"}}`+"\n"), 0o600))
	childPath := filepath.Join(dir, "rollout-2026-08-07T09-00-01-"+childID+".jsonl")
	child := `{"type":"session_meta","payload":{"source":{"subagent":{"thread_spawn":{"parent_thread_id":"` + sessionID + `"}}}}}` + "\n" +
		`{"timestamp":"2026-08-07T09:00:02Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"custom-one","input":"const r = await tools.exec_command({cmd:\"make test\"}); text(r.output);"}}` + "\n" +
		`{"timestamp":"2026-08-07T09:00:05Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"custom-one","output":[{"type":"input_text","text":"Script completed\nWall time 3 seconds\nOutput:\n"},{"type":"input_text","text":"ok"}]}}` + "\n"
	require.NoError(t, os.WriteFile(childPath, []byte(child), 0o600))

	timing := make(chan time.Duration, 1)
	e := &CodexExecutor{CommandTimingHandler: func(command string, d time.Duration) {
		assert.Equal(t, "make test", command)
		timing <- d
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.tailRolloutFile(ctx, sessionID, nil, rolloutSinks{})
	}()

	select {
	case got := <-timing:
		assert.Equal(t, 3*time.Second, got)
	case <-time.After(2 * time.Second):
		t.Fatal("child-session custom exec timing was not emitted")
	}
	cancel()
	<-done
}

func TestCodexExecutor_discoverRolloutStates_FindsOlderChildAcrossMidnight(t *testing.T) {
	dir := t.TempDir()
	rootID := "019e3bbe-9788-79f1-b668-acde00000020"
	childID := "019e3bbe-9788-79f1-b668-acde00000021"
	rootDir := filepath.Join(dir, "sessions", "2026", "08", "07")
	childDir := filepath.Join(dir, "sessions", "2026", "08", "08")
	require.NoError(t, os.MkdirAll(rootDir, 0o750))
	require.NoError(t, os.MkdirAll(childDir, 0o750))
	rootPath := filepath.Join(rootDir, "rollout-2026-08-07T23-59-59-"+rootID+".jsonl")
	childPath := filepath.Join(childDir, "rollout-2026-08-08T00-00-01-"+childID+".jsonl")
	require.NoError(t, os.WriteFile(rootPath, []byte(`{"type":"session_meta","payload":{"session_id":"`+rootID+`","source":"exec"}}`+"\n"), 0o600))
	require.NoError(t, os.WriteFile(childPath, []byte(`{"type":"session_meta","payload":{"source":{"subagent":{"thread_spawn":{"parent_thread_id":"`+rootID+`"}}}}}`+"\n"), 0o600))
	rootTime := time.Date(2026, 8, 8, 0, 1, 0, 0, time.Local)
	require.NoError(t, os.Chtimes(rootPath, rootTime, rootTime))
	require.NoError(t, os.Chtimes(childPath, rootTime.Add(-time.Minute), rootTime.Add(-time.Minute)))

	e := &CodexExecutor{CommandTimingHandler: func(string, time.Duration) {}}
	states := make(map[string]*rolloutTailState)
	t.Cleanup(func() {
		for _, state := range states {
			require.NoError(t, state.file.Close())
		}
	})
	e.discoverRolloutStates(rootPath, states, map[string]bool{rootID: true}, newRolloutDiscovery())

	assert.Contains(t, states, rootPath)
	assert.Contains(t, states, childPath)
}

func TestCodexExecutor_discoverRolloutStates_SkipsChildrenWithoutTimingHandler(t *testing.T) {
	dir := t.TempDir()
	rootID := "019e3bbe-9788-79f1-b668-acde00000030"
	childID := "019e3bbe-9788-79f1-b668-acde00000031"
	rootPath := filepath.Join(dir, "rollout-2026-08-07T09-00-00-"+rootID+".jsonl")
	childPath := filepath.Join(dir, "rollout-2026-08-07T09-00-01-"+childID+".jsonl")
	require.NoError(t, os.WriteFile(rootPath, []byte(`{"type":"session_meta","payload":{"session_id":"`+rootID+`","source":"exec"}}`+"\n"), 0o600))
	require.NoError(t, os.WriteFile(childPath, []byte(`{"type":"session_meta","payload":{"source":{"subagent":{"thread_spawn":{"parent_thread_id":"`+rootID+`"}}}}}`+"\n"), 0o600))

	e := &CodexExecutor{OutputHandler: func(string) {}}
	states := make(map[string]*rolloutTailState)
	t.Cleanup(func() {
		for _, state := range states {
			require.NoError(t, state.file.Close())
		}
	})
	e.discoverRolloutStates(rootPath, states, map[string]bool{rootID: true}, newRolloutDiscovery())

	assert.Contains(t, states, rootPath)
	assert.NotContains(t, states, childPath)
}

func TestCodexExecutor_discoverRolloutStates_RefreshesDirectoryCacheForNewChild(t *testing.T) {
	dir := t.TempDir()
	rootID := "019e3bbe-9788-79f1-b668-acde00000040"
	childID := "019e3bbe-9788-79f1-b668-acde00000041"
	rootPath := filepath.Join(dir, "rollout-2026-08-07T09-00-00-"+rootID+".jsonl")
	childPath := filepath.Join(dir, "rollout-2026-08-07T09-00-01-"+childID+".jsonl")
	require.NoError(t, os.WriteFile(rootPath, []byte(`{"type":"session_meta","payload":{"session_id":"`+rootID+`","source":"exec"}}`+"\n"), 0o600))

	e := &CodexExecutor{CommandTimingHandler: func(string, time.Duration) {}}
	states := make(map[string]*rolloutTailState)
	t.Cleanup(func() {
		for _, state := range states {
			require.NoError(t, state.file.Close())
		}
	})
	knownParents := map[string]bool{rootID: true}
	discovery := newRolloutDiscovery()
	// Ensure the next directory entry changes its timestamp even on coarse filesystems.
	beforeChild := time.Date(2026, 8, 7, 0, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(dir, beforeChild, beforeChild))
	e.discoverRolloutStates(rootPath, states, knownParents, discovery)
	assert.NotContains(t, states, childPath)

	require.NoError(t, os.WriteFile(childPath, []byte(`{"type":"session_meta","payload":{"source":{"subagent":{"thread_spawn":{"parent_thread_id":"`+rootID+`"}}}}}`+"\n"), 0o600))
	// Advance the directory timestamp explicitly: rapid writes can share a filesystem clock tick.
	updated := discovery.directories[dir].stamp.modTime.Add(time.Second)
	require.NoError(t, os.Chtimes(dir, updated, updated))
	e.discoverRolloutStates(rootPath, states, knownParents, discovery)

	assert.Contains(t, states, childPath)
}

func TestCodexExecutor_discoverRolloutStates_CachesStableUnrelatedFilesAndRetriesIncompleteFiles(t *testing.T) {
	dir := t.TempDir()
	rootID := "019e3bbe-9788-79f1-b668-acde00000010"
	childID := "019e3bbe-9788-79f1-b668-acde00000011"
	unrelatedID := "019e3bbe-9788-79f1-b668-acde00000012"
	rootPath := filepath.Join(dir, "rollout-2026-08-07T09-00-00-"+rootID+".jsonl")
	unrelatedPath := filepath.Join(dir, "rollout-2026-08-07T09-00-01-"+unrelatedID+".jsonl")
	incompletePath := filepath.Join(dir, "rollout-2026-08-07T09-00-02-"+childID+".jsonl")
	require.NoError(t, os.WriteFile(rootPath, []byte(`{"type":"session_meta","payload":{"session_id":"`+rootID+`","source":"exec"}}`+"\n"), 0o600))
	require.NoError(t, os.WriteFile(unrelatedPath, []byte(`{"type":"session_meta","payload":{"session_id":"`+unrelatedID+`","source":"exec"}}`+"\n"), 0o600))
	require.NoError(t, os.WriteFile(incompletePath, nil, 0o600))
	e := &CodexExecutor{CommandTimingHandler: func(string, time.Duration) {}}
	states := make(map[string]*rolloutTailState)
	t.Cleanup(func() {
		for _, state := range states {
			require.NoError(t, state.file.Close())
		}
	})
	knownParents := map[string]bool{rootID: true}
	discovery := newRolloutDiscovery()
	e.discoverRolloutStates(rootPath, states, knownParents, discovery)
	assert.Contains(t, states, rootPath)
	assert.NotContains(t, states, unrelatedPath)
	assert.NotContains(t, states, incompletePath)
	assert.Contains(t, discovery.parents, unrelatedPath)
	assert.NotContains(t, discovery.parents, incompletePath)
	assert.Contains(t, discovery.incomplete, incompletePath)

	relatedMeta := []byte(`{"type":"session_meta","payload":{"source":{"subagent":{"thread_spawn":{"parent_thread_id":"` + rootID + `"}}}}}` + "\n")
	require.NoError(t, os.WriteFile(unrelatedPath, relatedMeta, 0o600))
	require.NoError(t, os.WriteFile(incompletePath, relatedMeta, 0o600))
	e.discoverRolloutStates(rootPath, states, knownParents, discovery)

	assert.NotContains(t, states, unrelatedPath, "a complete unrelated first record is immutable and should not be reparsed")
	assert.Contains(t, states, incompletePath, "an incomplete first record must be retried after more data arrives")
	assert.NotContains(t, discovery.incomplete, incompletePath)
}

func TestRolloutParentThreadID_RejectsOversizedMetadataRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte("x"), (1<<20)+1), 0o600))

	parentID, ready := rolloutParentThreadID(path)

	assert.Empty(t, parentID)
	assert.False(t, ready)
}

func TestCodexExecutor_tailRolloutFile_CancelDropsPendingCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	sessionID := "019e3bbe-9788-79f1-b668-acde00000004"
	dir := filepath.Join(home, ".codex", "sessions", "2026", "08", "07")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	path := filepath.Join(dir, "rollout-2026-08-07T09-00-00-"+sessionID+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(`{"type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"make test\"}","call_id":"pending"}}`), 0o600))

	var calls int
	e := &CodexExecutor{CommandTimingHandler: func(string, time.Duration) { calls++ }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.tailRolloutFile(ctx, sessionID, nil, rolloutSinks{})
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	assert.Zero(t, calls)
}

func TestCodexExecutor_findRolloutFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	e := &CodexExecutor{}

	t.Run("returns empty when no file", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		got := e.findRolloutFile(ctx, "019e3bbe-9788-79f1-b668-000000000000")
		assert.Empty(t, got)
	})

	t.Run("resolves matching path", func(t *testing.T) {
		sessionID := "019e3bbe-9788-79f1-b668-111111111111"
		dir := filepath.Join(home, ".codex", "sessions", "2026", "05", "18")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		path := filepath.Join(dir, "rollout-2026-05-18T10-40-06-"+sessionID+".jsonl")
		require.NoError(t, os.WriteFile(path, nil, 0o600))

		got := e.findRolloutFile(context.Background(), sessionID)
		assert.Equal(t, path, got)
	})

	t.Run("respects ctx cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got := e.findRolloutFile(ctx, "019e3bbe-9788-79f1-b668-222222222222")
		assert.Empty(t, got)
	})
}

func TestCodexExecutor_processStderr_emitsSessionID(t *testing.T) {
	e := &CodexExecutor{}
	const id = "019e3bbe-9788-79f1-b668-aaaaaaaaaaaa"
	stderr := "--------\n[26-05-18 10:40:06] workdir: /tmp/x\n[26-05-18 10:40:06] session id: " + id + "\n--------\n"
	ch := make(chan string, 1)
	res := e.processStderr(context.Background(), strings.NewReader(stderr), stderrStreamOpts{sessionIDCh: ch})
	require.NoError(t, res.err)

	select {
	case got := <-ch:
		assert.Equal(t, id, got)
	default:
		t.Fatal("session id was not delivered to channel")
	}
}

func TestCodexExecutor_firstRunHeaderEmission(t *testing.T) {
	stderr := "--------\nworkdir: /tmp/x\nmodel: gpt-5.5\nprovider: openai\nsandbox: danger-full-access\nreasoning effort: high\nreasoning summaries: auto\nsession id: 019e3bbe-9788-79f1-b668-000000000000\n--------\n**Thinking**\n"

	t.Run("first run leaks whitelisted header lines", func(t *testing.T) {
		var captured []string
		e := &CodexExecutor{
			runner: &mockCodexRunner{
				runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
					return mockStreams(stderr, "ok"), mockWait(), nil
				},
			},
			OutputHandler: func(text string) { captured = append(captured, strings.TrimSuffix(text, "\n")) },
		}
		result := e.Run(context.Background(), "x")
		require.NoError(t, result.Error)

		assert.Contains(t, captured, "model: gpt-5.5", "first-run model: should leak")
		assert.Contains(t, captured, "sandbox: danger-full-access", "first-run sandbox: should leak")
		assert.Contains(t, captured, "reasoning effort: high", "first-run effort: should leak")
		assert.NotContains(t, captured, "Thinking", "stderr bold reasoning is no longer forwarded (reasoning comes from the rollout)")
		for _, hidden := range []string{"--------", "workdir: /tmp/x", "provider: openai", "reasoning summaries: auto"} {
			assert.NotContains(t, captured, hidden, "%q must stay hidden", hidden)
		}
		for _, line := range captured {
			assert.NotContains(t, line, "session id:", "session id must not leak (privacy/noise)")
		}
	})

	t.Run("second run on same executor suppresses entire header", func(t *testing.T) {
		var firstCaptured, secondCaptured []string
		makeHandler := func(dst *[]string) func(string) {
			return func(text string) { *dst = append(*dst, strings.TrimSuffix(text, "\n")) }
		}
		e := &CodexExecutor{
			runner: &mockCodexRunner{
				runFunc: func(_ context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
					return mockStreams(stderr, "ok"), mockWait(), nil
				},
			},
		}
		e.OutputHandler = makeHandler(&firstCaptured)
		require.NoError(t, e.Run(context.Background(), "x").Error)

		e.OutputHandler = makeHandler(&secondCaptured)
		require.NoError(t, e.Run(context.Background(), "x").Error)

		assert.Contains(t, firstCaptured, "model: gpt-5.5", "first run must include model:")
		for _, hidden := range []string{"model: gpt-5.5", "sandbox: danger-full-access", "reasoning effort: high"} {
			assert.NotContains(t, secondCaptured, hidden, "second-run %q must be suppressed", hidden)
		}
		// with the header suppressed and stderr reasoning no longer forwarded, a
		// second run emits nothing to stderr display (reasoning comes from the rollout).
		assert.Empty(t, secondCaptured, "second run has nothing to forward from stderr")
	})
}

func TestCodexExecutor_Run_ExtraArgs(t *testing.T) {
	tests := []struct {
		name      string
		extraArgs string
		newExec   func() *CodexExecutor // fresh instance per run; CodexExecutor holds a mutex and an atomic and cannot be copied
		expect    []string              // exact tail expected after loopai's own args
	}{
		{
			name:      "empty extras add nothing",
			extraArgs: "",
			expect:    nil,
		},
		{
			name:      "whitespace-only extras add nothing",
			extraArgs: "   ",
			expect:    nil,
		},
		{
			name:      "tab-only extras add nothing",
			extraArgs: "\t\n",
			expect:    nil,
		},
		{
			// a tab folded into the neighboring token would make "b=2" a bare positional,
			// which codex exec takes as its prompt and demotes loopai's stdin prompt to an appendix
			name:      "tab separated extras stay separate tokens",
			extraArgs: "-c a=1\t-c b=2",
			expect:    []string{"-c", "a=1", "-c", "b=2"},
		},
		{
			name:      "quoted value survives splitting",
			extraArgs: `-c service_tier="default"`,
			expect:    []string{"-c", "service_tier=default"},
		},
		{
			name:      "value containing = survives intact",
			extraArgs: `-c shell_environment_policy.set.FOO="a=b"`,
			expect:    []string{"-c", "shell_environment_policy.set.FOO=a=b"},
		},
		{
			name:      "quoted whitespace stays one argument",
			extraArgs: `-c notify="say hi"`,
			expect:    []string{"-c", "notify=say hi"},
		},
		{
			name:      "multiple extras keep their order",
			extraArgs: `-c service_tier="default" --color never`,
			expect:    []string{"-c", "service_tier=default", "--color", "never"},
		},
		{
			// splitArgs consumes unescaped quotes, so a TOML value whose type depends on
			// them must be backslash-escaped: codex parses each -c value as TOML and a
			// bare [CLAUDE.md] fails to load, taking the whole session with it
			name:      "escaped quotes reach codex intact",
			extraArgs: `-c project_doc_fallback_filenames=[\"CLAUDE.md\"]`,
			expect:    []string{"-c", `project_doc_fallback_filenames=["CLAUDE.md"]`},
		},
		{
			// extras are appended even on the findings-only reviewer, after its
			// --sandbox read-only, so this flag defeats ForceReadOnly. codex accepts the
			// two together (verified against codex-cli 0.147.0); pinned so the exposure
			// is a deliberate documented property rather than an accident.
			name:      "extras reach the ForceReadOnly reviewer and can bypass its sandbox",
			extraArgs: "--dangerously-bypass-approvals-and-sandbox",
			newExec: func() *CodexExecutor {
				return &CodexExecutor{ForceReadOnly: true, Sandbox: "danger-full-access"}
			},
			expect: []string{"--dangerously-bypass-approvals-and-sandbox"},
		},
		{
			name:      "extras land after loopai overrides so the user wins on collision",
			extraArgs: `-c model="user-choice"`,
			newExec: func() *CodexExecutor {
				return &CodexExecutor{Model: "loopai-choice", ReasoningEffort: "high", ProjectDoc: "DOC.md", MultiAgent: true}
			},
			expect: []string{"-c", "model=user-choice"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var withExtras, without []string
			mock := &mockCodexRunner{
				runFunc: func(_ context.Context, _ string, args ...string) (CodexStreams, func() error, error) {
					withExtras = args
					return mockStreams("", "result"), mockWait(), nil
				},
			}
			newExec := tt.newExec
			if newExec == nil {
				newExec = func() *CodexExecutor { return &CodexExecutor{} }
			}

			e := newExec()
			e.runner, e.ExtraArgs = mock, tt.extraArgs
			require.NoError(t, e.Run(context.Background(), "prompt").Error)

			baseMock := &mockCodexRunner{
				runFunc: func(_ context.Context, _ string, args ...string) (CodexStreams, func() error, error) {
					without = args
					return mockStreams("", "result"), mockWait(), nil
				},
			}
			base := newExec()
			base.runner = baseMock
			require.NoError(t, base.Run(context.Background(), "prompt").Error)

			// everything loopai composes itself stays byte-identical; extras are strictly appended
			assert.Equal(t, append(without, tt.expect...), withExtras)
		})
	}
}

func TestCodexExecutor_Run_CancelProcessTree(t *testing.T) {
	t.Setenv("LOOPAI_TREE_ROLE", "parent")
	exe, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := filepath.Join(t.TempDir(), "ready")
	t.Setenv("LOOPAI_TREE_READY", ready)
	runner := &execCodexRunner{}
	e := &CodexExecutor{
		runner: &processTreeCodexRunner{runner: runner, executable: exe},
	}
	done := make(chan Result, 1)
	go func() { done <- e.Run(ctx, "") }()
	require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil },
		10*time.Second, 10*time.Millisecond, "process tree did not start")
	cancel()
	select {
	case result := <-done:
		require.ErrorIs(t, result.Error, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("Run blocked on stdout or stderr after process tree cancellation")
	}
}

type processTreeCodexRunner struct {
	runner     *execCodexRunner
	executable string
}

func (r *processTreeCodexRunner) Run(ctx context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
	return r.runner.Run(ctx, r.executable, "-test.run=^TestProcessTreeHelper$")
}

// taskCompleteFixture isolates rollout lookup from the user's real Codex sessions.
func taskCompleteFixture(t *testing.T, events string) (sessionID, dir string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", home)
	sessionID = "019e3bbe-9788-79f1-b668-deadbeefcafe"
	dir = filepath.Join(home, "sessions", "2026", "10", "03")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "rollout-test-"+sessionID+".jsonl"), []byte(events), 0o600))
	return sessionID, dir
}

// taskCompleteRunner keeps both pipes and Wait open until exit or cancellation.
// Cancellation deliberately returns pipe errors, just like real tree cleanup.
func taskCompleteRunner(sessionID, stdout string, exit <-chan error) *mockCodexRunner {
	return &mockCodexRunner{runFunc: func(ctx context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
		stderrR, stderrW := io.Pipe()
		stdoutR, stdoutW := io.Pipe()
		waitDone := make(chan error, 1)
		go func() {
			_, _ = fmt.Fprintln(stderrW, "session id: "+sessionID)
			_, _ = io.WriteString(stdoutW, stdout)
			var waitErr, pipeErr error
			select {
			case waitErr = <-exit:
			case <-ctx.Done():
				waitErr, pipeErr = errors.New("process killed"), os.ErrClosed
			}
			_ = stdoutW.CloseWithError(pipeErr)
			_ = stderrW.CloseWithError(pipeErr)
			waitDone <- waitErr
		}()
		return CodexStreams{Stderr: stderrR, Stdout: stdoutR}, func() error { return <-waitDone }, nil
	}}
}

func TestCodexExecutor_Run_TaskComplete(t *testing.T) {
	const message = "rollout answer <<<RALPHEX:ALL_TASKS_DONE>>>"
	tests := []struct {
		name       string
		waitOnly   bool
		action     string
		stdout     string
		nilHandler bool
		idle       bool
	}{
		{name: "clean exit preserves stdout", action: "exit", stdout: "stdout answer"},
		{name: "clean exit preserves empty stdout", action: "exit"},
		{name: "failed exit stays an error", action: "fail", stdout: "partial answer"},
		{name: "hang falls back to completion and detects signal", action: "grace"},
		{name: "hang preserves stdout despite closed pipe", action: "grace", stdout: "stdout answer"},
		{name: "hang with nil display handlers", action: "grace", nilHandler: true},
		{name: "hang in wait after pipes close", action: "grace", waitOnly: true},
		{name: "parent cancel during grace", action: "cancel"},
		{name: "idle timeout during grace", action: "idle", idle: true},
		{name: "grace with idle timeout configured", action: "grace", idle: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// a token_count before task_complete: the session's usage must survive every exit path
			tokens := `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":` +
				`{"input_tokens":30000,"cached_input_tokens":24000,"cache_write_input_tokens":1200,"output_tokens":1100,"total_tokens":31100}}}}` + "\n"
			event := `{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":` + strconv.Quote(message) + "}}\n"
			sessionID, _ := taskCompleteFixture(t, tokens+event)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			exit := make(chan error, 1)
			started := make(chan time.Duration, 1)
			fire := make(chan time.Time, 1)
			var stopped atomic.Bool
			var lines []string // only read after Run has joined all callbacks
			e := &CodexExecutor{
				ForceReadOnly: true,
				runner:        taskCompleteRunner(sessionID, tt.stdout, exit),
				completionTimer: func(d time.Duration) (<-chan time.Time, func()) {
					started <- d
					return fire, func() { stopped.Store(true) }
				},
			}
			if tt.waitOnly {
				e.runner = &mockCodexRunner{runFunc: func(runCtx context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
					return mockStreams("session id: "+sessionID+"\n", ""), func() error {
						<-runCtx.Done()
						return errors.New("process killed")
					}, nil
				}}
			}
			if !tt.nilHandler {
				e.OutputHandler = func(line string) { lines = append(lines, line) }
			}
			if tt.idle {
				e.IdleTimeout = 500 * time.Millisecond
			}
			resultCh := make(chan Result, 1)
			go func() { resultCh <- e.Run(ctx, "review") }()
			select {
			case duration := <-started:
				assert.Equal(t, 60*time.Second, duration)
			case <-ctx.Done():
				t.Fatal("task_complete did not start the grace timer")
			}
			switch tt.action {
			case "exit":
				exit <- nil
			case "fail":
				exit <- errors.New("exit status 1")
			case "cancel":
				cancel()
			case "grace":
				fire <- time.Now()
			}
			var result Result
			select {
			case result = <-resultCh:
			case <-time.After(3 * time.Second):
				t.Fatal("Run did not return after process termination")
			}
			assert.True(t, stopped.Load(), "grace timer must be stopped on every exit path")
			assert.Equal(t, tt.action == "idle", result.IdleTimedOut)
			assert.Equal(t, &Usage{InputTokens: 4800, CachedInputTokens: 24000, CacheWriteInputTokens: 1200, OutputTokens: 1100},
				result.Usage, "usage is kept on every exit path")
			switch tt.action {
			case "cancel":
				require.ErrorIs(t, result.Error, context.Canceled)
			case "fail":
				require.ErrorContains(t, result.Error, "exit status 1")
			default:
				require.NoError(t, result.Error)
			}
			want := tt.stdout
			if tt.action == "grace" && want == "" {
				want = message
			}
			assert.Equal(t, want, result.Output)
			assert.Equal(t, detectSignal(want), result.Signal)
			if tt.action == "grace" && !tt.nilHandler {
				assert.Equal(t, []string{"codex did not exit after task_complete; terminating"}, lines)
			} else {
				assert.Empty(t, lines)
			}
		})
	}
}

func TestCodexExecutor_Run_TaskComplete_Stderr(t *testing.T) {
	tests := []struct {
		name       string
		stderr     string
		stdout     string
		message    string
		wantOutput string
		wantError  string
	}{
		{name: "quota with empty completion", stderr: "ERROR: usage limit reached", wantError: "limit"},
		{name: "API error with empty completion", stderr: "ERROR: API unavailable", wantError: "error"},
		{
			name:   "quota takes precedence over error and preserves stdout",
			stderr: "ERROR: API unavailable\nERROR: usage limit reached", stdout: "partial review",
			wantOutput: "partial review", wantError: "limit",
		},
		{
			name: "error preserves completion fallback", stderr: "ERROR: API unavailable",
			message: "partial review", wantOutput: "partial review", wantError: "error",
		},
		{
			name: "stdout discussing errors is not a failure", stdout: "review usage limit and API unavailable handling",
			wantOutput: "review usage limit and API unavailable handling",
		},
		{
			name: "completion discussing errors is not a failure", message: "review usage limit and API unavailable handling",
			wantOutput: "review usage limit and API unavailable handling",
		},
		{name: "stderr chatter is not a failure", stderr: "review usage limit and API unavailable handling"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := `{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":` + strconv.Quote(tt.message) + "}}\n"
			sessionID, _ := taskCompleteFixture(t, event)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			fire := make(chan time.Time)
			close(fire)
			e := &CodexExecutor{
				ForceReadOnly: true,
				LimitPatterns: []string{"usage limit"},
				ErrorPatterns: []string{"API unavailable"},
				runner: &mockCodexRunner{runFunc: func(runCtx context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
					// Emit diagnostics before the session ID so the live scan has captured
					// them before the rollout can trigger the injected grace timer.
					return mockStreams(tt.stderr+"\nsession id: "+sessionID+"\n", tt.stdout), func() error {
						<-runCtx.Done()
						return errors.New("process killed")
					}, nil
				}},
				completionTimer: func(time.Duration) (<-chan time.Time, func()) { return fire, func() {} },
			}
			result := e.Run(ctx, "review")
			switch tt.wantError {
			case "limit":
				var limitErr *LimitPatternError
				require.ErrorAs(t, result.Error, &limitErr)
				assert.Equal(t, "usage limit", limitErr.Pattern)
				assert.Equal(t, "codex /status", limitErr.HelpCmd)
			case "error":
				var patternErr *PatternMatchError
				require.ErrorAs(t, result.Error, &patternErr)
				assert.Equal(t, "API unavailable", patternErr.Pattern)
				assert.Equal(t, "codex /status", patternErr.HelpCmd)
			default:
				require.NoError(t, result.Error)
			}
			assert.Equal(t, tt.wantOutput, result.Output)
			assert.False(t, result.IdleTimedOut)
		})
	}
}

func TestCodexExecutor_Run_WithoutMainTaskComplete(t *testing.T) {
	for _, child := range []bool{false, true} {
		t.Run(fmt.Sprintf("child_completion_%t", child), func(t *testing.T) {
			sessionID, dir := taskCompleteFixture(t, "")
			if child {
				events := `{"type":"session_meta","payload":{"source":{"subagent":{"thread_spawn":{"parent_thread_id":"` + sessionID + `"}}}}}` + "\n" +
					`{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":"child done"}}` + "\n"
				require.NoError(t, os.WriteFile(filepath.Join(dir, "rollout-test-019e3bbe-9788-79f1-b668-deadbeef0001.jsonl"), []byte(events), 0o600))
			}
			var timerStarted atomic.Bool
			e := &CodexExecutor{
				runner:               taskCompleteRunner(sessionID, "", nil),
				IdleTimeout:          100 * time.Millisecond,
				CommandTimingHandler: func(string, time.Duration) {}, // enable child discovery
				completionTimer: func(time.Duration) (<-chan time.Time, func()) {
					timerStarted.Store(true)
					fire := make(chan time.Time, 1)
					fire <- time.Now()
					return fire, func() {}
				},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			result := e.Run(ctx, "review")
			require.NoError(t, result.Error)
			assert.True(t, result.IdleTimedOut)
			assert.False(t, timerStarted.Load(), "only main-session task_complete can start grace")
		})
	}
}

func TestCodexExecutor_processRolloutLine_TaskComplete(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, line   string
		render, want bool
	}{
		{name: "main completion", line: `{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":"done"}}`, render: true, want: true},
		{name: "child completion", line: `{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":"done"}}`},
		{name: "wrong envelope", line: `{"type":"response_item","payload":{"type":"task_complete","last_agent_message":"done"}}`, render: true},
		{name: "other event", line: `{"type":"event_msg","payload":{"type":"task_started"}}`, render: true},
		{name: "malformed completion", line: `{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":1}}`, render: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			completed := make(chan string, 1)
			e := &CodexExecutor{}
			// A full or nil notification channel must never block rollout draining.
			for range 2 {
				e.processRolloutLine([]byte(tt.line), newCodexTimingState(), time.Now, tt.render, rolloutSinks{completed: completed})
			}
			e.processRolloutLine([]byte(tt.line), newCodexTimingState(), time.Now, tt.render, rolloutSinks{})
			if tt.want {
				require.Len(t, completed, 1)
				assert.Equal(t, "done", <-completed)
			} else {
				assert.Empty(t, completed)
			}
		})
	}
}

func TestCodexExecutor_newTaskCompleteTimer(t *testing.T) {
	t.Parallel()
	e := &CodexExecutor{completionGrace: time.Millisecond}
	fire, stop := e.newTaskCompleteTimer()
	defer stop()
	select {
	case <-fire:
	case <-time.After(time.Second):
		t.Fatal("configured grace duration did not expire")
	}
}

func TestCodexExecutor_watchTaskComplete_ExitWinsExpiredTimer(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	completed := make(chan string, 2)
	completed <- "first"
	completed <- "duplicate"
	runDone := make(chan struct{})
	var stopped bool
	e := &CodexExecutor{completionTimer: func(time.Duration) (<-chan time.Time, func()) {
		fire := make(chan time.Time, 1)
		fire <- time.Now()
		close(runDone)
		return fire, func() { stopped = true }
	}}
	assert.Equal(t, "first", e.watchTaskComplete(ctx, cancel, completed, runDone))
	require.NoError(t, ctx.Err(), "an already exited process must not be grace-killed")
	assert.True(t, stopped)
	assert.Len(t, completed, 1, "duplicates must not restart the timer")
}

// A header can name a session whose rollout is unavailable (for example, a wrapper
// uses a different CODEX_HOME). That must not invent completion or delay shutdown.
func TestCodexExecutor_Run_MissingRollout(t *testing.T) {
	for _, mode := range []string{"normal exit", "idle timeout", "parent deadline"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("CODEX_HOME", home)
			exit := make(chan error, 1)
			var timerStarted atomic.Bool
			e := &CodexExecutor{
				ForceReadOnly: true,
				runner:        taskCompleteRunner("019e3bbe-9788-79f1-b668-deadbeefcafe", "partial answer", exit),
				completionTimer: func(time.Duration) (<-chan time.Time, func()) {
					timerStarted.Store(true)
					return make(chan time.Time), func() {}
				},
			}
			deadline := 3 * time.Second
			switch mode {
			case "normal exit":
				exit <- nil
			case "idle timeout":
				e.IdleTimeout = 100 * time.Millisecond
			case "parent deadline":
				deadline = 100 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), deadline)
			defer cancel()
			result := e.Run(ctx, "review")
			if mode == "parent deadline" {
				require.ErrorIs(t, result.Error, context.DeadlineExceeded)
			} else {
				require.NoError(t, result.Error)
			}
			assert.Equal(t, "partial answer", result.Output)
			assert.Equal(t, mode == "idle timeout", result.IdleTimedOut)
			assert.False(t, timerStarted.Load(), "missing rollout cannot trigger grace completion")
			assert.Nil(t, result.Usage, "a missing rollout reports no usage")
		})
	}
}

func TestCodexUsage_result(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		usage      *codexUsage
		configured string
		want       *Usage
	}{
		{name: "nil accumulator", usage: nil},
		{name: "no totals", usage: &codexUsage{model: "gpt-6.2-astra"}},
		{
			// codex counts cache reads and cache writes inside input_tokens; the three Usage input
			// counts are disjoint, so their sum is codex's input_tokens again
			name:  "cache reads and writes subtracted from input",
			usage: &codexUsage{model: "gpt-6.2-astra", totals: &rolloutTokenUsage{InputTokens: 1000, CachedInputTokens: 600, CacheWriteInputTokens: 50, OutputTokens: 70}},
			want:  &Usage{Model: "gpt-6.2-astra", InputTokens: 350, CachedInputTokens: 600, CacheWriteInputTokens: 50, OutputTokens: 70},
		},
		{
			name:       "configured model when the rollout names none",
			usage:      &codexUsage{totals: &rolloutTokenUsage{InputTokens: 10, OutputTokens: 2}},
			configured: "gpt-cfg",
			want:       &Usage{Model: "gpt-cfg", InputTokens: 10, OutputTokens: 2},
		},
		{
			name:  "no model anywhere",
			usage: &codexUsage{totals: &rolloutTokenUsage{InputTokens: 10}},
			want:  &Usage{InputTokens: 10},
		},
		{
			name:  "inconsistent cache count never goes negative",
			usage: &codexUsage{totals: &rolloutTokenUsage{InputTokens: 10, CachedInputTokens: 30}},
			want:  &Usage{CachedInputTokens: 30},
		},
		{
			name:  "inconsistent cache write count never goes negative",
			usage: &codexUsage{totals: &rolloutTokenUsage{InputTokens: 10, CachedInputTokens: 8, CacheWriteInputTokens: 5}},
			want:  &Usage{CachedInputTokens: 8, CacheWriteInputTokens: 5},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.usage.result(tt.configured))
		})
	}
}

func TestCodexExecutor_processRolloutLine_Usage(t *testing.T) {
	t.Parallel()
	const (
		turn   = `{"type":"turn_context","payload":{"model":"gpt-6.2-astra","summary":"auto","sandbox_policy":{"type":"read-only"}}}`
		first  = `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":5,"output_tokens":10,"total_tokens":110}}}}`
		second = `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":300,"cached_input_tokens":200,"cache_write_input_tokens":7,"output_tokens":30,"total_tokens":330}}}}`
		empty  = `{"type":"event_msg","payload":{"type":"token_count","info":null}}`
	)
	tests := []struct {
		name   string
		lines  []string
		render bool
		want   codexUsage
	}{
		{
			name: "last token_count wins and null info keeps totals", lines: []string{turn, first, second, empty}, render: true,
			want: codexUsage{model: "gpt-6.2-astra", totals: &rolloutTokenUsage{InputTokens: 300, CachedInputTokens: 200, CacheWriteInputTokens: 7, OutputTokens: 30}},
		},
		{name: "null info only", lines: []string{turn, empty}, render: true, want: codexUsage{model: "gpt-6.2-astra"}},
		{name: "child rollout is not counted", lines: []string{turn, first, second}},
		{
			name:  "wrong envelope is ignored",
			lines: []string{`{"type":"response_item","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1}}}}`}, render: true,
		},
		{name: "malformed turn_context is ignored", lines: []string{`{"type":"turn_context","payload":{"model":7}}`}, render: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got codexUsage
			e := &CodexExecutor{}
			for _, line := range tt.lines {
				e.processRolloutLine([]byte(line), newCodexTimingState(), time.Now, tt.render, rolloutSinks{usage: &got})
				// a nil accumulator must be tolerated on every path
				e.processRolloutLine([]byte(line), newCodexTimingState(), time.Now, tt.render, rolloutSinks{})
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

// usageFixtureRun drives Run against rollout fixtures in an isolated CODEX_HOME. each
// call takes the next session id; its wait blocks until the tail has read the
// fixture's task_complete record, so every record before it has been processed, then
// runs beforeExit (to append late records) and exits cleanly.
type usageFixtureRun struct {
	dir     string
	started chan struct{}
}

func newUsageFixtureRun(t *testing.T) *usageFixtureRun {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", home)
	dir := filepath.Join(home, "sessions", "2026", "11", "15")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	return &usageFixtureRun{dir: dir, started: make(chan struct{}, 8)}
}

// install copies testdata/codex/<fixture> as the rollout of sessionID and returns its path.
func (f *usageFixtureRun) install(t *testing.T, fixture, sessionID, childID string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "codex", fixture)) //nolint:gosec // test fixture
	require.NoError(t, err)
	content := strings.NewReplacer("{{SESSION_ID}}", sessionID, "{{CHILD_ID}}", childID).Replace(string(data))
	id := sessionID
	if childID != "" {
		id = childID
	}
	path := filepath.Join(f.dir, "rollout-2026-11-15T10-00-00-"+id+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func (f *usageFixtureRun) executor(sessionIDs []string, beforeExit func(sessionID string)) *CodexExecutor {
	var calls atomic.Int32
	return &CodexExecutor{
		runner: &mockCodexRunner{runFunc: func(ctx context.Context, _ string, _ ...string) (CodexStreams, func() error, error) {
			id := sessionIDs[calls.Add(1)-1]
			return mockStreams("session id: "+id+"\n", "answer"), func() error {
				select {
				case <-f.started:
				case <-ctx.Done():
					return ctx.Err()
				}
				if beforeExit != nil {
					beforeExit(id)
				}
				return nil
			}, nil
		}},
		completionTimer: func(time.Duration) (<-chan time.Time, func()) {
			f.started <- struct{}{}
			return make(chan time.Time), func() {}
		},
	}
}

func TestCodexExecutor_Run_Usage(t *testing.T) {
	const (
		sessionID = "019e3bbe-9788-79f1-b668-0000000a0001"
		childID   = "019e3bbe-9788-79f1-b668-0000000a0002"
	)
	mainUsage := &Usage{Model: "gpt-6.2-astra", InputTokens: 5300, CachedInputTokens: 24000, CacheWriteInputTokens: 1200, OutputTokens: 1100}
	tests := []struct {
		name       string
		fixture    string
		child      bool
		configured string
		stripModel bool
		lateRecord string
		want       *Usage
	}{
		{name: "last token_count totals with cache reads and writes subtracted", fixture: "usage-rollout.jsonl", want: mainUsage},
		{name: "rollout model wins over configured model", fixture: "usage-rollout.jsonl", configured: "gpt-cfg", want: mainUsage},
		{
			name: "configured model without turn_context", fixture: "usage-rollout.jsonl", configured: "gpt-cfg", stripModel: true,
			want: &Usage{Model: "gpt-cfg", InputTokens: 5300, CachedInputTokens: 24000, CacheWriteInputTokens: 1200, OutputTokens: 1100},
		},
		{name: "no token_count totals", fixture: "no-usage-rollout.jsonl"},
		{name: "child totals are not counted", fixture: "no-usage-rollout.jsonl", child: true},
		{name: "child totals do not replace the main totals", fixture: "usage-rollout.jsonl", child: true, want: mainUsage},
		{
			// unterminated, so only the final drain after exit can read it
			name: "token_count in the final drain", fixture: "usage-rollout.jsonl",
			lateRecord: `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":40000,"cached_input_tokens":31000,"cache_write_input_tokens":1500,"output_tokens":1600,"total_tokens":41600}}}}`,
			want:       &Usage{Model: "gpt-6.2-astra", InputTokens: 7500, CachedInputTokens: 31000, CacheWriteInputTokens: 1500, OutputTokens: 1600},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newUsageFixtureRun(t)
			path := f.install(t, tt.fixture, sessionID, "")
			if tt.stripModel {
				data, err := os.ReadFile(path) //nolint:gosec // test temp file
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, bytes.ReplaceAll(data, []byte(`"model":"gpt-6.2-astra",`), nil), 0o600))
			}
			if tt.child {
				f.install(t, "usage-child-rollout.jsonl", sessionID, childID)
			}
			var beforeExit func(string)
			if tt.lateRecord != "" {
				beforeExit = func(string) {
					file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // test temp file
					require.NoError(t, err)
					_, err = file.WriteString(tt.lateRecord)
					require.NoError(t, err)
					require.NoError(t, file.Close())
				}
			}
			e := f.executor([]string{sessionID}, beforeExit)
			e.Model = tt.configured
			var childCommands atomic.Int32
			if tt.child {
				// enables child rollout discovery and proves the child was read
				e.CommandTimingHandler = func(string, time.Duration) { childCommands.Add(1) }
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			result := e.Run(ctx, "task")
			require.NoError(t, result.Error)
			assert.Equal(t, "answer", result.Output)
			assert.Equal(t, tt.want, result.Usage)
			if tt.child {
				assert.Equal(t, int32(1), childCommands.Load(), "the child rollout must have been read")
			}
		})
	}
}

func TestCodexExecutor_Run_UsageIsPerCall(t *testing.T) {
	const (
		first  = "019e3bbe-9788-79f1-b668-0000000b0001"
		second = "019e3bbe-9788-79f1-b668-0000000b0002"
	)
	f := newUsageFixtureRun(t)
	f.install(t, "usage-rollout.jsonl", first, "")
	f.install(t, "no-usage-rollout.jsonl", second, "")
	e := f.executor([]string{first, second}, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	firstResult := e.Run(ctx, "task")
	require.NoError(t, firstResult.Error)
	require.NotNil(t, firstResult.Usage)
	assert.Equal(t, int64(1100), firstResult.Usage.OutputTokens)

	secondResult := e.Run(ctx, "task")
	require.NoError(t, secondResult.Error)
	assert.Nil(t, secondResult.Usage, "a later call must not inherit the previous call's usage")
	assert.Equal(t, int64(1100), firstResult.Usage.OutputTokens, "the first result must not be mutated by a later call")
}
