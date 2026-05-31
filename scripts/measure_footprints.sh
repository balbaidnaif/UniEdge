#!/bin/bash
# Day 2 footprint measurement: UniEdge (agent + 1 QEMU + cgroup) vs K3s
# (k3s server + containerd-shim + 1 pod). Phases run sequentially, never
# concurrently, per CLAUDE.md ("never run K3s and the agent concurrently
# during benchmarks").
#
# Output:
#   ~/results/uniedge_footprint.txt  (Phase A)
#   ~/results/k3s_footprint.txt      (Phase B)
#
# Usage:
#   bash scripts/measure_footprints.sh           # both phases (Phase B needs sudo)
#   bash scripts/measure_footprints.sh uniedge   # Phase A only (no sudo)
#   bash scripts/measure_footprints.sh k3s       # Phase B only (sudo)
#
# Prerequisites:
#   - ./uniedge-agent built and `scripts/setcap.sh` applied
#   - ~/uniedge-cache/httpbingo_v1.0 present (per CLAUDE.md)
#   - ~/baseline-container/k3s-deploy.yaml present (Phase B only)

set -euo pipefail

cd "$(dirname "$0")/.."

PHASE="${1:-all}"
RESULTS_DIR="$HOME/results"
mkdir -p "$RESULTS_DIR"

phase_uniedge() {
    echo ">>> Phase A: UniEdge footprint"

    # Cleanup any prior state.
    pgrep -f "uniedge-agent run" | xargs -r kill -TERM 2>/dev/null || true
    sleep 1
    pgrep -f qemu-system-x86_64 | xargs -r kill -KILL 2>/dev/null || true
    sleep 0.5
    rmdir /sys/fs/cgroup/uniedge/httpbingo-* 2>/dev/null || true
    rm -f "$HOME/uniedge-agent/uniedge.db"
    : > /tmp/uniedge-daemon.log

    # Deploy via one-shot CLI; daemon then reconciles the running instance.
    ./uniedge-agent deploy --config test-deploy.json

    ./uniedge-agent run > /tmp/uniedge-daemon.log 2>&1 &
    DAEMON_PID=$!
    sleep 5

    QEMU_PID=$(pgrep -f qemu-system-x86_64 | head -1)
    if [[ -z "$QEMU_PID" ]]; then
        echo "error: no QEMU process found after daemon start" >&2
        kill -TERM "$DAEMON_PID" 2>/dev/null || true
        wait 2>/dev/null || true
        return 1
    fi

    AGENT_RSS=$(ps -o rss= -p "$DAEMON_PID" | tr -d ' ')
    QEMU_RSS=$(ps -o rss= -p "$QEMU_PID" | tr -d ' ')
    CG_DIR=$(ls -d /sys/fs/cgroup/uniedge/httpbingo-* 2>/dev/null | head -1 || true)
    if [[ -n "$CG_DIR" && -r "$CG_DIR/memory.current" ]]; then
        CG_CURRENT=$(cat "$CG_DIR/memory.current")
        CG_MAX=$(cat "$CG_DIR/memory.max")
    else
        CG_CURRENT="n/a"
        CG_MAX="n/a"
    fi
    TOTAL=$((AGENT_RSS + QEMU_RSS))

    {
        echo "=== UniEdge (1 instance) — $(date -Iseconds) ==="
        echo "Agent daemon RSS (KB): $AGENT_RSS"
        echo "QEMU RSS (KB):         $QEMU_RSS"
        echo "Cgroup memory.current (bytes): $CG_CURRENT"
        echo "Cgroup memory.max (bytes):     $CG_MAX"
        echo "Total RSS (KB):        $TOTAL"
        echo ""
    } | tee -a "$RESULTS_DIR/uniedge_footprint.txt"

    # Cleanup: SIGTERM daemon (graceful), QEMU survives, then teardown.
    kill -TERM "$DAEMON_PID" 2>/dev/null || true
    wait "$DAEMON_PID" 2>/dev/null || true
    ./uniedge-agent teardown --function httpbingo
}

phase_k3s() {
    echo ">>> Phase B: K3s footprint"

    if pgrep -f "uniedge-agent run" >/dev/null; then
        echo "error: uniedge-agent daemon is running; stop it before benchmarking K3s" >&2
        return 1
    fi
    if [[ ! -f "$HOME/baseline-container/k3s-deploy.yaml" ]]; then
        echo "error: ~/baseline-container/k3s-deploy.yaml not found" >&2
        return 1
    fi

    sudo systemctl start k3s
    sleep 30
    sudo k3s kubectl apply -f "$HOME/baseline-container/k3s-deploy.yaml"
    sleep 15

    K3S_PID=$(pgrep -f 'k3s server' | head -1 || true)
    K3S_RSS=$(ps -o rss= -p "${K3S_PID:-0}" 2>/dev/null | tr -d ' ' || echo "0")
    SHIM_RSS=$(ps -o rss= -C containerd-shim-runc-v2 2>/dev/null | awk 'NR>1 {s+=$1} END {print s+0}')
    POD_RSS=$(sudo k3s kubectl top pod --no-headers 2>/dev/null | awk '/sensor/ {print $3; exit}')
    POD_RSS="${POD_RSS:-N/A}"

    {
        echo "=== K3s + 1 pod — $(date -Iseconds) ==="
        echo "K3s server RSS (KB):           ${K3S_RSS:-0}"
        echo "containerd-shim RSS sum (KB):  ${SHIM_RSS:-0}"
        echo "Pod working-set:               $POD_RSS"
        echo ""
    } | tee -a "$RESULTS_DIR/k3s_footprint.txt"

    sudo k3s kubectl delete -f "$HOME/baseline-container/k3s-deploy.yaml"
    sudo systemctl stop k3s
}

case "$PHASE" in
    uniedge|a|A) phase_uniedge ;;
    k3s|b|B)     phase_k3s ;;
    all|both)    phase_uniedge; phase_k3s ;;
    *) echo "usage: $0 [uniedge|k3s|all]" >&2; exit 2 ;;
esac
