#!/usr/bin/env bash

set -euo pipefail
repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

python3 - "$repo_root" <<'PY'
import sys
from pathlib import Path

for host in ("claude", "codex"):
    path = Path(sys.argv[1]) / "assets" / host / "skills/loopai-brainstorm-v2/SKILL.md"
    text = path.read_text(encoding="utf-8")
    review, handoff = text.split("## Hand Off to Loopai Plan")
    menu = review.find("Accept all and write plan")
    assert 0 <= review.find("material constraints and risks") < menu, f"{host}: show risks before the choice"
    assert "Принять все и составить план" in review and "Review one by one" in review, f"{host}: missing menu"
    for rule in (
        "every later item unread", "without accepting anything", "carry the constraint into planning",
        "no mechanism decisions", "ask once", "only about the affected",
        "nothing remains unread or unresolved", "whether in bulk, by code or one by one",
        "last item approves the design", "without a separate approval",
    ):
        assert rule in review, f"{host}: missing decision rule: {rule}"
    for obsolete in ("Approve this design?", "get one approval", "requires separate design approval"):
        assert obsolete not in text, f"{host}: duplicate approval: {obsolete}"
    assert "defaults accepted in bulk" in handoff and "## Decision Log" in handoff
    if host == "claude":
        assert "AskUserQuestion" in review and "run the grill round before its first launch question" in handoff
    else:
        assert "Invoke `$loopai-plan`" in handoff and "from Claude Code before launching" in handoff

print("check-brainstorm-v2-skill tests passed")
PY
