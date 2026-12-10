package processor

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/umputun/ralphex/pkg/processor/phase"
)

type runRecorder struct {
	runner *Runner
	mu     sync.Mutex

	saveFailureLogged bool
}

func (r *runRecorder) TaskIteration(failed bool) {
	r.update(func(record *RunRecord) {
		r.runner.currentTasks.Iterations++
		record.Tasks.Iterations++
		if failed {
			r.runner.currentTasks.FailedRetries++
			record.Tasks.FailedRetries++
		}
	})
}

func (r *runRecorder) InternalReviewDone(loopIterations int, endedBy string) {
	r.update(func(record *RunRecord) {
		record.InternalReview.FirstRan = true
		record.InternalReview.LoopIterations = loopIterations
		record.InternalReview.EndedBy = endedBy
	})
}

func (r *runRecorder) ExternalIteration(index int, key, label, reviewerOutput, evaluatorResponse string) {
	boundedReviewerOutput, reviewerTruncated := truncateForRecord(reviewerOutput)
	boundedEvaluatorResponse, evaluatorTruncated := truncateForRecord(evaluatorResponse)
	r.updateExternal(func(reviewers *[]ExternalReviewerRecord) {
		reviewer := externalRecord(reviewers, key, label)
		// Blocks counts completed loops, so the loop this iteration belongs to is the next one
		reviewer.Iterations = append(reviewer.Iterations, ExternalIterationRecord{
			Index: index, Block: reviewer.Blocks + 1, ReviewerOutput: boundedReviewerOutput, EvaluatorResponse: boundedEvaluatorResponse,
			Truncated: reviewerTruncated || evaluatorTruncated,
		})
	})
}

// ExternalDone aggregates every completed loop of a reviewer: review_cadence = task runs the
// chain once per task and again at the end, and overwriting would keep only the last block.
func (r *runRecorder) ExternalDone(done phase.ReviewerCompletion) {
	key := done.Reviewer.Key()
	r.updateExternal(func(reviewers *[]ExternalReviewerRecord) {
		reviewer := externalRecord(reviewers, key, done.Label)
		reviewer.Duration += Duration(done.Duration)
		reviewer.EndedBy = done.EndedBy
		reviewer.HadFindings = reviewer.HadFindings || done.HadFindings
		reviewer.Blocks++
	})
}

// updateExternal applies an external-review mutation to the record and, inside a per-task block,
// to the invocation's own copy, which survives the record reset after the task phase commits.
func (r *runRecorder) updateExternal(mutate func(*[]ExternalReviewerRecord)) {
	r.update(func(record *RunRecord) {
		mutate(&record.External)
		if r.runner.perTaskReview {
			mutate(&r.runner.currentExternal)
			boundExternalReviewText(r.runner.currentExternal)
		}
	})
}

// SetPendingReviewFixes records whether the final block still owes a commit of work the per-task
// cadence left uncommitted. the flag is kept in the persisted record so a run stopped before its
// final block still commits them after a resume, and cleared once the post-review loop has.
func (r *runRecorder) SetPendingReviewFixes(pending bool) {
	r.update(func(record *RunRecord) {
		r.runner.perTaskLeftovers = pending
		record.PendingReviewFixes = pending
	})
}

func (r *runRecorder) PostReviewDone(iterations int) {
	r.update(func(record *RunRecord) {
		record.PostReview.Ran = true
		record.PostReview.Iterations = iterations
	})
}

func externalRecord(reviewers *[]ExternalReviewerRecord, key, label string) *ExternalReviewerRecord {
	for i := range *reviewers {
		if (*reviewers)[i].Key == key {
			if label != "" {
				(*reviewers)[i].Label = label
			}
			return &(*reviewers)[i]
		}
	}
	*reviewers = append(*reviewers, ExternalReviewerRecord{Key: key, Label: label})
	return &(*reviewers)[len(*reviewers)-1]
}

func (r *runRecorder) update(mutate func(*RunRecord)) {
	if r == nil || r.runner == nil {
		return
	}
	r.mu.Lock()
	mutate(&r.runner.record)
	boundExternalReviewText(r.runner.record.External)
	r.runner.snapshotRunTimings()
	record := cloneRunRecord(r.runner.record)
	r.mu.Unlock()
	r.save(record)
}

func (r *runRecorder) save(record RunRecord) {
	store := r.runner.recordStore
	if store == nil {
		return
	}
	if err := store.Save(record); err != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		if !r.saveFailureLogged {
			r.runner.log.Print("run record: save failed: %v", err)
			r.saveFailureLogged = true
		}
	}
}

func cloneRunRecord(record RunRecord) RunRecord {
	cloned := record
	if record.Validation != nil {
		validation := *record.Validation
		cloned.Validation = &validation
	}
	if record.PhaseDurations != nil {
		cloned.PhaseDurations = make(map[string]Duration, len(record.PhaseDurations))
		maps.Copy(cloned.PhaseDurations, record.PhaseDurations)
	}
	cloned.External = cloneExternalRecords(record.External)
	if cloned.External == nil {
		cloned.External = []ExternalReviewerRecord{}
	}
	if record.Finalize != nil {
		finalize := *record.Finalize
		finalize.Files = slices.Clone(record.Finalize.Files)
		cloned.Finalize = &finalize
	}
	cloned.Stages = slices.Clone(record.Stages)
	if record.StageCursor != nil {
		cursor := *record.StageCursor
		cloned.StageCursor = &cursor
	}
	if record.StageBaseline != nil {
		baseline := *record.StageBaseline
		cloned.StageBaseline = &baseline
	}
	return cloned
}

func cloneExternalRecords(reviewers []ExternalReviewerRecord) []ExternalReviewerRecord {
	if reviewers == nil {
		return nil
	}
	cloned := make([]ExternalReviewerRecord, len(reviewers))
	for i := range reviewers {
		cloned[i] = reviewers[i]
		cloned[i].Iterations = append([]ExternalIterationRecord(nil), reviewers[i].Iterations...)
	}
	return cloned
}

func (r *Runner) prepareReviewResume(ctx context.Context) {
	switch r.cfg.Mode {
	case ModeReview, ModeCodexOnly:
		r.resume = r.loadReviewResume(ctx)
		r.resumeReady = true
	default:
		r.resume = reviewResume{}
		r.resumeReady = false
	}
}

func (r *Runner) startRunRecord() {
	r.invocationStarted = time.Now().UTC()
	r.currentTasks = TaskRunRecord{}
	r.currentExternal = nil
	r.perTaskLeftovers = false
	r.priorPhaseDurations = nil
	r.priorValidation = ValidationRunRecord{}
	r.loadedRecord = false
	if r.recorder == nil {
		r.recorder = &runRecorder{runner: r}
		if r.deps != nil {
			r.deps.Recorder = r.recorder
		}
	}

	fresh := r.newRunRecord()
	if stored, found := r.loadRunRecord(); found {
		switch {
		case r.resumeReady && reviewResumeHasProgress(r.resume):
			fresh = stored
			reconcileRunRecord(&fresh, r.resume, reviewerKeys(r.cfg))
		case r.cfg.Mode == ModeFull:
			r.loadedRecord = true
			fresh = stored
			// the leftover fixes of an earlier invocation's per-task block are still uncommitted
			r.perTaskLeftovers = stored.PendingReviewFixes
		case stored.StageCursor != nil && stored.Mode == r.cfg.Mode:
			// an earlier invocation stopped with a stage open and no checkpoint to resume from: its
			// edits are already in the tree the next snapshot takes, so only the stored cursor can
			// still attribute them to the stage that made them. A finished run closed its stage
			// before finalize and leaves no cursor, so its measurements are never carried.
			carryStageData(&fresh, stored)
		}
	}
	if !r.cfg.ReportEnabled {
		// nothing is measured without a report, so a carried cursor would never be closed: a later
		// report-enabled run on the branch would charge every edit made in between, the base merged
		// by finalize included, to that cursor's stage. Stages measured earlier would undercount this
		// invocation's unmeasured work too, so the next measured run starts over from a baseline.
		carryStageData(&fresh, RunRecord{})
	}
	r.record = fresh
	// every invocation that reaches finalize syncs again, so a stored result describes an
	// earlier attempt and must not reach this run's report
	r.record.Finalize = nil
	boundExternalReviewText(r.record.External)
	r.priorPhaseDurations = maps.Clone(fresh.PhaseDurations)
	if fresh.Validation != nil {
		r.priorValidation = *fresh.Validation
	}
	r.fillRunRecordFields()
	r.recorder.save(cloneRunRecord(r.record))
}

func (r *Runner) loadRunRecord() (RunRecord, bool) {
	if r.recordStore == nil {
		return RunRecord{}, false
	}
	stored, found, err := r.recordStore.Load()
	if err != nil {
		r.log.Print("run record: load failed: %v", err)
		return RunRecord{}, false
	}
	if !found || stored.Version != runRecordVersion {
		return RunRecord{}, false
	}
	branch, err := r.currentBranch()
	if err != nil {
		r.log.Print("run record: current branch failed: %v", err)
		return RunRecord{}, false
	}
	return stored, stored.Branch == branch
}

func (r *Runner) finishRunRecord() {
	if r.recorder == nil {
		return
	}
	r.recorder.mu.Lock()
	r.snapshotRunTimings()
	r.record.FinishedAt = time.Now().UTC()
	record := cloneRunRecord(r.record)
	r.recorder.mu.Unlock()
	r.recorder.save(record)
}

func (r *Runner) resetRunRecord() {
	r.loadedRecord = false
	r.priorPhaseDurations = nil
	r.priorValidation = ValidationRunRecord{}
	if r.recordStore != nil {
		if err := r.recordStore.Remove(); err != nil {
			r.log.Print("run record: removal failed: %v", err)
		}
	}
	previous := r.record
	r.record = r.newRunRecord()
	r.record.Tasks = r.currentTasks
	r.record.External = cloneExternalRecords(r.currentExternal)
	r.record.PendingReviewFixes = r.perTaskLeftovers
	// stage measurements describe the branch, not the invalidated review outcomes
	carryStageData(&r.record, previous)
	r.fillRunRecordFields()
	if (r.record.PendingReviewFixes || r.record.hasStageData()) && r.recorder != nil {
		// the store was just emptied; a process death before the next event must not lose the
		// flag or the stage measurements
		r.recorder.save(cloneRunRecord(r.record))
	}
}

func (r *Runner) adoptLoadedRunRecord() {
	if !r.loadedRecord {
		return
	}
	if reviewResumeHasProgress(r.resume) {
		// Task events may already have added this invocation's timings. Trim
		// only the historical snapshot, then add current measurements once.
		r.record.PhaseDurations = maps.Clone(r.priorPhaseDurations)
		reconcileRunRecord(&r.record, r.resume, reviewerKeys(r.cfg))
		r.priorPhaseDurations = maps.Clone(r.record.PhaseDurations)
		r.snapshotRunTimings()
		r.loadedRecord = false
		r.recorder.save(cloneRunRecord(r.record))
		return
	}
	previous := r.record
	r.record = r.newRunRecord()
	r.record.Tasks = r.currentTasks
	r.record.External = cloneExternalRecords(r.currentExternal)
	r.record.PendingReviewFixes = r.perTaskLeftovers
	carryStageData(&r.record, previous)
	r.loadedRecord = false
	r.priorPhaseDurations = nil
	r.priorValidation = ValidationRunRecord{}
	r.fillRunRecordFields()
	if r.recorder != nil {
		r.recorder.save(cloneRunRecord(r.record))
	}
}

// reconcileRunRecord keeps only review outcomes backed by honored checkpoints.
// A changed chain or reset HEAD can invalidate a suffix while retaining internal
// review or earlier reviewers; stale assessments must not enter the new report.
// Stage measurements are left alone: they count lines the working tree changed,
// which stay changed whether or not a checkpoint is honored.
func reconcileRunRecord(record *RunRecord, resume reviewResume, keys []string) {
	var external []ExternalReviewerRecord
	for _, key := range keys[:min(resume.completedReviewers, len(keys))] {
		for _, reviewer := range record.External {
			if reviewer.Key == key {
				external = append(external, reviewer)
				break
			}
		}
	}
	if len(external) != len(record.External) {
		// These aggregate buckets cannot be split by reviewer. Omit the old
		// measurements rather than attach invalidated stages to the new chain.
		delete(record.PhaseDurations, "external review")
		delete(record.PhaseDurations, "evaluation")
	}
	record.External = external
	if !resume.skipInternal {
		record.InternalReview = InternalReviewRunRecord{}
		delete(record.PhaseDurations, "internal review")
	}
	if !resume.skipPostReview {
		if record.PostReview.Ran {
			// Post-review shares the internal-review timer bucket.
			delete(record.PhaseDurations, "internal review")
		}
		record.PostReview = PostReviewRunRecord{}
	}
	delete(record.PhaseDurations, "other") // finalize/report always run again
	record.Report = ""
}

func (r *Runner) newRunRecord() RunRecord {
	record := RunRecord{Version: runRecordVersion, StartedAt: time.Now().UTC()}
	if !r.invocationStarted.IsZero() {
		record.StartedAt = r.invocationStarted
	}
	if branch, err := r.currentBranch(); err == nil {
		record.Branch = branch
	}
	return record
}

func (r *Runner) currentBranch() (string, error) {
	if r.git == nil {
		return "", errors.New("git checker not configured")
	}
	branch, err := r.git.CurrentBranch()
	if err != nil {
		return "", fmt.Errorf("resolve current branch: %w", err)
	}
	return branch, nil
}

func (r *Runner) fillRunRecordFields() {
	r.record.Version = runRecordVersion
	r.record.Plan = r.cfg.PlanFile
	r.record.BaseRef = r.cfg.DefaultBranch
	r.record.Mode = r.cfg.Mode
	// the review-only modes run no task phase, so the review block's provider is the executor;
	// plan mode needs no case of its own because its task slot carries the plan spec
	r.record.Executor = r.cfg.taskProvider()
	if r.cfg.Mode == ModeReview || r.cfg.Mode == ModeCodexOnly {
		r.record.Executor = r.cfg.reviewProvider()
	}
	r.record.TaskModel = r.cfg.TaskModel
	r.record.ReviewModel = r.cfg.ReviewModel
	if r.record.ReviewModel == "" {
		r.record.ReviewModel = r.record.TaskModel
	}
	r.record.FinishedAt = time.Time{}
	if r.record.StartedAt.IsZero() {
		r.record.StartedAt = time.Now().UTC()
	}
}

func reviewResumeHasProgress(resume reviewResume) bool {
	return resume.skipInternal || resume.completedReviewers > 0 || resume.skipPostReview
}
