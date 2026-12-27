"""Package one independent Quasar Bridge plugin from plugins/<id>."""
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parent


def build(plugin_id, tag):
    if not re.fullmatch(r"[a-z][a-z0-9-]{0,37}", plugin_id):
        raise SystemExit("Expected a plugin ID")
    src = ROOT / "plugins" / plugin_id
    go = (src / "plugin.base.json").is_file()
    base = src / ("plugin.base.json" if go else "plugin.json")
    manifest = json.loads(base.read_bytes())
    version = manifest["version"]
    if manifest["id"] != plugin_id or not re.fullmatch(r"(?:0|[1-9][0-9]*)(?:\.(?:0|[1-9][0-9]*)){2}", version):
        raise SystemExit("Invalid version or plugin ID does not match folder")
    expected = plugin_id + "-v" + version
    if tag and tag != expected:
        raise SystemExit("Expected tag " + expected)
    if go:
        subprocess.run(["go", "test", *sorted(p.name for p in src.glob("*.go"))], cwd=src, check=True)
        subprocess.run(["sh", "build.sh"], cwd=src, check=True)
        src = src / "dist"
    raw = (src / "plugin.json").read_bytes()
    package = json.loads(raw)
    if package["id"] != plugin_id or package["version"] != version or not package["artifacts"]:
        raise SystemExit("Invalid package identity or missing artifacts")
    dest = ROOT / "dist" / plugin_id
    dest.parent.mkdir(exist_ok=True)
    with tempfile.TemporaryDirectory(dir=dest.parent) as tmp:
        output = Path(tmp) / plugin_id
        output.mkdir()
        (output / "plugin.json").write_bytes(raw)
        for artifact in package["artifacts"].values():
            name = artifact["file"]
            if not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._-]{0,95}", name) or name.lower() == "plugin.json":
                raise SystemExit("Invalid artifact name")
            data = (src / name).read_bytes()
            if len(data) != artifact["size"] or hashlib.sha256(data).hexdigest() != artifact["sha256"]:
                raise SystemExit("Recalculate size and SHA-256 for " + name)
            (output / name).write_bytes(data)
        if dest.exists():
            shutil.rmtree(dest)
        output.rename(dest)
    print(f"{expected}  {dest}")


if __name__ == "__main__":
    tag = os.getenv("GITHUB_REF_NAME", "") if os.getenv("GITHUB_REF_TYPE") == "tag" else ""
    if len(sys.argv) == 2:
        name = sys.argv[1]
    elif len(sys.argv) == 1 and tag:
        name = tag.rpartition("-v")[0]
    else:
        raise SystemExit("usage: python3 build.py PLUGIN_ID")
    build(name, tag)
