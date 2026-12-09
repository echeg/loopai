package processor

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/umputun/ralphex/pkg/plan"
)

// labels of the task block loopai inserts at the top of a report's Summary section.
const (
	reportTaskLabel   = "**Task (from the plan):**"
	reportResultLabel = "**Result:**"
)

// report headings the inserted blocks are placed under.
const (
	reportSummaryHeading     = "Summary"
	reportChangeScopeHeading = "Change scope"
)

// renderStageTable renders the lines each measured stage of the run changed, or an empty string
// when the record holds no stage entry. Rows run tasks, internal review, the external reviewers in
// the order they first opened, then post-review. The vs tasks column compares each stage's added
// lines with the tasks stage's and is shown only when the branch held no changes before measurement
// began, since otherwise the tasks row is not the whole of the work it would be compared with.
func renderStageTable(record RunRecord) string {
	rows := orderedStages(record.Stages)
	if len(rows) == 0 {
		return ""
	}
	tasksAdded := 0
	for _, row := range rows {
		if row.Stage == stageTasks {
			tasksAdded = row.Added()
		}
	}
	withRatio := record.StageBaseline == nil && tasksAdded > 0

	var b strings.Builder
	b.WriteString("| stage | code | tests | docs | other | added | deleted |")
	if withRatio {
		b.WriteString(" vs tasks |")
	}
	b.WriteString("\n|---|---:|---:|---:|---:|---:|---:|")
	if withRatio {
		b.WriteString("---:|")
	}
	b.WriteByte('\n')
	for _, row := range rows {
		name := row.Stage
		if row.Partial {
			name += " (partial)"
		}
		fmt.Fprintf(&b, "| %s | +%d | +%d | +%d | +%d | +%d | -%d |",
			tableCell(name), row.Code, row.Tests, row.Docs, row.Other, row.Added(), row.Deleted)
		if withRatio {
			fmt.Fprintf(&b, " %s |", stageRatio(row, tasksAdded))
		}
		b.WriteByte('\n')
	}
	if record.StageBaseline != nil {
		fmt.Fprintf(&b, "\nBefore measurement began the branch already differed from its base by +%d / -%d lines; "+
			"those lines belong to no row.\n", record.StageBaseline.Additions, record.StageBaseline.Deletions)
	}
	return strings.TrimSpace(b.String())
}

// orderedStages returns the stage entries in report order: tasks, internal review, every other
// entry (the external reviewers) in recorded order, then post-review.
func orderedStages(stages []StageChange) []StageChange {
	rank := func(stage string) int {
		switch stage {
		case stageTasks:
			return 0
		case stageInternalReview:
			return 1
		case stagePostReview:
			return 3
		default:
			return 2
		}
	}
	rows := slices.Clone(stages)
	slices.SortStableFunc(rows, func(a, b StageChange) int { return cmp.Compare(rank(a.Stage), rank(b.Stage)) })
	return rows
}

// stageRatio renders a stage's added lines relative to the tasks stage, rounded to a whole percent.
func stageRatio(row StageChange, tasksAdded int) string {
	if row.Stage == stageTasks {
		return "100%"
	}
	return fmt.Sprintf("+%d%%", int(math.Round(float64(row.Added())*100/float64(tasksAdded))))
}

// reportResultLabelInPlan is how an overview line reading exactly like the result label is
// rewritten: underscores render the same bold text, and SplitReportSummary no longer splits there.
const reportResultLabelInPlan = "__Result:__"

// renderTaskBlock renders the plan overview under the task label, followed by the result label the
// section's existing body continues under; empty when the plan has no overview. An unfenced overview
// line that reads exactly like the result label is rewritten, so the only such line is loopai's own.
func renderTaskBlock(overview string) string {
	overview = strings.TrimSpace(overview)
	if overview == "" {
		return ""
	}
	lines := strings.Split(overview, "\n")
	fenced := plan.FencedLines(lines)
	for i, line := range lines {
		if !fenced[i] && strings.TrimSpace(line) == reportResultLabel {
			lines[i] = strings.Replace(line, reportResultLabel, reportResultLabelInPlan, 1)
		}
	}
	return reportTaskLabel + "\n\n" + strings.Join(lines, "\n") + "\n\n" + reportResultLabel
}

// insertReportBlocks places the task block at the top of the report's Summary section and the
// stage table at the top of its Change scope section, on the model-authored report and the
// facts-only fallback alike. Headings inside fenced blocks are not section headings. An empty
// block inserts nothing; a block whose heading the report lacks, as a customized report prompt
// may produce, is skipped and its heading returned in missing.
func insertReportBlocks(report, taskBlock, stageTable string) (result string, missing []string) {
	result = report
	for _, insert := range []struct{ heading, block string }{
		{reportSummaryHeading, taskBlock},
		{reportChangeScopeHeading, stageTable},
	} {
		if insert.block == "" {
			continue
		}
		updated, ok := insertUnderHeading(result, insert.heading, insert.block)
		if !ok {
			missing = append(missing, insert.heading)
			continue
		}
		result = updated
	}
	return result, missing
}

// insertUnderHeading inserts block right after the first `## <heading>` line outside a fenced
// block, followed by one blank line and the section's existing body.
func insertUnderHeading(report, heading, block string) (string, bool) {
	lines := strings.Split(strings.ReplaceAll(report, "\r\n", "\n"), "\n")
	fenced := plan.FencedLines(lines)
	for i, line := range lines {
		title, ok := strings.CutPrefix(line, "## ")
		if !ok || fenced[i] || strings.TrimSpace(title) != heading {
			continue
		}
		rest := i + 1
		for rest < len(lines) && strings.TrimSpace(lines[rest]) == "" {
			rest++
		}
		out := make([]string, 0, len(lines)+3)
		out = append(out, lines[:i+1]...)
		out = append(out, block, "")
		out = append(out, lines[rest:]...)
		return strings.TrimRight(strings.Join(out, "\n"), "\n"), true
	}
	return report, false
}

// SplitReportSummary separates a report Summary section body into the task block loopai inserts
// from the plan's Overview and the rest, the result, which is what the run delivered. A body
// without the task and result labels is returned whole as result with an empty task.
func SplitReportSummary(body string) (task, result string) {
	body = strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
	rest, ok := strings.CutPrefix(body, reportTaskLabel)
	if !ok {
		return "", body
	}
	lines := strings.Split(rest, "\n")
	fenced := plan.FencedLines(lines)
	for i, line := range lines {
		if fenced[i] || strings.TrimSpace(line) != reportResultLabel {
			continue
		}
		task = strings.TrimSpace(strings.Join(lines[:i], "\n"))
		result = strings.TrimSpace(strings.Join(lines[i+1:], "\n"))
		return task, result
	}
	return "", body
}

// addReportBlocks inserts the task block and the stage table into a report, logging each block
// whose heading the report lacks.
func (r *Runner) addReportBlocks(report string, record RunRecord, facts RunFacts) string {
	updated, missing := insertReportBlocks(report, renderTaskBlock(facts.TaskOverview), renderStageTable(record))
	for _, heading := range missing {
		r.log.Print("completion report: no %q section, skipping the block loopai inserts there", "## "+heading)
	}
	return updated
}
