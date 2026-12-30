package executor

import (
	"context"
	"fmt"
	"time"
)

const (
	// stallLoopBlocks is how many consecutive reasoning blocks of one size count as a loop.
	// codex splits long reasoning into blocks of a fixed token count, so real reasoning
	// gives full blocks of varying encrypted size, while a model repeating itself gives the
	// same size every time. healthy sessions were never seen with more than two in a row.
	stallLoopBlocks = 10
	// stallReasoningGap is the longest pause between two reasoning blocks that still counts
	// as reasoning; blocks arrive about every ten seconds. a longer one is a wait, such as
	// the retry-after an overloaded server asks for, or a sleeping computer.
	stallReasoningGap = 2 * time.Minute
)

// codexStallDetector finds a codex session that reasons without getting anywhere. codex
// itself does not recover from that: each internal retry resends the reasoning already
// received, loop included, so only a fresh session helps. idle timeouts do not see it,
// because reasoning records keep arriving. the detector acts only when one arrives, so
// a long command or a silent wait never triggers it.
type codexStallDetector struct {
	limit    time.Duration
	stop     func(reason string) // called at most once
	start    time.Time           // first block of the current uninterrupted reasoning
	last     time.Time           // latest block
	size     int                 // encrypted size of the latest block
	repeated int                 // consecutive blocks of that size
	stopped  bool
}

// newCodexStallDetector returns nil, which watches nothing, when limit is not positive.
func newCodexStallDetector(limit time.Duration, stop func(reason string)) *codexStallDetector {
	if limit <= 0 {
		return nil
	}
	return &codexStallDetector{limit: limit, stop: stop}
}

// observe takes one response_item of the main rollout. everything but reasoning is
// progress: a message, a tool call, or its output. now stands in for a timestamp the
// record lacks.
func (d *codexStallDetector) observe(payload rolloutPayload, timestamp string, now func() time.Time) {
	if d == nil || d.stopped {
		return
	}
	if payload.Type != "reasoning" {
		d.start, d.last, d.size, d.repeated = time.Time{}, time.Time{}, 0, 0
		return
	}

	at, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		at = now()
	}
	if d.last.IsZero() || at.Sub(d.last) > stallReasoningGap {
		d.start = at
	}
	d.last = at

	// the size count survives a pause: codex's retry resumes the same loop after it
	size := len(payload.EncryptedContent)
	switch size {
	case 0:
		d.repeated = 0
	case d.size:
		d.repeated++
	default:
		d.repeated = 1
	}
	d.size = size

	switch {
	case d.repeated >= stallLoopBlocks:
		d.report(fmt.Sprintf("reasoning is looping, %d identical-size blocks in a row", d.repeated))
	case at.Sub(d.start) >= d.limit:
		d.report(fmt.Sprintf("only reasoning for %s, no command or message", d.limit))
	}
}

func (d *codexStallDetector) report(reason string) {
	d.stopped = true
	d.stop(reason)
}

// codexStallError is the cancellation cause of a session stopped by codexStallDetector.
type codexStallError struct{ reason string }

func (e *codexStallError) Error() string { return "codex stalled: " + e.reason }

// stallCallback stops a session through cancel unless runDone says its process already
// exited: the final rollout drain runs after that and must not discard a finished answer.
func stallCallback(cancel context.CancelCauseFunc, runDone <-chan struct{}) func(reason string) {
	return func(reason string) {
		select {
		case <-runDone:
		default:
			cancel(&codexStallError{reason: reason})
		}
	}
}

// stallResult builds the Result of a stopped session. like an idle timeout it is not an
// error, and a limit or error diagnostic seen earlier still wins.
func (e *CodexExecutor) stallResult(stdoutContent, signal string, stderr stderrResult, reason string) Result {
	if patternErr := e.checkPatterns(stdoutContent, stderr); patternErr != nil {
		return Result{Output: stdoutContent, Signal: signal, Error: patternErr}
	}
	return Result{Output: stdoutContent, Signal: signal, StallReason: reason}
}
