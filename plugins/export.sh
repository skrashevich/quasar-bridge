#!/bin/sh
# Copy a standalone example or a collection without build outputs or local state.
set -eu
if [ "$#" -ne 2 ]; then
    echo "usage: sh plugins/export.sh EXAMPLE|collection NEW_DIRECTORY" >&2
    exit 1
fi
root=$(CDPATH='' cd "$(dirname "$0")" && pwd)

copy_plugin() {
    case "$1" in
        sh|go) src="$root/template/$1" ;;
        counter|station-status|shopping-list|yt-music|soundcloud|stopwatch) src="$root/examples/$1" ;;
        *) echo "unknown example: $1" >&2; exit 1 ;;
    esac
    dest=$2
    mkdir -- "$dest"
    if [ -f "$src/plugin.base.json" ]; then
        cp "$src"/*.go "$src/plugin.base.json" "$root/template/go/build.sh" "$root/template/go/.gitignore" "$dest/"
        if [ -f "$src/bundle.json" ]; then
            cp "$root/template/go/bundle.py" "$src/bundle.json" "$dest/"
            for file in "$src/prepare.py" "$src"/*.patch; do
                if [ -f "$file" ]; then cp "$file" "$dest/"; fi
            done
            if [ -d "$src/resources" ]; then cp -R "$src/resources" "$dest/"; fi
        fi
        if [ "$3" = standalone ]; then
            mkdir -p "$dest/.github/workflows"
            cp "$root/template/go/release.yml" "$dest/.github/workflows/"
        fi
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
}

if [ "$1" = collection ]; then
    mkdir -- "$2"
    mkdir -p "$2/plugins" "$2/.github/workflows"
    cp "$root/template/collection/release.yml" "$2/.github/workflows/"
    cp "$root/template/collection/build.py" "$root/template/collection/README.md" "$2/"
    printf '/dist/\n' > "$2/.gitignore"
    for example in counter station-status shopping-list yt-music soundcloud stopwatch; do
        copy_plugin "$example" "$2/plugins/$example" collection
    done
else
    copy_plugin "$1" "$2" standalone
fi
