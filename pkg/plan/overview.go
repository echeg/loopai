package plan

import (
	"regexp"
	"strings"
)

// overviewHeaderPattern matches the plan's `## Overview` heading after a trailing CR is stripped.
var overviewHeaderPattern = regexp.MustCompile(`^##[ \t]+Overview[ \t]*$`)

// Overview returns the trimmed body of the first `## Overview` section in plan content, or an
// empty string when the plan has none. The section ends at the next `#` or `##` heading, the same
// section end ParsePlan uses to close a task; `###` and deeper headings stay inside it. Lines inside
// fenced code blocks never open or end the section, but are kept in the returned body. Line endings
// are normalized to LF.
func Overview(content string) string {
	var ft fenceTracker
	var body []string
	inSection := false
	for rawLine := range strings.SplitSeq(content, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if ft.skip(line) {
			if inSection {
				body = append(body, line)
			}
			continue
		}
		if !inSection {
			inSection = overviewHeaderPattern.MatchString(line)
			continue
		}
		if sectionHeaderPattern.MatchString(line) {
			break
		}
		body = append(body, line)
	}
	return strings.TrimSpace(strings.Join(body, "\n"))
}

// UnclosedFence returns a line that closes the fenced block still open at the end of content under
// the fence rules ParsePlan applies, or an empty string when every fenced block is closed. The line
// is the opener's own indentation followed by its marker (a run of backticks or tildes): a closer at
// column 0 would end a list item the fence belongs to, and a Markdown parser that, like CommonMark,
// reads a line indented 4 or more columns as no fence at all would take it for a new opener.
func UnclosedFence(content string) string {
	var ft fenceTracker
	indent := ""
	for rawLine := range strings.SplitSeq(content, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		wasOpen := ft.open != ""
		ft.skip(line)
		if !wasOpen && ft.open != "" {
			indent = line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		}
	}
	if ft.open == "" {
		return ""
	}
	return indent + ft.open
}

// FencedLines reports, for each line, whether it opens, closes, or lies inside a fenced code block
// under the fence rules ParsePlan applies. A trailing CR on a line is ignored.
func FencedLines(lines []string) []bool {
	var ft fenceTracker
	fenced := make([]bool, len(lines))
	for i, line := range lines {
		fenced[i] = ft.skip(strings.TrimSuffix(line, "\r"))
	}
	return fenced
}
