package plan

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOverview(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{
			name: "normal plan",
			content: "# Feature\n\n## Overview\n\n- add the thing\n- keep the rest\n\n### Detail\nsub text\n\n" +
				"## Context\n- other\n",
			want: "- add the thing\n- keep the rest\n\n### Detail\nsub text",
		},
		{name: "no overview section", content: "# Feature\n\n## Context\n- other\n", want: ""},
		{name: "empty input", content: "", want: ""},
		{name: "overview last in file", content: "# Feature\n\n## Overview\nthe last section\n", want: "the last section"},
		{
			name:    "level-two heading inside a fence does not end the section",
			content: "# Feature\n\n## Overview\nbefore\n```markdown\n## Not a section\n```\nafter\n\n## Next\nignored\n",
			want:    "before\n```markdown\n## Not a section\n```\nafter",
		},
		{
			name:    "overview heading inside a fence is not the section",
			content: "# Feature\n\n```\n## Overview\nfenced\n```\n\n## Overview\nreal\n",
			want:    "real",
		},
		{
			name:    "crlf input",
			content: "# Feature\r\n\r\n## Overview\r\nline one\r\nline two\r\n\r\n## Context\r\nx\r\n",
			want:    "line one\nline two",
		},
		{
			name:    "level-one heading ends the section",
			content: "# Feature\n\n## Overview\nbody\n# Appendix\nignored\n",
			want:    "body",
		},
		{
			name:    "only the first overview is used",
			content: "# Feature\n\n## Overview\nfirst\n\n## Overview\nsecond\n",
			want:    "first",
		},
		{name: "hash number line stays inside", content: "## Overview\nfixes\n#123 is the issue\n", want: "fixes\n#123 is the issue"},
		{name: "empty section", content: "## Overview\n\n## Context\nx\n", want: ""},
		{
			name:    "inline triple-backtick code span opens no fence",
			content: "## Overview\n```example``` is inline code\n\n## Implementation Steps\n### Task 1: x\n",
			want:    "```example``` is inline code",
		},
		{
			name:    "indented first line keeps its indentation",
			content: "## Overview\n\n    ## Risk\n    example\n\nprose  \n\n## Context\nx\n",
			want:    "    ## Risk\n    example\n\nprose",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, Overview(tc.content))
		})
	}
}

func TestTrimBlankLines(t *testing.T) {
	tests := []struct{ name, text, want string }{
		{name: "empty", text: "", want: ""},
		{name: "only whitespace", text: " \n\t\n", want: ""},
		{name: "leading blank lines dropped, indentation kept", text: "\n  \n    code\nprose", want: "    code\nprose"},
		{name: "trailing whitespace dropped", text: "text \t\r\n\n", want: "text"},
		{name: "inner blank lines kept", text: "a\n\nb", want: "a\n\nb"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, TrimBlankLines(tc.text))
		})
	}
}

func TestUnclosedFence(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "no fence", content: "plain\ntext", want: ""},
		{name: "closed fence", content: "```go\ncode\n```\n", want: ""},
		{name: "open backtick fence", content: "text\n```go\ncode", want: "```"},
		{name: "open tilde fence", content: "~~~~\ncode\n~~~", want: "~~~~"},
		{name: "opener cut mid info string", content: "text\n```g", want: "```"},
		{name: "longer opener", content: "````\n```\n", want: "````"},
		{name: "crlf closed", content: "```\r\ncode\r\n```\r\n", want: ""},
		{name: "indented opener keeps its indentation", content: "- step:\n    ```sh\n    make test", want: "    ```"},
		{name: "tab-indented opener keeps its tab", content: "\t~~~\ncode", want: "\t~~~"},
		{name: "indentation of the last opener", content: "  ```\na\n  ```\n```\nb", want: "```"},
		{name: "inline triple-backtick code span", content: "```example``` is inline code\n## Risk", want: ""},
		{name: "tilde opener with backticks in its info string", content: "~~~ `x`\ncode", want: "~~~"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := UnclosedFence(tc.content)
			assert.Equal(t, tc.want, got)
			if got != "" {
				assert.Empty(t, UnclosedFence(tc.content+"\n"+got), "the returned line closes the block")
			}
		})
	}
}
