package processor

import (
	"bytes"
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	gmhtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	xhtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"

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

// renderTaskBlock renders the plan overview as a blockquote under the task label, followed by the
// result label the section's existing body continues under; empty when the plan has no overview.
// The overview is foreign Markdown, and a block it leaves open would run past the result label: a
// fence the plan pairs differently than CommonMark does, or a list item a fence belongs to, hid the
// result and every later section on the PR page. Quoting every line closes all of them where the
// quote ends, at the blank line before the result label, and keeps every overview line from reading
// as a report heading, a fence line, or the result label. A quote does not stop a browser from
// extending HTML the overview left open, since CommonMark passes raw HTML to the page as is;
// boundTaskOverview contains that through containOverviewHTML. Leading tabs become spaces at 4-column stops, so the quote
// marker does not shift an indented line out of a code block; the first line keeps its indentation
// for the same reason.
func renderTaskBlock(overview string) string {
	overview = plan.TrimBlankLines(overview)
	if overview == "" {
		return ""
	}
	lines := strings.Split(overview, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			lines[i] = ">"
			continue
		}
		lines[i] = "> " + expandLeadingTabs(line)
	}
	return reportTaskLabel + "\n\n" + strings.Join(lines, "\n") + "\n\n" + reportResultLabel
}

// expandLeadingTabs replaces the tabs in line's leading whitespace with the spaces that reach the
// same column under CommonMark's 4-column tab stops.
func expandLeadingTabs(line string) string {
	column, width := 0, 0
	for ; width < len(line) && (line[width] == ' ' || line[width] == '\t'); width++ {
		if line[width] == '\t' {
			column += 4 - column%4
			continue
		}
		column++
	}
	if !strings.Contains(line[:width], "\t") {
		return line
	}
	return strings.Repeat(" ", column) + line[width:]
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

// insertUnderHeading inserts block right after the first `## <heading>` line that ReportHeadingLines
// reads as a heading, followed by one blank line and the section's existing body.
func insertUnderHeading(report, heading, block string) (string, bool) {
	lines := strings.Split(strings.ReplaceAll(report, "\r\n", "\n"), "\n")
	headings := ReportHeadingLines(lines)
	for i, line := range lines {
		if !headings[i] || !isReportHeading(line, heading) {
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

// SplitReportSummary separates a report Summary section body into the plan overview loopai quotes
// under the task label, returned without its quote markers, and the rest, the result, which is what
// the run delivered. It splits at the first line that is the result label alone and opens a paragraph
// of the section itself, as a CommonMark parser reads the body; a line of the quoted overview, a code
// block, or a list item never does. A body that does not open with the task label alone on its line,
// or holds no such result label after it, is returned whole as result with an empty task.
func SplitReportSummary(body string) (task, result string) {
	body = strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
	lines := strings.Split(body, "\n")
	if strings.TrimSpace(lines[0]) != reportTaskLabel {
		return "", body
	}
	blocks := reportTopLevelBlocks(lines)
	for i := 1; i < len(lines); i++ {
		if _, paragraph := blocks[i].(*ast.Paragraph); !paragraph || strings.TrimSpace(lines[i]) != reportResultLabel {
			continue
		}
		quoted := lines[1:i]
		unquoted := make([]string, len(quoted))
		for j, line := range quoted {
			if line == ">" {
				continue
			}
			unquoted[j] = strings.TrimPrefix(line, "> ")
		}
		return plan.TrimBlankLines(strings.Join(unquoted, "\n")), strings.TrimSpace(strings.Join(lines[i+1:], "\n"))
	}
	return "", body
}

// ReportHeadingLines reports, for each line of a completion report, whether a heading of the report
// itself starts on it. The report is Markdown and is read by a CommonMark parser, the way the PR page
// renders it, so a line that looks like a heading starts none when it lies inside a fenced or
// indented code block, an HTML block, a list item, or a block quote. A list item's fence is read at
// the item's indentation, which no rule about a line's own column can tell: under `- item`, an opener
// four columns deep and a closer two deep pair, and a column-0 line ends a fence the item left open.
// A trailing CR on a line is ignored.
func ReportHeadingLines(lines []string) []bool {
	headings := make([]bool, len(lines))
	for i, block := range reportTopLevelBlocks(lines) {
		_, headings[i] = block.(*ast.Heading)
	}
	return headings
}

// reportTopLevelBlocks returns, for each line of report Markdown, the block of the document itself
// that starts on it, as a CommonMark parser reads the lines, or nil where none does. A trailing CR on
// a line is ignored.
func reportTopLevelBlocks(lines []string) []ast.Node {
	blocks := make([]ast.Node, len(lines))
	starts := make([]int, len(lines))
	size := 0
	for _, line := range lines {
		size += len(line) + 1
	}
	source := make([]byte, 0, size)
	for i, line := range lines {
		starts[i] = len(source)
		source = append(source, strings.TrimSuffix(line, "\r")...)
		source = append(source, '\n')
	}
	doc := goldmark.DefaultParser().Parse(text.NewReader(source))
	for node := doc.FirstChild(); node != nil; node = node.NextSibling() {
		pos := node.Pos()
		if pos < 0 {
			continue
		}
		// the first line starting after pos follows the line pos lies on
		next, _ := slices.BinarySearch(starts, pos+1)
		blocks[next-1] = node
	}
	return blocks
}

// overviewHTMLCloser is the line containOverviewHTML tries first on an overview that leaves a comment
// or a tag open. It is an HTML block of its own, so it ends whatever list item or quote held the open
// one instead of joining it, and is passed to the page as is. Its `-->` ends a comment, and its `>`
// the bogus comment a `<?` or `<!` opens. Inside a tag its `'` or `"` ends a quoted attribute value,
// every other character before the last reads as attribute text, and its `>` ends the tag.
const overviewHTMLCloser = `<!-- '" -->`

// containOverviewHTML returns the overview, with its tag whitespace normalized, unchanged when the
// task block it renders leaves the page reading the result label as a paragraph of its own, and
// otherwise makes the overview's raw HTML harmless. CommonMark passes raw HTML to the page as is, and
// Markdown closes its own blocks where the quote ends, but no Markdown container ends HTML the
// overview left open, so the page read the result and every later section as comment text, as an
// attribute value, or as the content of a table cell or another element an end tag cannot leave. The
// closer is tried first, since it keeps a comment hidden, as an overview cut at a heading inside a
// commented-out section has one; what it cannot end, such as a table the overview cap cut inside a
// cell, gets the overview's raw HTML escaped, so the page shows it as text. Escaping can re-pair a code
// span: a backtick inside an escaped tag's attribute then opens a span that ends where an example's
// span began, and the tag that example quoted reaches the page. Every result is therefore checked
// again, and an overview whose escaped form still leaks gets every `<` escaped, code included, since
// then no tag can open at all.
func containOverviewHTML(overview string) string {
	overview = normalizeTagWhitespace(overview)
	if !overviewLeaksHTML(overview) {
		return overview
	}
	if closed := strings.TrimSuffix(overview, "\n") + "\n" + overviewHTMLCloser; !overviewLeaksHTML(closed) {
		return closed
	}
	if escaped := escapeOverviewHTML(overview); !overviewLeaksHTML(escaped) {
		return escaped
	}
	return strings.ReplaceAll(overview, "<", "&lt;")
}

// tagControlSpaces turns the vertical tab and the form feed into a space.
var tagControlSpaces = strings.NewReplacer("\v", " ", "\f", " ")

// normalizeTagWhitespace replaces every tab after the first `<` of a line, and every vertical tab
// and form feed, with a space. GitHub's CommonMark reads a tab, vertical tab, or form feed after a
// block tag's name, between a tag's attributes, and before its `>` as it reads a space, where the
// goldmark parser overviewLeaksHTML checks with reads only a space at a block's first tag, so
// `<div\ttitle='…` was paragraph text to the check and an attribute value left open on the page.
// Replacing them in the overview itself makes the check read the bytes the page gets. A tab before a
// line's first `<` is kept, since after a list or quote marker it sets the content column a space
// would move, and no tag has started there; the vertical tab and form feed are invisible control
// characters a plan has no use for, and a multi-line tag may continue after one at a line's start.
func normalizeTagWhitespace(overview string) string {
	lines := strings.Split(tagControlSpaces.Replace(overview), "\n")
	for i, line := range lines {
		if lt := strings.IndexByte(line, '<'); lt >= 0 {
			lines[i] = line[:lt] + strings.ReplaceAll(line[lt:], "\t", " ")
		}
	}
	return strings.Join(lines, "\n")
}

// overviewLeaksHTML reports whether a browser reading the task block of overview, rendered as
// CommonMark with raw HTML passed through, would read anything other than a paragraph of the page
// itself holding only the bold result label at its end. A comment, tag, or attribute value left open
// swallows the label; a table cell, template, object, or MathML token element left open keeps the
// quote's end tag from closing it, so the label lands inside; a formatting element left open, such as
// `<b>` or `<a>`, is reopened inside the label's paragraph and every later one.
func overviewLeaksHTML(overview string) bool {
	block := renderTaskBlock(overview)
	if block == "" {
		return false
	}
	var page bytes.Buffer
	md := goldmark.New(goldmark.WithRendererOptions(gmhtml.WithUnsafe()))
	if err := md.Convert([]byte(block), &page); err != nil {
		return true
	}
	doc, err := xhtml.Parse(&page)
	if err != nil {
		return true
	}
	var body *xhtml.Node
	for n := range doc.Descendants() {
		if n.Type == xhtml.ElementNode && n.DataAtom == atom.Body {
			body = n
			break
		}
	}
	if body == nil {
		return true
	}
	last := body.LastChild
	for last != nil && last.Type != xhtml.ElementNode {
		last = last.PrevSibling
	}
	return !isResultLabelParagraph(last)
}

// isResultLabelParagraph reports whether n is an HTML paragraph holding only the bold result label.
func isResultLabelParagraph(n *xhtml.Node) bool {
	if n == nil || n.Type != xhtml.ElementNode || n.DataAtom != atom.P || n.Namespace != "" {
		return false
	}
	strong := n.FirstChild
	if strong == nil || strong != n.LastChild || strong.Type != xhtml.ElementNode || strong.DataAtom != atom.Strong {
		return false
	}
	label := strong.FirstChild
	return label != nil && label == strong.LastChild && label.Type == xhtml.TextNode &&
		label.Data == strings.Trim(reportResultLabel, "*")
}

// escapeOverviewHTML replaces every `<` of the overview's raw HTML, HTML blocks and inline tags alike,
// with `&lt;`, so the page shows that HTML as text and none of it opens anything. Overview text,
// code, and links are left as they are, since the renderer already escapes them.
func escapeOverviewHTML(overview string) string {
	source := []byte(overview)
	escape := make([]bool, len(source))
	mark := func(segment text.Segment) {
		for i := segment.Start; i < segment.Stop && i < len(escape); i++ {
			escape[i] = true
		}
	}
	doc := goldmark.DefaultParser().Parse(text.NewReader(source))
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node := n.(type) {
		case *ast.HTMLBlock:
			lines := node.Lines()
			for i := range lines.Len() {
				mark(lines.At(i))
			}
			if node.HasClosure() {
				mark(node.ClosureLine)
			}
		case *ast.RawHTML:
			for i := range node.Segments.Len() {
				mark(node.Segments.At(i))
			}
		}
		return ast.WalkContinue, nil
	})
	var b strings.Builder
	b.Grow(len(source))
	for i, c := range source {
		if c == '<' && escape[i] {
			b.WriteString("&lt;")
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// isReportHeading reports whether line is the level-two report heading `## <heading>`.
func isReportHeading(line, heading string) bool {
	title, ok := strings.CutPrefix(line, "## ")
	return ok && strings.TrimSpace(title) == heading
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
