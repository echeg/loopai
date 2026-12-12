#!/usr/bin/env python3
"""Print the native Codex executable behind a codex PATH entry.

An npm install puts a Node launcher (@openai/codex/bin/codex.js) on PATH. It spawns a native binary from a
platform package (@openai/codex-<os>-<arch>/vendor/<triple>/bin/codex). Node cannot start inside the grill's
restricted permission profile, and the native binary sits outside the launcher's directory, so the grill runs
the native binary directly. Any other install already is the native binary; its path is printed exactly as
given, so the caller still grants both the PATH entry's directory and the symlink target's directory.

usage: codex_binary.py <codex-path>
"""

import glob
import os
import platform
import sys


def _arch_names() -> tuple[str, ...]:
    machine = platform.machine().lower()
    if machine in ("arm64", "aarch64"):
        return ("aarch64", "arm64")
    if machine in ("x86_64", "amd64"):
        return ("x86_64", "x64")
    return (machine,)


def resolve(codex_path: str) -> str:
    real = os.path.realpath(codex_path)
    if os.path.basename(real) != "codex.js" or os.path.basename(os.path.dirname(real)) != "bin":
        return codex_path
    package_root = os.path.dirname(os.path.dirname(real))
    # same lookup order as the launcher: nested platform package, sibling platform package, bundled vendor/
    patterns = (
        os.path.join(package_root, "node_modules", "@openai", "codex-*", "vendor", "*", "bin", "codex"),
        os.path.join(os.path.dirname(package_root), "codex-*", "vendor", "*", "bin", "codex"),
        os.path.join(package_root, "vendor", "*", "bin", "codex"),
    )
    os_name = "apple-darwin" if sys.platform == "darwin" else sys.platform
    arches = _arch_names()
    for pattern in patterns:
        for candidate in sorted(glob.glob(pattern)):
            triple = os.path.basename(os.path.dirname(os.path.dirname(candidate)))
            if os_name not in triple or not triple.startswith(arches[0]):
                continue
            if os.path.isfile(candidate) and os.access(candidate, os.X_OK):
                return os.path.realpath(candidate)
    raise LookupError(f"no native Codex binary for {arches[0]}-{os_name} behind the npm launcher {real}")


def main() -> int:
    if len(sys.argv) != 2:
        print("usage: codex_binary.py <codex-path>", file=sys.stderr)
        return 64
    try:
        print(resolve(sys.argv[1]))
    except LookupError as error:
        print(error, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
