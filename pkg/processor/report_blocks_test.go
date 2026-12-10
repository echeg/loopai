package processor

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yuin/goldmark"
	gmhtml "github.com/yuin/goldmark/renderer/html"
	xhtml "golang.org/x/net/html"

	"github.com/umputun/ralphex/pkg/executor"
	"github.com/umputun/ralphex/pkg/plan"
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
			want: "# Report: x\nmeta\n\n## Summary\n**Task (from the plan):**\n\n> Fix the thing.\n\n**Result:**\n\nDelivered it.\n\n" +
				"## Change scope\n| stage |\n|---|\n| tasks |\n\nTwo files.\n\n## Evidence\nnone"},
		{name: "crlf report is normalized",
			report:    "# Report: x\r\n## Summary\r\nDone.\r\n## Change scope\r\nFiles.",
			taskBlock: taskBlock, table: table,
			want: "# Report: x\n## Summary\n**Task (from the plan):**\n\n> Fix the thing.\n\n**Result:**\n\nDone.\n" +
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
			want:        "# Report: x\n\n## Summary\n**Task (from the plan):**\n\n> Fix the thing.\n\n**Result:**\n\nDone.",
			wantMissing: []string{reportChangeScopeHeading}},
		{name: "missing heading with empty block is not reported",
			report: "# Report: x\n\n## Summary\nDone.", table: "",
			taskBlock: taskBlock,
			want:      "# Report: x\n\n## Summary\n**Task (from the plan):**\n\n> Fix the thing.\n\n**Result:**\n\nDone."},
		{name: "heading inside a fenced block is skipped",
			report:    "# Report: x\n\n## Evidence\n```md\n## Summary\n```\n\n## Summary\nDone.",
			taskBlock: taskBlock,
			want: "# Report: x\n\n## Evidence\n```md\n## Summary\n```\n\n## Summary\n**Task (from the plan):**\n\n" +
				"> Fix the thing.\n\n**Result:**\n\nDone."},
		{name: "only fenced headings count as missing",
			report:      "# Report: x\n\n~~~\n## Change scope\n~~~",
			table:       table,
			want:        "# Report: x\n\n~~~\n## Change scope\n~~~",
			wantMissing: []string{reportChangeScopeHeading}},
		{name: "empty section body",
			report:    "# Report: x\n\n## Summary\n\n## Change scope\n",
			taskBlock: taskBlock, table: table,
			want: "# Report: x\n\n## Summary\n**Task (from the plan):**\n\n> Fix the thing.\n\n**Result:**\n\n" +
				"## Change scope\n| stage |\n|---|\n| tasks |"},
		{name: "level-three heading with the same name is not the section",
			report: "# Report: x\n\n### Summary\nno\n\n## Summary\nyes", taskBlock: taskBlock,
			want: "# Report: x\n\n### Summary\nno\n\n## Summary\n**Task (from the plan):**\n\n> Fix the thing.\n\n**Result:**\n\nyes"},
		{name: "unclosed fence line indented four columns hides no later heading",
			report:    "# Report: x\n\n## Summary\nAn opener such as\n\n    ~~~\n\nis code.\n\n## Change scope\nFiles.",
			taskBlock: taskBlock, table: table,
			want: "# Report: x\n\n## Summary\n**Task (from the plan):**\n\n> Fix the thing.\n\n**Result:**\n\nAn opener such as\n\n" +
				"    ~~~\n\nis code.\n\n## Change scope\n| stage |\n|---|\n| tasks |\n\nFiles."},
		{name: "fence lines indented four columns in separate sections do not pair",
			report:    "# Report: x\n\n## Summary\nDone.\n\n    ~~~\n\n## Change scope\nFiles.\n\n## Validation\n    ~~~",
			taskBlock: taskBlock, table: table,
			want: "# Report: x\n\n## Summary\n**Task (from the plan):**\n\n> Fix the thing.\n\n**Result:**\n\nDone.\n\n    ~~~\n\n" +
				"## Change scope\n| stage |\n|---|\n| tasks |\n\nFiles.\n\n## Validation\n    ~~~"},
		{name: "list item fence opened four columns deep hides no later heading",
			report:    "# Report: x\n\n## Summary\n- Example output:\n    ~~~text\n    sample\n  ~~~\n\n## Change scope\nFiles.",
			taskBlock: taskBlock, table: table,
			want: "# Report: x\n\n## Summary\n**Task (from the plan):**\n\n> Fix the thing.\n\n**Result:**\n\n- Example output:\n" +
				"    ~~~text\n    sample\n  ~~~\n\n## Change scope\n| stage |\n|---|\n| tasks |\n\nFiles."},
		{name: "heading inside an HTML comment is skipped",
			report: "# Report: x\n\n<!--\n## Change scope\n-->\n\n## Change scope\nFiles.",
			table:  table,
			want:   "# Report: x\n\n<!--\n## Change scope\n-->\n\n## Change scope\n| stage |\n|---|\n| tasks |\n\nFiles."},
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
	assert.Contains(t, got, "## Summary\n**Task (from the plan):**\n\n> Fix the thing.\n\n**Result:**\n\n- task iterations: 0\n")
	assert.Contains(t, got, "## Change scope\n| stage | code |")
	assert.Contains(t, got, "| tasks | +5 | +0 | +0 | +0 | +5 | -0 | 100% |\n\n- commits: 0\n")

	sections := strings.Split(got, "\n## ")
	require.Len(t, sections, 11, "the eleven-section contract keeps its ten level-two headings")
}

func TestRenderTaskBlock(t *testing.T) {
	assert.Empty(t, renderTaskBlock(""))
	assert.Empty(t, renderTaskBlock("  \n "))
	assert.Equal(t, "**Task (from the plan):**\n\n> Do it.\n\n**Result:**", renderTaskBlock("\nDo it.\n"))
	assert.Equal(t, "**Task (from the plan):**\n\n> Do it.\n>\n> - one\n>\n>     code\n\n**Result:**",
		renderTaskBlock("Do it.\n\n- one\n  \n    code"), "a blank or whitespace-only line is a bare quote marker")
}

func TestExpandLeadingTabs(t *testing.T) {
	for _, tc := range []struct{ line, want string }{
		{line: "", want: ""},
		{line: "text", want: "text"},
		{line: "  spaces only", want: "  spaces only"},
		{line: "\tcode", want: "    code"},
		{line: "\t\tdeeper", want: "        deeper"},
		{line: "  \tto the next stop", want: "    to the next stop"},
		{line: "    \tafter four", want: "        after four"},
		{line: "inner\ttab stays", want: "inner\ttab stays"},
		{line: "\t", want: "    "},
	} {
		assert.Equal(t, tc.want, expandLeadingTabs(tc.line), "%q", tc.line)
	}
}

func TestRenderTaskBlock_IndentedHeadingStaysCode(t *testing.T) {
	overview := boundTaskOverview(plan.Overview("# Plan\n\n## Overview\n\n    ## Risk\n    high\n\n\t## Tab\n\nShip it.\n\n## Context\nx\n"))
	block := renderTaskBlock(overview)
	assert.Equal(t, "**Task (from the plan):**\n\n>     ## Risk\n>     high\n>\n>     ## Tab\n>\n> Ship it.\n\n**Result:**", block,
		"indented lines stay indented code inside the quote")

	report, missing := insertReportBlocks("# Report: x\n\n## Summary\nDelivered.\n\n## Risk\nlow", block, "")
	require.Empty(t, missing)
	var headings []string
	for line := range strings.SplitSeq(report, "\n") {
		if strings.HasPrefix(line, "## ") {
			headings = append(headings, line)
		}
	}
	assert.Equal(t, []string{"## Summary", "## Risk"}, headings, "the plan's indented example adds no report heading")
	_, summary, _ := strings.Cut(report, "## Summary\n")
	summary, _, _ = strings.Cut(summary, "\n## Risk\n")
	_, result := SplitReportSummary(summary)
	assert.Equal(t, "Delivered.", result)
}

func TestRenderTaskBlock_InlineTripleBacktickSpan(t *testing.T) {
	// ```example``` is an inline code span in CommonMark, so it must not open a fence that copies the
	// plan's later headings into Summary and gets a synthesized closer the report reads as an opener
	content := "# Plan\n\n## Overview\n\n```example``` runs first.\n\n## Implementation Steps\n\n### Task 1: x\n- [ ] y\n"
	overview := boundTaskOverview(plan.Overview(content))
	assert.Equal(t, "```example``` runs first.", overview)
	block := renderTaskBlock(overview)

	report, missing := insertReportBlocks("# Report: x\n\n## Summary\nDelivered.\n\n## Risk\nlow", block, "")
	require.Empty(t, missing)
	var headings []string
	for line := range strings.SplitSeq(report, "\n") {
		if strings.HasPrefix(line, "## ") {
			headings = append(headings, line)
		}
	}
	assert.Equal(t, []string{"## Summary", "## Risk"}, headings, "no plan heading is copied into the report")
	_, summary, _ := strings.Cut(report, "## Summary\n")
	summary, _, _ = strings.Cut(summary, "\n## Risk\n")
	_, result := SplitReportSummary(summary)
	assert.Equal(t, "Delivered.", result)
}

func TestRenderTaskBlock_PlanResultLabel(t *testing.T) {
	overview := "Goal.\n\n**Result:**\n\n  **Result:**  \n- **Result:** inline\n```md\n**Result:**\n```"
	block := renderTaskBlock(overview)
	assert.Equal(t, "**Task (from the plan):**\n\n> Goal.\n>\n> **Result:**\n>\n>   **Result:**  \n> - **Result:** inline\n"+
		"> ```md\n> **Result:**\n> ```\n\n**Result:**", block, "the plan's label lines are quoted, not rewritten")

	task, result := SplitReportSummary(block + "\n\nDelivered it.")
	assert.Equal(t, overview, task, "the task comes back unquoted")
	assert.Equal(t, "Delivered it.", result, "the split happens at loopai's label, not the plan's")
}

// TestRenderTaskBlock_ContainsOverviewMarkdown covers plan overviews whose Markdown a CommonMark
// renderer leaves open past the overview when it is inserted verbatim, which on the PR page put the
// result and every later section inside a code block or an HTML comment. Every overview line must be
// quoted and the quote must end at a blank line before the result label, which is what closes the
// open block there; loopai's own readers must see the report's sections unchanged, and so must a
// browser reading the rendered page, which no Markdown container stops from extending a comment the
// overview leaves open over the rest of the page.
func TestRenderTaskBlock_ContainsOverviewMarkdown(t *testing.T) {
	for name, overview := range map[string]string{
		"column-0 closer of a fence opened four columns deep": "Intro.\n\n    ```sh\n```\nAfter.",
		"list item fence closed at column 0":                  "- Run:\n  ```sh\n  make\n```\nAfter.",
		"list item fence with a dedented line":                "- Run:\n  ```sh\nmake\n  ```\nAfter.",
		"heading behind a fence opened four columns deep":     "Intro.\n\n    ```sh\n## Risk\nPlan risk.\n    ```",
		"tab-indented fence around a heading":                 "Intro.\n\n\t~~~\n## Risk\nPlan risk.\n\t~~~",
		"unclosed HTML comment":                               "Text\n<!--",
		"unclosed HTML comment in a list item":                "- Note:\n  <!--\n  hidden",
		"second comment on a closed comment's line":           "<!-- a --> <!-- b\nmore",
		"unclosed processing instruction":                     "Text\n\n<?php echo 1;",
		"unclosed fence":                                      "Text\n```sh\nmake",
		"unclosed single-quoted attribute in a block tag":     "Text\n\n<div title='cut",
		"unclosed double-quoted attribute in a block tag":     "Text\n\n<div title=\"cut",
		"unclosed unquoted attribute in a block tag":          "Text\n\n<div title=cut",
		"block tag cut after its name":                        "Text\n\n<div",
		"unclosed end tag":                                    "Text\n\n</div class='cut",
		"block tag attribute cut by the overview cap":         "Text\n\n<div title='" + strings.Repeat("a", taskOverviewRuneCap) + "'>\n</div>",
		"table cell cut by the overview cap":                  "Text\n\n<table><tr><td>" + strings.Repeat("a", taskOverviewRuneCap) + "</td></tr></table>",
		"table cell in details cut by the overview cap": "<details><summary>s</summary>\n<table><tr><td>" +
			strings.Repeat("a", taskOverviewRuneCap) + "</td></tr></table>\n</details>",
		"unclosed table row":         "Text\n\n<table><tr>",
		"unclosed template":          "Text\n\n<template>cut",
		"unclosed object":            "Text\n\n<object>cut",
		"unclosed MathML mi element": "Text\n\n<math><mi>cut",
	} {
		t.Run(name, func(t *testing.T) {
			block := renderTaskBlock(boundTaskOverview(overview))
			lines := strings.Split(block, "\n")
			require.Greater(t, len(lines), 4)
			assert.Equal(t, []string{reportTaskLabel, ""}, lines[:2])
			assert.Equal(t, []string{"", reportResultLabel}, lines[len(lines)-2:], "a blank line ends the quote")
			for _, line := range lines[2 : len(lines)-2] {
				assert.True(t, line == ">" || strings.HasPrefix(line, "> "), "unquoted overview line %q", line)
			}

			report, missing := insertReportBlocks("# Report: x\n\n## Summary\nDelivered.\n\n## Change scope\nFiles.\n\n## Risk\nlow",
				block, "| stage |\n|---|")
			require.Empty(t, missing)
			reportLines := strings.Split(report, "\n")
			headingLines := ReportHeadingLines(reportLines)
			var headings []string
			for i, line := range reportLines {
				if headingLines[i] && strings.HasPrefix(line, "## ") {
					headings = append(headings, line)
				}
			}
			assert.Equal(t, []string{"## Summary", "## Change scope", "## Risk"}, headings)
			_, summary, _ := strings.Cut(report, "## Summary\n")
			summary, _, _ = strings.Cut(summary, "\n## Change scope\n")
			task, result := SplitReportSummary(summary)
			assert.Equal(t, strings.ReplaceAll(boundTaskOverview(overview), "\t", "    "), task)
			assert.Equal(t, "Delivered.", result)

			pageHeadings, paragraphs := renderReportPage(t, report)
			assert.Equal(t, []string{"Summary", "Change scope", "Risk"}, pageHeadings, "rendered page headings")
			assert.Equal(t, []string{reportTaskLabelText, reportResultLabelText, "Delivered.", "| stage |\n|---|", "Files.", "low"},
				paragraphs, "rendered paragraphs outside the quote")
		})
	}
}

// plain text of the task block labels as the rendered page shows them.
const (
	reportTaskLabelText   = "Task (from the plan):"
	reportResultLabelText = "Result:"
)

// renderReportPage renders report Markdown as the PR page does, with raw HTML passed through, and
// parses the page as a browser does; it returns the text of every h2 and every paragraph that sits
// outside a block quote. Comment text is never part of either.
func renderReportPage(t *testing.T, report string) (headings, paragraphs []string) {
	t.Helper()
	var page bytes.Buffer
	require.NoError(t, goldmark.New(goldmark.WithRendererOptions(gmhtml.WithUnsafe())).Convert([]byte(report), &page))
	doc, err := xhtml.Parse(&page)
	require.NoError(t, err)
	var text func(n *xhtml.Node) string
	text = func(n *xhtml.Node) string {
		if n.Type == xhtml.TextNode {
			return n.Data
		}
		var b strings.Builder
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			b.WriteString(text(c))
		}
		return b.String()
	}
	var walk func(n *xhtml.Node, quoted bool)
	walk = func(n *xhtml.Node, quoted bool) {
		if n.Type == xhtml.ElementNode {
			switch n.Data {
			case "h2":
				if !quoted {
					headings = append(headings, text(n))
				}
			case "blockquote":
				quoted = true
			case "p":
				if !quoted {
					paragraphs = append(paragraphs, text(n))
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, quoted)
		}
	}
	walk(doc, false)
	return headings, paragraphs
}

func TestOverviewLeaksHTML(t *testing.T) {
	tests := []struct {
		name     string
		overview string
		want     bool
	}{
		{name: "empty", overview: ""},
		{name: "plain text", overview: "Ship it."},
		{name: "closed comment block", overview: "Text\n<!--\nhidden\n-->\nAfter."},
		{name: "closed one-line comment", overview: "<!-- note -->\nAfter."},
		{name: "abrupt empty comments", overview: "<!-->\n\n<!--->\nAfter."},
		{name: "comment closed with a bang", overview: "<!--\nx\n--!>\nAfter."},
		{name: "inline comment closed", overview: "Text <!-- note --> more."},
		{name: "unclosed inline opener is text", overview: "Text <!-- more."},
		{name: "opener in a code span", overview: "Use `<!--` to start."},
		{name: "opener in a fenced block", overview: "```html\n<!--\n```"},
		{name: "opener in indented code", overview: "Text\n\n    <!--"},
		{name: "closed block tag", overview: "<div title='a>b' data=x>\nText\n</div>"},
		{name: "comment opener inside an attribute value", overview: "<div title=\"<!--\">\nText\n</div>"},
		{name: "incomplete inline tag is text", overview: "Text <span title='cut and more."},
		{name: "tag in a code span", overview: "Use `<div title='x` here."},
		{name: "closed table", overview: "<table><tr><td>a</td></tr></table>\n\nAfter."},
		{name: "closed details around a table", overview: "<details><summary>s</summary>\n\n<table><tr><td>a</td></tr></table>\n\n</details>"},
		{name: "unclosed block element the quote end closes", overview: "<div>\n\nText"},
		{name: "closed inline formatting", overview: "Text <b>bold</b> and <a href=\"x\">link</a>."},
		{name: "unclosed comment block", overview: "Text\n<!--", want: true},
		{name: "unclosed comment in a list item", overview: "- Note:\n  <!--\n  hidden", want: true},
		{name: "second comment on a closed comment's line", overview: "<!-- a --> <!-- b\nmore", want: true},
		{name: "unclosed comment in a nested quote", overview: "> <!--\n> hidden", want: true},
		{name: "unclosed processing instruction", overview: "<?php echo 1;", want: true},
		{name: "unclosed declaration", overview: "<!DOCTYPE html", want: true},
		{name: "unclosed CDATA", overview: "<![CDATA[ data", want: true},
		{name: "unclosed single-quoted attribute", overview: "Text\n\n<div title='cut", want: true},
		{name: "unclosed double-quoted attribute", overview: "Text\n\n<div title=\"cut", want: true},
		{name: "unclosed unquoted attribute", overview: "<div title=cut", want: true},
		{name: "block tag cut after its name", overview: "<div", want: true},
		{name: "unclosed end tag", overview: "</div class='cut", want: true},
		{name: "unclosed table cell", overview: "Text\n\n<table><tr><td>cut", want: true},
		{name: "unclosed table row", overview: "Text\n\n<table><tr>", want: true},
		{name: "unclosed table", overview: "Text\n\n<table>", want: true},
		{name: "unclosed table cell inside details", overview: "<details><summary>s</summary>\n<table><tr><td>cut", want: true},
		{name: "unclosed template", overview: "<template>cut", want: true},
		{name: "unclosed object", overview: "<object>cut", want: true},
		{name: "unclosed MathML mi element", overview: "<math><mi>cut", want: true},
		{name: "unclosed select", overview: "<select>cut", want: true},
		{name: "unclosed bold", overview: "Text <b>cut", want: true},
		{name: "unclosed link", overview: "Text <a href=\"x\">cut", want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, overviewLeaksHTML(tc.overview))
		})
	}
}

func TestContainOverviewHTML(t *testing.T) {
	t.Run("nothing open is unchanged", func(t *testing.T) {
		for _, overview := range []string{"Ship it.", "<!-- note -->\nText", "<table><tr><td>a</td></tr></table>"} {
			assert.Equal(t, overview, containOverviewHTML(overview))
		}
	})

	t.Run("comment and tag states get the closer", func(t *testing.T) {
		for _, overview := range []string{
			"Text\n<!--", "<?php x", "<div a='x", "<div a=\"x", "<div a=x", "<div", "</div class='cut", "<!-- a --> <!-- b",
		} {
			assert.Equal(t, overview+"\n"+overviewHTMLCloser, containOverviewHTML(overview), overview)
		}
	})

	t.Run("structure the closer cannot end gets the HTML escaped", func(t *testing.T) {
		tests := []struct{ overview, want string }{
			{"Text\n\n<table><tr><td>cut", "Text\n\n&lt;table>&lt;tr>&lt;td>cut"},
			{"<details><summary>s</summary>\n<table><tr><td>cut", "&lt;details>&lt;summary>s&lt;/summary>\n&lt;table>&lt;tr>&lt;td>cut"},
			{"<template>cut", "&lt;template>cut"},
			{"<math><mi>cut", "&lt;math>&lt;mi>cut"},
			{"Text <b>cut and `<b>` code", "Text &lt;b>cut and `<b>` code"},
		}
		for _, tc := range tests {
			assert.Equal(t, tc.want, containOverviewHTML(tc.overview), tc.overview)
		}
	})

	t.Run("whitespace goldmark reads only as a space in a tag becomes a space", func(t *testing.T) {
		tests := []struct{ overview, want string }{
			{"Text\n\n<div\ttitle='cut", "Text\n\n<div title='cut\n" + overviewHTMLCloser},
			{"<div\vtitle='cut", "<div title='cut\n" + overviewHTMLCloser},
			{"<div\ftitle='cut", "<div title='cut\n" + overviewHTMLCloser},
			{"</div\t>\nText", "</div >\nText"},
			{"<span\t>\n<b title=\"cut", "&lt;span >\n&lt;b title=\"cut"},
			{"<span>\t\n<b title=\"cut", "&lt;span> \n&lt;b title=\"cut"},
		}
		for _, tc := range tests {
			assert.Equal(t, tc.want, containOverviewHTML(tc.overview), "%q", tc.overview)
		}
	})

	t.Run("escaping that re-pairs a code span falls back to escaping every tag opener", func(t *testing.T) {
		overview := "Use <b title=\"`\"> then `<table><tr><td>` in the example."
		escaped := escapeOverviewHTML(overview)
		require.True(t, overviewLeaksHTML(escaped), "the first escape must expose the table for this case to test anything")
		assert.Equal(t, "Use &lt;b title=\"`\"> then `&lt;table>&lt;tr>&lt;td>` in the example.", containOverviewHTML(overview))
	})

	t.Run("the result never leaks", func(t *testing.T) {
		for _, overview := range []string{
			"Text\n<!--", "<div title='cut", "<table><tr><td>cut", "<table>", "<object>cut", "<select>cut",
			"<a href=\"x\">cut", "<textarea>cut", "- item\n  <table><tr><td>cut", "> <table><tr><td>cut",
			"<table><tr><td><!-- cut", "<div title='x\n<table><tr><td>cut", "Text\n\n<div\ttitle='cut",
			"<span\t>\n<b title=\"cut", "- item\n\t<div\ttitle='cut", "Use <b title=\"`\"> then `<table><tr><td>` in the example.",
		} {
			assert.False(t, overviewLeaksHTML(containOverviewHTML(overview)), "%q", overview)
		}
	})
}

func TestNormalizeTagWhitespace(t *testing.T) {
	tests := []struct{ name, overview, want string }{
		{name: "no tag", overview: "a\tb\n\tcode", want: "a\tb\n\tcode"},
		{name: "tab after a tag opener", overview: "<div\ttitle='x'>\t</div>", want: "<div title='x'> </div>"},
		{name: "tab before the first opener kept", overview: "-\t<div\tx", want: "-\t<div x"},
		{name: "leading tab of a continuation line kept", overview: "<a\n\ttitle='x'>", want: "<a\n\ttitle='x'>"},
		{name: "vertical tab and form feed anywhere", overview: "\va\fb <i\vx\f>", want: " a b <i x >"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, normalizeTagWhitespace(tc.overview))
		})
	}
}

func TestEscapeOverviewHTML(t *testing.T) {
	tests := []struct{ name, overview, want string }{
		{name: "no HTML", overview: "Text with a < b and `<b>`.", want: "Text with a < b and `<b>`."},
		{name: "inline tags", overview: "Text <b>x</b> <!-- c -->", want: "Text &lt;b>x&lt;/b> &lt;!-- c -->"},
		{name: "HTML block lines", overview: "<div>\n<p>a</p>\n</div>\n\nAfter <i>x", want: "&lt;div>\n&lt;p>a&lt;/p>\n&lt;/div>\n\nAfter &lt;i>x"},
		{name: "comment block with its closing line", overview: "<!--\nx\n-->\nAfter", want: "&lt;!--\nx\n-->\nAfter"},
		{name: "fenced and indented code kept", overview: "```\n<table>\n```\n\n    <td>", want: "```\n<table>\n```\n\n    <td>"},
		{name: "autolink kept", overview: "See <https://example.com>.", want: "See <https://example.com>."},
		{name: "HTML block in a list item", overview: "- a\n  <table>\n  <tr>", want: "- a\n  &lt;table>\n  &lt;tr>"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, escapeOverviewHTML(tc.overview))
		})
	}
}

func TestReportHeadingLines(t *testing.T) {
	task := []string{"## Summary", "**Task (from the plan):**", ""}
	tests := []struct {
		name  string
		lines []string
		want  []bool
	}{
		{name: "empty", lines: []string{}, want: []bool{}},
		{name: "fenced heading", lines: []string{"```md", "## Risk", "```", "## Risk"}, want: []bool{false, false, false, true}},
		{name: "opener indented three spaces, closer at column 0", lines: []string{"   ~~~", "## x", "~~~~ ", "## y"},
			want: []bool{false, false, false, true}},
		{name: "line indented four columns is no fence", lines: []string{"    ~~~", "## x", "    ~~~", "## y"},
			want: []bool{false, true, false, true}},
		{name: "tab-indented line is no fence", lines: []string{"\t```", "## x"}, want: []bool{false, true}},
		{name: "closer indented four columns does not close", lines: []string{"```", "    ```", "## x"},
			want: []bool{false, false, false}},
		{name: "backtick in a backtick info string is no fence", lines: []string{"```a`b", "## x"}, want: []bool{false, true}},
		{name: "closer with an info string does not close", lines: []string{"```", "```go", "## x"},
			want: []bool{false, false, false}},
		{name: "shorter or other closer does not close", lines: []string{"````", "```", "~~~~", "## x"},
			want: []bool{false, false, false, false}},
		{name: "crlf", lines: []string{"```\r", "## x\r", "```\r", "## y\r"}, want: []bool{false, false, false, true}},
		{name: "quoted fence lines are no fence", lines: []string{"> ```sh", "## x", "> ```", "## y"},
			want: []bool{false, true, false, true}},
		{name: "list item fence opened four columns deep and closed two deep",
			lines: []string{"- Example output:", "    ~~~text", "    ## sample", "  ~~~", "## Change scope"},
			want:  []bool{false, false, false, false, true}},
		{name: "list item fence closed four columns deep",
			lines: []string{"- Run:", "  ~~~", "  ## code", "    ~~~", "## Risk"},
			want:  []bool{false, false, false, false, true}},
		{name: "list item fence ended by the item", lines: []string{"- Run:", "  ~~~", "  make", "## Risk"},
			want: []bool{false, false, false, true}},
		{name: "fence-like line inside an HTML block", lines: []string{"<div>", "~~~", "</div>", "", "## Risk"},
			want: []bool{false, false, false, false, true}},
		{name: "heading inside an HTML comment", lines: []string{"<!--", "## Risk", "-->", "## Validation"},
			want: []bool{false, false, false, true}},
		{name: "indented heading is code", lines: []string{"", "    ## Risk"}, want: []bool{false, false}},
		{name: "task label is plain Markdown",
			lines: append(slices.Clone(task), "    ```", "## Risk", "```", "**Result:**", "```", "## x"),
			want:  []bool{true, false, false, false, true, false, false, false, true}},
		{name: "a result label after later sections pairs no fence across them",
			lines: append(slices.Clone(task), "Plain.", "## Change scope", "    ~~~", "## Risk", "high", "## Validation",
				"    ~~~", "**Result:**"),
			want: []bool{true, false, false, false, true, false, true, false, true, false, false}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ReportHeadingLines(tc.lines))
		})
	}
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
		{name: "task block", body: "**Task (from the plan):**\n\n> Fix the thing.\n\n**Result:**\n\nDelivered it.",
			wantTask: "Fix the thing.", wantResult: "Delivered it."},
		{name: "crlf", body: "**Task (from the plan):**\r\n\r\nFix.\r\n\r\n**Result:**\r\n\r\nDone.",
			wantTask: "Fix.", wantResult: "Done."},
		{name: "facts-only counters", body: "**Task (from the plan):**\n\nFix.\n\n**Result:**\n\n- task iterations: 1\n- failed retries: 0",
			wantTask: "Fix.", wantResult: "- task iterations: 1\n- failed retries: 0"},
		{name: "quoted result label in the overview",
			body:     "**Task (from the plan):**\n\n> Goal.\n>\n> **Result:**\n>\n>     indented\n\n**Result:**\n\nDone.",
			wantTask: "Goal.\n\n**Result:**\n\n    indented", wantResult: "Done."},
		{name: "result label inside a fence of an unquoted block",
			body:     "**Task (from the plan):**\n\n```md\n**Result:**\n```\n\n**Result:**\n\nDone.",
			wantTask: "```md\n**Result:**\n```", wantResult: "Done."},
		{name: "result label in indented code is not the label",
			body:     "**Task (from the plan):**\n\n> Fix.\n\n    **Result:**\n\n**Result:**\n\nDone.",
			wantTask: "Fix.\n\n    **Result:**", wantResult: "Done."},
		{name: "list item fence before the result label",
			body:     "**Task (from the plan):**\n\n> Fix.\n\n- Example:\n    ~~~\n  ~~~\n\n**Result:**\n\nDone.",
			wantTask: "Fix.\n\n- Example:\n    ~~~\n  ~~~", wantResult: "Done."},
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
			assert.Contains(t, report, "## Summary\n**Task (from the plan):**\n\n> Ship the feature.\n\n"+tc.wantResult)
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
