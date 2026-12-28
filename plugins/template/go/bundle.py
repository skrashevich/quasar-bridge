"""Build reproducible, bounded service archives from bundle.json."""
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import tempfile


def package(target, profile, plugin, root):
    arch = target.split("@")[0]
    if not re.fullmatch(r"linux-(arm64|armv7|amd64)(@[a-z0-9][a-z0-9_-]{0,47})?", target):
        raise ValueError(target)
    entry = "bin/" + plugin
    files = {entry: (Path("dist") / (plugin + "-" + arch), 0o700)}
    for name in ("LICENSE", "NOTICE"):
        if Path(name).is_file():
            files[name] = (Path(name), 0o600)
    for directory in (Path("resources"), root / target):
        for path in directory.rglob("*"):
            if path.is_symlink():
                raise ValueError(path)
            if not path.is_file():
                continue
            key = path.relative_to(directory).as_posix()
            if key in files or not all(re.fullmatch("[A-Za-z0-9][A-Za-z0-9._-]{0,95}", p)
                                       for p in key.split("/")):
                raise ValueError(key)
            files[key] = (path, 0o700 if path.stat().st_mode & 0o111 else 0o600)
    name = plugin + "-" + target.replace("@", "-") + ".tar.gz"
    dest = Path("dist") / name
    tree = hashlib.sha256()
    size = 0
    with dest.open("wb") as output, gzip.GzipFile(filename="", fileobj=output, mode="wb", mtime=0) as gz, \
            tarfile.open(fileobj=gz, mode="w|", format=tarfile.USTAR_FORMAT) as tar:
        for key in sorted(files, key=lambda k: k.split("/")):
            src, mode = files[key]
            data = src.read_bytes()
            info = tarfile.TarInfo(key)
            info.mode, info.size = mode, len(data)
            size += len(data)
            tree.update(f"{key} {mode:o} {len(data)}\n".encode())
            tree.update(data)
            tar.addfile(info, io.BytesIO(data))
    blob = dest.read_bytes()
    if len(blob) > 16 << 20 or size > 64 << 20 or len(files) > 512:
        raise ValueError("Package limits exceeded")
    result = dict(profile, file=name, size=len(blob), sha256=hashlib.sha256(blob).hexdigest(),
                  format="tar.gz", entrypoint=entry, unpacked_size=size)
    if profile["storage"] == "unpacked":
        result["tree_sha256"] = tree.hexdigest()
    return result


def main():
    dist = Path("dist")
    spec = json.loads(Path("bundle.json").read_text())
    manifest = json.loads((dist / "plugin.json").read_text())
    with tempfile.TemporaryDirectory() as work:
        if Path("prepare.py").is_file():
            subprocess.run([sys.executable, "prepare.py", work], check=True)
        result = {target: package(target, profile, manifest["id"], Path(work))
                  for target, profile in spec.items()}
    for old in manifest["artifacts"].values():
        (dist / old["file"]).unlink()
    manifest["artifacts"] = result
    (dist / "plugin.json").write_text(json.dumps(manifest, indent=2, ensure_ascii=False) + "\n")


if __name__ == "__main__":
    main()
