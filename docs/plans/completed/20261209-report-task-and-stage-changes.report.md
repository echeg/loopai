# Report: Report: task description and per-stage change table

Plan: `docs/plans/20261209-report-task-and-stage-changes.md` · Branch: `report-task-and-stage-changes` · Base: `master` · Mode: `full` · Executor: `claude` · Task model: `claude:opus:high` · Review model: `claude:opus:xhigh` · Started: 2026-12-09T14:16:39Z · Finished: 2026-12-10T02:17:06Z

## Summary
**What the report now contains.** The completion report gains two blocks that Go inserts into both the model-written report and the facts-only fallback. No heading is added, so the eleven-section contract and `skillContract` are unchanged.

- **Task block under `## Summary`:** `**Task (from the plan):**` holds the plan's `## Overview`, quoted and capped at 4000 runes, then `**Result:**` introduces the section's own text.
- **Stage table under `## Change scope`:** it shows the lines changed by each stage: tasks, internal review, each external reviewer key, and post-review. Each row is split into code, tests, docs, and other, with added, deleted, and `vs tasks` columns.

**How stages are measured.**
- Measurement uses working-tree snapshots. A temporary index builds the tree, then a tree-to-tree `--numstat` compares snapshots. The real index and refs are never touched.
- A cursor in `RunRecord` survives record resets, resumes, and an interrupted review-mode stage.
- Finalize closes the cursor, so finalize is not a row.
- Failures are best-effort. A failed stage gets a `(partial)` row, and the run's outcome never changes.
- With `report_enabled = false`, nothing is measured.

**Changes to the report's readers.**
- `pr_body.go` (facts-only check) and `detach_journal.go` (4 KiB outcome summary) now read the Summary through `processor.SplitReportSummary`, so they see only the result.
- All report section parsing now goes through a goldmark CommonMark reader, `processor.ReportHeadingLines`.

**Hardening from 10 external review rounds.**
- Git lookups are bounded by the stage timeout. Exit 1 from a lookup counts as "absent" and any other failure is an error.
- Both baseline lookups use one resolved base commit.
- Plan files are matched as repository-relative paths.
- The overview is contained: it is quoted, an HTML closer is appended, escaping is the fallback, and whitespace inside tags is normalized.
- `pkg/plan`'s fence rule (mirrored in the Copilot wrapper) no longer treats a backtick opener whose info string contains a backtick as a fence.

**Phase durations.** These add up to the full 12h00m27s wall clock:

| Phase | Duration |
|---|---|
| evaluation | 21,078,971 ms (≈5h51m) |
| tasks | 17,029,392 ms (≈4h44m) |
| internal review | 3,190,687 ms (≈53m) |
| external review | 1,301,390 ms (≈22m) |
| other | 626,615 ms (≈10m) |

**Run counts.** 8 task iterations with 0 failed retries. Internal review ran 1 loop iteration, ending `review_done`. Post-review ran 1 iteration.

**Finalize.** The finalize base sync found the branch already up to date with `origin/master` (4b4e93d9). It merged nothing, so all changes below are this run's work.

## Change scope
**Size and diff base.** 40 files changed: 6 added and 34 modified, +4843/−144.

The diff is measured against `origin/master` after the up-to-date sync. Local `master` already holds the plan commit `031d0258`, so the plan file shows as added.

**Production code**
- New: `pkg/processor/stage_changes.go` (stage model, path classification, cursor, baseline), `pkg/processor/report_blocks.go` (stage table, task block, insertion, CommonMark heading reader, HTML containment), and `pkg/plan/overview.go`.
- `pkg/git/external.go` and `service.go`:
  - add `WorkingTreeSnapshotContext`, `TreeNumstatContext`, `DiffStatsContext`, `DiffNameStatusContext`, `ResolveDiffBaseContext`, and `FileStat`;
  - add the shared temp-index tree helper;
  - add `probe`-based ref resolution.
- `run_record.go`, `run_recorder.go`, and `runner.go` add the three `omitempty` stage fields, the carry-over rules, and the change points.
- `phase/external_review.go` adds `OnReviewerStart` and `ExternalReviewer.Key()`.
- `run_facts.go` adds `TaskOverview` and `## Stage changes`.
- `cmd/loopai/main.go` wires `SetStageGit` and `SetStageSourceRoot`. `pr_body.go` and `detach_journal.go` move to the new readers.
- `pkg/plan/parse.go` and `copilot-as-claude.sh` change the fence rule.
- `go.mod` promotes `github.com/yuin/goldmark` and `golang.org/x/net` from indirect to direct dependencies. The versions are unchanged.

**Tests**
- Largest: `stage_changes_test.go` (795 changed lines), `report_blocks_test.go` (719), `service_test.go` (412), and `runner_test.go` (302).
- Smaller additions in `pr_body_test.go`, `run_facts_test.go`, `overview_test.go`, `parse_test.go`, `external_review_test.go`, and the wrapper suite.
- `main_test.go` and `detach_launch_unix_test.go` fix pre-existing flaky tests:
  - longer deadlines;
  - cmux stub warm-up;
  - `runtime.KeepAlive` on the hang stub's ack pipe.

**Docs.** `CLAUDE.md`, `README.md`, `llms.txt`, `docs/host-integration.md` (which now defines journal `report.summary` and `outcome.json` `report_summary` as the result part only), and the `report.txt` prompt wording. Only the wording changed; no `## ` line was added or removed.

**Commits.** 11 commits:
- the plan commit;
- 8 `feat:` commits, one per task plus documentation;
- `7958733f`, the internal review fixes: 14 files, +295/−104;
- `c12c3b10`, the external review fixes, which were left uncommitted when the reviewer hit its iteration cap and were committed by post-review: 28 files, +1871/−285.

## Evidence
The facts do not record a pass or fail result for each of the 48 validation runs. The evidence below is the before/after record in the evaluator responses and the tests in the diff:

- **Rounds 2, 3, 6, 9, and 10:** the evaluator reports that each new regression test failed against the code before its fix and passed after it. Examples:
  - round 3: the `TestReportConsumersReadTaskBlockFences` consumer test "fails against the old parser";
  - round 9: the table, template, object, and math cases "fail under the old behavior and pass now";
  - round 10: the `TestContainOverviewHTML` cases were "red for the expected reasons".
- **Round 2, Copilot wrapper:** the new fixture `open-after-inline-backtick-span.md` would have synthesized `ALL_TASKS_DONE` past an unchecked box without the bash fix. With the fix, all 107 wrapper cases pass.
- **Round 6, rendering:** Pandoc's GFM reader showed the old unquoted task block rendering `**Result:**` and `## Risk` as code. After the overview was quoted, the round-7 reviewer confirmed the fenced case was fixed. Pandoc also agreed with the round-10 contained outputs.
- **Final state:** the round-10 evaluator reports `make test` exit 0 and `make lint` 0 issues. Rounds 3, 5, and 7 report the same.
  - Rounds 2, 4, and 9 also saw single failing `cmd/loopai` tests (cmux or detach). Each passed alone and was attributed to load.
  - The cmux timing failures were traced to the macOS first-exec scan and fixed with a warm-up.

## Risk
**medium**

- **Public APIs.** Every new exported identifier is internal to this module, which has no external Go consumers:
  - in `pkg/git` and `pkg/processor`: `SplitReportSummary`, `ReportHeadingLines`, `SetStageGit`, and `SetStageSourceRoot`;
  - in `phase`: `OnReviewerStart` and `Key()`.

  One behavior change reaches existing callers. `DiffStats` and the ref resolution behind it now return an error for any Git failure other than an absent ref, where they used to return zero stats. A completion summary or PR body that silently showed zeros can now surface an error.
- **Data schemas.**
  - `RunRecord` gains three `omitempty` fields under `runRecordVersion` 1, and older records load unchanged.
  - The host-visible journal `report.summary` and `outcome.json` `report_summary` now drop the task block. This is a documented change in meaning for host integrations.
  - Report section parsing moved from a hand-written fence regex to goldmark. Heading boundaries in existing reports can therefore be read differently in edge cases (indented or list-item fences).
- **Configuration.** No new keys.
  - The `report.txt` wording changed. A customized copy keeps the old wording, but the blocks are still inserted.
  - `pkg/plan`'s fence rule changed, so a ```` ```x``` ```` line is now inline code. This shifts plan-completion detection in Go and in the Copilot wrapper in the CommonMark-correct direction.
- **Concurrency and performance.**
  - Snapshots use a temporary index, run serially inside the run, and are each bounded by a 2-minute timeout.
  - Each stage change writes unreferenced blobs, which `git gc` prunes. With `review_cadence = task`, this repeats per reviewer per task, a cost that grows with large dirty trees.
- **Migrations.** None.
- **Review coverage.** The external reviewer ended by `max_iterations`. Round 10's fixes (tab normalization and the full-escape fallback) were checked by tests and the evaluator only, not by another reviewer round. The HTML-containment logic is intricate and new.

## Merge danger
**Door:** two-way

A plain revert removes the inserted blocks, the `omitempty` record fields (which older binaries ignore), and the summary-semantics change. No released config format or published API is involved, and reports archived in the meantime remain readable.

**Blast radius:** reporting

The change affects the completion report, PR body selection, the journal and outcome summary, and run-record contents. It also changes the plan fence rule and makes `DiffStats` error-propagating.

## Migrations and operational steps
none

Optionally, refresh a customized `.loopai/prompts/report.txt` with `loopai-update` so the model stops restating the task and reproducing the stage table. The blocks are inserted either way.

## Plan deviation
All eight tasks are complete, and no plan item was blocked or skipped.

**Added items**
- ➕ `TestRunner_StageGitFailureLeavesRunOutcome`: a full run whose every snapshot or numstat fails still succeeds, finalizes, and reports all stages `(partial)`. Delivered in Task 7.
- ➕ Pre-existing load-sensitive `cmd/loopai` deadlines:
  - `cancelWhenPathExists` raised from 5 s to 20 s;
  - the gh `hang` stub raised from 5 s to 30 s;
  - the elapsed bounds raised from 4 s to 15 s.

  Delivered in `main_test.go`.
- ➕ A pre-existing race in the hang-mode detach stub: the unused ack pipe could be finalized during the wait, closing fd 4, which the launcher read as an exit. Fixed with `runtime.KeepAlive` in `detach_launch_unix_test.go`.

**Deviations from the plan's design, driven by review**
- **Overview rendering:** the overview is rendered as a blockquote, not verbatim as the Technical Details showed. It also passes through HTML containment (`containOverviewHTML`: an appended `<!-- '" -->` closer, escaping as a fallback, and a full-`<` escape after that). `normalizeTagWhitespace` turns tabs after a line's first `<` into spaces, a small visible text change.
- **Overview trimming:** `plan.Overview` keeps the first line's indentation instead of trimming fully.
- **Fence-aware location:** headings are now located by a goldmark CommonMark parser (`ReportHeadingLines`). `reportFencePattern` was removed. `go.mod` promotes goldmark and `x/net` to direct dependencies; the plan said "no new dependencies", and both modules were already vendored.
- **Baseline:** beyond `DiffStats(r.DiffBase())`, it now resolves the base once (`ResolveDiffBaseContext`). It ignores plan-only differences through `DiffNameStatusContext`, with symlink- and worktree-aware path matching and `SetStageSourceRoot`. A name-status failure keeps the baseline.
- **`StageGit` interface:** grew `DiffStatsContext`, `DiffNameStatusContext`, `ResolveDiffBaseContext`, and `Root`.
- **Measurement scope:** with reports disabled, nothing is measured and the stored stage fields are dropped. A review-mode record with an open cursor and no checkpoint carries its stage data into the next invocation.
- **Outside the plan's file list:**
  - the `pkg/plan` fence-rule change and its mirror in `copilot-as-claude.sh`;
  - the cmux stub warm-up in `main_test.go`;
  - the `docs/host-integration.md` update.

## Backlog
None. No backlog entries were filed.

## External review
### codex:gpt-6.2-astra:high
- label: codex
- iterations: 10
- duration_ms: 22380342
- ended by: max_iterations
- had findings: true

**Iteration 1**
- P1 stage measurement can block cancellation (baseline Git calls and `snapshotIndex` ignored the deadline) -> fixed
- P2 resuming an interrupted review loses the stage's edits -> fixed
- P2 snapshots taken with `report_enabled = false` -> fixed
- P2 indented `## Risk` in the Overview promoted to a heading by `TrimSpace` -> fixed
- P2 baseline lookups resolve the base differently and drop a known baseline -> fixed
- P3 suffix plan-path matching reverses the baseline decision -> fixed
- seventh finding (truncated in the facts; the evaluator refers to two Windows-sensitive git tests) -> outcome not recorded in the supplied text

**Iteration 2**
- P2 stale stage cursor after a report-disabled resume -> fixed
- P2 the two baseline lookups resolve to different revisions (tag vs `origin/main`) -> fixed
- P2 a one-line ```` ```example``` ```` code span breaks the report sections -> fixed
- P3 an absolute `plans_dir` misclassifies sibling plans in a linked worktree -> fixed

**Iteration 3**
- P2 an indented code example truncates the Summary through a parser mismatch -> fixed
- P2 `resolveDiffBase` silently discards the baseline on a Git failure -> fixed
- P3 a symlinked plans directory inside the checkout hides `vs tasks` -> fixed

**Iteration 4**
- P2 `show-ref` and `rev-parse HEAD` failures still read as absent or zero -> fixed
- P2 an indented `~~~` in the model's Summary hides later sections -> fixed
- P3 two new Git subtests fail on native Windows -> fixed

**Iteration 5**
- P2 separate indented `~~~` lines pair across sections -> fixed
- P3 absolute-path baseline tests fail on native Windows -> fixed
- P3 symlink baseline tests need privileges on Windows -> fixed

**Iteration 6**
- P2 a plan fence hides the result and Risk in the rendered PR -> fixed
- P3 a result label in Validation lets the parser hide Risk -> fixed

**Iteration 7**
- P2 an unclosed HTML comment in the overview hides the result and Risk -> fixed
- P2 a list-item fence in the model's Summary suppresses the stage table -> fixed

**Iteration 8**
- P2 truncating inside a quoted HTML attribute hides the result and Risk -> fixed

**Iteration 9**
- P2 truncating inside an HTML table cell hides the result and Risk -> fixed

**Iteration 10**
- P2 a tab after an HTML tag name bypasses containment -> fixed
- P2 escaping re-pairs a code span and exposes a live tag -> fixed

## Validation
- `make test`
- `make lint`
- `GOOS=windows GOARCH=amd64 go build ./...`
- Timings: duration_ms 11905831 (≈3h18m26s) over 48 runs.