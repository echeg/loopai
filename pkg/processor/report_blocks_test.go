package processor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/ralphex/pkg/executor"
	"github.com/umputun/ralphex/pkg/processor/mocks"
	"github.com/umputun/ralphex/pkg/status"
)

func TestRenderStageTable(t *testing.T) {
	tests := []struct {
		name   string
		record RunRecord
		want   string
	}{
		{name: "no entries", record: RunRecord{}, want: ""},
		{name: "full mode with ratio column", record: RunRecord{Stages: []StageChange{
			{Stage: stageTasks, Code: 1840, Tests: 960, Docs: 210, Deleted: 180},
			{Stage: stageInternalReview, Code: 120, Tests: 310, Docs: 40, Deleted: 25},
			{Stage: "codex:gpt-6-astra:xhigh", Code: 16, Tests: 63, Docs: 15, Deleted: 2},
			{Stage: stagePostReview},
		}}, want: "| stage | code | tests | docs | other | added | deleted | vs tasks |\n" +
			"|---|---:|---:|---:|---:|---:|---:|---:|\n" +
			"| tasks | +1840 | +960 | +210 | +0 | +3010 | -180 | 100% |\n" +
			"| internal review | +120 | +310 | +40 | +0 | +470 | -25 | +16% |\n" +
			"| codex:gpt-6-astra:xhigh | +16 | +63 | +15 | +0 | +94 | -2 | +3% |\n" +
			"| post-review | +0 | +0 | +0 | +0 | +0 | -0 | +0% |"},
		{name: "baseline hides ratio and adds a line", record: RunRecord{
			Stages:        []StageChange{{Stage: stageTasks, Code: 10, Deleted: 2}, {Stage: stagePostReview, Other: 1}},
			StageBaseline: &StageBaseline{Additions: 40, Deletions: 7},
		}, want: "| stage | code | tests | docs | other | added | deleted |\n" +
			"|---|---:|---:|---:|---:|---:|---:|\n" +
			"| tasks | +10 | +0 | +0 | +0 | +10 | -2 |\n" +
			"| post-review | +0 | +0 | +0 | +1 | +1 | -0 |\n\n" +
			"Before measurement began the branch already differed from its base by +40 / -7 lines; " +
			"those lines belong to no row."},
		{name: "partial entry", record: RunRecord{Stages: []StageChange{
			{Stage: stageTasks, Code: 4}, {Stage: "claude:opus", Tests: 2, Partial: true},
		}}, want: "| stage | code | tests | docs | other | added | deleted | vs tasks |\n" +
			"|---|---:|---:|---:|---:|---:|---:|---:|\n" +
			"| tasks | +4 | +0 | +0 | +0 | +4 | -0 | 100% |\n" +
			"| claude:opus (partial) | +0 | +2 | +0 | +0 | +2 | -0 | +50% |"},
		{name: "zero-line tasks hides ratio", record: RunRecord{Stages: []StageChange{
			{Stage: stageTasks}, {Stage: stageInternalReview, Code: 3},
		}}, want: "| stage | code | tests | docs | other | added | deleted |\n" +
			"|---|---:|---:|---:|---:|---:|---:|\n" +
			"| tasks | +0 | +0 | +0 | +0 | +0 | -0 |\n" +
			"| internal review | +3 | +0 | +0 | +0 | +3 | -0 |"},
		{name: "no tasks entry in review mode", record: RunRecord{Stages: []StageChange{
			{Stage: "codex:gpt", Code: 2}, {Stage: stagePostReview, Code: 1},
		}}, want: "| stage | code | tests | docs | other | added | deleted |\n" +
			"|---|---:|---:|---:|---:|---:|---:|\n" +
			"| codex:gpt | +2 | +0 | +0 | +0 | +2 | -0 |\n" +
			"| post-review | +1 | +0 | +0 | +0 | +1 | -0 |"},
		{name: "reviewer keys with pipes are escaped", record: RunRecord{Stages: []StageChange{
			{Stage: "custom:a|b", Code: 1},
		}}, want: "| stage | code | tests | docs | other | added | deleted |\n" +
			"|---|---:|---:|---:|---:|---:|---:|\n" +
			"| custom:a\\|b | +1 | +0 | +0 | +0 | +1 | -0 |"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, renderStageTable(tc.record))
		})
	}
}

func TestRenderStageTable_RowOrder(t *testing.T) {
	// per-task cadence records stages as they first open: tasks, then a reviewer, then internal
	// review and a second reviewer at the end; the table still reads tasks, internal review,
	// reviewers in first-open order, post-review
	record := RunRecord{Stages: []StageChange{
		{Stage: stagePostReview, Code: 1},
		{Stage: "codex:b", Code: 1},
		{Stage: stageTasks, Code: 1},
		{Stage: "claude:a", Code: 1},
		{Stage: stageInternalReview, Code: 1},
	}}
	rows := strings.Split(renderStageTable(record), "\n")[2:]
	names := make([]string, 0, len(rows))
	for _, line := range rows {
		names = append(names, strings.TrimSpace(strings.Split(line, "|")[1]))
	}
	assert.Equal(t, []string{stageTasks, stageInternalReview, "codex:b", "claude:a", stagePostReview}, names)
	assert.Equal(t, stagePostReview, record.Stages[0].Stage, "the record itself is not reordered")
}

func TestInsertReportBlocks(t *testing.T) {
	const table = "| stage |\n|---|\n| tasks |"
	taskBlock := renderTaskBlock("Fix the thing.")
	tests := []struct {
		name        string
		report      string
		taskBlock   string
		table       string
		want        string
		wantMissing []string
	}{
		{name: "model-authored report",
			report:    "# Report: x\nmeta\n\n## Summary\n\nDelivered it.\n\n## Change scope\nTwo files.\n\n## Evidence\nnone",
			taskBlock: taskBlock, table: table,
			want: "# Report: x\nmeta\n\n## Summary\n**Task (from the plan):**\n\nFix the thing.\n\n**Result:**\n\nDelivered it.\n\n" +
				"## Change scope\n| stage |\n|---|\n| tasks |\n\nTwo files.\n\n## Evidence\nnone"},
		{name: "crlf report is normalized",
			report:    "# Report: x\r\n## Summary\r\nDone.\r\n## Change scope\r\nFiles.",
			taskBlock: taskBlock, table: table,
			want: "# Report: x\n## Summary\n**Task (from the plan):**\n\nFix the thing.\n\n**Result:**\n\nDone.\n" +
				"## Change scope\n| stage |\n|---|\n| tasks |\n\nFiles."},
		{name: "empty blocks insert nothing",
			report: "# Report: x\n\n## Summary\nDone.", want: "# Report: x\n\n## Summary\nDone."},
		{name: "missing summary",
			report:    "# Report: x\n\n## Change scope\nFiles.",
			taskBlock: taskBlock, table: table,
			want:        "# Report: x\n\n## Change scope\n| stage |\n|---|\n| tasks |\n\nFiles.",
			wantMissing: []string{reportSummaryHeading}},
		{name: "missing change scope",
			report:    "# Report: x\n\n## Summary\nDone.",
			taskBlock: taskBlock, table: table,
			want:        "# Report: x\n\n## Summary\n**Task (from the plan):**\n\nFix the thing.\n\n**Result:**\n\nDone.",
			wantMissing: []string{reportChangeScopeHeading}},
		{name: "missing heading with empty block is not reported",
			report: "# Report: x\n\n## Summary\nDone.", table: "",
			taskBlock: taskBlock,
			want:      "# Report: x\n\n## Summary\n**Task (from the plan):**\n\nFix the thing.\n\n**Result:**\n\nDone."},
		{name: "heading inside a fenced block is skipped",
			report:    "# Report: x\n\n## Evidence\n```md\n## Summary\n```\n\n## Summary\nDone.",
			taskBlock: taskBlock,
			want: "# Report: x\n\n## Evidence\n```md\n## Summary\n```\n\n## Summary\n**Task (from the plan):**\n\n" +
				"Fix the thing.\n\n**Result:**\n\nDone."},
		{name: "only fenced headings count as missing",
			report:      "# Report: x\n\n~~~\n## Change scope\n~~~",
			table:       table,
			want:        "# Report: x\n\n~~~\n## Change scope\n~~~",
			wantMissing: []string{reportChangeScopeHeading}},
		{name: "empty section body",
			report:    "# Report: x\n\n## Summary\n\n## Change scope\n",
			taskBlock: taskBlock, table: table,
			want: "# Report: x\n\n## Summary\n**Task (from the plan):**\n\nFix the thing.\n\n**Result:**\n\n" +
				"## Change scope\n| stage |\n|---|\n| tasks |"},
		{name: "level-three heading with the same name is not the section",
			report: "# Report: x\n\n### Summary\nno\n\n## Summary\nyes", taskBlock: taskBlock,
			want: "# Report: x\n\n### Summary\nno\n\n## Summary\n**Task (from the plan):**\n\nFix the thing.\n\n**Result:**\n\nyes"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, missing := insertReportBlocks(tc.report, tc.taskBlock, tc.table)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.wantMissing, missing)
		})
	}
}

func TestInsertReportBlocks_FactsOnlyReport(t *testing.T) {
	record := RunRecord{Plan: "docs/plans/20261209-thing.md", Stages: []StageChange{{Stage: stageTasks, Code: 5}}}
	report := factsOnlyReport(record, RunFacts{})
	got, missing := insertReportBlocks(report, renderTaskBlock("Fix the thing."), renderStageTable(record))

	assert.Empty(t, missing)
	assert.Contains(t, got, "## Summary\n**Task (from the plan):**\n\nFix the thing.\n\n**Result:**\n\n- task iterations: 0\n")
	assert.Contains(t, got, "## Change scope\n| stage | code |")
	assert.Contains(t, got, "| tasks | +5 | +0 | +0 | +0 | +5 | -0 | 100% |\n\n- commits: 0\n")

	sections := strings.Split(got, "\n## ")
	require.Len(t, sections, 11, "the eleven-section contract keeps its ten level-two headings")
}

func TestRenderTaskBlock(t *testing.T) {
	assert.Empty(t, renderTaskBlock(""))
	assert.Empty(t, renderTaskBlock("  \n "))
	assert.Equal(t, "**Task (from the plan):**\n\nDo it.\n\n**Result:**", renderTaskBlock("\nDo it.\n"))
}

func TestRenderTaskBlock_PlanResultLabel(t *testing.T) {
	overview := "Goal.\n\n**Result:**\n\n  **Result:**  \n- **Result:** inline stays\n```md\n**Result:**\n```"
	block := renderTaskBlock(overview)
	assert.Equal(t, "**Task (from the plan):**\n\nGoal.\n\n__Result:__\n\n  __Result:__  \n- **Result:** inline stays\n"+
		"```md\n**Result:**\n```\n\n**Result:**", block, "only unfenced label lines are rewritten")

	task, result := SplitReportSummary(block + "\n\nDelivered it.")
	assert.Equal(t, strings.TrimPrefix(strings.TrimSuffix(block, "\n\n**Result:**"), "**Task (from the plan):**\n\n"), task)
	assert.Equal(t, "Delivered it.", result, "the split happens at loopai's label, not the plan's")
}

func TestSplitReportSummary(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantTask   string
		wantResult string
	}{
		{name: "no labels", body: "Delivered it.\n\nMore.", wantResult: "Delivered it.\n\nMore."},
		{name: "empty", body: ""},
		{name: "task block", body: "**Task (from the plan):**\n\nFix the thing.\n\n**Result:**\n\nDelivered it.",
			wantTask: "Fix the thing.", wantResult: "Delivered it."},
		{name: "crlf", body: "**Task (from the plan):**\r\n\r\nFix.\r\n\r\n**Result:**\r\n\r\nDone.",
			wantTask: "Fix.", wantResult: "Done."},
		{name: "facts-only counters", body: "**Task (from the plan):**\n\nFix.\n\n**Result:**\n\n- task iterations: 1\n- failed retries: 0",
			wantTask: "Fix.", wantResult: "- task iterations: 1\n- failed retries: 0"},
		{name: "result label inside a fence in the overview",
			body:     "**Task (from the plan):**\n\n```md\n**Result:**\n```\n\n**Result:**\n\nDone.",
			wantTask: "```md\n**Result:**\n```", wantResult: "Done."},
		{name: "task label without result label", body: "**Task (from the plan):**\n\nFix.",
			wantResult: "**Task (from the plan):**\n\nFix."},
		{name: "task label not at the start", body: "Intro.\n**Task (from the plan):**\n\nFix.\n\n**Result:**\n\nDone.",
			wantResult: "Intro.\n**Task (from the plan):**\n\nFix.\n\n**Result:**\n\nDone."},
		{name: "empty result", body: "**Task (from the plan):**\n\nFix.\n\n**Result:**", wantTask: "Fix."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			task, result := SplitReportSummary(tc.body)
			assert.Equal(t, tc.wantTask, task)
			assert.Equal(t, tc.wantResult, result)
		})
	}
}

func TestSplitReportSummary_RoundTripsInsertion(t *testing.T) {
	report, _ := insertReportBlocks("# Report: x\n\n## Summary\nDelivered.\n\n## Change scope\nx",
		renderTaskBlock("Fix the thing.\n\n### Detail\n- one"), "")
	body := strings.TrimSpace(strings.SplitN(strings.SplitN(report, "## Summary\n", 2)[1], "\n## ", 2)[0])
	task, result := SplitReportSummary(body)
	assert.Equal(t, "Fix the thing.\n\n### Detail\n- one", task)
	assert.Equal(t, "Delivered.", result)
}

func TestRunner_ReportInsertsTaskBlockAndStageTable(t *testing.T) {
	tests := []struct {
		name        string
		modelOutput string
		wantResult  string
	}{
		{name: "model-authored report",
			modelOutput: "# Report: feature\n\n## Summary\nDelivered.\n\n## Change scope\nOne file.",
			wantResult:  "**Result:**\n\nDelivered.\n\n## Change scope\n| stage |"},
		{name: "facts-only fallback", modelOutput: "no report here",
			wantResult: "**Result:**\n\n- task iterations: 0\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			planFile := filepath.Join(root, "20261209-feature.md")
			require.NoError(t, os.WriteFile(planFile, []byte("# Feature\n\n## Overview\nShip the feature.\n\n## Validation Commands\n- `go test ./...`\n"), 0o600))
			lines := newStageLinesGit()
			r := NewWithExecutors(Config{
				Mode: ModeCodexOnly, PlanFile: planFile, DefaultBranch: "main", ReportEnabled: true,
				AppConfig: testAppConfig(t),
			}, newRunnerMockLogger(""), Executors{Task: newMockExecutor(nil)}, &status.PhaseHolder{})
			r.SetRunRecordStore(&runRecordMemoryStore{})
			r.SetStageGit(lines)
			r.phases.external = testExternalReviewPhase{toolValue: "codex", hadFindings: true}
			r.phases.review = testReviewPhase{loopFunc: func(context.Context, string) error {
				lines.edit("pkg/a.go", 5)
				lines.edit("pkg/a_test.go", 2)
				return nil
			}}
			r.phases.finalize = testFinalizePhase{}
			r.phases.report = testReportPhase{runFunc: func(_ context.Context, facts string) (string, error) {
				assert.Contains(t, facts, "## Stage changes\n| stage | code |")
				return tc.modelOutput, nil
			}}

			require.NoError(t, r.Run(t.Context()))
			report := r.Report()
			assert.Contains(t, report, "## Summary\n**Task (from the plan):**\n\nShip the feature.\n\n"+tc.wantResult)
			assert.Contains(t, report, "| post-review | +5 | +2 | +0 | +0 | +7 | -0 |")
		})
	}
}

func TestRunner_ReportMissingHeadingLogsOnce(t *testing.T) {
	root := t.TempDir()
	planFile := filepath.Join(root, "20261209-feature.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Feature\n\n## Overview\nShip it.\n"), 0o600))
	log := newRunnerMockLogger("")
	r := NewWithExecutors(Config{Mode: ModeCodexOnly, PlanFile: planFile, ReportEnabled: true, AppConfig: testAppConfig(t)},
		log, Executors{Task: newMockExecutor([]executor.Result{})}, &status.PhaseHolder{})
	r.phases.external = testExternalReviewPhase{toolValue: "none"}
	r.phases.finalize = testFinalizePhase{}
	r.phases.report = testReportPhase{runFunc: func(context.Context, string) (string, error) {
		return "# Report: custom\n\n## Outcome\nDone.", nil
	}}

	require.NoError(t, r.Run(t.Context()))
	assert.Equal(t, "# Report: custom\n\n## Outcome\nDone.", r.Report())
	assert.Equal(t, 1, countMissingSectionLogs(log), "only the task block has content; no stage git means no table")
}

func countMissingSectionLogs(log *mocks.LoggerMock) int {
	count := 0
	for _, call := range log.PrintCalls() {
		if strings.HasPrefix(call.Format, "completion report: no %q section") {
			count++
		}
	}
	return count
}
