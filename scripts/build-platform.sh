#!/bin/sh
# Build on a development machine. The target needs no Python or Go toolchain.
set -eu
umask 077
cd "$(dirname "$0")/.."
arch=${1:-arm64}
case "$arch" in
  arm64|amd64) target=linux-$arch ;;
  armv7) arch=arm; export GOARM=7; target=linux-armv7 ;;
  *) echo "usage: $0 [arm64|armv7|amd64]" >&2; exit 2 ;;
esac
out=dist/platform-$target
mkdir -p "$out/as09a"
export GOOS=linux GOARCH=$arch CGO_ENABLED=0
go build -trimpath -ldflags="-s -w" -o "$out/quasar-bridge" ./cmd/quasar-bridge
go build -trimpath -ldflags="-s -w" -o "$out/as09a/as09a" ./plugins/examples/as09a
cp config.platform.example.json LICENSE NOTICE THIRD_PARTY_NOTICES "$out/"
cp docs/platform-plugins.md "$out/README.md"
python3 - "$target" "$out/as09a" <<'PY'
import hashlib, json, pathlib, sys
target, path = sys.argv[1], pathlib.Path(sys.argv[2])
manifest = json.loads(pathlib.Path('plugins/examples/as09a/plugin.base.json').read_text())
artifact = (path / 'as09a').read_bytes()
manifest['artifacts'] = {target: dict(file='as09a', size=len(artifact), sha256=hashlib.sha256(artifact).hexdigest())}
def write(name, data):
    (path / name).write_text(json.dumps(data, ensure_ascii=False, indent=2) + '\n')
write('plugin.json', manifest)
write('install.json', dict(operation='install', id='as09a'))
write('configure.example.json', dict(operation='configure', id='as09a', autostart=True,
      settings=dict(token='', port=18090), platform=dict(endpoints=['speaker'], microphone=True)))
PY
printf '%s\n' "$out"
