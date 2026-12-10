package plan

import (
	"regexp"
	"strings"
)

// overviewHeaderPattern matches the plan's `## Overview` heading after a trailing CR is stripped.
var overviewHeaderPattern = regexp.MustCompile(`^##[ \t]+Overview[ \t]*$`)

// Overview returns the body of the first `## Overview` section in plan content, or an empty string
// when the plan has none. The section ends at the next `#` or `##` heading, the same section end
// ParsePlan uses to close a task; `###` and deeper headings stay inside it. Lines inside fenced code
// blocks never open or end the section, but are kept in the returned body. Leading blank lines and
// trailing whitespace are trimmed, while the first line keeps its indentation: an indented line is a
// code block, and stripping it would turn a `## ` line there into a heading of whatever document the
// overview is copied into. Line endings are normalized to LF.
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
	return TrimBlankLines(strings.Join(body, "\n"))
}

// TrimBlankLines removes leading blank lines and trailing whitespace from text, keeping the
// indentation of its first non-blank line.
func TrimBlankLines(text string) string {
	lines := strings.Split(strings.TrimRight(text, " \t\r\n"), "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	return strings.Join(lines, "\n")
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
