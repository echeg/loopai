"""Start the loopai --detach launcher as a one-shot macOS user service."""

import json
import os
from pathlib import Path
import plistlib
import shutil
import socket
import subprocess
import sys
import tempfile


def serve(address, args):
    # launchd supplies the job's environment. Receive CLI configuration and the
    # short-lived bearer through a private socket, outside launchctl's job record.
    with socket.socket(socket.AF_UNIX) as peer:
        peer.settimeout(150)
        peer.connect(address)
        with peer.makefile("rb") as stream:
            overrides = json.load(stream)
        result = subprocess.run(args, env={**os.environ, **overrides}, capture_output=True,
                                text=True, errors="replace")
        peer.sendall(json.dumps([result.returncode, result.stdout, result.stderr]).encode())


def launch(args):
    if (os.environ.get("CODEX_SANDBOX") or os.environ.get("CODEX_SANDBOX_NETWORK_DISABLED") == "1"
            or os.environ.get("SANDBOX_RUNTIME") == "1"):
        sys.exit("refusing to start a detached run inside an agent sandbox")
    binary = shutil.which("loopai")
    if not binary:
        sys.exit("loopai executable not found")
    # Custom plan commands can depend on arbitrary exported variables. Preserve
    # their environment, leaving the conversation's T3 and terminal bindings out.
    host_keys = {"T3CODE_HOME", "T3CODE_CLI_PATH"}
    session_prefixes = ("T3CODE_", "T3_ACP_MCP_", "CMUX_")
    config = {key: value for key, value in os.environ.items()
              if key in host_keys or not key.startswith(session_prefixes)}
    domain = f"gui/{os.getuid()}"
    # A short path fits macOS sockaddr_un even when the user's TMPDIR is long.
    with tempfile.TemporaryDirectory(prefix="loopai-t3-", dir="/tmp") as directory:
        root = Path(directory)
        label = "ai.loopai." + root.name
        address = str(root / "start.sock")
        job = root / "job.plist"
        job.write_bytes(plistlib.dumps({
            "Label": label, "RunAtLoad": True, "AbandonProcessGroup": True,
            "WorkingDirectory": os.getcwd(),
            "ProgramArguments": [sys.executable, "-I", str(Path(__file__).resolve()),
                                 "--service", address, os.path.abspath(binary), *args],
        }))
        with socket.socket(socket.AF_UNIX) as listener:
            listener.bind(address)
            listener.listen(1)
            listener.settimeout(15)
            ctl = "/bin/launchctl"
            subprocess.run([ctl, "bootstrap", domain, str(job)], check=True)
            try:
                peer, _ = listener.accept()
                with peer:
                    peer.settimeout(150)
                    peer.sendall(json.dumps(config).encode())
                    peer.shutdown(socket.SHUT_WR)
                    with peer.makefile("rb") as stream:
                        status, output, errors = json.load(stream)
                sys.stdout.write(output)
                sys.stderr.write(errors)
                return status if status >= 0 else 128 - status
            finally:
                subprocess.run([ctl, "bootout", f"{domain}/{label}"], check=True)


if __name__ == "__main__":
    try:
        if sys.argv[1:2] == ["--service"]:
            serve(sys.argv[2], sys.argv[3:])
        else:
            sys.exit(launch(sys.argv[1:]))
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        sys.exit(f"loopai launchd handoff failed: {error}")
