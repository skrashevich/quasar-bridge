#!/bin/sh
# Bridge supplies one action and a JSON line. No user text goes into arithmetic.
set -eu
umask 077
IFS= read -r request
n=0
if [ -f count ]; then
    IFS= read -r n < count
    case "$n" in
        ''|*[!0-9]*|0?*|???????*) exit 1 ;;
    esac
fi

case "$1" in
    add)    if [ "$n" -lt 999999 ]; then n=$((n+1)); fi ;;
    undo)   if [ "$n" -gt 0 ]; then n=$((n-1)); fi ;;
    value)  printf 'На счётчике %s.\n' "$n"; exit 0 ;;
    *)      exit 1 ;;
esac

# Bridge runs one action per installation at a time.
printf '%s\n' "$n" > count.tmp
mv -f count.tmp count
printf 'На счётчике %s.\n' "$n"
