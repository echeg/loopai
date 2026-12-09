# Report: task description and per-stage change table

## Overview
- The completion report gains two Go-inserted blocks: the task description copied from the plan's
  `## Overview`, placed at the top of `## Summary`, and a table at the top of `## Change scope`
  showing how many lines each stage of the run changed (tasks, internal review, each external
  reviewer, post-review), split into code, tests, docs, and other.
- Problem: external review (Codex `gpt-6-astra:xhigh` in the reported case) sometimes multiplies the
  amount of code a plan produces, and the report cannot show it. It carries only the whole-branch
  diff against the base, so a reader cannot tell task work from review work. The report also loses
  its description of the task entirely whenever the facts-only fallback is used.
- Both blocks are rendered by Go and inserted into the model-authored report and the facts-only
  fallback alike, inside the existing sections. No report heading is added, so the eleven-section
  contract, `skillContract`, and every skill stay unchanged.
- This plan changes the report only. Review prompts, evaluator rules, and iteration limits are not
  touched; the numbers this plan produces are the input for deciding whether to change them.

## Decisions
- **Context**: the user has no number for how much each stage adds, and wants the final report to
  say what the task was, PR-description style. `RunRecord` and `RunFacts` hold nothing per stage,
  and the model-written Summary disappears in the facts-only fallback (2 of the 15 archived reports).
- **Chosen approach**:
  - Task description: Go copies the plan's `## Overview` into `## Summary` under a
    `**Task (from the plan):**` label, followed by a `**Result:**` label and the section's existing
    body. The model writes only the result.
  - Stage table: Go inserts it at the top of `## Change scope`. Columns: stage, code, tests, docs,
    other, added, deleted, vs tasks. Rows: tasks, internal review, one row per external reviewer
    key, post-review. Under `review_cadence = task` a reviewer's blocks sum into its row and task
    segments sum into the tasks row.
  - Measurement by working-tree snapshots: one cursor in the run record (current stage plus the
    tree snapshot taken at its start). Opening a stage takes a new snapshot, diffs it against the
    cursor's tree, adds the numbers to the outgoing stage, and moves the cursor. Numbers are stored
    when measured, never recomputed at report time.
  - Classification by path, fixed and not configurable.
  - Best-effort: a Git failure marks the affected stage as partial and never fails the run.
- **Rejected alternatives**:
  - Boundary HEAD SHAs diffed at report time: the external evaluator commits only on
    `EXTERNAL_REVIEW_DONE`, so a loop ended by iteration cap or stalemate leaves its fixes to the
    post-review `commitPrefix` and its row would read 0, in exactly the runaway case this metric
    exists for.
  - Attributing commits by subject line: breaks on customized prompts and on leftovers committed by
    post-review.
  - Task description written only by the model: absent in the facts-only fallback.
  - Model copies Go-rendered blocks out of `{{RUN_FACTS}}`: a customized `report.txt` left by an
    earlier `--init` would silently lose them.
  - New level-two report headings: would change the `TestSkillContract` fingerprint and force a
    bump of every skill's `expected=`.
  - Severity threshold, evaluator proportionality rule, growth budget: deferred until the per-stage
    numbers show which stage inflates the work.
- **Verified facts**:
  - `pkg/processor/run_facts.go` renders `## Diff totals` from one `DiffStats(base)` call.
  - `pkg/processor/completion_report.go`: `extractReport` validates only the `# Report:` title;
    `factsOnlyReport` is the fallback; `Runner.runReport` (`pkg/processor/runner.go:675`) picks one.
  - `cmd/loopai/testdata/skill-contract.golden` fingerprints only the `##` headings of the embedded
    `report.txt`; text inside existing sections does not change it.
  - `cmd/loopai/pr_body.go`: `reportPRBody` emits `## Summary` whole and omits `## Change scope`.
    `factsOnlySummaryPattern` is anchored at the start of the Summary body (`^- task iterations:`),
    so a block inserted before the counters stops it matching unless the check is updated.
  - `cmd/loopai/detach_journal.go:283` `reportSummary` cuts the Summary body to 4 KiB
    (`runs.CapReportSummary`) for `outcome.json`, the journal `report` event, and the Mode 2 final
    message; with the task block first, the cut would keep the plan text and drop the result.
  - `pkg/git/external.go:634` `mergeWorkingTreeWouldConflict` already builds a temp-index tree
    (`snapshotIndex`, `GIT_INDEX_FILE`, `add -A`, a reset of `loopaiRuntimePaths()`, `write-tree`).
  - `pkg/plan` has no accessor for a plan's `## Overview`; `make_plan.txt` and the `loopai-plan`
    skill both emit that section. `collectRunFacts` already reads the plan file.
  - `resetRunRecord` (`pkg/processor/run_recorder.go:255`) rebuilds the record after a task-phase
    commit and copies `currentTasks`, `currentExternal`, and `PendingReviewFixes` explicitly;
    `adoptLoadedRunRecord` and the `ModeFull` branch of `startRunRecord` follow the same pattern,
    and `reconcileRunRecord` drops review outcomes not backed by an honored checkpoint.
  - `phase.ExternalReviewPhaseOpts` has `OnReviewerDone` but no start hook; `Runner.afterTaskReview`
    wraps per-task blocks and restores `PhaseTask` in a deferred function.
  - The external evaluator leaves fixes uncommitted between rounds, which is why `DiffFingerprint`
    reads the working tree.
  - `createRunner` (`cmd/loopai/main.go:4179`) wires `req.GitSvc` into the runner; in worktree mode
    that is the worktree's service.
  - In all 15 archived reports every external loop ended by `done` (31 findings fixed, 1 dismissed,
    0 filed). The inflation is not reproduced in this repository.

## Context (from discovery)
- Files/components involved:
  - `pkg/git/external.go`, `pkg/git/service.go` - tree snapshot and tree-to-tree numstat
  - `pkg/processor/run_record.go`, `run_recorder.go`, `runner.go` - stage model, cursor, change points
  - `pkg/processor/phase/external_review.go` - reviewer start hook
  - `pkg/processor/run_facts.go`, `completion_report.go` - rendering and insertion
  - `pkg/plan/` - `## Overview` accessor
  - `pkg/config/defaults/prompts/report.txt` - prompt wording
  - `cmd/loopai/main.go`, `pr_body.go`, `detach_journal.go` - wiring and Summary consumers
  - `README.md`, `llms.txt`, `CLAUDE.md` - documentation
- Related patterns found: best-effort reporters (cmux, Orca, keep-awake) that never fail a run;
  consumer-side interfaces (`RunFactsSource`, `FinalizeGit`); explicit carry-over of invocation
  state across record resets; `warnMissing*` one-time warnings for customized prompts.
- Dependencies identified: none new. Git plumbing only (`write-tree`, `diff --numstat` on trees).

## Development Approach
- **Testing approach**: Regular (code first, then tests)
- Complete each task fully before moving to the next
- Make small, focused changes
- **CRITICAL: every task MUST include new/updated tests** for code changes in that task
  - tests are not optional - they are a required part of the checklist
  - write unit tests for new functions/methods
  - write unit tests for modified functions/methods
  - add new test cases for new code paths
  - update existing test cases if behavior changes
  - tests cover both success and error scenarios
- **CRITICAL: all tests must pass before starting next task** - no exceptions
- **CRITICAL: update this plan file when scope changes during implementation**
- Run tests after each change
- Maintain backward compatibility: a run record written before this change loads unchanged
  (`runRecordVersion` stays 1, the new fields are `omitempty`), and a report without the new blocks
  is still parsed by every consumer
- Follow CLAUDE.md: lowercase comments except exported godoc, `fmt.Errorf("context: %w", err)`,
  table-driven `testify` tests, `t.TempDir()`, one `_test.go` per source file, mocks generated with
  `moq` and never hand-edited, `filepath` for paths, no new dependencies, never edit `CHANGELOG.md`
- Do not add, remove, or rename any `## ` line in `pkg/config/defaults/prompts/report.txt`, do not
  change any file under `assets/`, and do not bump `skillContract` or the manifest versions

## Validation Commands
- `make test`
- `make lint`
- `GOOS=windows GOARCH=amd64 go build ./...`

## Testing Strategy
- **Unit tests**: required for every task (see Development Approach above)
- **E2E tests**: the project's `e2e/` suite covers the web dashboard only; this plan adds no UI and
  changes no dashboard behaviour, so no e2e test is added

## Progress Tracking
- Mark completed items with `[x]` immediately when done
- Add newly discovered tasks with ➕ prefix
- Document issues/blockers with ⚠️ prefix
- Update plan if implementation deviates from original scope
- Keep plan in sync with actual work done

## What Goes Where
- **Implementation Steps** (`[ ]` checkboxes): tasks achievable within this codebase - code changes,
  tests, documentation updates
- **Post-Completion** (no checkboxes): items requiring external action - reading the table on real
  runs and deciding on review-behavior changes
- **Checkbox placement**: Checkboxes belong only in Task sections. Do not put checkboxes in Success
  criteria, Overview, Context, Decisions, or Decision Log.

## Decision Log
- 2026-12-09 brainstorm: **accepted** - the task description comes from the plan's `## Overview`,
  inserted by Go; the model writes only the result (Decisions, Task 5, Task 6).
- 2026-12-09 brainstorm: **accepted** - measurement by working-tree snapshots at stage changes
  (Decisions, Task 1, Task 3).
- 2026-12-09 brainstorm: **accepted** - table columns code / tests / docs / other / added / deleted /
  vs tasks; finalize is not a row (Technical Details).
- 2026-12-09 brainstorm: **accepted** - both blocks live inside the existing `## Summary` and
  `## Change scope`; no new headings.
- 2026-12-09 brainstorm: **rejected** - "store HEAD at stage boundaries and diff at report time" - a
  reviewer loop ended by iteration cap or stalemate commits nothing, so its row would read 0.
- 2026-12-09 brainstorm: **rejected** - "attribute commits to stages by subject line" - breaks on
  customized prompts and on leftovers committed by post-review.
- 2026-12-09 brainstorm: **rejected** - "show the stage table in the PR body" - out of scope; the PR
  keeps its `## Changes` block.
- 2026-12-09 brainstorm: **deferred** - severity threshold and proportionality rule for external
  review - wait for the per-stage numbers from real runs.

## Implementation Steps

### Task 1: Tree snapshot and tree-to-tree numstat in `pkg/git`
- [x] extract the temp-index sequence of `mergeWorkingTreeWouldConflict` (`pkg/git/external.go:634`)
  into a shared helper that returns the written tree id, and keep that function's behavior unchanged
- [x] add `Service.WorkingTreeSnapshotContext(ctx) (string, error)`: the tree of the working
  directory including uncommitted and untracked non-ignored files, with `loopaiRuntimePaths()`
  excluded; the real index, working tree, and refs must not change
- [x] add `Service.TreeNumstatContext(ctx, from, to string) ([]FileStat, error)` over
  `git diff --numstat -z -M <from> <to>`: `FileStat{Path, Additions, Deletions}`, the new path for a
  rename, and 0/0 for a binary file
- [x] honor the configured `vcs_command` and context cancellation like the neighbouring helpers
- [x] write tests on real temporary repositories: a modified tracked file, a new untracked file, an
  ignored file (absent from the snapshot), a file under `.loopai/` (absent), a rename (counted as a
  rename, not as full add plus delete), a binary file (0 lines)
- [x] write a test that the real index file is byte-identical before and after a snapshot, and that
  `git status --porcelain` output is unchanged
- [x] write tests for the error cases: an unknown tree id in `TreeNumstatContext`, a canceled context
- [x] run `go test ./pkg/git/...` - must pass before task 2

### Task 2: Stage change model and path classification
- [x] add `pkg/processor/stage_changes.go` with `StageChange` (stage key; added lines per category
  `Code`, `Tests`, `Docs`, `Other`; `Deleted`; `Partial`), `StageCursor` (stage, tree), and
  `StageBaseline` (additions, deletions)
- [x] add `classifyChangePath(path string) category`, checked in this order: other (`vendor/`,
  `node_modules/`, `third_party/` as any path segment; lock files `go.sum`, `package-lock.json`,
  `yarn.lock`, `pnpm-lock.yaml`, `Cargo.lock`, `*.lock`), tests (a path segment `test`, `tests`,
  `testdata`, `__tests__`, or `e2e`; a base name containing `_test.`, `.test.`, or `.spec.`,
  starting with `test_`, or ending in `Tests.cs` or `Test.cs`), docs (`.md`, `.rst`, `.adoc`, or a
  first segment `docs`), code (everything else); match on forward-slash paths as Git prints them
- [x] add an accumulator that folds `[]git.FileStat` into a `StageChange`
- [x] add `Stages []StageChange`, `StageCursor *StageCursor`, and `StageBaseline *StageBaseline` to
  `RunRecord` with `omitempty` tags, keep `runRecordVersion` at 1, and deep-copy them in
  `cloneRunRecord`
- [x] write a table-driven test for `classifyChangePath` covering every rule, the precedence between
  them (`vendor/x/foo_test.go` is other, `docs/foo_test.go` is tests), and Windows-irrelevant
  forward-slash input
- [x] write tests for the accumulator and for `cloneRunRecord` independence of the new fields
- [x] write a test that a record JSON without the new fields still loads
- [x] run `go test ./pkg/processor/...` - must pass before task 3

### Task 3: Stage cursor in the runner
- [x] define the consumer interface `StageGit` in `pkg/processor` (`WorkingTreeSnapshotContext`,
  `TreeNumstatContext`) and add `Runner.SetStageGit`; a nil source makes every stage call a no-op
- [x] add `Runner.openStage(ctx, stage)`: take a snapshot, and when a cursor with a tree exists,
  numstat cursor tree to the new tree and add the result to the cursor's stage; then set the cursor
  to the new stage and tree, and save the record through the recorder
- [x] add `Runner.closeStage(ctx)`: the same attribution, then clear the cursor
- [x] bound each stage operation by its own timeout (`stageSnapshotTimeout`, 2 minutes) derived
  from the run context; on any error or timeout set `Partial` on the affected stage, log one
  progress-log line per run, keep the new cursor only when its snapshot succeeded, and return
  nothing to the caller, so a failure cannot change the run's outcome
- [x] record `StageBaseline` once, on the first `openStage` of a record that has no stage data and no
  cursor: `factsSource.DiffStats(r.DiffBase())`, stored only when additions plus deletions is above 0
- [x] carry `Stages`, `StageCursor`, and `StageBaseline` across `resetRunRecord`,
  `adoptLoadedRunRecord` (both branches), and the stored-record branches of `startRunRecord`; make
  `reconcileRunRecord` leave them alone
- [x] write tests with a fake `StageGit`: attribution to the outgoing stage, repeated stages summing
  into one entry, `closeStage` clearing the cursor, a nil source doing nothing
- [x] write tests for the failure paths: snapshot error, numstat error, timeout - `Partial` is set,
  the run continues, and the log line appears once
- [x] write tests that the three fields survive `resetRunRecord`, a resumed `ModeFull` record, and a
  reconciled review resume that drops reviewer records
- [x] write tests for the baseline: empty branch diff stores none, a non-empty one is stored once
  and never overwritten by a later stage
- [x] run `go test ./pkg/processor/...` - must pass before task 4

### Task 4: Wire the stage change points
- [x] add `OnReviewerStart func(ctx context.Context, reviewer ExternalReviewer, label string)` to
  `phase.ExternalReviewPhaseOpts` and call it in `ExternalReviewPhase.Run` right before `runLoop`,
  never for a reviewer skipped by resume
- [x] in `runFull`, open stage `tasks` before `r.phases.task.Run`
- [x] in `afterTaskReview`, reopen stage `tasks` in the deferred restore, after the block's own
  bookkeeping, so the reviewer rows end where the block ends
- [x] in `runInternalReview`, open stage `internal review` unless the checkpoint skips it
- [x] in the runner's external-phase options, open the reviewer's stage from `OnReviewerStart` using
  the same key `ExternalDone` builds (`Tool + ":" + ModelSpec`)
- [x] in `runExternalAndPostReview`, open stage `post-review` before `r.phases.review.Loop`, unless
  the checkpoint skips it
- [x] call `closeStage` at the top of `runFinalize`, so changes merged from the base are attributed
  to no stage
- [x] call `r.SetStageGit(req.GitSvc)` next to `SetRunFactsSource` in `createRunner`
  (`cmd/loopai/main.go`)
- [x] write runner tests for the stage sequence in `ModeFull`, `ModeReview`, and `ModeCodexOnly`,
  and for `ModeTasksOnly` opening no stage
- [x] write a runner test for `review_cadence = task`: task segments and per-task reviewer blocks
  alternate and sum into one `tasks` entry and one entry per reviewer
- [x] write a runner test for a reviewer whose loop ends by iteration cap with uncommitted changes:
  the lines land in the reviewer's entry and `post-review` gets none of them
- [x] write a phase test that `OnReviewerStart` fires once per executed reviewer and not for a
  resumed-over one
- [x] run `go test ./pkg/processor/... ./cmd/loopai/...` - must pass before task 5

### Task 5: Plan overview as a report fact
- [x] add `plan.Overview(content string) string` in `pkg/plan`: the body of the first `## Overview`
  section, ended by the next level-two heading under the rules `ParsePlan` uses for a section end,
  with fenced blocks skipped by `fenceTracker`; trimmed, empty when the section is absent
- [x] add `TaskOverview string` to `RunFacts` and fill it in `collectRunFacts` from the plan content
  already read there
- [x] bound it to `taskOverviewRuneCap` (4000 runes) on a rune boundary with the existing
  `truncatedRecordMarker`; when the cut lands inside a fenced block, close that fence so the text
  cannot swallow the report sections that follow it
- [x] write tests for `plan.Overview`: a normal plan, no `## Overview`, the section last in the
  file, a `## ` line inside a fenced block that must not end the section, CRLF input
- [x] write tests for the cap: under the limit unchanged, over the limit cut with the marker, a cut
  inside a fence yields balanced fences
- [x] write a test that an unreadable or missing plan leaves `TaskOverview` empty without an error
- [x] run `go test ./pkg/plan/... ./pkg/processor/...` - must pass before task 6

### Task 6: Render and insert the two blocks
- [x] add `renderStageTable(record RunRecord) string` in `pkg/processor`: rows in the order tasks,
  internal review, reviewers in order of first appearance, post-review; empty string when the record
  has no stage entry; a `(partial)` suffix on the stage name of a `Partial` entry; the `vs tasks`
  column only when no baseline is recorded and the tasks entry added more than 0 lines; with a
  baseline, a line under the table stating the additions and deletions the branch held before
  measurement began
- [x] add the insertion step used by `runReport` on both paths: the task block
  (`**Task (from the plan):**`, the overview, `**Result:**`) right after the `## Summary` heading
  and the stage table right after the `## Change scope` heading, located fence-aware; a report
  lacking a heading gets that block skipped with one progress-log line, and an empty overview or an
  empty table inserts nothing
- [x] add an exported `processor.SplitReportSummary(body string) (task, result string)` that
  separates the inserted block from the rest, returning the whole body as `result` when the labels
  are absent
- [x] apply `factsOnlySummaryPattern` in `cmd/loopai/pr_body.go` to the `result` part, so a
  facts-only report still selects the legacy PR body
- [x] make `reportSummary` in `cmd/loopai/detach_journal.go` cap the `result` part, so the 4 KiB
  outcome summary carries what was delivered rather than the plan text
- [x] add a `## Stage changes` block to `renderRunFacts` (the same table), and reword
  `pkg/config/defaults/prompts/report.txt`: the Summary must not restate the task and the Change
  scope must not reproduce the stage table, because loopai inserts both; the model may cite the
  stage numbers when summarizing
- [x] write tests for `renderStageTable`: full mode with the ratio column, a baseline hiding it, a
  partial entry, no entries, reviewer order, zero-line stages
- [x] write tests for insertion on the model-authored path and on `factsOnlyReport`, for a
  customized report missing `## Summary` or `## Change scope`, for a heading inside a fenced block,
  and for a plan without `## Overview`
- [x] write tests for `SplitReportSummary`, for the PR body choosing the legacy body from a
  facts-only report that carries the task block, and for `reportSummary` returning the result part
- [x] confirm `TestSkillContract` passes without `-update`
- [x] run `make test` - must pass before task 7

### Task 7: Verify acceptance criteria
- [x] verify a full run's report carries the task block under `## Summary` and the stage table
  under `## Change scope` on both the model-authored and the facts-only path
- [x] verify a capped reviewer with uncommitted fixes is counted in its own row
- [x] verify the table survives a resumed run and a record reset after task-phase commits
- [x] verify a snapshot failure never changes a run's outcome
- [x] ➕ add `TestRunner_StageGitFailureLeavesRunOutcome`: a full run whose every snapshot or numstat fails
  still succeeds, runs every session, finalizes, and reports all stages `(partial)`
- [x] ➕ fix pre-existing load-sensitive `cmd/loopai` test deadlines seen failing under `make test`:
  `cancelWhenPathExists` fallback 5s -> 20s, gh `hang` stub 5s -> 30s with its two elapsed bounds 4s -> 15s
- [x] verify no file under `assets/` or `.claude-plugin/` changed and `skillContract` is unchanged
- [x] run `make test`
- [x] run `make lint` - all issues must be fixed
- [x] run `GOOS=windows GOARCH=amd64 go build ./...`
- [x] verify test coverage of the new files meets the project standard (80%+)

### Task 8: [Final] Update documentation
- [x] update the completion-report section of `README.md` with the task block, the stage table, its
  columns, the classification rules, and the meaning of `(partial)` and of the baseline line
- [x] update the report paragraph of `llms.txt` the same way, in compact form
- [x] update `CLAUDE.md`: the stage cursor, its change points, the carry-over rule across record
  resets, why sums over stages differ from the whole-branch diff, why finalize is not a row, and
  the `SplitReportSummary` seam used by `pr_body.go` and `detach_journal.go`
- [x] ➕ fix a pre-existing race in the hang-mode detach test stub: its unused ack `*os.File` could be
  finalized during the gate wait, closing fd 4 so the launcher read an exit (`runtime.KeepAlive`)

*Note: loopai automatically moves completed plans to `docs/plans/completed/`*

## Technical Details

Report layout after this change:

```markdown
## Summary
**Task (from the plan):**

<plan Overview, verbatim, at most 4000 runes>

**Result:**

<existing section body: the model's summary, or the facts-only counters>

## Change scope
| stage | code | tests | docs | other | added | deleted | vs tasks |
|---|---:|---:|---:|---:|---:|---:|---:|
| tasks | +1840 | +960 | +210 | +0 | +3010 | -180 | 100% |
| internal review | +120 | +310 | +40 | +0 | +470 | -25 | +16% |
| codex:gpt-6-astra:xhigh | +16 | +63 | +15 | +0 | +94 | -2 | +3% |
| post-review | +0 | +0 | +0 | +0 | +0 | -0 | +0% |

<existing section body>
```

- `added` is the sum of the four category columns; `vs tasks` is a stage's `added` divided by the
  tasks stage's `added`.
- Stage keys: `tasks`, `internal review`, `<tool>:<model spec>` for each reviewer (the key
  `ExternalDone` already uses), `post-review`.
- Cursor semantics: opening a stage closes the previous one, so no explicit end marks exist except
  `closeStage` before finalize. Every working-tree change between the first open and that close
  belongs to exactly one stage. A reviewer loop that is interrupted or errors stays the open stage
  until the next open or the close.
- Sums over stages differ from the whole-branch diff on purpose: a line added by a task and
  rewritten by a review counts in both rows. The existing whole-branch totals stay as they are.
- In `--review` and `--external-only`, which run in the user's own checkout, unrelated dirty files
  are present in both snapshots of a stage and cancel out unless edited during the run.
- A snapshot writes blobs for changed and untracked non-ignored files into the object store as
  unreferenced objects, which `git gc` prunes. Seeding the temporary index from the real one keeps
  the stat cache, so an unchanged large repository is not rehashed.
- A cursor read back from a stored record may name a tree that no longer exists; the numstat then
  fails and the stage is marked partial, the same path as any other Git failure.
- The baseline rule hides the `vs tasks` column whenever the branch already differed from the diff
  base when measurement began. That includes a worktree cut from a non-default branch; the line
  under the table states the pre-existing size so the reader can judge.

## Post-Completion
*Items requiring manual intervention or external systems - no checkboxes, informational only*

**Manual verification**:
- Run a real plan with the Codex `xhigh` reviewer in a project where the inflation was observed and
  read the stage table.
- Check the report of a run resumed after a failure and of a `review_cadence = task` run.

**Follow-up decision**:
- With numbers from several runs, decide whether external review needs a severity threshold, a
  proportionality rule for the evaluator, or a growth budget. Each is a separate plan.
