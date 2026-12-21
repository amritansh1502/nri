#!/bin/bash
# Prints the current CPU quota (cpu.max) of a running container inside a kind
# node. Usage: ./check-cpu.sh <container-name> [node]
#
# Example:
#   ./check-cpu.sh target nri-control-plane
#
# cpu.max format: "<quota> <period>", e.g. "200000 100000" = 2 CPUs,
# "max 100000" = unlimited.

set -euo pipefail

CTR_NAME="${1:?usage: check-cpu.sh <container-name> [node]}"
NODE="${2:-nri-control-plane}"

# The remote script is single-quoted so nothing is expanded locally.
# The container name is passed as $1 to the remote bash.
docker exec "$NODE" bash -ec '
  CID=$(crictl ps --name "$1" -q | head -1)
  if [ -z "$CID" ]; then
    echo "no running container named $1"
    exit 1
  fi
  PID=$(crictl inspect "$CID" -o go-template --template "{{.status.pid}}")
  CG=$(grep -o "/kubepods.*" /proc/$PID/cgroup | tail -1)
  echo "$1 ($CID): $(cat /sys/fs/cgroup$CG/cpu.max)"
' check-cpu "$CTR_NAME"
