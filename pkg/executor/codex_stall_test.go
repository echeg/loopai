package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stallRecord is one main-rollout record of a stall scenario. size is the length of a
// reasoning block's encrypted content; kind overrides the default reasoning record.
type stallRecord struct {
	after time.Duration // since the previous record
	kind  string
	size  int
}

func (r stallRecord) line(t *testing.T, at time.Time) string {
	t.Helper()
	envelope, payload := "response_item", map[string]any{"type": r.kind}
	switch r.kind {
	case "", "reasoning":
		payload = map[string]any{"type": "reasoning", "summary": []any{}, "encrypted_content": strings.Repeat("x", r.size)}
	case "message":
		payload["role"] = "assistant"
	case "token_count", "item_completed":
		envelope = "event_msg"
	}
	data, err := json.Marshal(map[string]any{"timestamp": at.UTC().Format(time.RFC3339Nano), "type": envelope, "payload": payload})
	require.NoError(t, err)
	return string(data)
}

// reasoningRun returns n reasoning blocks every step, sized by size(i).
func reasoningRun(n int, step time.Duration, size func(i int) int) []stallRecord {
	records := make([]stallRecord, 0, n)
	for i := range n {
		records = append(records, stallRecord{after: step, size: size(i)})
	}
	return records
}

func TestCodexExecutor_processRolloutLine_Stall(t *testing.T) {
	t.Parallel()
	const limit = 10 * time.Minute
	varied := func(i int) int { return 9000 + i%7*20 }
	same := func(int) int { return 9420 }
	concat := func(parts ...[]stallRecord) []stallRecord {
		var all []stallRecord
		for _, p := range parts {
			all = append(all, p...)
		}
		return all
	}
	one := func(kind string) []stallRecord { return []stallRecord{{after: time.Second, kind: kind}} }

	tests := []struct {
		name    string
		limit   time.Duration
		child   bool
		records []stallRecord
		want    string // substring of the only reported reason; empty means no stall
	}{
		{name: "reasoning alone past the limit", limit: limit, records: reasoningRun(62, 10*time.Second, varied), want: "10m0s"},
		{name: "reasoning alone below the limit", limit: limit, records: reasoningRun(60, 10*time.Second, varied)},
		{name: "identical blocks", limit: limit, records: reasoningRun(10, 10*time.Second, same), want: "10 identical-size"},
		{name: "one block short of a loop", limit: limit, records: reasoningRun(9, 10*time.Second, same)},
		{name: "command between identical blocks", limit: limit, records: concat(
			reasoningRun(9, 10*time.Second, same), one("custom_tool_call"), reasoningRun(9, 10*time.Second, same))},
		{name: "command output restarts the clock", limit: limit, records: concat(
			reasoningRun(50, 10*time.Second, varied), one("custom_tool_call_output"), reasoningRun(50, 10*time.Second, varied))},
		{name: "message restarts the clock", limit: limit, records: concat(
			reasoningRun(50, 10*time.Second, varied), one("message"), reasoningRun(50, 10*time.Second, varied))},
		{name: "token counts and item events are not progress", limit: limit, records: concat(
			reasoningRun(31, 10*time.Second, varied), one("token_count"), one("item_completed"), reasoningRun(31, 10*time.Second, varied)), want: "10m0s"},
		{name: "loop continues across a retry", limit: limit, records: concat(
			reasoningRun(6, 10*time.Second, same), one("token_count"),
			[]stallRecord{{after: 312 * time.Second, size: 9420}}, reasoningRun(3, 10*time.Second, same)), want: "10 identical-size"},
		{name: "a server-directed wait is not reasoning time", limit: limit, records: concat(
			reasoningRun(20, 10*time.Second, varied),
			[]stallRecord{{after: 375 * time.Second, size: 9001}}, reasoningRun(20, 10*time.Second, varied))},
		{name: "long command is not reasoning time", limit: limit, records: concat(
			reasoningRun(3, 10*time.Second, varied), one("custom_tool_call"),
			[]stallRecord{{after: time.Hour, kind: "custom_tool_call_output"}}, reasoningRun(3, 10*time.Second, varied))},
		{name: "blocks without encrypted content are not a loop", limit: limit, records: reasoningRun(12, 10*time.Second, func(int) int { return 0 })},
		{name: "zero limit disables both checks", records: reasoningRun(100, 10*time.Second, same)},
		{name: "child agent is not watched", limit: limit, child: true, records: reasoningRun(100, 10*time.Second, same)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var reasons []string
			e := &CodexExecutor{}
			sinks := rolloutSinks{stall: newCodexStallDetector(tt.limit, func(reason string) { reasons = append(reasons, reason) })}
			at := time.Date(2026, 12, 30, 9, 53, 0, 0, time.UTC)
			for _, r := range tt.records {
				at = at.Add(r.after)
				e.processRolloutLine([]byte(r.line(t, at)), newCodexTimingState(), time.Now, !tt.child, sinks)
			}
			if tt.want == "" {
				assert.Empty(t, reasons)
				return
			}
			require.Len(t, reasons, 1, "a stall is reported once")
			assert.Contains(t, reasons[0], tt.want)
		})
	}
}

func TestCodexExecutor_processRolloutLine_StallWithoutTimestamp(t *testing.T) {
	t.Parallel()
	var reasons []string
	e := &CodexExecutor{}
	sinks := rolloutSinks{stall: newCodexStallDetector(time.Minute, func(reason string) { reasons = append(reasons, reason) })}
	at := time.Date(2026, 12, 30, 9, 53, 0, 0, time.UTC)
	for i := range 8 {
		at = at.Add(10 * time.Second)
		line := fmt.Sprintf(`{"type":"response_item","payload":{"type":"reasoning","encrypted_content":%q}}`, strings.Repeat("x", i+1))
		e.processRolloutLine([]byte(line), newCodexTimingState(), func() time.Time { return at }, true, sinks)
	}
	require.Len(t, reasons, 1, "arrival time stands in for a missing timestamp")
}

func TestCodexExecutor_Run_Stall(t *testing.T) {
	loop := func(t *testing.T) string {
		t.Helper()
		var b strings.Builder
		at := time.Now()
		for _, r := range reasoningRun(10, time.Second, func(int) int { return 9420 }) {
			at = at.Add(r.after)
			b.WriteString(r.line(t, at) + "\n")
		}
		return b.String()
	}

	t.Run("looping session is stopped without an error", func(t *testing.T) {
		sessionID, _ := taskCompleteFixture(t, loop(t))
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		e := &CodexExecutor{ReasoningTimeout: 10 * time.Minute, runner: taskCompleteRunner(sessionID, "", nil)}

		result := e.Run(ctx, "review")

		require.NoError(t, result.Error)
		require.NoError(t, ctx.Err(), "the detector must stop the session, not the test deadline")
		assert.Contains(t, result.StallReason, "10 identical-size")
		assert.False(t, result.IdleTimedOut)
	})

	t.Run("idle timeout does not mask the reason", func(t *testing.T) {
		sessionID, _ := taskCompleteFixture(t, loop(t))
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		e := &CodexExecutor{ReasoningTimeout: 10 * time.Minute, IdleTimeout: time.Minute, runner: taskCompleteRunner(sessionID, "", nil)}

		result := e.Run(ctx, "review")

		require.NoError(t, result.Error)
		assert.Contains(t, result.StallReason, "10 identical-size")
		assert.False(t, result.IdleTimedOut)
	})

	t.Run("records drained after the process exited do not stop it", func(t *testing.T) {
		runDone := make(chan struct{})
		var cause error
		stop := stallCallback(func(err error) { cause = err }, runDone)
		stop("live")
		require.Error(t, cause)
		cause = nil
		close(runDone)
		stop("late")
		require.NoError(t, cause)
	})

	t.Run("limit diagnostic wins over a stall", func(t *testing.T) {
		e := &CodexExecutor{LimitPatterns: []string{"usage limit"}}
		result := e.stallResult("", "", stderrResult{limitMatch: "usage limit"}, "looping")
		var limitErr *LimitPatternError
		require.ErrorAs(t, result.Error, &limitErr)
		assert.Empty(t, result.StallReason)
	})
}

func TestCodexExecutor_processStderr_Reconnect(t *testing.T) {
	t.Parallel()
	stderr := strings.Join([]string{
		"ERROR: Reconnecting... 1/5",
		"ERROR: Reconnecting... 1/5", // a later request can fail its own first attempt
		"ERROR: Reconnecting... waiting for network",
		"ERROR: Reconnecting... waiting for network",
		"ERROR: Reconnecting... 2/5",
		"ERROR: Reconnecting... waiting for network",
		"ERROR: something else",
		`log.Print("ERROR: Reconnecting... 3/5")`,
		"Reconnecting... 4/5",
	}, "\n")
	var got []string
	e := &CodexExecutor{OutputHandler: func(text string) { got = append(got, strings.TrimSpace(text)) }}
	res := e.processStderr(context.Background(), strings.NewReader(stderr), stderrStreamOpts{})
	require.NoError(t, res.err)
	assert.Equal(t, []string{
		"codex: Reconnecting... 1/5",
		"codex: Reconnecting... 1/5",
		"codex: Reconnecting... waiting for network",
		"codex: Reconnecting... 2/5",
		"codex: Reconnecting... waiting for network",
	}, got)
}
