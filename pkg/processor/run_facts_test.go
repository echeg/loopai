package processor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/umputun/ralphex/pkg/config"
	gitpkg "github.com/umputun/ralphex/pkg/git"
	"github.com/umputun/ralphex/pkg/plan"
)

type runFactsSourceStub struct {
	commits    []gitpkg.Commit
	commitsErr error
	files      []gitpkg.FileChange
	filesErr   error
	stats      gitpkg.DiffStats
	statsErr   error
	bases      []string
	head       string
}

func (s *runFactsSourceStub) CommitsBetween(base, head string) ([]gitpkg.Commit, error) {
	s.bases = append(s.bases, base)
	s.head = head
	return s.commits, s.commitsErr
}

func (s *runFactsSourceStub) DiffNameStatus(base string) ([]gitpkg.FileChange, error) {
	s.bases = append(s.bases, base)
	return s.files, s.filesErr
}

func (s *runFactsSourceStub) DiffStats(base string) (gitpkg.DiffStats, error) {
	s.bases = append(s.bases, base)
	return s.stats, s.statsErr
}

func TestRunnerCollectRunFacts(t *testing.T) {
	t.Run("collects repository plan and backlog facts", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		planPath := filepath.Join("docs", "plans", "feature.md")
		backlogPath := filepath.Join("custom", "backlog", "follow-up.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planPath), 0o750))
		require.NoError(t, os.MkdirAll(filepath.Dir(backlogPath), 0o750))
		planContent := "# Feature\n\n" +
			"- [x] ➕ added during work\n" +
			"- [ ] ⚠️ waiting on upstream\n" +
			"- [x] manual check (skipped - not automatable)\n\n" +
			"## Validation Commands\n\n" +
			"- `make test`\n"
		require.NoError(t, os.WriteFile(planPath, []byte(planContent), 0o600))
		require.NoError(t, os.WriteFile(backlogPath, []byte("# Follow-up issue\n\nDetails.\n"), 0o600))

		source := &runFactsSourceStub{
			commits: []gitpkg.Commit{{Hash: "abc", Subject: "feature"}},
			files: []gitpkg.FileChange{
				{Status: "A", Path: filepath.ToSlash(backlogPath)},
				{Status: "M", Path: "pkg/processor/runner.go"},
			},
			stats: gitpkg.DiffStats{Files: 2, Additions: 12, Deletions: 3},
		}
		runner := &Runner{
			cfg: Config{
				PlanFile: planPath, DefaultBranch: "main",
				AppConfig: &config.Config{BacklogDir: filepath.Join("custom", "backlog")},
			},
			log: newMockLogger(), factsSource: source,
		}

		got := runner.collectRunFacts(t.Context())

		assert.Equal(t, source.commits, got.Commits)
		assert.Equal(t, source.files, got.Files)
		assert.Equal(t, source.stats, got.DiffStats)
		assert.Equal(t, []BacklogFile{{
			Status: "A", Path: filepath.ToSlash(backlogPath), Title: "Follow-up issue",
		}}, got.Backlog)
		assert.Equal(t, []string{"make test"}, got.ValidationCommands)
		assert.Equal(t, plan.Drift{
			Added:   []string{"➕ added during work"},
			Blocked: []string{"⚠️ waiting on upstream"},
			Skipped: []string{"manual check (skipped - not automatable)"},
		}, got.Drift)
		assert.Equal(t, []string{"main", "main", "main"}, source.bases)
		assert.Equal(t, "HEAD", source.head)
	})

	t.Run("measures against origin after finalize merged the base", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		require.NoError(t, os.WriteFile("plan.md", []byte("# Feature\n"), 0o600))
		source := &runFactsSourceStub{}
		runner := &Runner{
			cfg: Config{PlanFile: "plan.md", DefaultBranch: "main"},
			log: newMockLogger(), factsSource: source,
			finalizeOutcome: FinalizeOutcome{Status: FinalizeMerged, Base: "origin/main"},
		}

		runner.collectRunFacts(t.Context())

		assert.Equal(t, []string{"origin/main", "origin/main", "origin/main"}, source.bases)
	})

	t.Run("keeps successful fields when individual sources fail", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		planPath := "plan.md"
		require.NoError(t, os.WriteFile(planPath, []byte("# Feature\n"), 0o600))
		source := &runFactsSourceStub{
			commits:    []gitpkg.Commit{{Hash: "ignored"}},
			commitsErr: errors.New("log unavailable"),
			files:      []gitpkg.FileChange{{Status: "M", Path: "kept.go"}},
			stats:      gitpkg.DiffStats{Files: 99},
			statsErr:   errors.New("stats unavailable"),
		}
		logger := newMockLogger()
		runner := &Runner{
			cfg: Config{PlanFile: planPath, DefaultBranch: "master"},
			log: logger, factsSource: source,
		}

		got := runner.collectRunFacts(t.Context())

		assert.Empty(t, got.Commits)
		assert.Equal(t, source.files, got.Files)
		assert.Equal(t, gitpkg.DiffStats{}, got.DiffStats)
		messages := make([]string, 0, len(logger.PrintCalls()))
		for _, call := range logger.PrintCalls() {
			messages = append(messages, fmt.Sprintf(call.Format, call.Args...))
		}
		assert.Contains(t, messages, "run facts: commits: log unavailable")
		assert.Contains(t, messages, "run facts: diff stats: stats unavailable")
	})

	t.Run("copies the plan overview", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		content := "# Feature\r\n\r\n## Overview\r\n- add the thing\r\n- keep the rest\r\n\r\n## Context\r\n- x\r\n"
		require.NoError(t, os.WriteFile("plan.md", []byte(content), 0o600))
		runner := &Runner{cfg: Config{PlanFile: "plan.md"}, log: newMockLogger()}

		got := runner.collectRunFacts(t.Context())

		assert.Equal(t, "- add the thing\n- keep the rest", got.TaskOverview)
	})

	t.Run("plan without overview leaves it empty", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		require.NoError(t, os.WriteFile("plan.md", []byte("# Feature\n\n## Context\n- x\n"), 0o600))
		runner := &Runner{cfg: Config{PlanFile: "plan.md"}, log: newMockLogger()}

		assert.Empty(t, runner.collectRunFacts(t.Context()).TaskOverview)
	})

	t.Run("missing plan leaves the overview empty without failing", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		logger := newMockLogger()
		runner := &Runner{cfg: Config{PlanFile: "missing.md"}, log: logger}

		got := runner.collectRunFacts(t.Context())

		assert.Empty(t, got.TaskOverview)
		assert.NotEmpty(t, logger.PrintCalls())
	})

	t.Run("unreadable plan leaves the overview empty", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		require.NoError(t, os.Mkdir("plan.md", 0o750))
		runner := &Runner{cfg: Config{PlanFile: "plan.md"}, log: newMockLogger()}

		assert.Empty(t, runner.collectRunFacts(t.Context()).TaskOverview)
	})

	t.Run("backlog read failure preserves all paths and readable titles", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		require.NoError(t, os.WriteFile("plan.md", []byte("# Feature\n"), 0o600))
		require.NoError(t, os.MkdirAll("docs/backlog", 0o750))
		require.NoError(t, os.WriteFile("docs/backlog/readable.md", []byte("# Readable issue\n"), 0o600))
		source := &runFactsSourceStub{
			files: []gitpkg.FileChange{
				{Status: "A", Path: "docs/backlog/missing.md"},
				{Status: "A", Path: "docs/backlog/readable.md"},
				{Status: "A", Path: "docs/backlog/also-missing.md"},
			},
		}
		logger := newMockLogger()
		runner := &Runner{
			cfg: Config{PlanFile: "plan.md"}, log: logger, factsSource: source,
		}

		got := runner.collectRunFacts(t.Context())

		assert.Equal(t, []BacklogFile{
			{Status: "A", Path: "docs/backlog/missing.md"},
			{Status: "A", Path: "docs/backlog/readable.md", Title: "Readable issue"},
			{Status: "A", Path: "docs/backlog/also-missing.md"},
		}, got.Backlog)
		assert.Contains(t, factsOnlyReport(RunRecord{}, got), "| A | docs/backlog/readable.md | Readable issue |")
		assert.Equal(t, source.files, got.Files)
		require.Len(t, logger.PrintCalls(), 1)
		assert.Contains(t, fmt.Sprintf(logger.PrintCalls()[0].Format, logger.PrintCalls()[0].Args...), "run facts: backlog:")
	})
}

func TestBoundTaskOverview(t *testing.T) {
	t.Run("under the cap is unchanged", func(t *testing.T) {
		overview := "short\n```go\ncode\n```"
		assert.Equal(t, overview, boundTaskOverview(overview))
	})

	t.Run("exactly the cap is unchanged", func(t *testing.T) {
		overview := strings.Repeat("я", taskOverviewRuneCap)
		assert.Equal(t, overview, boundTaskOverview(overview))
	})

	t.Run("over the cap is cut on a rune boundary with the marker", func(t *testing.T) {
		overview := strings.Repeat("я", taskOverviewRuneCap+10)
		got := boundTaskOverview(overview)
		assert.Equal(t, strings.Repeat("я", taskOverviewRuneCap)+truncatedRecordMarker, got)
		assert.True(t, utf8.ValidString(got))
	})

	t.Run("cut inside a fence closes it before the marker", func(t *testing.T) {
		head := "intro\n```go\n"
		overview := head + strings.Repeat("x", taskOverviewRuneCap) + "\n```\nafter"
		got := boundTaskOverview(overview)
		assert.True(t, strings.HasSuffix(got, "\n```"+truncatedRecordMarker), got)
		assert.Empty(t, plan.UnclosedFence(strings.TrimSuffix(got, truncatedRecordMarker)))
		assert.Equal(t, taskOverviewRuneCap, utf8.RuneCountInString(strings.TrimSuffix(got, "\n```"+truncatedRecordMarker)))
	})

	t.Run("cut inside an indented fence closes it at the opener's indentation", func(t *testing.T) {
		head := "- run:\n    ```sh\n"
		overview := head + strings.Repeat("z", taskOverviewRuneCap) + "\n    ```\nafter"
		got := boundTaskOverview(overview)
		assert.True(t, strings.HasSuffix(got, "z\n    ```"+truncatedRecordMarker), got)
		assert.Empty(t, plan.UnclosedFence(strings.TrimSuffix(got, truncatedRecordMarker)))
	})

	t.Run("cut at a line end inside a tilde fence adds no blank line", func(t *testing.T) {
		body := strings.Repeat("y", taskOverviewRuneCap-len("~~~~\n")-1) + "\n"
		overview := "~~~~\n" + body + "more\n~~~~"
		got := boundTaskOverview(overview)
		assert.Equal(t, "~~~~\n"+body+"~~~~"+truncatedRecordMarker, got)
	})

	t.Run("cut outside a fence adds no closer", func(t *testing.T) {
		overview := "```\ncode\n```\n" + strings.Repeat("z", taskOverviewRuneCap)
		got := boundTaskOverview(overview)
		assert.NotContains(t, strings.TrimPrefix(got, "```\ncode\n```\n"), "```")
		assert.True(t, strings.HasSuffix(got, truncatedRecordMarker))
	})

	t.Run("fence left open by the plan itself is closed", func(t *testing.T) {
		assert.Equal(t, "text\n```sh\nmake test\n```", boundTaskOverview("text\n```sh\nmake test"))
	})

	t.Run("comment left open by a heading inside it is closed", func(t *testing.T) {
		overview := plan.Overview("# Plan\n\n## Overview\nText\n<!--\n## Old section\nold\n-->\n\n## Context\nx\n")
		require.Equal(t, "Text\n<!--", overview)
		assert.Equal(t, "Text\n<!--\n"+overviewHTMLCloser, boundTaskOverview(overview))
	})

	t.Run("cut inside a comment closes it before the marker", func(t *testing.T) {
		overview := "intro\n<!--\n" + strings.Repeat("c", taskOverviewRuneCap) + "\n-->\nafter"
		got := boundTaskOverview(overview)
		assert.True(t, strings.HasSuffix(got, "c\n"+overviewHTMLCloser+truncatedRecordMarker), got)
	})

	t.Run("cut inside a quoted attribute closes the tag before the marker", func(t *testing.T) {
		overview := "intro\n\n<div title='" + strings.Repeat("a", taskOverviewRuneCap) + "'>\nbody\n</div>"
		got := boundTaskOverview(overview)
		assert.True(t, strings.HasSuffix(got, "a\n"+overviewHTMLCloser+truncatedRecordMarker), got)
	})

	t.Run("cut inside a table cell escapes the HTML before the marker", func(t *testing.T) {
		overview := "intro\n\n<table><tr><td>" + strings.Repeat("a", taskOverviewRuneCap) + "</td></tr></table>"
		got := boundTaskOverview(overview)
		assert.True(t, strings.HasPrefix(got, "intro\n\n&lt;table>&lt;tr>&lt;td>aaa"), got)
		assert.True(t, strings.HasSuffix(got, "a"+truncatedRecordMarker), got)
		assert.NotContains(t, got, overviewHTMLCloser)
	})

	t.Run("closed tag adds no closer", func(t *testing.T) {
		overview := "<div title='a>b'>\nbody\n</div>"
		assert.Equal(t, overview, boundTaskOverview(overview))
	})

	t.Run("closed comment adds no closer", func(t *testing.T) {
		overview := "Text <!-- note -->\n<!--\nblock\n-->\nAfter."
		assert.Equal(t, overview, boundTaskOverview(overview))
	})
}
