#!/bin/sh
# Bridge writes "method" first. Match only that literal prefix, never eval input.
set -eu
start=0
laps=0
while IFS= read -r request; do
    now=$(date +%s)
    state=running
    case "$request" in
        '{"method":"start"'*)
            if [ "$start" -eq 0 ]; then start=$now; fi
            message='Секундомер запущен.' ;;
        '{"method":"reset"'*)
            start=$now
            laps=0
            message='Отсчёт начат заново.' ;;
        '{"method":"lap"'*)
            laps=$((laps+1))
            message="Круг $laps. Прошло $((now-start)) секунд." ;;
        '{"method":"status"'*)
            message="Прошло $((now-start)) секунд. Кругов — $laps." ;;
        '{"method":"stop"'*)
            state=stopped
            message="Секундомер остановлен. Прошло $((now-start)) секунд." ;;
        *) exit 1 ;;
    esac
    printf '{"status":{"state":"%s","elapsed":%s,"laps":%s},"message":"%s"}\n' \
        "$state" "$((now-start))" "$laps" "$message"
    if [ "$state" = stopped ]; then exit 0; fi
done
