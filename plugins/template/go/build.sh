#!/bin/sh
set -eu
cd "$(dirname "$0")"
mkdir -p dist
export GOOS=linux CGO_ENABLED=0
for arch in arm64 armv7 amd64; do
    GOARCH="${arch%v7}" GOARM=7 go build -trimpath -buildvcs=false -ldflags='-s -w' \
        -o "dist/count-linux-$arch" main.go
done
python3 - <<'PY'
import hashlib, json, os, pathlib
manifest = json.loads(pathlib.Path("plugin.base.json").read_text())
if os.getenv("GITHUB_REF_TYPE") == "tag" and os.environ["GITHUB_REF_NAME"] != "v" + manifest["version"]:
    raise SystemExit("Tag does not match plugin version")
manifest["artifacts"] = {}
for arch in ("arm64", "armv7", "amd64"):
    target = "linux-" + arch
    f = pathlib.Path("dist") / ("count-" + target)
    data = f.read_bytes()
    if not 0 < len(data) <= 16 * 1024 * 1024:
        raise SystemExit("Invalid artifact size")
    manifest["artifacts"][target] = dict(file=f.name, size=len(data), sha256=hashlib.sha256(data).hexdigest())
pathlib.Path("dist/plugin.json").write_text(json.dumps(manifest, indent=2, ensure_ascii=False) + "\n")
PY
