#!/usr/bin/env bash

set -Eeuo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

source "${SCRIPT_DIR}/common.sh"

usage() {
    echo "Usage:"
    echo "  collect.sh <scenario> <dataset-directory>"
    exit 1
}

[[ $# -eq 2 ]] || usage

SCENARIO="$1"
DATASET_DIR="$2"

require_scenario "${SCENARIO}"
require_directory "${DATASET_DIR}"

log_info "Collecting benchmark metadata..."

json_string() {
    jq -n --arg value "$1" '$value'
}

cat > "${DATASET_DIR}/metadata.json" <<EOF
{
  "benchmark": {
    "id": $(json_string "$(benchmark_id "${SCENARIO}")"),
    "title": $(json_string "$(benchmark_title "${SCENARIO}")"),
    "protocol": $(json_string "$(benchmark_protocol "${SCENARIO}")"),
    "url": $(json_string "$(benchmark_url "${SCENARIO}")"),
    "threads": $(benchmark_threads "${SCENARIO}"),
    "connections": $(benchmark_connections "${SCENARIO}"),
    "duration": $(json_string "$(benchmark_duration "${SCENARIO}")"),
    "warmup": $(json_string "$(benchmark_warmup "${SCENARIO}")"),
    "iterations": $(benchmark_iterations "${SCENARIO}")
  },

  "environment": {
    "hardware_profile": $(json_string "$(hardware_profile "${SCENARIO}")"),
    "environment_profile": $(json_string "$(environment_profile "${SCENARIO}")"),
    "software_profile": $(json_string "$(software_profile "${SCENARIO}")"),
    "methodology_version": $(json_string "$(methodology_version "${SCENARIO}")")
  },

  "system": {
    "timestamp": $(json_string "$(timestamp)"),
    "hostname": $(json_string "$(hostname_name)"),
    "os": $(json_string "$(os_name)"),
    "kernel": $(json_string "$(kernel_version)"),
    "cpu": $(json_string "$(cpu_model)"),
    "logical_cpus": $(logical_cpus),
    "memory": $(json_string "$(memory_total)")
  },

  "git": {
    "branch": $(json_string "$(git_branch)"),
    "commit": $(json_string "$(git_commit)"),
    "dirty": $(git_dirty && echo true || echo false)
  },

  "tools": {
    "go": $(json_string "$(tool_version go)"),
    "wrk": $(json_string "$(tool_version wrk)"),
    "vegeta": $(json_string "$(tool_version vegeta)"),
    "perf": $(json_string "$(tool_version perf)"),
    "pidstat": $(json_string "$(tool_version pidstat)"),
    "vmstat": $(json_string "$(tool_version vmstat)"),
    "jq": $(json_string "$(tool_version jq)"),
    "yq": $(json_string "$(tool_version yq)")
  }
}
EOF

jq -e . "${DATASET_DIR}/metadata.json" >/dev/null
log_success "Metadata written."

echo
echo "Metadata:"
echo "  ${DATASET_DIR}/metadata.json"
