package processor

import (
	"testing"

	"github.com/stretchr/testify/assert"

	gitpkg "github.com/umputun/ralphex/pkg/git"
)

func TestClassifyChangePath(t *testing.T) {
	tests := []struct {
		path string
		want changeCategory
	}{
		// other: vendored directories anywhere in the path
		{path: "vendor/github.com/x/y.go", want: changeCategoryOther},
		{path: "web/node_modules/pkg/index.js", want: changeCategoryOther},
		{path: "lib/third_party/z.c", want: changeCategoryOther},
		// other: lock files
		{path: "go.sum", want: changeCategoryOther},
		{path: "web/package-lock.json", want: changeCategoryOther},
		{path: "yarn.lock", want: changeCategoryOther},
		{path: "pnpm-lock.yaml", want: changeCategoryOther},
		{path: "Cargo.lock", want: changeCategoryOther},
		{path: "Gemfile.lock", want: changeCategoryOther},
		// tests: directory segments
		{path: "test/helpers.go", want: changeCategoryTests},
		{path: "pkg/tests/run.py", want: changeCategoryTests},
		{path: "cmd/loopai/testdata/skill-contract.golden", want: changeCategoryTests},
		{path: "src/__tests__/app.js", want: changeCategoryTests},
		{path: "e2e/dashboard.go", want: changeCategoryTests},
		// tests: file names
		{path: "pkg/plan/plan_test.go", want: changeCategoryTests},
		{path: "src/app.test.ts", want: changeCategoryTests},
		{path: "src/app.spec.js", want: changeCategoryTests},
		{path: "src/test_parser.py", want: changeCategoryTests},
		{path: "Game/PlayerTests.cs", want: changeCategoryTests},
		{path: "Game/PlayerTest.cs", want: changeCategoryTests},
		// docs: extensions, case-insensitive, and a top-level docs directory
		{path: "README.md", want: changeCategoryDocs},
		{path: "pkg/notes.RST", want: changeCategoryDocs},
		{path: "guide.adoc", want: changeCategoryDocs},
		{path: "docs/plans/plan.txt", want: changeCategoryDocs},
		{path: "docs/diagram.png", want: changeCategoryDocs},
		// code: everything else
		{path: "pkg/processor/runner.go", want: changeCategoryCode},
		{path: "Makefile", want: changeCategoryCode},
		{path: "pkg/docs/render.go", want: changeCategoryCode},
		{path: "testing/helper.go", want: changeCategoryCode},
		{path: "attest/check.go", want: changeCategoryCode},
		{path: "docs", want: changeCategoryCode},
		{path: "test", want: changeCategoryCode},
		{path: "vendor", want: changeCategoryCode},
		{path: "contest_entry.go", want: changeCategoryCode},
		// precedence: other before tests before docs
		{path: "vendor/x/foo_test.go", want: changeCategoryOther},
		{path: "node_modules/pkg/README.md", want: changeCategoryOther},
		{path: "testdata/go.sum", want: changeCategoryOther},
		{path: "docs/foo_test.go", want: changeCategoryTests},
		{path: "tests/README.md", want: changeCategoryTests},
		// only forward slashes separate segments, as Git prints them
		{path: `vendor\x\y.go`, want: changeCategoryCode},
		{path: `docs\guide.txt`, want: changeCategoryCode},
	}

	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			assert.Equal(t, tc.want, classifyChangePath(tc.path))
		})
	}
}

func TestStageChangeAddFileStats(t *testing.T) {
	change := StageChange{Stage: "tasks"}
	change.addFileStats([]gitpkg.FileStat{
		{Path: "pkg/a.go", Additions: 10, Deletions: 2},
		{Path: "pkg/a_test.go", Additions: 7, Deletions: 1},
		{Path: "README.md", Additions: 3},
		{Path: "go.sum", Additions: 4, Deletions: 4},
		{Path: "assets/logo.png"}, // binary: numstat reports 0/0
	})
	assert.Equal(t, StageChange{Stage: "tasks", Code: 10, Tests: 7, Docs: 3, Other: 4, Deleted: 7}, change)
	assert.Equal(t, 24, change.Added())

	// a second fold accumulates instead of replacing, and keeps the partial flag
	change.Partial = true
	change.addFileStats([]gitpkg.FileStat{{Path: "pkg/b.go", Additions: 5, Deletions: 3}})
	assert.Equal(t, StageChange{Stage: "tasks", Code: 15, Tests: 7, Docs: 3, Other: 4, Deleted: 10, Partial: true}, change)
	assert.Equal(t, 29, change.Added())

	change.addFileStats(nil)
	assert.Equal(t, 29, change.Added())
}

func TestStageChangeAddedZero(t *testing.T) {
	assert.Zero(t, StageChange{Stage: "post-review", Deleted: 4}.Added())
}
