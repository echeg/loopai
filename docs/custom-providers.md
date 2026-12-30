# Custom Providers for Claude Phases

loopai runs each phase on the provider its model spec names: `claude` (Claude Code, the default provider: the embedded `task_model` is `claude:opus:high`) or `codex` (the codex CLI). The `claude_command` and `claude_args` configuration options allow replacing Claude Code with any CLI tool that produces compatible output — codex, Gemini CLI, local LLMs, or custom scripts — for every phase whose spec names `claude`. The same provider can also be selected per run with `--claude-command` and `--claude-args`.

**For codex specifically, name it in the model spec** (`task_model = codex:<model>[:effort]`), as described in the next section. The `claude_command` wrapper path remains supported for backwards compatibility and for tools without first-class integration (Gemini, Copilot, OpenCode, local LLMs).

## Codex phases (`codex:` specs) — native codex path

Every model spec is `provider[:model[:effort]]`. `task_model`'s provider runs tasks; `review_model`'s runs internal review, finding evaluation, finalize, and the report; `plan_model`'s runs plan creation. The last two fall back to `task_model` whole, provider included, so `task_model = codex:gpt-6.3-astra:medium` alone puts every phase on Codex, while adding `review_model = claude:opus:high` hands the review block to Claude. `codex` alone uses the codex CLI's own defaults from `~/.codex/config.toml`, and `codex::medium` keeps that default model with an explicit effort. External review remains available: with `external_reviewers` unset, loopai selects the provider other than `task_model`'s, so a Codex task phase is reviewed by Claude; `--review` and `--external-only` run no task phase and select the provider other than `review_model`'s. Set `external_reviewers =` (empty) to disable it.

The former `--codex` flag and `executor = codex` key were removed and fail at startup naming this replacement, as do `codex_model` and `codex_reasoning_effort`, whose values now belong in the model and effort segments of each codex spec.

Why this path exists alongside `codex-as-claude.sh`:

- loopai calls the codex CLI directly. No translation layer, no Claude stream-json emulation, no extra `jq` round-trips.
- Multi-agent reviews are configured through additive `-c` flag overrides on the codex command line (`-c features.multi_agent=true`, `-c agents.reviewer.description=...`). The overrides layer on top of the user's `~/.codex/config.toml` rather than replacing it, so user customizations (model, sandbox, MCP servers) are preserved.
- Review prompts (`review_first.txt`, `review_second.txt`) are shared between Claude and Codex. The `{{agent:<name>}}` and `{{agents:dynamic}}` expanders in `pkg/processor/prompts.go` take the provider of the phase running the prompt and emit the matching invocation: `Use the Task tool ...` for Claude, `spawn_agent(agent='reviewer', task='...')` for Codex. The task prompt follows `task_model`'s provider; review, evaluation, and finalize prompts follow `review_model`'s. When the review provider is Codex, loopai additionally prepends a section-level orchestration directive block (the `=== Codex orchestration directives ===` preamble) covering the `spawn_agent` argument guard and `wait_agent` dead-agent retry, so customized review prompts inherit the current orchestration rules.
- `--pass-claude-md` adds `-c project_doc_fallback_filenames=["CLAUDE.md"]` so codex's native AGENTS.md walk picks up project-level `./CLAUDE.md`.

### Setup

```bash
# one-off
loopai --task-model codex:gpt-6.3-astra:medium docs/plans/feature.md

# codex writes, claude reviews
loopai --task-model codex:gpt-6.3-astra:medium --review-model claude:opus:high docs/plans/feature.md

# with project CLAUDE.md passthrough
loopai --task-model codex --pass-claude-md docs/plans/feature.md
```

Or persist via config:

```ini
# in ~/.config/loopai/config or .loopai/config
task_model     = codex:gpt-6.3-astra:medium
pass_claude_md = true
```

### Extra codex arguments

`--codex-args`, or `codex_args` in config, appends extra arguments to every codex invocation loopai composes — every phase whose spec names codex and every external codex reviewer. Unlike `claude_args`, which replaces the claude command's whole argument list, these are strictly additive and land after loopai's own `-c` overrides and sandbox flags, so an explicit `-c` value wins on key collision. An explicit `--codex-args=` clears a value inherited from configuration. The `codex-as-claude.sh` wrapper path below is unaffected; it uses `claude_args` and its own `CODEX_*` variables.

```bash
loopai --task-model codex '--codex-args=-c service_tier="default"' docs/plans/feature.md
```

```ini
codex_args = -c service_tier="default"
```

On the command line the value must be attached with `=`, as above: a value starting with `-` is otherwise read as the next option and loopai exits with `expected argument for flag '--codex-args'`. Quote the whole `--codex-args=...` token so the shell keeps it together.

The value is tokenized like a shell word list, and quotes group whitespace but are then removed. Backslashes follow the same shell rules: literal inside single quotes, an escape for `"` and `\` inside double quotes, and an escape for the next character when unquoted, so `-c cwd="C:\work dir"` keeps its backslash. Codex parses each `-c` value as TOML and falls back to a literal string, which is what makes the example above work. A value whose TOML *type* depends on its quotes must escape them, or codex fails to load its config and every codex phase dies at startup — note that the `--pass-claude-md` override above is exactly this shape:

```ini
# wrong: reaches codex as [CLAUDE.md]
codex_args = -c project_doc_fallback_filenames=["CLAUDE.md"]
# right
codex_args = -c project_doc_fallback_filenames=[\"CLAUDE.md\"]
```

Last-occurrence-wins covers `-c key=value` only. Repeating any flag loopai already passes — one that takes a value or a bare switch — is a fatal codex parse error rather than an override, so set `codex_sandbox` instead of putting `--sandbox` here. Codex plan, task, and review phases also pass `--dangerously-bypass-approvals-and-sandbox` whenever the effective sandbox is `danger-full-access` (their default), so repeating that one aborts every phase as well. Extras land after the `exec` subcommand, so an option that exists only on the top-level `codex` command (`--search`) is a fatal `unexpected argument` error rather than a pass-through; most global options (`-c`, `--model`, `--sandbox`, `--cd`, `--profile`) are accepted by `exec` too. A bare positional token becomes `codex exec`'s prompt, and codex then appends the prompt loopai sends on stdin as a trailing `<stdin>` block, so the task instructions are demoted to an appendix of the stray token.

Extras are trusted input, like `codex_command`. They also reach the external codex reviewer that loopai otherwise pins to a read-only sandbox so it can only report findings. loopai never emits `--dangerously-bypass-approvals-and-sandbox` on that path, so codex accepts it alongside the `--sandbox read-only` pin and putting it here gives the reviewer write access to the repository; a codex phase rejects the same value as a duplicate flag only when its effective sandbox is `danger-full-access` (the codex phase default), because that is when loopai emits the flag itself — with `codex_sandbox` set to anything else codex phases accept the bypass silently as well.

### Requirements

A codex phase requires the codex CLI version 0.130.0 or newer. It relies on `[features] multi_agent`, `[agents.<name>]` agent registration, and (with `--pass-claude-md`) `project_doc_fallback_filenames` — all supported in 0.130.0. Older codex versions silently ignore unknown `-c` overrides, so a misconfigured run will not error visibly. There is no runtime version check; verify with `codex --version`.

### Provider and reviewer combinations

Any task and review provider pair works, including Codex tasks with a Claude review block and the reverse, and each combines with `--external-only` and any explicit external reviewer. With `external_reviewers` unset, the automatic reviewer is the provider other than `task_model`'s: Claude for a Codex task phase, Codex for a Claude one. Under `--review` and `--external-only`, which run no task phase, it is the provider other than `review_model`'s, so the reviewer never matches the model that evaluates its findings. Explicit `claude`, `codex`, and `custom` entries are honored, including same-provider review when deliberately requested; an empty `external_reviewers` disables the phase. For multiple reviewers, use `external_reviewers` as described below. `--pass-claude-md` requires Codex as the task or review provider. Every distinct provider the run's phases and reviewer chain name has its binary checked at startup.

### Prompt customization

`review_first.txt` and `review_second.txt` are shared between Claude and Codex. A user's customized `~/.config/loopai/prompts/review_first.txt` applies whichever provider `review_model` names. The `{{agent:<name>}}` and `{{agents:dynamic}}` expansions within those prompts switch syntax with the review provider (Task tool for Claude, `spawn_agent` for Codex), so the same prompt body works for both. A customized `review_first.txt` without `{{agents:dynamic}}` disables project-specific dynamic agents under both providers; the first review iteration logs a warning naming the dropped agents.

Under Codex all agents collapse into the single registered `reviewer` agent, so per-agent `model:` and `agent:` frontmatter is discarded with a `codex mode ignores frontmatter overrides for agent ...` warning (once per agent name). The agent body and its `description` are still used, so dynamic agent selection works the same under both providers.

When the review provider is Codex, loopai automatically prepends a section-level orchestration directive block (covering `spawn_agent` fork_context guard and `wait_agent` dead-agent retry) at runtime — you do NOT need to put those directives in your customized prompt files. The block is generated by `prependCodexReviewGuidance` in `pkg/processor/prompts.go` and fires only for a Codex review provider; `prependCodexTaskGuidance` does the same for the task prompt under a Codex task provider.

### User-level CLAUDE.md

`--pass-claude-md` enables project-level `./CLAUDE.md` discovery only. For user-level `~/.claude/CLAUDE.md`, loopai never writes to the user's `~/.codex/` directory. At the first `--pass-claude-md` run with a Codex task or review phase, if `~/.claude/CLAUDE.md` exists and `~/.codex/AGENTS.md` does not, loopai prints a one-time hint suggesting `ln -s ~/.claude/CLAUDE.md ~/.codex/AGENTS.md` and continues. The user opts in by running the command themselves.

## How it works (`claude_command` wrapper path)

loopai's `ClaudeExecutor` runs the configured command and passes the prompt via stdin, then reads stdout as a stream of JSON events. Each line must be a valid JSON object. The executor recognizes these event types:

| Event type | Fields used | Purpose |
|---|---|---|
| `content_block_delta` | `delta.type` ("text_delta"), `delta.text` | Streaming text output |
| `result` | `result` (string or `{"output": "..."}`) | End of execution |
| `assistant` | `message.content[].text` | Full message (alternative to streaming) |
| `assistant` | Bash `message.content[]` tool-use blocks (`id`, `name`, `input.command`, optional `input.run_in_background`) | Start optional foreground validation-command timing |
| `user` | `message.content[]` tool-result blocks (`tool_use_id`) | Complete optional validation-command timing |
| `message_stop` | `message.content[].text` | Final message (same structure as `assistant`) |

The executor also recognizes `message_stop` events, but wrapper scripts don't need to emit these — they are internal to Claude Code. The minimum viable wrapper produces `content_block_delta` events for text and a `result` event at the end.

The completion-report phase captures the model's Markdown from ordinary assistant text. A wrapper
used for that phase must therefore forward the complete report through one of the recognized text
fields above, such as `content_block_delta.delta.text` or `result`; writing the report to a file,
stderr, or only a tool-use event leaves loopai with no report body and triggers the facts-only
fallback.

Tool events are optional. Wrappers that emit only text and result events, including the bundled
compatibility wrappers, continue to work but cannot produce `validation:` timing lines.
Background Bash uses and unmatched tool-use/tool-result pairs are intentionally not timed; foreground
durations are measured between the paired events' arrival times.

### Signal detection

loopai prompts instruct the agent to emit phase-specific signals such as `<<<RALPHEX:ALL_TASKS_DONE>>>` when task execution completes, `<<<RALPHEX:TASK_FAILED>>>` on an unrecoverable failure, `<<<RALPHEX:REVIEW_DONE>>>` when a review finds no issues, or `<<<RALPHEX:FINALIZE_DONE>>>` / `<<<RALPHEX:FINALIZE_BLOCKED>>>` (followed by a one-line reason) when the finalize session has validated, or refused, the merge of the base branch. These signals must appear in the text content of `content_block_delta` or `result` events. The wrapper doesn't need to handle signals — as long as the underlying tool follows the prompt instructions and the text passes through, signals will be detected automatically.

### Argument handling

`ClaudeExecutor` builds the command as:

```
<claude_command> <claude_args...> [--model <model>] [--effort <level>] --print
```

For the native `claude` command, including an absolute path to it, loopai adds
`--disallowedTools=ScheduleWakeup` before `--print` in every phase. This keeps
a pending timer from delaying the next phase. The restriction also applies
with `--claude-args=`. A custom wrapper that launches Claude Code under a
different command name can pass the same flag itself.

`--model` and `--effort` are injected when the current phase's `plan_model`/`task_model`/`review_model` spec provides them (the model and effort segments of `claude:model[:effort]`). A wrapper's model names need no Claude spelling: loopai skips the provider/model mismatch check when `claude_command` is a custom command, so `task_model = claude:gpt-5:high` reaches a codex-backed wrapper as `--model gpt-5 --effort high`. A spec from before provider prefixes, such as `task_model = gpt-5:high`, stops loopai at startup; with a custom `claude_command` the error suggests `claude:gpt-5:high`, which keeps the phase on the wrapper, rather than a `codex:` rewrite that would move it to the native codex CLI. Either, both, or neither may be present. Any matching flag already in `claude_args` is stripped before injection to avoid duplicates. Wrappers that don't implement these flags will ignore them via the catch-all `*) shift ;;` pattern.

The prompt is passed via stdin (not as a CLI argument). This avoids the cmd.exe 8191-character command-line limit on Windows, where large prompts (e.g., after variable expansion) can exceed the limit.

When `claude_args` has a value (default: `--dangerously-skip-permissions --output-format stream-json --verbose`), those flags are split and passed as arguments. Splitting uses the same tokenizer as `codex_args`: quotes group whitespace and are then removed, and backslashes follow shell rules — literal inside single quotes, an escape for `"` and `\` inside double quotes, and an escape for the next character when unquoted. A backslash inside single quotes is therefore kept as a literal character rather than escaping what follows it. Wrapper scripts should normally ignore unknown Claude flags. If a wrapper cannot tolerate configured/default arguments, use `--claude-args=` on the command line to explicitly clear them for a single run.

**Wrapper scripts should accept the prompt via stdin** and also accept `-p <prompt>` for backward compatibility. Use `[[ ! -t 0 ]]` to detect non-interactive stdin before reading. **Wrapper scripts should also ignore unknown flags gracefully** — use a catch-all `*) shift ;;` in the argument parser.

### Per-run provider overrides

Use CLI flags when you want to test or switch providers without editing `~/.config/loopai/config` or `.loopai/config`. These flags override config for the current invocation only:

```bash
loopai --claude-command=/path/to/wrapper.sh --external-reviewers=custom --custom-review-script=/path/to/review.sh docs/plans/feature.md
```

When a `custom` entry is listed, `--custom-review-script` points at the script
that receives the external review prompt file path. The former
`--external-review-tool` and `--external-review-model` flags were removed and fail
at startup with the equivalent `--external-reviewers=` entry.

For an ordered chain, use a comma-separated list of `provider[:model[:effort]]`
entries in config or on the command line:

```ini
external_reviewers = codex:gpt-5.5:xhigh, custom, claude:fable:max
custom_review_script = /path/to/review.sh
```

```bash
loopai \
  --external-reviewers=codex:gpt-5.5:xhigh,custom,claude:fable:max \
  --custom-review-script=/path/to/review.sh \
  docs/plans/feature.md
```

A chain inherited from another config layer applies unless cleared; use an empty local value or
`--external-reviewers=` to clear and disable it. Reviewers run in list order, and each runs until
it reports no findings, reaches its independent iteration cap, or triggers its independent
stalemate threshold. Reviewers only find issues; the `review_model` provider (falling back to `task_model`'s)
evaluates findings and owns all repository writes.

A `custom` entry cannot include a model and requires `custom_review_script`; every custom entry
uses that script. Providers may repeat, and every entry creates a distinct review loop; repeated
custom entries all use the same script. The script contract is unchanged: it receives the external-review prompt-file
path as its only argument and writes findings to standard output.
The script inherits loopai's environment minus the Claude Code session markers (`CLAUDECODE`,
`CLAUDE_CODE_SESSION_ID`, and the rest of that family), so a script that calls `claude` starts
a fresh session instead of hanging as a nested one. Provider credentials such as
`ANTHROPIC_API_KEY` are passed through.

## Codex wrapper (included compatibility example)

**Compatibility path.** The wrapper at `scripts/codex-as-claude/codex-as-claude.sh` is kept for backwards compatibility — existing setups continue to work, but the wrapper carries overhead (JSONL-to-stream-json translation via `jq`) and uses Claude-flavored review prompts in front of a codex model. The first-class path avoids both.

The wrapper translates codex JSONL events to Claude stream-json format.

### Setup

```ini
# in ~/.config/loopai/config or .loopai/config
claude_command = /path/to/scripts/codex-as-claude/codex-as-claude.sh
```

For a one-off run without editing config:

```bash
loopai --claude-command=/path/to/scripts/codex-as-claude/codex-as-claude.sh docs/plans/feature.md
```

### Environment variables

| Variable | Default | Description |
|---|---|---|
| `CODEX_MODEL` | (codex default) | Model to use with codex |
| `CODEX_SANDBOX` | `danger-full-access` | Sandbox mode for codex |
| `CODEX_VERBOSE` | `0` | Set to `1` to include command execution output (file reads, shell commands) |

### Event translation

The wrapper translates codex JSONL events as follows:

| Codex event | Claude event |
|---|---|
| `item.completed` + `agent_message` | `content_block_delta` with the message text |
| `item.completed` + `command_execution` | skipped by default (set `CODEX_VERBOSE=1` to include) |
| `item.completed` + `reasoning` | skipped |
| `item.started` | skipped |
| `turn.completed` | `result` (end of execution) |
| `thread.started`, `turn.started` | skipped |

Command execution events are skipped by default because codex reads many files on startup (skills, configs) and echoes their full content, producing excessive noise in the progress log. Agent messages contain the meaningful output.

### How it works

```bash
# codex emits JSONL like:
{"type":"item.completed","item":{"type":"agent_message","text":"fixed the bug"}}

# wrapper translates to:
{"type":"content_block_delta","delta":{"type":"text_delta","text":"fixed the bug\n"}}
```

The script uses `jq` for JSON parsing, which must be installed and available in `PATH`.

## GitHub Copilot CLI wrapper (included example)

The repository includes a wrapper at `scripts/copilot-as-claude/copilot-as-claude.sh` that keeps loopai on the existing `claude_command` / `claude_args` path by translating GitHub Copilot CLI JSONL events into Claude stream-json output.

Unlike the Gemini wrapper, Copilot already has a native non-interactive JSONL mode. Unlike OpenCode, it also has native permission flags, so the wrapper can lean on Copilot's own autonomy controls instead of inventing a wrapper-specific config layer. The Copilot wrapper mainly handles prompt ingestion from stdin, event translation, review-prompt adaptation, stderr passthrough, and fallback `result` emission.

### Setup

```ini
# in ~/.config/loopai/config or .loopai/config
claude_command = /path/to/scripts/copilot-as-claude/copilot-as-claude.sh
```

For a one-off run without editing config:

```bash
loopai --claude-command=/path/to/scripts/copilot-as-claude/copilot-as-claude.sh docs/plans/feature.md
```

### Authentication

Authenticate Copilot using either:

- `copilot login` (OAuth device flow with stored credentials)
- `COPILOT_GITHUB_TOKEN`
- `GH_TOKEN`
- `GITHUB_TOKEN`

Copilot checks the token variables in the order above. Fine-grained PATs must include the `Copilot Requests` permission. Classic PATs (`ghp_`) are not supported by the Copilot CLI.

### Environment variables

| Variable | Default | Description |
|---|---|---|
| `COPILOT_MODEL` | (Copilot CLI default) | Model to use |
| `COPILOT_GITHUB_TOKEN` | unset | Preferred auth token for automation |
| `GH_TOKEN` | unset | GitHub CLI token fallback |
| `GITHUB_TOKEN` | unset | Final auth token fallback |
| `GH_HOST` | `github.com` | Alternate GitHub host for Enterprise Cloud data residency |

### Why this wrapper uses Copilot JSONL mode

The wrapper runs Copilot with `-s --output-format json --stream on` so it can consume native JSONL events instead of scraping terminal text. It emits completed assistant messages rather than token deltas to keep loopai output readable, while still using explicit completion events to map into Claude `result` output and echoing stderr back into the stream for existing error and limit detection.

### Permission model

The wrapper uses Copilot's native autonomy flags: `--autopilot --no-ask-user --allow-all`.

- `--autopilot` enables the multi-step autonomous execution required for unattended task/review phases
- `--no-ask-user` prevents Copilot from pausing the run with follow-up questions
- `--allow-all` enables tool, path, and URL permissions together, matching loopai's unattended task/review model

For loopai plan creation, the wrapper instead uses `--autopilot --allow-all` and intentionally leaves off `--no-ask-user`. Plan mode is supposed to surface clarification through `<<<RALPHEX:QUESTION>>>` signals, so the wrapper avoids the unattended question-suppression path and instructs Copilot to use signal-based questions instead of the native `ask_user` tool. It intentionally avoids Copilot's native `--mode plan`, because that tended to re-draft after user acceptance instead of writing the accepted plan and emitting `PLAN_READY`.

GitHub's programmatic autopilot guidance uses the same core pattern: "Use the `--allow-all` (or `--yolo`) option" together with `--autopilot`, optionally adding `--max-autopilot-continues` for a safety cap in CI or scripts.

If you need a narrower policy, fork the wrapper and replace `--allow-all` with explicit `--allow-tool`, `--allow-url`, or related permission flags.

### How it differs from other included wrappers

| Wrapper | Transport | Permissions | Copilot-specific difference |
|---|---|---|---|
| Codex | Native JSONL | Codex sandbox/env flags | Copilot uses native `--autopilot`/`--allow-all`/`--no-ask-user` for task/review runs, switches to `--autopilot --allow-all` for plan creation, and adds adapters for Claude Task-tool wording plus signal-based plan questions |
| OpenCode | Native JSONL | Merges `OPENCODE_CONFIG_CONTENT` with auto-allow permissions | Copilot uses built-in permission flags rather than JSON config merging |
| Gemini | Plain text | Gemini CLI settings outside the wrapper | Copilot streams structured JSONL events, so the wrapper can emit completed assistant messages and terminal events without scraping plain text lines |

## OpenCode wrapper (included example)

The repository includes a wrapper at `scripts/opencode/opencode-as-claude.sh` that translates OpenCode JSONL events to Claude stream-json format. It uses `jq` for JSON parsing and auto-sets permission auto-allow (`{"permission":{"*":"allow"}}`) for autonomous execution.

### Setup

```ini
# in ~/.config/loopai/config or .loopai/config
claude_command = /path/to/scripts/opencode/opencode-as-claude.sh
```

### Environment variables

| Variable | Default | Description |
|---|---|---|
| `OPENCODE_MODEL` | (opencode default) | Model in provider/model format, e.g. `github-copilot/claude-opus-4.6` |
| `OPENCODE_VARIANT` | (opencode default) | Model variant/reasoning effort, e.g. `high`, `medium`, or `low` |
| `OPENCODE_EFFORT` | (opencode default) | Alias for `OPENCODE_VARIANT` when `OPENCODE_VARIANT` is unset |
| `OPENCODE_REASONING` | (opencode default) | Alias for `OPENCODE_VARIANT` when both `OPENCODE_VARIANT` and `OPENCODE_EFFORT` are unset |
| `OPENCODE_VERBOSE` | `0` | Set to `1` to include step start events in output |
| `OPENCODE_CONFIG_CONTENT` | `{"permission":{"*":"allow"}}` | JSON config merged with auto-allow permissions via `jq` deep merge |

If `OPENCODE_CONFIG_CONTENT` is already set, the wrapper merges `{"permission":{"*":"allow"}}` into it, preserving existing settings. Invalid JSON in this variable causes the wrapper to exit with an error.

### Event translation

| OpenCode event | Claude event |
|---|---|
| `text` | `content_block_delta` with `.part.text` |
| `step_finish` | `result` (end of execution) |
| `step_start` | skipped by default (set `OPENCODE_VERBOSE=1` to include) |

Text content is passed verbatim — no truncation or escaping — preserving signal strings like `<<<RALPHEX:...>>>`. Non-JSON lines are passed through for the executor's non-JSON fallback. Stderr is captured and emitted as `content_block_delta` events after the main stream for error/limit pattern detection.

### How it works

```bash
# opencode emits JSONL like:
{"type":"text","part":{"text":"fixed the bug\n"}}

# wrapper translates to:
{"type":"content_block_delta","delta":{"type":"text_delta","text":"fixed the bug\n"}}
```

For review prompts (detected by `<<<RALPHEX:REVIEW_DONE>>>` in the prompt text), the wrapper prepends adapter instructions telling the model to execute review agent tasks sequentially, since OpenCode does not support parallel sub-agents.

## Gemini CLI wrapper (included example)

The repository includes a wrapper at `scripts/gemini-as-claude/gemini-as-claude.sh` that translates Gemini CLI plain-text output to Claude stream-json format.

### Setup

```ini
# in ~/.config/loopai/config or .loopai/config
claude_command = /path/to/scripts/gemini-as-claude/gemini-as-claude.sh
```

### Environment variables

| Variable | Default | Description |
|---|---|---|
| `GEMINI_MODEL` | (gemini default) | Model to use with Gemini CLI |

### How it works

Since Gemini outputs plain text, the script simply wraps each line in a `content_block_delta` JSON event.

```bash
# gemini emits text like:
fixed the bug

# wrapper translates to:
{"type":"content_block_delta","delta":{"type":"text_delta","text":"fixed the bug\n"}}
```

## Antigravity (agy) CLI wrapper (included example)

The repository includes a wrapper at `scripts/agy-as-claude/agy-as-claude.sh` that translates the `agy` (Antigravity) CLI plain-text output to Claude stream-json format.

### Compatibility

Tested with `agy` 1.0.2. The wrapper depends on three `agy` flags being available:
- `--dangerously-skip-permissions` — auto-approve tool/command permissions for unattended runs
- `--print-timeout` — print mode timeout (raises the agy default of `5m`)
- `-p` / `--print` / `--prompt` — non-interactive single-prompt mode

If your `agy` build is missing or renames any of these flags, the wrapper will not work as a Claude replacement.

The `agy` CLI in this version does **not** expose a `--model` flag, so model selection is not surfaced via an `AGY_MODEL` env var. Configure the model through `agy`'s own configuration if it supports doing so.

### Setup

```ini
# in ~/.config/loopai/config or .loopai/config
claude_command = /path/to/scripts/agy-as-claude/agy-as-claude.sh
```

### Unattended execution

The wrapper invokes `agy` with `--dangerously-skip-permissions` to auto-approve tool and command permissions, ensuring the task and review phases can run autonomously without prompts.

### Environment variables

| Variable | Default | Description |
|----------|---------|-------------|
| `AGY_PRINT_TIMEOUT` | `2h` | Print mode timeout passed to `agy`. The `agy` CLI defaults to `5m` which is shorter than typical loopai task/review sessions. Override if you need a different limit. |

### Environment isolation

To prevent deadlocks when running `agy` as a sub-process within an active Antigravity agent process, the wrapper **unsets every `ANTIGRAVITY_*` environment variable before calling `agy`** (prefix-wide cleanup via `unset ${!ANTIGRAVITY_@}`, not a fixed list). This is intentional — it survives Antigravity adding new `ANTIGRAVITY_*` variables in future versions without requiring wrapper updates. Variables currently known to cause nested-agent issues include:
- `ANTIGRAVITY_AGENT`
- `ANTIGRAVITY_TRAJECTORY_ID`
- `ANTIGRAVITY_LS_ADDRESS`
- `ANTIGRAVITY_CSRF_TOKEN`
- `ANTIGRAVITY_PROJECT_ID`

If you set custom `ANTIGRAVITY_*` variables to influence `agy` behavior and need them inside the wrapper, the prefix-wide cleanup will strip them too — set them inside the wrapper instead, after the unset, or pass them via flags.

### How it works

Since `agy` outputs plain text when run non-interactively, the script wraps each line in a `content_block_delta` JSON event.

```bash
# agy emits text like:
fixed the bug

# wrapper translates to:
{"type":"content_block_delta","delta":{"type":"text_delta","text":"fixed the bug\n"}}
```

For review prompts (detected by `<<<RALPHEX:REVIEW_DONE>>>` in the prompt text), the wrapper prepends sequential instructions to run the review flow sequentially rather than attempting parallel execution.

## pi CLI wrapper (included example)

The repository includes a wrapper at `scripts/pi-as-claude/pi-as-claude.sh` that translates pi's `--mode json` JSONL event stream to Claude stream-json format. Like the Codex and Copilot wrappers, it uses `jq` for JSON parsing.

The wrapper runs pi with `--mode json --print` and passes the prompt on stdin (avoiding the per-arg command-line length cap), so pi streams structured JSONL events that the wrapper maps into Claude `content_block_delta` / `result` output.

### Setup

```ini
# in ~/.config/loopai/config or .loopai/config
claude_command = /path/to/scripts/pi-as-claude/pi-as-claude.sh
```

For a one-off run without editing config:

```bash
loopai --claude-command=/path/to/scripts/pi-as-claude/pi-as-claude.sh docs/plans/feature.md
```

### Environment variables

| Variable | Default | Description |
|---|---|---|
| `PI_PROVIDER` | (pi default: `google`) | Provider passed as `--provider` when set |
| `PI_MODEL` | (pi default) | Model used when loopai does not append a `--model` flag |
| `PI_THINKING` | (pi default) | Thinking level used when loopai does not append an `--effort` flag |
| `PI_VERBOSE` | `0` | Set to `1` to include tool execution events in the stream |
| `PI_EXTRA_ARGS` | (none) | Extra flags appended verbatim to the pi invocation (word-split on whitespace); e.g. `--nolo-mode full` to auto-approve tools in non-interactive runs |

### Thinking / effort mapping

loopai appends `--model <m>` / `--effort <e>` per phase. The wrapper forwards `--model` to pi's `--model` and maps `--effort` to pi's `--thinking`:

| loopai effort | pi thinking |
|---|---|
| `off`, `minimal`, `low`, `medium`, `high`, `xhigh` | passed through verbatim |
| `max` | `xhigh` (pi has no `max`; a one-line note is printed to stderr) |

### Event translation

The wrapper translates pi JSONL events as follows:

| pi event | Claude event |
|---|---|
| `message_update` + `assistantMessageEvent.type == "text_delta"` | buffered; each complete line is flushed as one `content_block_delta` |
| `tool_execution_start` / `tool_execution_update` / `tool_execution_end` | empty keepalive delta by default (set `PI_VERBOSE=1` to include `[tool]` lines) |
| `session` header, `queue_update`, `compaction_*`, `auto_retry_*` | empty keepalive delta |
| `turn_end` / `agent_end` | flush remaining buffer, then `result` (end of turn) |

pi streams assistant text as token-level deltas (e.g. `"The"`, `" quick"`, `" brown"`), so the wrapper buffers deltas and emits only complete lines. Emitting one event per token would garble the log with a newline after every token and, more importantly, split `<<<RALPHEX:...>>>` signals across blocks — the executor's per-block signal detection only matches a signal that lands intact in a single `content_block_delta`.

Suppressed events are translated to empty text deltas rather than dropped: loopai's `idle_timeout` resets on every line of wrapper output, so a long tool execution that produced no output at all would otherwise kill a healthy session. The executor ignores empty text, so keepalives never appear in the progress log.

A fallback `{"type":"result","result":""}` is always emitted, covering pi exiting without a `turn_end`/`agent_end` event. Stderr is captured and emitted as `content_block_delta` events after the main stream for error/limit pattern detection, and pi's exit code is preserved. Any literal `<<<RALPHEX:` token on stderr is neutralized first (rewritten to `<<< RALPHEX:` with an inserted space), so a stray signal token echoed in pi diagnostics cannot be mistaken for a real completion signal — rate-limit and `API Error:` phrases pass through verbatim for error/limit detection.

### How it works

```bash
# pi emits token-level JSONL deltas like:
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"fixed the"}}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":" bug"}}
{"type":"turn_end"}

# wrapper buffers tokens and flushes the complete line:
{"type":"content_block_delta","delta":{"type":"text_delta","text":"fixed the bug\n"}}
```

For review prompts (detected by `<<<RALPHEX:REVIEW_DONE>>>` in the prompt text), the wrapper prepends adapter instructions telling the model to execute review agent tasks sequentially using pi's `read`/`bash`/`edit`/`write` tools, since pi exposes no parallel sub-agents.

The wrapper covers task and review phases only. Plan creation mode (`loopai --plan`) has no pi-specific adapter for `QUESTION`/`PLAN_DRAFT` handling (unlike the Copilot wrapper) and is untested with pi.

## Writing your own wrapper

A wrapper script must:

1. Read the prompt from stdin (loopai pipes it to avoid Windows command-line length limits)
2. Also accept `-p <prompt>` as a fallback for backward compatibility
3. Ignore other flags gracefully
4. Stream JSON events to stdout, one per line
5. Exit with code 0 on success
6. Optionally re-emit the child's stderr as `content_block_delta` events. These deltas count as error/limit pattern input only after a non-zero exit or a stream read error. Neutralize any literal `<<<RALPHEX:` token first (e.g. insert a space) so stray stderr text cannot be mistaken for a completion signal.

### Minimal template

```bash
#!/usr/bin/env bash
set -euo pipefail

# extract prompt from -p argument (backward compat) or stdin
prompt=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        -p) prompt="${2:-}"; shift; shift 2>/dev/null || true ;;
        *)  shift ;; # ignore unknown flags
    esac
done

if [[ -z "$prompt" ]]; then
    # fall back to stdin: loopai passes prompt via pipe to avoid Windows 8191-char cmd limit.
    # only read when stdin is not a terminal to avoid blocking interactive invocations.
    if [[ ! -t 0 ]]; then
        prompt=$(cat)
    fi
fi

if [[ -z "$prompt" ]]; then
    echo "error: no prompt provided (expected -p flag or stdin)" >&2
    exit 1
fi

# call your tool and translate output to claude stream-json.
# each text chunk should be emitted as:
#   {"type":"content_block_delta","delta":{"type":"text_delta","text":"..."}}
#
# end with:
#   {"type":"result","result":""}

# example: pipe tool output line by line
your-tool --prompt "$prompt" | while IFS= read -r line; do
    jq -cn --arg text "$line" \
        '{type: "content_block_delta", delta: {type: "text_delta", text: ($text + "\n")}}'
done

echo '{"type":"result","result":""}'
```

### Gemini CLI example

```bash
#!/usr/bin/env bash
set -euo pipefail

prompt=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        -p) prompt="$2"; shift 2 ;;
        *)  shift ;;
    esac
done

if [[ -z "$prompt" ]] && [[ ! -t 0 ]]; then prompt=$(cat); fi
[[ -z "$prompt" ]] && exit 1

# gemini outputs plain text; wrap each line as a stream event
gemini -p "$prompt" 2>/dev/null | while IFS= read -r line; do
    jq -cn --arg text "$line" \
        '{type: "content_block_delta", delta: {type: "text_delta", text: ($text + "\n")}}'
done

echo '{"type":"result","result":""}'
```

### Local LLM (ollama) example

```bash
#!/usr/bin/env bash
set -euo pipefail

prompt=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        -p) prompt="$2"; shift 2 ;;
        *)  shift ;;
    esac
done

if [[ -z "$prompt" ]] && [[ ! -t 0 ]]; then prompt=$(cat); fi
[[ -z "$prompt" ]] && exit 1

OLLAMA_MODEL="${OLLAMA_MODEL:-llama3}"

# ollama with JSON streaming
ollama run "$OLLAMA_MODEL" "$prompt" 2>/dev/null | while IFS= read -r line; do
    jq -cn --arg text "$line" \
        '{type: "content_block_delta", delta: {type: "text_delta", text: ($text + "\n")}}'
done

echo '{"type":"result","result":""}'
```

### OpenRouter API example

```bash
#!/usr/bin/env bash
set -euo pipefail

prompt=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        -p) prompt="$2"; shift 2 ;;
        *)  shift ;;
    esac
done

if [[ -z "$prompt" ]] && [[ ! -t 0 ]]; then prompt=$(cat); fi
[[ -z "$prompt" ]] && exit 1

OPENROUTER_MODEL="${OPENROUTER_MODEL:-anthropic/claude-sonnet-4}"

response=$(curl -s https://openrouter.ai/api/v1/chat/completions \
    -H "Authorization: Bearer $OPENROUTER_API_KEY" \
    -H "Content-Type: application/json" \
    -d "$(jq -cn --arg model "$OPENROUTER_MODEL" --arg prompt "$prompt" '{
        model: $model,
        messages: [{role: "user", content: $prompt}]
    }')")

text=$(echo "$response" | jq -r '.choices[0].message.content // empty')
if [[ -n "$text" ]]; then
    jq -cn --arg text "$text" \
        '{type: "content_block_delta", delta: {type: "text_delta", text: ($text + "\n")}}'
fi

echo '{"type":"result","result":""}'
```

## Limitations and considerations

**Signal emission:** the underlying tool must follow loopai prompt instructions to emit `<<<RALPHEX:...>>>` signals. Most capable models (GPT-4+, Claude, Gemini Pro) handle this reliably. Smaller/local models may not follow signal instructions consistently, which will cause loopai to retry or timeout.

**Tool use:** Claude Code natively supports file editing, command execution, and other tools. Alternative providers typically only output text — they cannot directly edit files or run commands. This means they work best for review phases (where the output is analyzed by Claude for fixing) rather than task execution phases (where the agent needs to write code and run tests).

**Streaming:** the wrapper should emit events as they become available, not buffer the entire response. This allows loopai to show real-time progress. The codex wrapper achieves this via the `while IFS= read -r line` pattern.

**Error handling:** if the underlying tool fails, the wrapper should either exit with a non-zero code or emit an authenticated error record such as `{"type":"result","is_error":true,"result":"<diagnostic>"}`. The authenticated diagnostic is checked against error/limit patterns even when the wrapper exits with code 0.


## Troubleshooting

**Empty output / no events:**
- Check that the tool is actually producing output: run the wrapper manually with `echo "say hello" | your-wrapper`
- Verify stderr is redirected (add `2>/dev/null` for the underlying tool)
- Ensure `jq` is installed and accessible

**Signals not detected:**
- The model must include the phase-specific signal requested by the prompt, such as `<<<RALPHEX:ALL_TASKS_DONE>>>`, `<<<RALPHEX:TASK_FAILED>>>`, or `<<<RALPHEX:REVIEW_DONE>>>`, in its text output
- Check that the prompt is passed through correctly (not truncated or escaped)
- Test manually: run the wrapper with a prompt that includes signal instructions

**JSON parsing errors:**
- Each line must be a complete, valid JSON object
- No trailing commas, no multi-line JSON objects
- Test with: `echo "test" | your-wrapper | jq .` (each line should parse)

**Timeout / stuck:**
- loopai supports an optional per-session timeout via `--session-timeout` flag or `session_timeout` config option (e.g., `30m`, `1h`). It always applies to Claude calls; when `task_model` or `review_model` names codex it applies to every executor call. Otherwise external codex/custom review is not affected.
- loopai also supports `--idle-timeout` flag or `idle_timeout` config option (e.g., `5m`). Unlike session timeout (fixed wall-clock limit), idle timeout resets on each output line and fires only when the session goes silent. It applies to every Claude call and every codex phase; external codex review is affected only when `task_model` or `review_model` names codex. Custom review is not affected.
- `codex_reasoning_timeout` (default `10m`, `0` disables) stops a codex session that only reasons, without a command or message, or whose reasoning loops. It applies to every codex phase and to external codex review, whatever the other phases run.
- Check if the underlying tool has its own timeout settings
- For codex: adjust `CODEX_SANDBOX` if the sandbox is blocking operations
