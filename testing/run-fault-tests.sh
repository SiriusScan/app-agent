#!/usr/bin/env bash
# Fault-injection tests: real server and agent processes, a real RabbitMQ and a real Valkey.
#
#   testing/run-fault-tests.sh [--pair current|old-agent|old-server] [go test arguments, e.g. -run TestReconnect]
#
# --pair current     agent and server from this checkout (default)
# --pair old-agent   agent from the old checkout, server from this one
# --pair old-server  server from the old checkout, agent from this one
#
# The old checkout is FAULT_OLD_CHECKOUT, or a copy of origin/main when that is not set.
# A copy of this checkout without .git needs FAULT_OLD_CHECKOUT.
# FAULT_AGENT_CHECKOUT, FAULT_SERVER_CHECKOUT   build a binary from another checkout
# FAULT_AGENT_BIN, FAULT_SERVER_BIN             use a finished binary (no goroutine counts)
# FAULT_ARTIFACTS     keep the logs of every scenario in this folder
# FAULT_RACE=1        build both binaries with the race detector
# FAULT_CONTAINER_PREFIX, FAULT_RABBITMQ_IMAGE, FAULT_VALKEY_IMAGE
# Durations (Go syntax) are listed at the top of internal/faulttest/lab_test.go,
# e.g. FAULT_DOWNTIME=125s for the recorded reconnect run.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
pair=current
if [[ "${1:-}" == --pair ]]; then
  pair=${2:?--pair needs a value}
  shift 2
fi

prefix=${FAULT_CONTAINER_PREFIX:-sirius-agent-faults}-$$
rabbit=$prefix-rabbitmq
valkey=$prefix-valkey
# Short path: unix socket names are limited to about 100 characters.
work=$(mktemp -d /tmp/sirius-faults.XXXXXX)

cleanup() {
  status=$?
  trap - EXIT INT TERM
  docker rm -f -v "$rabbit" "$valkey" >/dev/null 2>&1 || true
  rm -rf "$work"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

old_checkout() {
  if [[ -z "${FAULT_OLD_CHECKOUT:-}" ]]; then
    if ! git -C "$root" rev-parse -q --verify 'origin/main^{commit}' >/dev/null 2>&1; then
      echo "origin/main is not available here; set FAULT_OLD_CHECKOUT to a checkout of the old version" >&2
      exit 2
    fi
    FAULT_OLD_CHECKOUT=$work/old
    mkdir "$FAULT_OLD_CHECKOUT"
    git -C "$root" archive origin/main | tar -x -C "$FAULT_OLD_CHECKOUT"
  fi
}

# The tests run in their package folder, so a relative path would end up there.
if [[ -n "${FAULT_ARTIFACTS:-}" ]]; then
  mkdir -p "$FAULT_ARTIFACTS"
  FAULT_ARTIFACTS=$(cd "$FAULT_ARTIFACTS" && pwd)
  export FAULT_ARTIFACTS
fi

agent_checkout=${FAULT_AGENT_CHECKOUT:-$root}
server_checkout=${FAULT_SERVER_CHECKOUT:-$root}
case $pair in
  current) ;;
  old-agent) old_checkout; agent_checkout=$FAULT_OLD_CHECKOUT; export FAULT_OLD_AGENT=1 ;;
  old-server) old_checkout; server_checkout=$FAULT_OLD_CHECKOUT; export FAULT_OLD_SERVER=1 ;;
  *) echo "unknown pair: $pair" >&2; exit 2 ;;
esac

# build <checkout> <package folder> <output>
build() {
  local checkout
  checkout=$(cd "$1" && pwd)
  echo "building $2 from $checkout"
  printf '{"Replace":{"%s/%s/zz_faultprobe.go":"%s/internal/faulttest/probe/probe.go.txt"}}' \
    "$checkout" "$2" "$root" >"$work/overlay.json"
  (cd "$checkout" && go build ${FAULT_RACE:+-race} -overlay "$work/overlay.json" -o "$3" "./$2")
}

if [[ -z "${FAULT_AGENT_BIN:-}" ]]; then
  build "$agent_checkout" cmd/sirius-agent "$work/sirius-agent"
  export FAULT_AGENT_BIN=$work/sirius-agent
fi
if [[ -z "${FAULT_SERVER_BIN:-}" ]]; then
  build "$server_checkout" cmd/server "$work/server"
  export FAULT_SERVER_BIN=$work/server
fi

# The host port must survive a container restart, so it cannot be left to Docker.
# start <name> <container port> <image> [command...]   sets $port
start() {
  local name=$1 inner=$2
  shift 2
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    port=$((20000 + RANDOM % 25000))
    if docker run -d --name "$name" --memory 1g -p "127.0.0.1:$port:$inner" "$@" >/dev/null 2>"$work/docker.err"; then
      return
    fi
    docker rm -f -v "$name" >/dev/null 2>&1 || true
  done
  cat "$work/docker.err" >&2
  return 1
}

for image in "${FAULT_RABBITMQ_IMAGE:=rabbitmq:3}" "${FAULT_VALKEY_IMAGE:=valkey/valkey}"; do
  docker image inspect "$image" >/dev/null 2>&1 || docker pull -q "$image" >/dev/null
done
start "$rabbit" 5672 "$FAULT_RABBITMQ_IMAGE"
export FAULT_RABBITMQ_CONTAINER=$rabbit FAULT_RABBITMQ_URL="amqp://guest:guest@127.0.0.1:$port/"
# Valkey saves once when it is stopped. Saving on every write stalls it for seconds on a busy disk.
start "$valkey" 6379 "$FAULT_VALKEY_IMAGE" valkey-server --appendonly no --save 3600 1
export FAULT_VALKEY_CONTAINER=$valkey FAULT_VALKEY_ADDR="127.0.0.1:$port"

export FAULT_WORK=$work
cd "$root"
go test -tags faults -count=1 -v -timeout "${FAULT_TIMEOUT:-90m}" "$@" ./internal/faulttest/
