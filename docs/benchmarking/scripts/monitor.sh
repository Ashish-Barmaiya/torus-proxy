#!/usr/bin/env bash

set -Eeuo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

source "${SCRIPT_DIR}/common.sh"

usage() {
    echo "Usage:"
    echo "  monitor.sh start <run-directory>"
    echo "  monitor.sh stop"
    exit 1
}

[[ $# -ge 1 ]] || usage

ACTION="$1"

PID_FILE="${TORUS_MONITOR_PID_FILE:-${XDG_RUNTIME_DIR:-/tmp}/torus-monitor-${UID}-${PPID}.pids}"

start_monitors() {

    [[ $# -ge 1 ]] || die "Run directory required."

    local RUN_DIR="$1"

    ensure_directory "${RUN_DIR}"

    local scenario="${2:-}"
    : > "${PID_FILE}"

    log_info "Starting monitoring..."

    pidstat -durh -C '^torus$' 1 > "${RUN_DIR}/pidstat.txt" &
    echo $! >> "${PID_FILE}"

    vmstat -y 1 > "${RUN_DIR}/vmstat.txt" &
    echo $! >> "${PID_FILE}"

    ss -tanp > "${RUN_DIR}/ss.txt" &
    echo $! >> "${PID_FILE}"

    if [[ -n "$scenario" && "$(scenario_value "$scenario" .monitoring.perf)" == true ]]; then
        local pid
        pid="$(pgrep -x torus)" || die "Torus process missing"
        [[ "$pid" =~ ^[0-9]+$ ]] || die "Expected a single Torus process"
        perf stat -o "${RUN_DIR}/perf.txt" -p "$pid" &
        echo $! >> "${PID_FILE}"
    fi

    log_success "Monitoring started."
}

stop_monitors() {

    [[ -s "${PID_FILE}" ]] || return 0

    log_info "Stopping monitoring..."

    while read -r pid; do
        kill -TERM "${pid}" 2>/dev/null || true
        wait "${pid}" 2>/dev/null || true
    done < "${PID_FILE}"

    if [[ -n "${TORUS_MONITOR_PID_FILE:-}" ]]; then
        : > "${PID_FILE}"
    else
        rm -f "${PID_FILE}"
    fi

    log_success "Monitoring stopped."
}

case "${ACTION}" in

    start)

        [[ $# -eq 2 || $# -eq 3 ]] || usage
        start_monitors "$2" "${3:-}"
        ;;

    stop)

        stop_monitors
        ;;

    *)

        usage
        ;;

esac
