package processor

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunRecordJSONRoundTrip(t *testing.T) {
	original := RunRecord{
		Version:        runRecordVersion,
		Plan:           "docs/plans/example.md",
		Branch:         "completion-report",
		BaseRef:        "master",
		Mode:           ModeFull,
		Executor:       "codex",
		TaskModel:      "gpt-5.6-sol:medium",
		ReviewModel:    "gpt-5.6-sol:high",
		StartedAt:      time.Date(2026, 9, 6, 1, 41, 47, 0, time.UTC),
		FinishedAt:     time.Date(2026, 9, 6, 2, 4, 5, 0, time.UTC),
		PhaseDurations: map[string]Duration{"task": Duration(3 * time.Second)},
		Validation:     &ValidationRunRecord{Duration: Duration(1500 * time.Millisecond), Runs: 2},
		Tasks:          TaskRunRecord{Iterations: 6, FailedRetries: 1},
		InternalReview: InternalReviewRunRecord{FirstRan: true, LoopIterations: 2, EndedBy: "review_done"},
		External: []ExternalReviewerRecord{
			{
				Key: "claude:opus:high", Label: "claude (opus:high)", Duration: Duration(1830 * time.Second),
				EndedBy: "done", HadFindings: true,
				Iterations: []ExternalIterationRecord{
					{Index: 1, ReviewerOutput: "finding", EvaluatorResponse: "fix it", Truncated: false},
				},
			},
		},
		PostReview: PostReviewRunRecord{Ran: true, Iterations: 1},
		Report:     "# Report: example",
		Stages: []StageChange{
			{Stage: "tasks", Code: 120, Tests: 80, Docs: 10, Other: 2, Deleted: 15},
			{Stage: "codex:gpt-6-astra:xhigh", Code: 9, Deleted: 1, Partial: true},
		},
		StageCursor:   &StageCursor{Stage: "post-review", Tree: "4b825dc642cb6eb9a060e54bf8d69288fbee4904"},
		StageBaseline: &StageBaseline{Additions: 40, Deletions: 3},
	}

	data, err := json.Marshal(original)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"duration_ms":1830000`)
	assert.Contains(t, string(data), `"task":3000`)
	assert.Contains(t, string(data), `"validation":{"duration_ms":1500,"runs":2}`)
	assert.Contains(t, string(data), `"stages":[{"stage":"tasks","code":120,"tests":80,"docs":10,"other":2,"deleted":15},`)
	assert.Contains(t, string(data), `"partial":true`)
	assert.Contains(t, string(data), `"stage_cursor":{"stage":"post-review","tree":"4b825dc642cb6eb9a060e54bf8d69288fbee4904"}`)
	assert.Contains(t, string(data), `"stage_baseline":{"additions":40,"deletions":3}`)

	var decoded RunRecord
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, original, decoded)
}

func TestTruncateForRecord(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		want          string
		wantTruncated bool
	}{
		{name: "below cap", input: strings.Repeat("a", runRecordTextCap-1), want: strings.Repeat("a", runRecordTextCap-1)},
		{name: "at cap", input: strings.Repeat("a", runRecordTextCap), want: strings.Repeat("a", runRecordTextCap)},
		{
			name: "above cap", input: strings.Repeat("a", runRecordTextCap+1),
			want: strings.Repeat("a", runRecordTextCap) + truncatedRecordMarker, wantTruncated: true,
		},
		{
			name: "multibyte boundary", input: strings.Repeat("a", runRecordTextCap-1) + "€suffix",
			want: strings.Repeat("a", runRecordTextCap-1) + truncatedRecordMarker, wantTruncated: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, truncated := truncateForRecord(tc.input)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.wantTruncated, truncated)
			assert.True(t, utf8.ValidString(got))
		})
	}
}

func TestRunRecordZeroValueMarshals(t *testing.T) {
	data, err := json.Marshal(RunRecord{})
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"version": 0,
		"plan": "",
		"branch": "",
		"base_ref": "",
		"mode": "",
		"executor": "",
		"task_model": "",
		"review_model": "",
		"started_at": "0001-01-01T00:00:00Z",
		"finished_at": "0001-01-01T00:00:00Z",
		"phase_durations": null,
		"tasks": {"iterations": 0, "failed_retries": 0},
		"internal_review": {"first_ran": false, "loop_iterations": 0, "ended_by": ""},
		"external": null,
		"post_review": {"ran": false, "iterations": 0},
		"report": ""
	}`, string(data))
}

func TestRunRecordLoadsWithoutStageFields(t *testing.T) {
	// a record written before stage measurement existed carries none of the stage keys
	legacy := `{
		"version": 1,
		"plan": "docs/plans/example.md",
		"branch": "example",
		"base_ref": "master",
		"mode": "full",
		"executor": "claude",
		"task_model": "claude:opus:high",
		"review_model": "",
		"started_at": "2026-09-06T01:41:47Z",
		"finished_at": "0001-01-01T00:00:00Z",
		"phase_durations": {"task": 3000},
		"tasks": {"iterations": 4, "failed_retries": 0},
		"internal_review": {"first_ran": true, "loop_iterations": 1, "ended_by": "review_done"},
		"external": [],
		"post_review": {"ran": false, "iterations": 0},
		"report": "",
		"pending_review_fixes": true
	}`

	var record RunRecord
	require.NoError(t, json.Unmarshal([]byte(legacy), &record))
	assert.Equal(t, runRecordVersion, record.Version)
	assert.Equal(t, 4, record.Tasks.Iterations)
	assert.True(t, record.PendingReviewFixes)
	assert.Nil(t, record.Stages)
	assert.Nil(t, record.StageCursor)
	assert.Nil(t, record.StageBaseline)
}

func TestDurationRejectsInvalidJSON(t *testing.T) {
	var duration Duration
	err := json.Unmarshal([]byte(`"not milliseconds"`), &duration)
	require.ErrorContains(t, err, "decode duration milliseconds")
}
