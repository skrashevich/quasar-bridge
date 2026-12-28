#!/bin/sh
# Run from anywhere. Pass a plugin directory or copy this file next to plugin.base.json.
set -eu
packer=$(CDPATH= cd "$(dirname "$0")" && pwd)/bundle.py
cd "${1:-$(dirname "$0")}"
id=$(python3 - <<'PY'
import json, pathlib, re
plugin_id = json.loads(pathlib.Path("plugin.base.json").read_text())["id"]
if not re.fullmatch(r"[a-z][a-z0-9-]{0,37}", plugin_id):
    raise SystemExit("Invalid plugin ID")
print(plugin_id)
PY
)
mkdir -p dist
# A single package using only the standard library works outside a Go module.
set --
for src in ./*.go; do
    case "$src" in
        *_test.go) continue ;;
        *) set -- "$@" "$src" ;;
    esac
done
export GOOS=linux CGO_ENABLED=0
for arch in arm64 armv7 amd64; do
    GOARCH="${arch%v7}" GOARM=7 go build -trimpath -buildvcs=false -ldflags='-s -w' \
        -o "dist/$id-linux-$arch" "$@"
done
python3 - <<'PY'
import hashlib, json, os, pathlib
manifest = json.loads(pathlib.Path("plugin.base.json").read_text())
tag = "v" + manifest["version"]
if os.getenv("GITHUB_REF_TYPE") == "tag" and os.environ["GITHUB_REF_NAME"] not in (tag, manifest["id"] + "-" + tag):
    raise SystemExit("Tag does not match plugin version")
manifest["artifacts"] = {}
for arch in ("arm64", "armv7", "amd64"):
    target = "linux-" + arch
    f = pathlib.Path("dist") / (manifest["id"] + "-" + target)
    data = f.read_bytes()
    if not 0 < len(data) <= 16 * 1024 * 1024:
        raise SystemExit("Invalid artifact size")
    manifest["artifacts"][target] = dict(file=f.name, size=len(data), sha256=hashlib.sha256(data).hexdigest())
pathlib.Path("dist/plugin.json").write_text(json.dumps(manifest, indent=2, ensure_ascii=False) + "\n")
PY
if [ -f bundle.json ]; then
    python3 "$packer"
fi
