---
name: loopai-brainstorm-v2
description: "Design a feature into a loopai implementation plan with few questions. Use when the user wants to design work that should become a loopai plan and usually accepts the recommended option, so the dialogue should ask only about direction while a grill round checks the rest; like loopai-brainstorm it hands off to loopai-plan and creates no spec file."
metadata:
  short-description: Design a feature into a loopai plan with few questions
---

<!-- adapted from obra/superpowers v6.2.0 (MIT); see ../../../../THIRD_PARTY_NOTICES.md -->

# Brainstorming Ideas Into Loopai Plans, Few Questions

Turn an idea into an approved design, then pass that design directly to `$loopai-plan`. Ask the user only what the repository cannot answer; decide the rest from the code and let a grill round check those decisions.

**Approval authorizes only the handoff to `$loopai-plan`.** Do not write code, scaffold a project, invoke an implementation skill or launch a run during brainstorming.

## Skill Contract Check

Run this first and read the printed line:

```bash
expected=5
if ! command -v loopai >/dev/null 2>&1; then
  actual=missing
else
  actual=$(loopai --skill-contract 2>/dev/null) || actual=0
  case $actual in ''|*[!0-9]*) actual=0 ;; esac
fi
echo "skill contract: skill=$expected binary=$actual"
```

- `binary=missing`: continue with this skill's existing handling of a missing CLI.
- `binary` lower than `skill`: tell the user "the installed loopai binary is older than these skills; run `$loopai-update`", then continue.
- `binary` higher than `skill`: tell the user "these skills are older than the installed loopai binary; run `$loopai-update`, then restart the Codex session", then continue.
- equal: continue silently.

Never stop on a mismatch.

## Checklist

Complete these activities in order:

1. Explore project context by checking relevant files, documentation, and recent commits.
2. Assess whether the request fits one implementation plan; decompose oversized work before refining it.
3. Verify every open point against the code and classify it as a direction question or a mechanism fork.
4. Ask the direction questions one at a time, only those among purpose, scope, constraints, order of work, success criteria, and non-goals that the repository cannot answer; state the rest in the design.
5. Show the design, its constraints and the proposed decisions together. Resolve pending items in dependency order.
6. On the final choice, hand off to `$loopai-plan` and name the grill round the user should run from Claude Code.

## Two Classes of Questions

Every open point is either a direction question or a mechanism fork. Classify it by one observable test: **can the repository answer it?**

- **Direction question: ask it.** The answer lives outside the repository: product intent, who the users are, whether live data or a running deployment exists, what to leave out, the order of several projects, acceptable risk. Ask these one per message, as before. They are the questions whose answers change the plan.
- **Mechanism fork: decide it.** The goal is agreed and the options are implementations of it, and the repository supplies the evidence: an existing pattern, a comment stating a principle, a similar earlier feature, a backlog entry, a test. Decide it, record the evidence, and do not ask.
- **Promotion.** A mechanism fork becomes a direction question when, after verification, no evidence favors one option. Mark a decided fork that is hard to reverse (schema, public API, data migration, external contract) with ⚠️ in the visible decision list so the user sees it at a glance; the marker does not by itself make it a question. A decided fork whose evidence touches user intent stays in the list; when the user needs to see it before answering a direction question, put it in that question's recommendation text rather than asking it on its own.

## Understand the Idea

- Inspect the current project before proposing changes. Follow its established patterns and review relevant files, documentation, tests, and recent commits.
- Assess scope before detailed questioning. If the request contains independent subsystems, propose an ordered split as one question: the user may take the first project, several, or all of them in one plan.
- Ask exactly one direction question per message, as a numbered list with a recommendation, and accept a number or free text in reply.
- Establish the goal, scope, constraints, success criteria, and important non-goals.
- Improve affected code boundaries when that directly serves the goal, but do not introduce unrelated refactoring.
- File adjacent problems noticed during exploration to the backlog instead of growing the design: create `docs/backlog/<kebab-slug>.md` (or the project's configured `backlog_dir`) with a `# <short problem title>` heading, then `- found: <YYYY-MM-DD>, plan: <plan-name>, phase: planning`, `- severity: minor|major`, `- area: <primary file or package>`, then a short description with file:line references and a suggested fix direction. List existing backlog files first and update a similar entry rather than duplicating it. Do not fix the problem now and do not pull it into scope. Commit that entry on its own right away with `git add <entry>` then `git commit -m "docs: add backlog entry" -- <entry>`, so anything the user had already staged stays out of this commit: loopai tolerates exactly one uncommitted path, the plan file, so an untracked backlog entry makes a later branch or worktree creation fail with `worktree has uncommitted changes`.

## Verify Before Deciding

Verification comes before the direction questions, not after them: a question written before the check may ask about something the code already decides. Before a fork is written down, in either class, check the base branch for an existing answer: grep for the concept and its likely names, read the module the change would touch, and scan recent commits on that area. Three outcomes:

- The code already solves it: record a verified fact with `file:line`, no fork.
- The code states a principle or has a pattern that favors one option: a mechanism fork, decided by that evidence.
- Nothing in the code favors an option: a direction question.

A fork written from memory of the branch or the earlier conversation, without this check, is the wrong shape: it asks the user to choose between an option and something that already exists.

## Present the Design and Decisions

After resolving direction, state the agreed goal and scope in one line. Drop unnecessary work and prefer small, independently testable components. Briefly explain how they work together, what happens on failure and how to verify success.

Show material constraints and risks before asking for a choice. Keep exclusions and consequences for data, compatibility, costs or deployment visible outside collapsed blocks.

If there are no mechanism decisions, skip the list and menu. Go straight to the handoff if the user already approved this proposal. Otherwise, ask once whether to write the plan as proposed or revise it.

Show one numbered list, prerequisites before dependents. Among independent decisions put the broadest impact first. A typical order is architecture, data and external contracts, component interactions, implementation details, then testing. Actual dependencies take precedence.

Lead with the proposed outcome (A) on one line per item. Keep ⚠️ and any consequential risk visible. Label real alternatives B, C, etc. Put reasons, evidence and trade-offs in collapsed blocks below the list, for example:

```markdown
3. ⚠️ A — Keep the existing public response shape. B — Version the endpoint and migrate clients.

<details>
<summary>3 · Why keep the response shape?</summary>

A keeps existing clients working (see `client.go:42`). B allows a cleaner schema but requires a migration.

</details>
```

If folding is unavailable or uncertain, show the same short lines and offer details on demand via `?3`. Keep evidence for the handoff in either mode.

Offer "1. Accept all and write plan (Recommended)" and "2. Review one by one", plus codes or free text in the same prompt. Use the conversation language ("Принять все и составить план" in Russian). Tell the user the last choice leads straight to planning. Adapt the key to the actual list, e.g. "3B accepts 1–2, picks B for 3 and leaves the rest unread. ?3 shows details."

- Resolve codes against the latest displayed list. `3B` accepts the displayed defaults of all pending items before 3, selects B for 3, and leaves **every later item unread**, including independent ones. `3A` works the same way for the default. A bare menu number selects a menu action.
- Recheck dependent decisions against the new choice, including indirect dependencies. Drop obsolete items, add newly required ones and ask any new direction question first. Briefly confirm the choice and show only the remaining list in dependency order, continuing after the accepted prefix (4 onward in this example). Keep surviving IDs stable where possible and flag any renumbering. If a change invalidates an accepted decision, reopen it and affected dependents explicitly.
- `?3` reveals details without accepting anything. For an unknown code or ambiguous reply, clarify without advancing. Free text changes only what it names. Never infer acceptance of unrelated items from a comment.
- "Accept all and write plan" accepts the displayed pending items. "Review one by one" walks through them individually with the same dependency checks.
- Read the entire reply. For "1, but keep the recipient anonymous", accept the choices subject to that constraint, recheck affected decisions and carry the constraint into planning without asking the user to repeat it.

## Finish the Review

- If you discover a new material decision, constraint or risk the user has yet to resolve, explain what changed and ask only about the affected point. Keep unrelated choices settled.
- Accepting the last item approves the design, whether in bulk, by code or one by one. Once nothing remains unread or unresolved, go straight to the handoff below without a separate approval or a second presentation of the design.

## Hand Off to Loopai Plan

1. Summarize the approved design as structured context for `$loopai-plan`:
   - context and goals
   - chosen approach and why
   - rejected alternatives and their trade-offs
   - architecture, interfaces, data flow and error handling
   - verified project facts, constraints, risks and any conditions in the user's reply
   - success criteria, non-goals, and testing expectations
   - the final decisions with their evidence, distinguishing explicit choices from defaults accepted in bulk
2. Invoke `$loopai-plan` with that summary and the instructions below in the same message, so they travel with the invocation rather than resting on earlier conversation, and instruct it to record that context in the plan's `## Decisions` section and to add a `## Decision Log` section (no checkboxes there) with:
   - one **accepted** entry per decided mechanism fork, naming the final choice and its basis (cite the user’s selection for an override, never invent a reason);
   - one **rejected** entry only for a point the user turned down in a direction question, with a reason the user actually stated; an option they merely did not pick carries no reason and is not logged.
   The alternatives of a decided fork are deliberately not logged as rejected: the grill critics skip a recorded rejection, and selecting B does not rule out reconsidering A.
3. Instruct `$loopai-plan` to ask nothing already answered. Codex has no `loopai-grill`, so after the plan is saved identify any decisions accepted in bulk and name the step to take from Claude Code before launching: the `loopai-grill` skill with the plan path.

Do not create a design spec file. The loopai plan is the durable output of this workflow. A slim architecture decision record is allowed only as a rare exception when the user explicitly requests one for a long-lived architectural decision; it does not replace the `$loopai-plan` handoff.
