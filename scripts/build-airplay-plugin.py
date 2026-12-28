#!/usr/bin/env python3
"""Build the optional AirPlay receiver and its release manifest."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import zipfile

ROOT = Path(__file__).resolve().parents[1]


def build(output, tag=None, upx=False):
    manifest = json.loads((ROOT / "plugins/airplay/plugin.base.json").read_text())
    if tag:
        if not re.fullmatch(r"v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)", tag):
            raise ValueError("release tag must be vMAJOR.MINOR.PATCH")
        manifest["version"] = tag[1:]
    manifest["artifacts"] = {}
    output.mkdir(parents=True, exist_ok=True)
    for arch in ("arm64", "armv7"):
        target = f"linux-{arch}"
        exe = output / f"airplay-{target}"
        env = dict(os.environ, CGO_ENABLED="0", GOOS="linux",
                   GOARCH="arm" if arch == "armv7" else arch, GOARM="7")
        subprocess.run(["go", "build", "-trimpath", "-ldflags=-s -w", "-o", str(exe),
                        "./plugins/airplay"], cwd=ROOT, env=env, check=True)
        if upx:
            subprocess.run(["upx", "-6", "--no-lzma", str(exe)], check=True)
            subprocess.run(["upx", "-t", str(exe)], check=True)
        # The player looks up its own PCM bundle at EOF. Append after UPX.
        subprocess.run(["go", "run", "github.com/skrashevich/station-airplay/cmd/station-pcm-package",
                        "-arch", arch, "-binary", str(exe)], cwd=ROOT, check=True)
        with zipfile.ZipFile(exe) as pcm:
            machines = sorted(data[18:20] for data in map(pcm.read, pcm.namelist())
                              if data.startswith(b"\x7fELF"))
            if machines != ([b"\x28\x00", b"\xb7\x00"] if arch == "arm64" else [b"\x28\x00"]):
                raise ValueError(f"incorrect PCM payloads for {target}")
        manifest["artifacts"][target] = {
            "file": exe.name, "size": exe.stat().st_size,
            "sha256": hashlib.sha256(exe.read_bytes()).hexdigest(),
        }
    (output / "plugin.json").write_text(json.dumps(manifest, indent=2, ensure_ascii=False) + "\n")
    subprocess.run(["go", "test", "./internal/plugins", "-count=1", "-run", "^TestBuiltPlugin$"],
                   cwd=ROOT, env=dict(os.environ, QUASAR_TEST_PLUGIN_DIR=str(output.resolve())), check=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, default=ROOT / "dist/airplay")
    parser.add_argument("--tag")
    parser.add_argument("--upx", action="store_true")
    args = parser.parse_args()
    build(args.output.resolve(), args.tag, args.upx)
