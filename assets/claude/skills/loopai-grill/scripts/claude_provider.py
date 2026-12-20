"""Exec the isolated Claude CLI with the user's gateway pair, if configured."""
import json
import os
from pathlib import Path
import sys
from urllib.parse import urlsplit


def forward_gateway(repository: Path) -> None:
    # Never combine an inherited endpoint with a credential from a different source.
    if any(key in os.environ for key in (
        "ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN",
        "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
    )):
        return

    directory = os.getenv("CLAUDE_CONFIG_DIR") or str(Path.home() / ".claude")
    settings = Path(directory) / "settings.json"
    if not settings.is_absolute() or settings.is_symlink() or repository in settings.resolve().parents:
        raise ValueError("unsafe user settings path")
    try:
        config = json.loads(settings.read_text(encoding="utf-8"))
    except FileNotFoundError:
        return
    env = config.get("env", {})
    if "ANTHROPIC_BASE_URL" not in env:
        return
    url = env["ANTHROPIC_BASE_URL"]
    token = env.get("ANTHROPIC_AUTH_TOKEN")
    if not all(isinstance(v, str) and v.strip() and not any(c in v for c in "\r\n\0")
               for v in (url, token)):
        raise ValueError("incomplete gateway pair")
    endpoint = urlsplit(url)
    if not endpoint.hostname or endpoint.username is not None or not (
        endpoint.scheme == "https" or
        (endpoint.scheme == "http" and endpoint.hostname in ("localhost", "127.0.0.1", "::1"))
    ):
        raise ValueError("invalid gateway URL")
    os.environ.update(ANTHROPIC_BASE_URL=url, ANTHROPIC_AUTH_TOKEN=token)


if __name__ == "__main__":
    try:
        forward_gateway(Path(sys.argv[1]))
    except (OSError, RuntimeError, ValueError, TypeError, AttributeError):
        # Parser exceptions can contain fragments of user settings.
        sys.exit("Cannot load Claude gateway. Check user settings.json and the ANTHROPIC_BASE_URL / ANTHROPIC_AUTH_TOKEN pair.")
    os.execvp("claude", ["claude", *sys.argv[2:]])
