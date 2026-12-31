#!/usr/bin/env python3
"""Build a standalone speaker archive from public files, without YAM tooling."""
import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import tempfile

ROOT = Path(__file__).resolve().parents[1]
PAYLOAD = ("start.sh", "control.sh", "install.sh", "setup.sh", "uninstall.sh",
           "S96quasar-bridge", "firmware.sh", "config.device.example.json")


def check_elf(path, arch):
    header = path.read_bytes()[:20]
    elf_class, machine = {"arm64": (2, b"\xb7\x00"), "armv7": (1, b"\x28\x00")}[arch]
    if header[:6] != b"\x7fELF" + bytes([elf_class, 1]) or header[18:20] != machine:
        raise ValueError(f"package requires a Linux {arch} ELF binary: {path.name}")


def build(arch="arm64", output=None, binary=None, tag=None, upx=False, airplay_package=None):
    if tag is not None and not re.fullmatch(r"v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-(?:beta|rc)[1-9][0-9]*)?", tag):
        raise ValueError("release tag must be vMAJOR.MINOR.PATCH with an optional -betaN or -rcN suffix")
    version = tag[1:] if tag else "dev"
    output = Path(output or ROOT / f"dist/quasar-bridge-linux-{arch}.tar.gz").resolve()
    with tempfile.TemporaryDirectory(prefix="quasar-speaker-") as tmp:
        executable = Path(tmp) / "quasar-bridge"
        if binary:
            shutil.copy2(binary, executable)
        else:
            env = dict(os.environ, CGO_ENABLED="0", GOOS="linux",
                       GOARCH="arm" if arch == "armv7" else "arm64", GOARM="7")
            subprocess.run(["go", "build", "-trimpath", f"-ldflags=-s -w -X github.com/skrashevich/quasar-bridge/internal/update.Version={version}", "-o",
                            str(executable), "./cmd/quasar-bridge"], cwd=ROOT, env=env, check=True)
        check_elf(executable, arch)
        if upx:
            subprocess.run(["upx", "-6", "--no-lzma", str(executable)], check=True)
            subprocess.run(["upx", "-t", str(executable)], check=True)
        files = [(name, (ROOT / "packaging/speaker" / name).read_bytes()) for name in PAYLOAD]
        files += [(name, (ROOT / name).read_bytes()) for name in ("LICENSE", "NOTICE", "THIRD_PARTY_NOTICES", "SOURCE.md")]
        files += [(str(path.relative_to(ROOT)), path.read_bytes())
                  for path in sorted((ROOT / "docs/licenses").glob("*.txt"))]
        files += [("bin/quasar-bridge", executable.read_bytes()),
                  ("ARCH", (arch + "\n").encode()), ("VERSION", (version + "\n").encode())]
        if airplay_package:
            # Optional offline upgrade media only. install.sh never copies
            # this directory into app/ or app.previous/.
            directory = Path(airplay_package)
            raw = (directory / "plugin.json").read_bytes()
            manifest = json.loads(raw)
            if (manifest.get("service") not in ("stdio", "airplay") or manifest.get("id") != "airplay"
                    or tag and manifest["version"] != version
                    and hashlib.sha256(raw).hexdigest() != "27165df3f95763436df89acbea205930ba93a162b2ee0eeff3bc12f1390a16d2"):
                raise ValueError("expected the matching AirPlay plugin")
            target = "linux-" + arch
            artifact = manifest["artifacts"][target]
            if artifact["file"] != "airplay-" + target:
                raise ValueError("unexpected AirPlay artifact name")
            path = directory / artifact["file"]
            check_elf(path, arch)
            data = path.read_bytes()
            if len(data) != artifact["size"] or hashlib.sha256(data).hexdigest() != artifact["sha256"]:
                raise ValueError("AirPlay artifact does not match the manifest")
            files += [("airplay-migration/plugin.json", raw), ("airplay-migration/" + path.name, data)]
        output.parent.mkdir(parents=True, exist_ok=True)
        with tarfile.open(output, "w:gz") as archive:
            for name, data in files:
                info = tarfile.TarInfo(name)
                info.size = len(data)
                info.mode = 0o755 if name.endswith(".sh") or name.startswith(("bin/", "S98")) else 0o644
                archive.addfile(info, io.BytesIO(data))
    output.with_suffix(output.suffix + ".sha256").write_text(
        f"{hashlib.sha256(output.read_bytes()).hexdigest()}  {output.name}\n")
    print(output)
    return output


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--arch", choices=("arm64", "armv7"), default="arm64")
    parser.add_argument("--output")
    parser.add_argument("--binary", help="prebuilt static Linux executable for the selected architecture")
    parser.add_argument("--tag", help="stable or beta release tag (defaults to a dev archive)")
    parser.add_argument("--airplay-package", help="optional verified files for offline migration of an existing receiver")
    parser.add_argument("--upx", action="store_true",
                        help="compress with UPX -6 --no-lzma and verify before packaging")
    args = parser.parse_args()
    build(args.arch, args.output, args.binary, args.tag, args.upx, args.airplay_package)
