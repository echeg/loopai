package processor

import (
	"path"
	"strings"

	gitpkg "github.com/umputun/ralphex/pkg/git"
)

// StageChange holds the lines one stage of a run changed, measured between working-tree snapshots.
// Added lines are split by path category; deletions are kept as one total.
type StageChange struct {
	Stage   string `json:"stage"`
	Code    int    `json:"code"`
	Tests   int    `json:"tests"`
	Docs    int    `json:"docs"`
	Other   int    `json:"other"`
	Deleted int    `json:"deleted"`
	// Partial is set when a snapshot or numstat failed, so the entry undercounts the stage.
	Partial bool `json:"partial,omitempty"`
}

// Added returns the stage's added lines across every category.
func (s StageChange) Added() int {
	return s.Code + s.Tests + s.Docs + s.Other
}

// addFileStats folds per-file numstat results into the stage's counters.
// Binary files arrive as 0/0 and therefore add nothing.
func (s *StageChange) addFileStats(stats []gitpkg.FileStat) {
	for _, stat := range stats {
		switch classifyChangePath(stat.Path) {
		case changeCategoryOther:
			s.Other += stat.Additions
		case changeCategoryTests:
			s.Tests += stat.Additions
		case changeCategoryDocs:
			s.Docs += stat.Additions
		default:
			s.Code += stat.Additions
		}
		s.Deleted += stat.Deletions
	}
}

// StageCursor names the stage currently open and the working-tree snapshot taken when it opened.
type StageCursor struct {
	Stage string `json:"stage"`
	Tree  string `json:"tree,omitempty"`
}

// StageBaseline is the size of the branch diff when stage measurement began, so lines the branch
// already held are not mistaken for the tasks stage's own work.
type StageBaseline struct {
	Additions int `json:"additions"`
	Deletions int `json:"deletions"`
}

// changeCategory is the fixed, non-configurable class a changed path is counted under.
type changeCategory int

const (
	changeCategoryCode changeCategory = iota
	changeCategoryTests
	changeCategoryDocs
	changeCategoryOther
)

// vendoredSegments mark third-party code wherever they appear as a directory.
var vendoredSegments = map[string]bool{"vendor": true, "node_modules": true, "third_party": true}

// lockFiles are generated dependency manifests counted as other.
var lockFiles = map[string]bool{
	"go.sum": true, "package-lock.json": true, "yarn.lock": true, "pnpm-lock.yaml": true, "Cargo.lock": true,
}

// testSegments mark test trees wherever they appear as a directory.
var testSegments = map[string]bool{"test": true, "tests": true, "testdata": true, "__tests__": true, "e2e": true}

// docExtensions are compared case-insensitively.
var docExtensions = map[string]bool{".md": true, ".rst": true, ".adoc": true}

// classifyChangePath sorts a Git-printed, forward-slash path into a category. Rules are checked in
// the order other, tests, docs, code, so vendored tests count as other and tests under docs/ as tests.
func classifyChangePath(p string) changeCategory {
	segments := strings.Split(p, "/")
	dirs, base := segments[:len(segments)-1], segments[len(segments)-1]

	if lockFiles[base] || strings.HasSuffix(base, ".lock") || anySegment(dirs, vendoredSegments) {
		return changeCategoryOther
	}
	if anySegment(dirs, testSegments) || isTestFileName(base) {
		return changeCategoryTests
	}
	if docExtensions[strings.ToLower(path.Ext(base))] || (len(dirs) > 0 && dirs[0] == "docs") {
		return changeCategoryDocs
	}
	return changeCategoryCode
}

func anySegment(dirs []string, set map[string]bool) bool {
	for _, dir := range dirs {
		if set[dir] {
			return true
		}
	}
	return false
}

func isTestFileName(base string) bool {
	return strings.Contains(base, "_test.") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") ||
		strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "Tests.cs") || strings.HasSuffix(base, "Test.cs")
}
