#!/bin/sh
# Copy a standalone example without build outputs, git history or local state.
set -eu
if [ "$#" -ne 2 ]; then
    echo "usage: sh plugins/export.sh EXAMPLE NEW_DIRECTORY" >&2
    exit 1
fi
root=$(CDPATH='' cd "$(dirname "$0")" && pwd)
case "$1" in
    sh|go) src="$root/template/$1" ;;
    counter|station-status|shopping-list|yt-music) src="$root/examples/$1" ;;
    *) echo "unknown example: $1" >&2; exit 1 ;;
esac
dest=$2
mkdir -- "$dest"
if [ -f "$src/plugin.base.json" ]; then
    cp "$src"/*.go "$src/plugin.base.json" "$root/template/go/build.sh" "$root/template/go/.gitignore" "$dest/"
    mkdir -p "$dest/.github/workflows"
    cp "$root/template/go/release.yml" "$dest/.github/workflows/"
else
    cp "$src"/*.sh "$src/plugin.json" "$dest/"
    printf '*.sh text eol=lf\n' > "$dest/.gitattributes"
fi
for file in LICENSE NOTICE; do
    if [ -f "$src/$file" ]; then
        cp "$src/$file" "$dest/"
    else
        cp "$root/../$file" "$dest/"
    fi
done
if [ -f "$src/README.md" ]; then
    cp "$src/README.md" "$dest/"
fi
