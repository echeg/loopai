package processor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/ralphex/pkg/config"
	gitpkg "github.com/umputun/ralphex/pkg/git"
	"github.com/umputun/ralphex/pkg/processor/mocks"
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

// stageGitStub hands out tree-1, tree-2, ... per snapshot and numstat results keyed by "from>to".
type stageGitStub struct {
	mu         sync.Mutex
	snapshots  int
	snapErrs   map[int]error // keyed by the 1-based snapshot call
	block      bool          // snapshots wait for their context to end
	blockStat  bool          // numstats wait for their context to end
	numstat    map[string][]gitpkg.FileStat
	numstatErr error
	numstats   []string
	// the branch diff measured for the baseline
	stats         gitpkg.DiffStats
	statsErr      error
	files         []gitpkg.FileChange
	filesErr      error
	blockBaseline bool // diff stats wait for their context to end
	bases         []string
	root          string
	// the commit the diff base resolves to: "hash:<base>" unless unresolved or resolveErr is set
	unresolved bool
	resolveErr error
	resolves   []string
}

func (g *stageGitStub) ResolveDiffBaseContext(_ context.Context, base string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.resolves = append(g.resolves, base)
	switch {
	case g.resolveErr != nil:
		return "", g.resolveErr
	case g.unresolved:
		return "", nil
	}
	return "hash:" + base, nil
}

func (g *stageGitStub) DiffStatsContext(ctx context.Context, base string) (gitpkg.DiffStats, error) {
	g.mu.Lock()
	g.bases = append(g.bases, base)
	block := g.blockBaseline
	g.mu.Unlock()
	if block {
		<-ctx.Done()
		return gitpkg.DiffStats{}, fmt.Errorf("diff numstat: %w", ctx.Err())
	}
	return g.stats, g.statsErr
}

func (g *stageGitStub) DiffNameStatusContext(_ context.Context, base string) ([]gitpkg.FileChange, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.bases = append(g.bases, base)
	return g.files, g.filesErr
}

func (g *stageGitStub) Root() string { return g.root }

func (g *stageGitStub) WorkingTreeSnapshotContext(ctx context.Context) (string, error) {
	g.mu.Lock()
	g.snapshots++
	call := g.snapshots
	err := g.snapErrs[call]
	block := g.block
	g.mu.Unlock()
	if block {
		<-ctx.Done()
		return "", fmt.Errorf("write-tree: %w", ctx.Err())
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("tree-%d", call), nil
}

func (g *stageGitStub) TreeNumstatContext(ctx context.Context, from, to string) ([]gitpkg.FileStat, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.numstats = append(g.numstats, from+">"+to)
	if g.blockStat {
		<-ctx.Done()
		return nil, fmt.Errorf("git diff --numstat: %w", ctx.Err())
	}
	if g.numstatErr != nil {
		return nil, g.numstatErr
	}
	return g.numstat[from+">"+to], nil
}

const stageFailureFormat = "stage changes: %v; the report's stage table is partial"

func newStageRunner(g StageGit) (*Runner, *runRecordMemoryStore, *mocks.LoggerMock) {
	store := &runRecordMemoryStore{}
	log := newMockLogger()
	r := &Runner{cfg: Config{Mode: ModeFull, PlanFile: "plan.md", ReportEnabled: true}, log: log, recordStore: store,
		git: &checkpointGit{branch: "feature"}}
	r.SetStageGit(g)
	r.startRunRecord()
	return r, store, log
}

func countStageFailures(log *mocks.LoggerMock) int {
	count := 0
	for _, call := range log.PrintCalls() {
		if call.Format == stageFailureFormat {
			count++
		}
	}
	return count
}

func TestRunnerStageAttribution(t *testing.T) {
	g := &stageGitStub{numstat: map[string][]gitpkg.FileStat{
		"tree-1>tree-2": {{Path: "pkg/a.go", Additions: 3, Deletions: 1}, {Path: "pkg/a_test.go", Additions: 2}},
		"tree-2>tree-3": {{Path: "README.md", Additions: 4, Deletions: 2}},
		"tree-3>tree-4": {{Path: "pkg/b.go", Additions: 5}},
		"tree-4>tree-5": {{Path: "go.sum", Additions: 1, Deletions: 1}},
	}}
	r, store, log := newStageRunner(g)
	ctx := context.Background()

	r.openStage(ctx, "tasks")
	assert.Equal(t, &StageCursor{Stage: "tasks", Tree: "tree-1"}, r.record.StageCursor)
	assert.Equal(t, []StageChange{{Stage: "tasks"}}, r.record.Stages, "an opened stage has an entry")

	r.openStage(ctx, "internal review")
	r.openStage(ctx, "tasks")
	r.openStage(ctx, "codex:gpt")
	r.closeStage(ctx)

	want := []StageChange{
		{Stage: "tasks", Code: 8, Tests: 2, Deleted: 1},
		{Stage: "internal review", Docs: 4, Deleted: 2},
		{Stage: "codex:gpt", Other: 1, Deleted: 1},
	}
	assert.Equal(t, want, r.record.Stages, "a reopened stage sums into its first entry")
	assert.Nil(t, r.record.StageCursor, "closeStage leaves no stage open")
	assert.Equal(t, want, store.record.Stages, "every stage change is persisted")
	assert.Nil(t, store.record.StageCursor)
	assert.Equal(t, []string{"tree-1>tree-2", "tree-2>tree-3", "tree-3>tree-4", "tree-4>tree-5"}, g.numstats)
	assert.Zero(t, countStageFailures(log))

	// closing with nothing open takes no snapshot
	r.closeStage(ctx)
	assert.Equal(t, 5, g.snapshots)
}

func TestRunnerStageNilSource(t *testing.T) {
	r, store, _ := newStageRunner(nil)
	saves := len(store.saves)
	r.openStage(context.Background(), "tasks")
	r.closeStage(context.Background())
	assert.Empty(t, r.record.Stages)
	assert.Nil(t, r.record.StageCursor)
	assert.Nil(t, r.record.StageBaseline)
	assert.Len(t, store.saves, saves, "a nil source saves nothing")
}

func TestRunnerStageFailures(t *testing.T) {
	t.Run("snapshot error marks both stages partial", func(t *testing.T) {
		g := &stageGitStub{snapErrs: map[int]error{2: errors.New("write-tree failed"), 4: errors.New("again")},
			numstat: map[string][]gitpkg.FileStat{"tree-3>tree-5": {{Path: "a.go", Additions: 2}}}}
		r, store, log := newStageRunner(g)
		ctx := context.Background()

		r.openStage(ctx, "tasks")
		r.openStage(ctx, "internal review") // snapshot fails
		assert.Equal(t, &StageCursor{Stage: "internal review"}, r.record.StageCursor, "a failed snapshot keeps no tree")
		assert.Equal(t, []StageChange{{Stage: "tasks", Partial: true}, {Stage: "internal review", Partial: true}}, r.record.Stages)

		r.openStage(ctx, "post-review") // the tree-less cursor is not measured
		assert.Empty(t, g.numstats)
		assert.Equal(t, &StageCursor{Stage: "post-review", Tree: "tree-3"}, r.record.StageCursor)

		r.openStage(ctx, "tasks") // second failure: no second log line
		r.openStage(ctx, "post-review")
		assert.Equal(t, []StageChange{
			{Stage: "tasks", Partial: true},
			{Stage: "internal review", Partial: true},
			{Stage: "post-review", Partial: true},
		}, r.record.Stages)
		assert.Equal(t, 1, countStageFailures(log), "the failure is logged once per run")
		assert.Equal(t, r.record.Stages, store.record.Stages)
	})

	t.Run("numstat error marks the outgoing stage partial", func(t *testing.T) {
		g := &stageGitStub{numstatErr: errors.New("bad object tree-1")}
		r, _, log := newStageRunner(g)
		ctx := context.Background()

		r.openStage(ctx, "tasks")
		r.openStage(ctx, "internal review")
		r.closeStage(ctx)
		assert.Equal(t, []StageChange{{Stage: "tasks", Partial: true}, {Stage: "internal review", Partial: true}}, r.record.Stages)
		assert.Nil(t, r.record.StageCursor)
		assert.Equal(t, 1, countStageFailures(log))
	})

	t.Run("numstat error keeps the new cursor", func(t *testing.T) {
		g := &stageGitStub{numstatErr: errors.New("bad object")}
		r, _, _ := newStageRunner(g)
		r.openStage(context.Background(), "tasks")
		r.openStage(context.Background(), "internal review")
		assert.Equal(t, &StageCursor{Stage: "internal review", Tree: "tree-2"}, r.record.StageCursor)
		assert.Equal(t, []StageChange{{Stage: "tasks", Partial: true}, {Stage: "internal review"}}, r.record.Stages)
	})

	t.Run("timeout marks partial and returns", func(t *testing.T) {
		g := &stageGitStub{}
		r, _, log := newStageRunner(g)
		r.stageTimeout = 20 * time.Millisecond
		ctx := context.Background()

		r.openStage(ctx, "tasks")
		g.mu.Lock()
		g.block = true
		g.mu.Unlock()
		done := make(chan struct{})
		go func() {
			r.openStage(ctx, "internal review")
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("a stage change must be bounded by its timeout")
		}
		assert.Equal(t, []StageChange{{Stage: "tasks", Partial: true}, {Stage: "internal review", Partial: true}}, r.record.Stages)
		assert.Equal(t, 1, countStageFailures(log))
	})

	t.Run("canceled run leaves the cursor for the resume", func(t *testing.T) {
		g := &stageGitStub{}
		r, _, log := newStageRunner(g)
		r.openStage(context.Background(), "tasks")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r.openStage(ctx, "internal review")
		r.closeStage(ctx)
		assert.Equal(t, 1, g.snapshots, "a canceled run takes no snapshot")

		// the run is canceled while the snapshot is in flight
		g.mu.Lock()
		g.block = true
		g.mu.Unlock()
		ctx, cancel = context.WithCancel(context.Background())
		time.AfterFunc(10*time.Millisecond, cancel)
		r.openStage(ctx, "internal review")

		assert.Equal(t, &StageCursor{Stage: "tasks", Tree: "tree-1"}, r.record.StageCursor)
		assert.Equal(t, []StageChange{{Stage: "tasks"}}, r.record.Stages, "nothing is marked partial")
		assert.Zero(t, countStageFailures(log))
	})

	t.Run("canceled run during the numstat leaves the cursor for the resume", func(t *testing.T) {
		g := &stageGitStub{blockStat: true}
		r, store, log := newStageRunner(g)
		r.openStage(context.Background(), "tasks")

		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(10*time.Millisecond, cancel)
		r.openStage(ctx, "internal review")

		assert.Equal(t, []string{"tree-1>tree-2"}, g.numstats, "the numstat was in flight")
		assert.Equal(t, &StageCursor{Stage: "tasks", Tree: "tree-1"}, r.record.StageCursor)
		assert.Equal(t, []StageChange{{Stage: "tasks"}}, r.record.Stages, "nothing is marked partial")
		assert.Equal(t, r.record.Stages, store.record.Stages)
		assert.Zero(t, countStageFailures(log))
	})
}

// fixturePath turns a slash-separated fixture path into one of this platform. An absolute fixture is
// placed on the temp directory's volume: on Windows a rooted path without a volume, such as
// \repo\work, is not absolute, so it would take the relative-path branch the case does not test.
func fixturePath(p string) string {
	if strings.HasPrefix(p, "/") {
		return filepath.VolumeName(os.TempDir()) + filepath.FromSlash(p)
	}
	return filepath.FromSlash(p)
}

// symlinkOrSkip creates link pointing at target, skipping the test where symlinks cannot be created,
// as on Windows without the privilege or Developer Mode.
func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestRunnerStageBaseline(t *testing.T) {
	t.Run("empty branch diff stores none", func(t *testing.T) {
		g := &stageGitStub{}
		r, _, _ := newStageRunner(g)
		r.cfg.DefaultBranch = "master"
		r.openStage(context.Background(), "tasks")
		r.openStage(context.Background(), "internal review")
		assert.Nil(t, r.record.StageBaseline)
		assert.Equal(t, []string{"master"}, g.resolves, "the baseline is measured on the first open only")
		assert.Equal(t, []string{"hash:master"}, g.bases)
	})

	t.Run("non-empty branch diff is stored once", func(t *testing.T) {
		g := &stageGitStub{stats: gitpkg.DiffStats{Files: 2, Additions: 40, Deletions: 3},
			files: []gitpkg.FileChange{{Status: "A", Path: "plan.md"}, {Status: "M", Path: "pkg/a.go"}}}
		r, store, _ := newStageRunner(g)
		r.cfg.DefaultBranch = "master"
		r.openStage(context.Background(), "internal review")
		want := &StageBaseline{Additions: 40, Deletions: 3}
		assert.Equal(t, want, r.record.StageBaseline)
		assert.Equal(t, want, store.record.StageBaseline)

		g.stats = gitpkg.DiffStats{Additions: 900, Deletions: 90}
		r.openStage(context.Background(), "codex:gpt")
		r.closeStage(context.Background())
		r.openStage(context.Background(), "post-review")
		assert.Equal(t, want, r.record.StageBaseline, "a later stage never overwrites the baseline")
		assert.Equal(t, []string{"master"}, g.resolves, "the base is resolved once, on the first open only")
		assert.Equal(t, []string{"hash:master", "hash:master"}, g.bases,
			"diff stats and name-status both measure from the resolved commit")
	})

	t.Run("plan files alone store none", func(t *testing.T) {
		for _, tc := range []struct {
			name, root, sourceRoot, planFile, plansDir string
			files                                      []gitpkg.FileChange
		}{
			{name: "the run's plan committed by loopai", planFile: "docs/plans/feature.md",
				files: []gitpkg.FileChange{{Status: "A", Path: "docs/plans/feature.md"}}},
			{name: "absolute worktree plan path", root: "/repo/.loopai/worktrees/feature",
				planFile: "/repo/.loopai/worktrees/feature/plan.md",
				files:    []gitpkg.FileChange{{Status: "A", Path: "plan.md"}}},
			{name: "chain plans in the plans directory", planFile: "docs/plans/one.md",
				files: []gitpkg.FileChange{{Status: "A", Path: "docs/plans/one.md"}, {Status: "A", Path: "docs/plans/two.MD"}}},
			{name: "configured plans directory", planFile: "work/one.md", plansDir: "work/",
				files: []gitpkg.FileChange{{Status: "A", Path: "work/one.md"}, {Status: "A", Path: "work/two.md"}}},
			{name: "absolute plans directory inside the repository", root: "/repo",
				planFile: "/repo/work/one.md", plansDir: "/repo/work",
				files: []gitpkg.FileChange{{Status: "A", Path: "work/one.md"}, {Status: "A", Path: "work/two.md"}}},
			{name: "absolute plans directory of the invoking checkout in a worktree run",
				root: "/repo/.loopai/worktrees/feature", sourceRoot: "/repo",
				planFile: "/repo/.loopai/worktrees/feature/docs/plans/one.md", plansDir: "/repo/docs/plans",
				files: []gitpkg.FileChange{{Status: "A", Path: "docs/plans/one.md"}, {Status: "A", Path: "docs/plans/two.md"}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := &stageGitStub{stats: gitpkg.DiffStats{Files: 1, Additions: 120}, files: tc.files,
					root: fixturePath(tc.root)}
				r, _, log := newStageRunner(g)
				r.SetStageSourceRoot(fixturePath(tc.sourceRoot))
				r.cfg.PlanFile = fixturePath(tc.planFile)
				if tc.plansDir != "" {
					r.cfg.AppConfig = &config.Config{PlansDir: fixturePath(tc.plansDir)}
				}
				r.openStage(context.Background(), "tasks")
				assert.Nil(t, r.record.StageBaseline)
				assert.Zero(t, countStageFailures(log))
			})
		}
	})

	t.Run("plan files beside other changes are stored", func(t *testing.T) {
		for _, tc := range []struct {
			name, root, sourceRoot, planFile, plansDir string
			files                                      []gitpkg.FileChange
			why                                        string
		}{
			{name: "archived plan below the plans directory", planFile: "docs/plans/feature.md",
				files: []gitpkg.FileChange{{Status: "A", Path: "docs/plans/feature.md"}, {Status: "A", Path: "docs/plans/completed/earlier.md"}},
				why:   "an archived plan below the plans directory is earlier work, not this run's plan"},
			{name: "root file sharing the plan's name", planFile: "docs/plans/feature.md",
				files: []gitpkg.FileChange{{Status: "A", Path: "docs/plans/feature.md"}, {Status: "A", Path: "feature.md"}},
				why:   "a file elsewhere with the plan's base name is not the plan"},
			{name: "absolute plan outside the repository", root: "/repo", planFile: "/elsewhere/plan.md",
				files: []gitpkg.FileChange{{Status: "A", Path: "plan.md"}},
				why:   "a plan outside the repository cannot be a path the branch diff lists"},
			{name: "absolute plan without a known root", planFile: "/repo/plan.md",
				files: []gitpkg.FileChange{{Status: "A", Path: "plan.md"}},
				why:   "without a root an absolute plan cannot be matched, so the baseline is kept"},
			{name: "absolute plans directory outside both checkouts",
				root: "/repo/.loopai/worktrees/feature", sourceRoot: "/repo",
				planFile: "/repo/.loopai/worktrees/feature/plans/one.md", plansDir: "/elsewhere/plans",
				files: []gitpkg.FileChange{{Status: "A", Path: "plans/one.md"}, {Status: "A", Path: "plans/two.md"}},
				why:   "a plans directory neither checkout holds names no path the branch diff lists"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := &stageGitStub{stats: gitpkg.DiffStats{Files: 3, Additions: 140, Deletions: 4}, files: tc.files,
					root: fixturePath(tc.root)}
				r, _, _ := newStageRunner(g)
				r.SetStageSourceRoot(fixturePath(tc.sourceRoot))
				r.cfg.PlanFile = fixturePath(tc.planFile)
				if tc.plansDir != "" {
					r.cfg.AppConfig = &config.Config{PlansDir: fixturePath(tc.plansDir)}
				}
				r.openStage(context.Background(), "tasks")
				assert.Equal(t, &StageBaseline{Additions: 140, Deletions: 4}, r.record.StageBaseline, tc.why)
			})
		}
	})

	t.Run("symlinked absolute plan path matches the resolved root", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "docs", "plans"), 0o750))
		link := filepath.Join(t.TempDir(), "link")
		symlinkOrSkip(t, root, link)
		g := &stageGitStub{stats: gitpkg.DiffStats{Additions: 10}, root: root,
			files: []gitpkg.FileChange{{Status: "A", Path: "docs/plans/feature.md"}}}
		r, _, _ := newStageRunner(g)
		r.cfg.PlanFile = filepath.Join(link, "docs", "plans", "feature.md")
		r.cfg.AppConfig = &config.Config{PlansDir: filepath.Join(link, "elsewhere")}
		r.openStage(context.Background(), "tasks")
		assert.Nil(t, r.record.StageBaseline, "a plan reached through a symlink is still the run's plan")
	})

	t.Run("plans directory symlinked inside the repository matches its target", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "docs", "plans"), 0o750))
		symlinkOrSkip(t, filepath.Join("docs", "plans"), filepath.Join(root, "plans"))
		for name, plansDir := range map[string]string{"relative": "plans", "absolute": filepath.Join(root, "plans")} {
			g := &stageGitStub{stats: gitpkg.DiffStats{Additions: 10}, root: root,
				files: []gitpkg.FileChange{{Status: "A", Path: "docs/plans/one.md"}, {Status: "A", Path: "docs/plans/two.md"}}}
			r, _, _ := newStageRunner(g)
			r.cfg.PlanFile = filepath.Join(root, "plans", "one.md")
			r.cfg.AppConfig = &config.Config{PlansDir: plansDir}
			r.openStage(context.Background(), "tasks")
			assert.Nil(t, r.record.StageBaseline, "%s: chain plans Git lists under the symlink's target are plans", name)
		}
	})

	t.Run("a symlink listed under its own path still matches", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "docs", "plans"), 0o750))
		require.NoError(t, os.MkdirAll(filepath.Join(root, "notes"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(root, "notes", "feature.md"), []byte("# plan\n"), 0o600))
		symlinkOrSkip(t, filepath.Join("..", "..", "notes", "feature.md"), filepath.Join(root, "docs", "plans", "feature.md"))
		g := &stageGitStub{stats: gitpkg.DiffStats{Additions: 10}, root: root,
			files: []gitpkg.FileChange{{Status: "A", Path: "docs/plans/feature.md"}}}
		r, _, _ := newStageRunner(g)
		r.cfg.PlanFile = filepath.Join(root, "docs", "plans", "feature.md")
		r.cfg.AppConfig = &config.Config{PlansDir: filepath.Join(root, "elsewhere")}
		r.openStage(context.Background(), "tasks")
		assert.Nil(t, r.record.StageBaseline, "Git lists a committed symlink under the link's own path")
	})

	t.Run("name-status error keeps the baseline and is logged", func(t *testing.T) {
		g := &stageGitStub{stats: gitpkg.DiffStats{Additions: 5, Deletions: 1}, filesErr: errors.New("bad base")}
		r, _, log := newStageRunner(g)
		r.openStage(context.Background(), "tasks")
		assert.Equal(t, &StageBaseline{Additions: 5, Deletions: 1}, r.record.StageBaseline,
			"unproven pre-existing changes hide the vs tasks column rather than pass for a clean branch")
		assert.Equal(t, &StageCursor{Stage: "tasks", Tree: "tree-1"}, r.record.StageCursor, "the stage still opens")
		assert.Equal(t, 1, countStageFailures(log))
	})

	t.Run("unresolvable base stores none without a diff", func(t *testing.T) {
		g := &stageGitStub{stats: gitpkg.DiffStats{Additions: 5}, unresolved: true}
		r, _, log := newStageRunner(g)
		r.openStage(context.Background(), "tasks")
		assert.Nil(t, r.record.StageBaseline)
		assert.Empty(t, g.bases, "nothing is diffed against a base that names no commit")
		assert.Zero(t, countStageFailures(log))
		assert.Equal(t, &StageCursor{Stage: "tasks", Tree: "tree-1"}, r.record.StageCursor, "the stage still opens")
	})

	t.Run("resolution error stores none and is logged", func(t *testing.T) {
		g := &stageGitStub{stats: gitpkg.DiffStats{Additions: 5}, resolveErr: errors.New("git failed")}
		r, _, log := newStageRunner(g)
		r.openStage(context.Background(), "tasks")
		assert.Nil(t, r.record.StageBaseline)
		assert.Empty(t, g.bases)
		assert.Equal(t, 1, countStageFailures(log))
		assert.Equal(t, &StageCursor{Stage: "tasks", Tree: "tree-1"}, r.record.StageCursor, "the stage still opens")
	})

	t.Run("diff stats error stores none and is logged", func(t *testing.T) {
		g := &stageGitStub{statsErr: errors.New("bad base")}
		r, _, log := newStageRunner(g)
		r.openStage(context.Background(), "tasks")
		assert.Nil(t, r.record.StageBaseline)
		assert.Equal(t, &StageCursor{Stage: "tasks", Tree: "tree-1"}, r.record.StageCursor, "the stage still opens")
		assert.Equal(t, 1, countStageFailures(log))
	})

	t.Run("a stalled baseline ends at the stage timeout", func(t *testing.T) {
		g := &stageGitStub{blockBaseline: true}
		r, _, log := newStageRunner(g)
		r.stageTimeout = 50 * time.Millisecond
		r.openStage(context.Background(), "tasks")
		assert.Nil(t, r.record.StageBaseline)
		assert.Equal(t, 1, countStageFailures(log))
		assert.Equal(t, "tasks", r.record.StageCursor.Stage, "the stage still opens")
	})

	t.Run("a stalled baseline returns when the run is canceled", func(t *testing.T) {
		g := &stageGitStub{blockBaseline: true}
		r, _, log := newStageRunner(g)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(20 * time.Millisecond)
			cancel()
		}()
		r.openStage(ctx, "tasks")
		assert.Nil(t, r.record.StageCursor, "a stopping run opens no stage")
		assert.Zero(t, g.snapshots, "no snapshot is taken after cancellation")
		assert.Zero(t, countStageFailures(log), "cancellation is not a measurement failure")
	})

	t.Run("reports disabled measure nothing", func(t *testing.T) {
		g := &stageGitStub{stats: gitpkg.DiffStats{Additions: 5}}
		r, _, _ := newStageRunner(g)
		r.cfg.ReportEnabled = false
		r.openStage(context.Background(), "tasks")
		r.closeStage(context.Background())
		assert.Zero(t, g.snapshots)
		assert.Empty(t, g.resolves)
		assert.Empty(t, g.bases)
		assert.False(t, r.record.hasStageData())
	})
}

func stageRecordFields() RunRecord {
	return RunRecord{
		Stages:        []StageChange{{Stage: "tasks", Code: 12, Deleted: 3}, {Stage: "codex:first", Tests: 4, Partial: true}},
		StageCursor:   &StageCursor{Stage: "codex:first", Tree: "tree-9"},
		StageBaseline: &StageBaseline{Additions: 7, Deletions: 1},
	}
}

func assertStageFields(t *testing.T, want, got RunRecord) {
	t.Helper()
	assert.Equal(t, want.Stages, got.Stages)
	assert.Equal(t, want.StageCursor, got.StageCursor)
	assert.Equal(t, want.StageBaseline, got.StageBaseline)
}

func TestRunnerStageFieldsSurviveRecordRebuilds(t *testing.T) {
	want := stageRecordFields()

	t.Run("reset after a task-phase commit", func(t *testing.T) {
		r, store, _ := newStageRunner(&stageGitStub{})
		carryStageData(&r.record, stageRecordFields())
		r.clearReviewCheckpoint("task phase committed new work")
		assertStageFields(t, want, r.record)
		assert.True(t, store.found, "the emptied store gets the stage data back at once")
		assertStageFields(t, want, store.record)
	})

	t.Run("resumed full-mode record", func(t *testing.T) {
		stored := stageRecordFields()
		stored.Version, stored.Branch = runRecordVersion, "feature"
		store := &runRecordMemoryStore{found: true, record: stored}
		r := &Runner{cfg: Config{Mode: ModeFull, PlanFile: "plan.md", ReportEnabled: true}, log: newMockLogger(),
			recordStore: store, git: &checkpointGit{branch: "feature"}}
		r.startRunRecord()
		assertStageFields(t, want, r.record)

		r.adoptLoadedRunRecord() // no review progress: the record is rebuilt
		assertStageFields(t, want, r.record)
		assertStageFields(t, want, store.record)

		// the next stage change measures from the stored cursor and leaves the baseline alone
		g := &stageGitStub{numstat: map[string][]gitpkg.FileStat{"tree-9>tree-1": {{Path: "pkg/x_test.go", Additions: 6, Deletions: 2}}},
			stats: gitpkg.DiffStats{Additions: 900}}
		r.SetStageGit(g)
		r.openStage(context.Background(), stageTasks)
		assert.Equal(t, []string{"tree-9>tree-1"}, g.numstats)
		assert.Equal(t, []StageChange{{Stage: "tasks", Code: 12, Deleted: 3}, {Stage: "codex:first", Tests: 10, Deleted: 2, Partial: true}},
			r.record.Stages, "the stored stage gets the lines changed since its stored snapshot")
		assert.Equal(t, &StageCursor{Stage: "tasks", Tree: "tree-1"}, r.record.StageCursor)
		assert.Equal(t, want.StageBaseline, r.record.StageBaseline)
		assert.Empty(t, g.resolves, "a resumed record measures no new baseline")
	})

	t.Run("reconciled review resume", func(t *testing.T) {
		stored := stageRecordFields()
		stored.Version, stored.Branch = runRecordVersion, "feature"
		stored.External = []ExternalReviewerRecord{{Key: "codex:first"}, {Key: "claude:second"}}
		store := &runRecordMemoryStore{found: true, record: stored}
		cfg := Config{Mode: ModeReview, PlanFile: "plan.md", ReportEnabled: true, ExternalReviewers: []config.ReviewerSpec{
			{Provider: "codex", ModelSpec: "first"}, {Provider: "claude", ModelSpec: "second"},
		}}
		r := &Runner{cfg: cfg, log: newMockLogger(), recordStore: store, git: &checkpointGit{branch: "feature"},
			resume: reviewResume{skipInternal: true, completedReviewers: 1}, resumeReady: true}
		r.startRunRecord()
		require.Len(t, r.record.External, 1, "the reviewer without an honored checkpoint is dropped")
		assertStageFields(t, want, r.record)
		assertStageFields(t, want, store.record)
	})

	t.Run("interrupted review-mode record without a checkpoint", func(t *testing.T) {
		stored := stageRecordFields()
		stored.Version, stored.Branch, stored.Mode = runRecordVersion, "feature", ModeCodexOnly
		stored.External = []ExternalReviewerRecord{{Key: "codex:first"}}
		store := &runRecordMemoryStore{found: true, record: stored}
		r := &Runner{cfg: Config{Mode: ModeCodexOnly, ReportEnabled: true}, log: newMockLogger(), recordStore: store,
			git: &checkpointGit{branch: "feature"}, resumeReady: true}
		r.startRunRecord()
		assert.Empty(t, r.record.External, "review outcomes without a checkpoint are discarded")
		assertStageFields(t, want, r.record)
		assertStageFields(t, want, store.record)

		// the restarted reviewer measures the interrupted one's uncommitted edits from the stored cursor
		g := &stageGitStub{numstat: map[string][]gitpkg.FileStat{"tree-9>tree-1": {{Path: "pkg/fix.go", Additions: 30}}}}
		r.SetStageGit(g)
		r.openStage(context.Background(), "codex:first")
		assert.Equal(t, []StageChange{{Stage: "tasks", Code: 12, Deleted: 3}, {Stage: "codex:first", Code: 30, Tests: 4, Partial: true}},
			r.record.Stages)
		assert.Equal(t, &StageCursor{Stage: "codex:first", Tree: "tree-1"}, r.record.StageCursor)
	})

	t.Run("finished or foreign review-mode record is not carried", func(t *testing.T) {
		finished := stageRecordFields()
		finished.StageCursor = nil
		foreign := stageRecordFields()
		foreign.Mode = ModeReview
		for name, stored := range map[string]RunRecord{"finished run": finished, "another mode": foreign} {
			t.Run(name, func(t *testing.T) {
				stored.Version, stored.Branch = runRecordVersion, "feature"
				if stored.Mode == "" {
					stored.Mode = ModeCodexOnly
				}
				store := &runRecordMemoryStore{found: true, record: stored}
				r := &Runner{cfg: Config{Mode: ModeCodexOnly, ReportEnabled: true}, log: newMockLogger(), recordStore: store,
					git: &checkpointGit{branch: "feature"}, resumeReady: true}
				r.startRunRecord()
				assert.False(t, r.record.hasStageData())
			})
		}
	})

	t.Run("reconciled full-mode resume", func(t *testing.T) {
		stored := stageRecordFields()
		stored.Version, stored.Branch = runRecordVersion, "feature"
		stored.External = []ExternalReviewerRecord{{Key: "codex:first"}}
		store := &runRecordMemoryStore{found: true, record: stored}
		r := &Runner{cfg: Config{Mode: ModeFull, PlanFile: "plan.md", ReportEnabled: true}, log: newMockLogger(),
			recordStore: store, git: &checkpointGit{branch: "feature"}, resume: reviewResume{skipInternal: true}}
		r.startRunRecord()
		r.adoptLoadedRunRecord()
		assert.Empty(t, r.record.External)
		assertStageFields(t, want, r.record)
	})

	t.Run("a resume with reports disabled drops the stage data", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mode   Mode
			resume reviewResume
		}{
			{name: "full mode", mode: ModeFull},
			{name: "review mode with a checkpoint", mode: ModeCodexOnly, resume: reviewResume{skipInternal: true}},
			{name: "review mode without a checkpoint", mode: ModeCodexOnly},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stored := stageRecordFields()
				stored.Version, stored.Branch, stored.Mode = runRecordVersion, "feature", tc.mode
				store := &runRecordMemoryStore{found: true, record: stored}
				r := &Runner{cfg: Config{Mode: tc.mode, PlanFile: "plan.md"}, log: newMockLogger(), recordStore: store,
					git: &checkpointGit{branch: "feature"}, resume: tc.resume, resumeReady: tc.mode != ModeFull}
				r.startRunRecord()
				assert.False(t, r.record.hasStageData(), "an unmeasured invocation keeps no cursor to close")
				assert.False(t, store.record.hasStageData(), "the stored cursor is dropped, not left for a later run")

				// a later report-enabled run on the branch starts over instead of resuming the old cursor
				later := &Runner{cfg: Config{Mode: tc.mode, PlanFile: "plan.md", ReportEnabled: true}, log: newMockLogger(),
					recordStore: store, git: &checkpointGit{branch: "feature"}, resumeReady: tc.mode != ModeFull}
				g := &stageGitStub{}
				later.SetStageGit(g)
				later.startRunRecord()
				later.openStage(context.Background(), "codex:first")
				assert.Empty(t, g.numstats, "no edit is charged to the dropped cursor's stage")
				assert.Equal(t, &StageCursor{Stage: "codex:first", Tree: "tree-1"}, later.record.StageCursor)
			})
		}
	})
}

func TestCarryStageDataEmpty(t *testing.T) {
	record := stageRecordFields()
	carryStageData(&record, RunRecord{})
	assert.False(t, record.hasStageData())
}
