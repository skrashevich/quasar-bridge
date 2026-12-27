#!/bin/sh
set -eu
IFS= read -r request
export LC_ALL=C

case "$1" in
    disk)
        # Inspect the filesystem containing the plugin's data directory.
        if free=$(df -Pk . 2>/dev/null | awk 'NR == 2 && $4 ~ /^[0-9]+$/ { printf "%.0f", int($4/1024) }') && [ -n "$free" ]; then
            printf 'В разделе данных свободно %s мегабайт.\n' "$free"
        else
            printf 'Не удалось узнать свободное место.\n'
        fi ;;
    uptime)
        if [ -r /proc/uptime ] && IFS=' ' read -r seconds rest < /proc/uptime; then
            minutes=$((${seconds%%.*}/60))
            printf 'После включения прошло часов — %s, минут — %s.\n' "$((minutes/60))" "$((minutes%60))"
        else
            printf 'Время работы недоступно.\n'
        fi ;;
    memory)
        if [ -r /proc/meminfo ] && free=$(awk '$1 == "MemAvailable:" { print int($2/1024) }' /proc/meminfo) && [ -n "$free" ]; then
            printf 'Доступно оперативной памяти — %s мегабайт.\n' "$free"
        else
            printf 'Сведения о памяти недоступны.\n'
        fi ;;
    *) exit 1 ;;
esac
