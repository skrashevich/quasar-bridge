#!/bin/sh
# No interpolation of untrusted input. The action is supplied separately.
IFS= read -r request || exit 1
case "$1" in
  hello) printf '%s\n' 'Привет! Рад тебя слышать.' ;;
  bye)   printf '%s\n' 'До встречи!' ;;
  *)     exit 1 ;;
esac
