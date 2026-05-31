#!/usr/bin/env bash
# Day 1 manual-deploy benchmark. 100 × raw QEMU boot → HTTP 200 → shutdown.
# Measures the VMM + unikernel boot floor — zero agent/orchestrator in the path.
# The agent-stack comparison comes on Day 3.
#
# Output: ~/results/manual_deploy.csv  (header + 100 rows)
# First ~10 rows are warmup; discard when computing summary statistics.

set -u
set -o pipefail

KERNEL=/home/ubuntu/uniedge-cache/httpbingo_v1.0
APPEND_CMD="/bin/go-httpbin"
MEM=64M
CPU="qemu64,+pdpe1gb,+rdrand,+rdseed,-vmx,-svm"
ITERATIONS=${ITERATIONS:-100}
BASE_PORT=${BASE_PORT:-18080}
PORT_RANGE=800   # cycle through 18080..18879 to avoid stale TIME_WAIT contention
READY_TIMEOUT_SEC=15
SHUTDOWN_GRACE_SEC=2

OUT="$HOME/results/manual_deploy.csv"

# --- preflight ---
if ! command -v qemu-system-x86_64 >/dev/null; then
    echo "ERROR: qemu-system-x86_64 not in PATH" >&2; exit 1
fi
if [ ! -r "$KERNEL" ]; then
    echo "ERROR: kernel not readable at $KERNEL" >&2; exit 1
fi
if pgrep qemu-system >/dev/null; then
    echo "ERROR: a qemu-system-* process is already running; benchmark aborted to avoid interference" >&2
    ps -ef | grep qemu-system | grep -v grep >&2
    exit 1
fi

mkdir -p "$(dirname "$OUT")"
echo "iteration,boot_ms" > "$OUT"
echo "writing to $OUT; $ITERATIONS iterations" >&2

trap 'echo; echo "interrupted; killing any live QEMU" >&2; pkill -KILL qemu-system-x86_64 2>/dev/null; exit 130' INT TERM

for i in $(seq 1 "$ITERATIONS"); do
    port=$((BASE_PORT + (i - 1) % PORT_RANGE))

    start_ns=$(date +%s%N)
    qemu-system-x86_64 \
        -kernel "$KERNEL" \
        -append "$APPEND_CMD" \
        -cpu "$CPU" \
        -m "$MEM" \
        -netdev "user,id=net0,hostfwd=tcp::${port}-:8080" \
        -device virtio-net-pci,netdev=net0 \
        -serial null \
        -nographic -nodefaults -no-reboot -vga none \
        >/dev/null 2>&1 &
    QEMU_PID=$!

    deadline_ns=$((start_ns + READY_TIMEOUT_SEC * 1000000000))
    boot_ms=-1
    while :; do
        now_ns=$(date +%s%N)
        if [ "$now_ns" -ge "$deadline_ns" ]; then break; fi
        if ! kill -0 "$QEMU_PID" 2>/dev/null; then
            # QEMU died before serving — record as failure
            break
        fi
        # --connect-timeout guards against hidden SYN-retransmit blocking
        if curl -sf -o /dev/null --connect-timeout 0.2 --max-time 0.3 "http://localhost:${port}/" 2>/dev/null; then
            end_ns=$(date +%s%N)
            boot_ms=$(( (end_ns - start_ns) / 1000000 ))
            break
        fi
        sleep 0.01
    done

    # Shutdown: SIGTERM, wait SHUTDOWN_GRACE_SEC, SIGKILL fallback
    kill -TERM "$QEMU_PID" 2>/dev/null || true
    waited=0
    while kill -0 "$QEMU_PID" 2>/dev/null && [ "$waited" -lt $((SHUTDOWN_GRACE_SEC * 10)) ]; do
        sleep 0.1
        waited=$((waited + 1))
    done
    if kill -0 "$QEMU_PID" 2>/dev/null; then
        kill -KILL "$QEMU_PID" 2>/dev/null || true
    fi
    wait "$QEMU_PID" 2>/dev/null || true

    echo "${i},${boot_ms}" >> "$OUT"
    if [ $((i % 10)) -eq 0 ] || [ "$i" -eq 1 ]; then
        echo "iter ${i}/${ITERATIONS} port=${port} boot_ms=${boot_ms}" >&2
    fi
done

lines=$(wc -l < "$OUT")
echo "done. wrote ${lines} lines to $OUT (expected $((ITERATIONS + 1)) including header)" >&2
