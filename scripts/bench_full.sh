#!/usr/bin/env bash
# bench_full.sh — UniEdge vs K3s evaluation across 5 criteria.
#
# Outputs to ~/results/full_eval/:
#   footprint_idle.csv     — system,rss_kb,timestamp_iso
#   footprint_instance.csv — system,iteration,rss_kb
#   deploy_latency.csv     — system,iteration,duration_ms,success_bool
#   density.csv            — system,n_replicas,system_used_mb,success_bool,notes
#   crash_detection.csv    — system,iteration,detection_ms,success_bool
#   summary.json           — aggregate stats
#   run.log                — full progress log
#
# Flags:
#   --dry-run         reduced iteration counts (validation only, ~10–15 min)
#   --resume          skip criteria whose CSVs already look complete
#   --criterion N     run only criterion N (1..5)
#
# Isolation invariant: K3s and the UniEdge daemon are NEVER running together.
# Every system stop is followed by a 10s settle and a pgrep verification.

set -euo pipefail

# ---------- paths ----------
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(dirname "$SCRIPT_DIR")"
AGENT_BIN="$PROJECT_DIR/uniedge-agent"
TEST_DEPLOY="$PROJECT_DIR/test-deploy.json"
K3S_MANIFEST="$HOME/baseline-container/k3s-deploy.yaml"
RESULTS_DIR="$HOME/results/full_eval"
RUN_LOG="$RESULTS_DIR/run.log"
DAEMON_LOG="/tmp/uniedge-bench-daemon.log"
CGROUP_ROOT="/sys/fs/cgroup/uniedge"
DB_PATH="$HOME/uniedge-agent/uniedge.db"
LOG_DIR="$HOME/uniedge-logs"

# ---------- configuration (no benchmark values hardcoded; only iter counts/timeouts) ----------
DEPLOY_LATENCY_ITERS=30
CRASH_DETECTION_ITERS=20      # reduced from 30 to keep total runtime ≤ 45 min
FOOTPRINT_INSTANCE_ITERS=5
DENSITY_UNIEDGE_NS=(1 5 10 20)
DENSITY_K3S_NS=(1 3 5)

K3S_SETTLE_SEC=60             # max wait for kubectl get nodes; polled
UNIEDGE_SETTLE_SEC=5          # daemon startup grace
ISOLATION_SLEEP_SEC=10        # mandatory post-stop settle
DEPLOY_TIMEOUT_SEC=30         # crit 3 readiness timeout
CRASH_TIMEOUT_SEC=10          # crit 5 detection timeout
DENSITY_TIMEOUT_SEC=120       # crit 4 wait-for-N-ready timeout
FOOTPRINT_STABILIZE_SEC=5     # post-Ready sleep before reading RSS / cgroup
DEPLOY_POLL_MS=100            # k3s deploy-latency poll resolution
CRASH_POLL_MS_UNIEDGE=50
CRASH_POLL_MS_K3S=100
DAEMON_STOP_TIMEOUT_SEC=15
K3S_STOP_TIMEOUT_SEC=60

DRY_RUN=0
RESUME=0
ONLY_CRITERION=""

# ---------- arg parsing ----------
while [[ $# -gt 0 ]]; do
    case "$1" in
        --dry-run)    DRY_RUN=1; shift ;;
        --resume)     RESUME=1; shift ;;
        --criterion)  ONLY_CRITERION="${2:-}"; shift 2 ;;
        -h|--help)
            sed -n '2,18p' "$0" | sed 's/^# *//; s/^#$//'
            exit 0 ;;
        *)
            echo "unknown flag: $1" >&2; exit 2 ;;
    esac
done

if [[ "$DRY_RUN" -eq 1 ]]; then
    DEPLOY_LATENCY_ITERS=3
    CRASH_DETECTION_ITERS=3
    FOOTPRINT_INSTANCE_ITERS=2
    DENSITY_UNIEDGE_NS=(1 2)
    DENSITY_K3S_NS=(1 2)
fi

if [[ -n "$ONLY_CRITERION" ]] && ! [[ "$ONLY_CRITERION" =~ ^[1-5]$ ]]; then
    echo "--criterion must be 1..5" >&2; exit 2
fi

mkdir -p "$RESULTS_DIR"

# ---------- logging ----------
log() {
    local msg="[$(date '+%Y-%m-%d %H:%M:%S')] $*"
    echo "$msg" >&2
    echo "$msg" >> "$RUN_LOG"
}

err() {
    local msg="[$(date '+%Y-%m-%d %H:%M:%S')] ERROR: $*"
    echo "$msg" >&2
    echo "$msg" >> "$RUN_LOG"
}

abort() {
    err "$@"
    exit 1
}

# ---------- preflight ----------
preflight() {
    [[ -x "$AGENT_BIN" ]] || abort "agent binary not found or not executable: $AGENT_BIN"
    [[ -r "$TEST_DEPLOY" ]] || abort "test-deploy.json not readable: $TEST_DEPLOY"
    [[ -r "$K3S_MANIFEST" ]] || abort "k3s manifest not readable: $K3S_MANIFEST"
    if ! getcap "$AGENT_BIN" 2>/dev/null | grep -q cap_sys_admin; then
        abort "agent binary lacks required capabilities; run: sudo bash $SCRIPT_DIR/setcap.sh"
    fi
    command -v qemu-system-x86_64 >/dev/null || abort "qemu-system-x86_64 not in PATH"
    command -v python3 >/dev/null || abort "python3 not in PATH"
    command -v free    >/dev/null || abort "free not in PATH"
    sudo -n true 2>/dev/null || abort "passwordless sudo not configured"
    if ! sudo -n systemctl cat k3s >/dev/null 2>&1; then
        abort "k3s service unit not present; install or check systemctl"
    fi
    if [[ ! -d "$CGROUP_ROOT" ]]; then
        log "creating cgroup root: $CGROUP_ROOT"
        sudo -n mkdir -p "$CGROUP_ROOT"
        sudo -n chown "$(whoami):$(whoami)" "$CGROUP_ROOT"
    fi
    log "preflight OK (dry_run=$DRY_RUN resume=$RESUME criterion=${ONLY_CRITERION:-all})"
    log "iters: deploy=$DEPLOY_LATENCY_ITERS crash=$CRASH_DETECTION_ITERS footprint=$FOOTPRINT_INSTANCE_ITERS"
    log "density: uniedge=[${DENSITY_UNIEDGE_NS[*]}] k3s=[${DENSITY_K3S_NS[*]}]"
}

# ---------- isolation primitives ----------
ensure_isolated() {
    local procs=""
    pgrep -f "k3s server"        >/dev/null 2>&1 && procs="$procs k3s"
    pgrep -f "uniedge-agent run" >/dev/null 2>&1 && procs="$procs uniedge-daemon"
    pgrep -f "qemu-system-x86_64" >/dev/null 2>&1 && procs="$procs qemu"
    [[ -z "$procs" ]] && return 0
    err "isolation violated; still running:$procs"
    return 1
}

stop_uniedge_daemon() {
    # $1 = "isolate" to apply 10s settle; "quick" to skip
    local mode="${1:-isolate}"
    if pgrep -f "uniedge-agent run" >/dev/null 2>&1; then
        pkill -TERM -f "uniedge-agent run" 2>/dev/null || true
        local deadline=$(($(date +%s) + DAEMON_STOP_TIMEOUT_SEC))
        while pgrep -f "uniedge-agent run" >/dev/null 2>&1; do
            if [[ $(date +%s) -ge $deadline ]]; then
                pkill -KILL -f "uniedge-agent run" 2>/dev/null || true
                break
            fi
            sleep 0.2
        done
    fi
    [[ "$mode" == "isolate" ]] && sleep "$ISOLATION_SLEEP_SEC"
    if pgrep -f "uniedge-agent run" >/dev/null 2>&1; then
        return 1
    fi
    return 0
}

stop_k3s_service() {
    local mode="${1:-isolate}"
    if pgrep -f "k3s server" >/dev/null 2>&1 || sudo -n systemctl is-active k3s >/dev/null 2>&1; then
        sudo -n systemctl stop k3s 2>/dev/null || true
        local deadline=$(($(date +%s) + K3S_STOP_TIMEOUT_SEC))
        while pgrep -f "k3s server" >/dev/null 2>&1; do
            [[ $(date +%s) -ge $deadline ]] && break
            sleep 0.5
        done
        # k3s leaves containerd-shims around briefly; give them a moment too
        local shim_deadline=$(($(date +%s) + 10))
        while pgrep -f "containerd-shim" >/dev/null 2>&1; do
            [[ $(date +%s) -ge $shim_deadline ]] && break
            sleep 0.3
        done
    fi
    [[ "$mode" == "isolate" ]] && sleep "$ISOLATION_SLEEP_SEC"
    if pgrep -f "k3s server" >/dev/null 2>&1; then
        return 1
    fi
    return 0
}

start_uniedge_daemon() {
    : > "$DAEMON_LOG"
    "$AGENT_BIN" run > "$DAEMON_LOG" 2>&1 &
    DAEMON_PID=$!
    sleep "$UNIEDGE_SETTLE_SEC"
    if ! kill -0 "$DAEMON_PID" 2>/dev/null; then
        return 1
    fi
    return 0
}

start_k3s_service() {
    sudo -n systemctl start k3s
    local deadline=$(($(date +%s) + K3S_SETTLE_SEC))
    while ! sudo -n k3s kubectl get nodes >/dev/null 2>&1; do
        if [[ $(date +%s) -ge $deadline ]]; then
            err "k3s API not responsive within ${K3S_SETTLE_SEC}s"
            return 1
        fi
        sleep 1
    done
    # Wait for node Ready=True
    local node_deadline=$(($(date +%s) + 30))
    while :; do
        local s=$(sudo -n k3s kubectl get node -o jsonpath='{.items[0].status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)
        [[ "$s" == "True" ]] && break
        [[ $(date +%s) -ge $node_deadline ]] && { err "k3s node not Ready within 30s"; return 1; }
        sleep 0.5
    done
    return 0
}

# ---------- per-system state cleanup (between iterations) ----------
clean_uniedge_state() {
    pkill -KILL -f qemu-system-x86_64 2>/dev/null || true
    # let kernel reap and drain cgroups
    local deadline=$(($(date +%s) + 5))
    while pgrep -f qemu-system-x86_64 >/dev/null 2>&1; do
        [[ $(date +%s) -ge $deadline ]] && break
        sleep 0.1
    done
    rm -f "$DB_PATH"
    rmdir "$CGROUP_ROOT"/httpbingo-* 2>/dev/null || true
    mkdir -p "$LOG_DIR"
    rm -f "$LOG_DIR"/*.log 2>/dev/null || true
}

clean_k3s_state() {
    sudo -n k3s kubectl delete -f "$K3S_MANIFEST" --ignore-not-found --wait=true --timeout=60s >/dev/null 2>&1 || true
    local deadline=$(($(date +%s) + 60))
    while sudo -n k3s kubectl get pods -l app=sensor-function -o name 2>/dev/null | grep -q .; do
        [[ $(date +%s) -ge $deadline ]] && break
        sleep 0.3
    done
}

# ---------- final cleanup trap ----------
final_cleanup() {
    log "final cleanup..."
    pkill -TERM -f "uniedge-agent run" 2>/dev/null || true
    sleep 1
    pkill -KILL -f "uniedge-agent run" 2>/dev/null || true
    pkill -KILL -f qemu-system-x86_64 2>/dev/null || true
    if pgrep -f "k3s server" >/dev/null 2>&1; then
        sudo -n k3s kubectl delete -f "$K3S_MANIFEST" --ignore-not-found >/dev/null 2>&1 || true
        sudo -n systemctl stop k3s 2>/dev/null || true
    fi
    rmdir "$CGROUP_ROOT"/httpbingo-* 2>/dev/null || true
}
trap final_cleanup EXIT

# ---------- helpers ----------
now_ns() { date +%s%N; }

uniedge_status_running_rows() {
    "$AGENT_BIN" status 2>/dev/null | awk 'NR>1 && $5=="running" {print $2,$3,$4}'
}

uniedge_running_count() {
    uniedge_status_running_rows | wc -l | tr -d ' '
}

wait_uniedge_n_running() {
    local target="$1" timeout_sec="$2"
    local deadline=$(($(date +%s) + timeout_sec))
    while :; do
        local cnt
        cnt=$(uniedge_running_count)
        [[ "$cnt" -ge "$target" ]] && return 0
        [[ $(date +%s) -ge $deadline ]] && return 1
        sleep 0.3
    done
}

k3s_pod_name_first() {
    sudo -n k3s kubectl get pod -l app=sensor-function \
        -o jsonpath='{.items[0].metadata.name}' 2>/dev/null
}

# Tight-poll for any pod with given label to hit Ready=True. Returns 0/1.
k3s_wait_label_ready_tight() {
    local label="$1" timeout_sec="$2" poll_ms="${3:-100}"
    local poll_sec
    poll_sec=$(awk -v ms="$poll_ms" 'BEGIN{printf "%.3f", ms/1000}')
    local deadline_ns=$(($(date +%s%N) + timeout_sec * 1000000000))
    while :; do
        local s
        s=$(sudo -n k3s kubectl get pod -l "$label" \
            -o jsonpath='{.items[0].status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)
        [[ "$s" == "True" ]] && return 0
        [[ $(date +%s%N) -ge $deadline_ns ]] && return 1
        sleep "$poll_sec"
    done
}

k3s_wait_replicas_ready() {
    local n="$1" timeout_sec="$2"
    local deadline=$(($(date +%s) + timeout_sec))
    while :; do
        local ready
        ready=$(sudo -n k3s kubectl get deployment sensor-function \
            -o jsonpath='{.status.readyReplicas}' 2>/dev/null)
        ready="${ready:-0}"
        [[ "$ready" -ge "$n" ]] && return 0
        [[ $(date +%s) -ge $deadline ]] && return 1
        sleep 0.3
    done
}

k3s_density_failure_reason() {
    # Best-effort classification when wait_replicas_ready times out.
    local oom_count
    oom_count=$(sudo -n k3s kubectl get events --field-selector reason=OOMKilling \
        --no-headers 2>/dev/null | wc -l | tr -d ' ')
    if [[ "$oom_count" -gt 0 ]]; then echo "OOM"; return; fi
    local pending
    pending=$(sudo -n k3s kubectl get pods -l app=sensor-function \
        -o jsonpath='{range .items[?(@.status.phase=="Pending")]}{.metadata.name}{"\n"}{end}' 2>/dev/null)
    if [[ -n "$pending" ]]; then echo "scheduling failed"; return; fi
    echo "timeout"
}

# ---------- criterion 1: idle footprint ----------
crit1_idle() {
    local out="$RESULTS_DIR/footprint_idle.csv"
    log "criterion 1/5: idle footprint"
    echo "system,rss_kb,timestamp_iso" > "$out"

    log "  uniedge: starting daemon"
    clean_uniedge_state
    if ! start_uniedge_daemon; then
        err "  uniedge daemon failed to start"
    else
        local rss ts
        rss=$(ps -o rss= -p "$DAEMON_PID" 2>/dev/null | tr -d ' ')
        ts=$(date -Iseconds)
        echo "uniedge,${rss:-0},$ts" >> "$out"
        log "  uniedge: pid=$DAEMON_PID rss=${rss}kb"
    fi
    stop_uniedge_daemon isolate || abort "uniedge daemon failed to stop"

    log "  k3s: starting (max ${K3S_SETTLE_SEC}s settle)"
    if ! start_k3s_service; then
        err "  k3s failed to start"
    else
        local k3s_pid rss ts
        k3s_pid=$(pgrep -f "k3s server" | head -1)
        rss=$(ps -o rss= -p "$k3s_pid" 2>/dev/null | tr -d ' ')
        ts=$(date -Iseconds)
        echo "k3s,${rss:-0},$ts" >> "$out"
        log "  k3s: pid=$k3s_pid rss=${rss}kb"
    fi
    stop_k3s_service isolate || abort "k3s failed to stop"
}

# ---------- criterion 2: per-instance footprint ----------
crit2_instance() {
    local out="$RESULTS_DIR/footprint_instance.csv"
    log "criterion 2/5: per-instance footprint"
    echo "system,iteration,rss_kb" > "$out"

    # UniEdge: deploy via CLI (no daemon needed for the cgroup measurement),
    # wait stabilize, read /sys/fs/cgroup/uniedge/<inst>/memory.current.
    local i
    for i in $(seq 1 "$FOOTPRINT_INSTANCE_ITERS"); do
        log "  uniedge iter $i/$FOOTPRINT_INSTANCE_ITERS"
        clean_uniedge_state
        if ! "$AGENT_BIN" deploy --config "$TEST_DEPLOY" >> "$RUN_LOG" 2>&1; then
            err "    deploy failed"
            echo "uniedge,$i,-1" >> "$out"
            continue
        fi
        sleep "$FOOTPRINT_STABILIZE_SEC"
        local inst_id
        inst_id=$(uniedge_status_running_rows | awk 'NR==1{print $1}')
        if [[ -z "$inst_id" ]]; then
            err "    no running instance after deploy"
            echo "uniedge,$i,-1" >> "$out"
        else
            local cg="$CGROUP_ROOT/$inst_id/memory.current"
            if [[ -r "$cg" ]]; then
                local bytes kb
                bytes=$(cat "$cg")
                kb=$((bytes / 1024))
                echo "uniedge,$i,$kb" >> "$out"
                log "    inst=$inst_id memory.current=${bytes}B (${kb}kb)"
            else
                err "    cgroup file unreadable: $cg"
                echo "uniedge,$i,-1" >> "$out"
            fi
        fi
        "$AGENT_BIN" teardown --function httpbingo >> "$RUN_LOG" 2>&1 || err "    teardown warning"
    done
    # No daemon was running; just verify quiesced before switching to k3s.
    pkill -KILL -f qemu-system-x86_64 2>/dev/null || true
    sleep "$ISOLATION_SLEEP_SEC"
    ensure_isolated || abort "crit 2: not isolated before k3s phase"

    for i in $(seq 1 "$FOOTPRINT_INSTANCE_ITERS"); do
        log "  k3s iter $i/$FOOTPRINT_INSTANCE_ITERS"
        if ! start_k3s_service; then
            err "    k3s failed to start"
            echo "k3s,$i,-1" >> "$out"
            stop_k3s_service isolate || true
            continue
        fi
        if ! sudo -n k3s kubectl apply -f "$K3S_MANIFEST" >> "$RUN_LOG" 2>&1; then
            err "    apply failed"
            echo "k3s,$i,-1" >> "$out"
            clean_k3s_state
            stop_k3s_service isolate || true
            continue
        fi
        if ! k3s_wait_label_ready_tight "app=sensor-function" 60 200; then
            err "    pod not Ready within 60s"
            echo "k3s,$i,-1" >> "$out"
            clean_k3s_state
            stop_k3s_service isolate || true
            continue
        fi
        sleep "$FOOTPRINT_STABILIZE_SEC"
        local pod kb
        pod=$(k3s_pod_name_first)
        kb=$(sudo -n k3s kubectl exec "$pod" -- grep -m1 ^VmRSS /proc/1/status 2>/dev/null | awk '{print $2}')
        if [[ -z "$kb" ]]; then
            err "    VmRSS read failed for pod=$pod"
            echo "k3s,$i,-1" >> "$out"
        else
            echo "k3s,$i,$kb" >> "$out"
            log "    pod=$pod VmRSS=${kb}kb"
        fi
        clean_k3s_state
        stop_k3s_service isolate || abort "    crit 2 k3s iter $i: failed to stop"
    done
}

# ---------- criterion 3: deploy latency ----------
crit3_deploy_latency() {
    local out="$RESULTS_DIR/deploy_latency.csv"
    log "criterion 3/5: deploy latency"
    echo "system,iteration,duration_ms,success_bool" > "$out"

    # UniEdge: deploy is one-shot (per day2_summary §6); no daemon required.
    local i
    for i in $(seq 1 "$DEPLOY_LATENCY_ITERS"); do
        log "  uniedge iter $i/$DEPLOY_LATENCY_ITERS"
        clean_uniedge_state
        local t0 t1 dur_ms exit_code success
        t0=$(now_ns)
        set +e
        "$AGENT_BIN" deploy --config "$TEST_DEPLOY" >> "$RUN_LOG" 2>&1
        exit_code=$?
        set -e
        t1=$(now_ns)
        dur_ms=$(( (t1 - t0) / 1000000 ))
        success=0
        if [[ "$exit_code" -eq 0 ]]; then
            local cnt
            cnt=$(uniedge_running_count)
            [[ "$cnt" -ge 1 ]] && success=1
        fi
        echo "uniedge,$i,$dur_ms,$success" >> "$out"
        log "    duration=${dur_ms}ms success=$success exit=$exit_code"
        "$AGENT_BIN" teardown --function httpbingo >> "$RUN_LOG" 2>&1 || true
        pkill -KILL -f qemu-system-x86_64 2>/dev/null || true
    done
    sleep "$ISOLATION_SLEEP_SEC"
    ensure_isolated || abort "crit 3: not isolated before k3s phase"

    log "  starting k3s for crit 3 batch (stays up across all iterations)"
    start_k3s_service || abort "k3s failed to start for crit 3"
    for i in $(seq 1 "$DEPLOY_LATENCY_ITERS"); do
        log "  k3s iter $i/$DEPLOY_LATENCY_ITERS"
        clean_k3s_state
        local t0 t1 dur_ms success applied
        success=0
        t0=$(now_ns)
        set +e
        sudo -n k3s kubectl apply -f "$K3S_MANIFEST" >> "$RUN_LOG" 2>&1
        applied=$?
        set -e
        if [[ "$applied" -eq 0 ]] && k3s_wait_label_ready_tight "app=sensor-function" "$DEPLOY_TIMEOUT_SEC" "$DEPLOY_POLL_MS"; then
            t1=$(now_ns)
            success=1
        else
            t1=$(now_ns)
        fi
        dur_ms=$(( (t1 - t0) / 1000000 ))
        echo "k3s,$i,$dur_ms,$success" >> "$out"
        log "    duration=${dur_ms}ms success=$success"
        clean_k3s_state
    done
    stop_k3s_service isolate || abort "k3s failed to stop after crit 3"
}

# ---------- criterion 4: density at scale ----------
crit4_density() {
    local out="$RESULTS_DIR/density.csv"
    log "criterion 4/5: density"
    echo "system,n_replicas,system_used_mb,success_bool,notes" > "$out"

    local n
    for n in "${DENSITY_UNIEDGE_NS[@]}"; do
        log "  uniedge N=$n"
        clean_uniedge_state
        local before after success notes i
        before=$(free -m | awk 'NR==2{print $3}')
        log "    before=${before}MB"
        success=1
        notes=""
        for i in $(seq 1 "$n"); do
            if ! "$AGENT_BIN" deploy --config "$TEST_DEPLOY" >> "$RUN_LOG" 2>&1; then
                success=0
                notes="agent error at i=$i"
                break
            fi
        done
        if [[ "$success" -eq 1 ]]; then
            if ! wait_uniedge_n_running "$n" "$DENSITY_TIMEOUT_SEC"; then
                success=0
                notes="timeout"
            fi
        fi
        after=$(free -m | awk 'NR==2{print $3}')
        echo "uniedge,$n,$after,$success,$notes" >> "$out"
        log "    after=${after}MB delta=$((after - before))MB success=$success notes='$notes'"
        "$AGENT_BIN" teardown --function httpbingo >> "$RUN_LOG" 2>&1 || true
        pkill -KILL -f qemu-system-x86_64 2>/dev/null || true
        sleep "$ISOLATION_SLEEP_SEC"
    done
    ensure_isolated || abort "crit 4: not isolated before k3s phase"

    for n in "${DENSITY_K3S_NS[@]}"; do
        log "  k3s N=$n"
        if ! start_k3s_service; then
            err "    k3s failed to start"
            echo "k3s,$n,0,0,start failed" >> "$out"
            stop_k3s_service isolate || true
            continue
        fi
        local before after success notes
        before=$(free -m | awk 'NR==2{print $3}')
        log "    before=${before}MB"
        success=1
        notes=""
        if ! sudo -n k3s kubectl apply -f "$K3S_MANIFEST" >> "$RUN_LOG" 2>&1; then
            success=0
            notes="apply failed"
        fi
        if [[ "$success" -eq 1 && "$n" -gt 1 ]]; then
            if ! sudo -n k3s kubectl scale deployment sensor-function --replicas="$n" >> "$RUN_LOG" 2>&1; then
                success=0
                notes="scale failed"
            fi
        fi
        if [[ "$success" -eq 1 ]]; then
            if ! k3s_wait_replicas_ready "$n" "$DENSITY_TIMEOUT_SEC"; then
                success=0
                notes="$(k3s_density_failure_reason)"
            fi
        fi
        after=$(free -m | awk 'NR==2{print $3}')
        echo "k3s,$n,$after,$success,$notes" >> "$out"
        log "    after=${after}MB delta=$((after - before))MB success=$success notes='$notes'"
        sudo -n k3s kubectl scale deployment sensor-function --replicas=0 >> "$RUN_LOG" 2>&1 || true
        clean_k3s_state
        stop_k3s_service isolate || abort "    crit 4 k3s N=$n: failed to stop"
    done
}

# ---------- criterion 5: crash detection latency ----------
crit5_crash_detection() {
    local out="$RESULTS_DIR/crash_detection.csv"
    log "criterion 5/5: crash detection"
    echo "system,iteration,detection_ms,success_bool" > "$out"

    local i
    for i in $(seq 1 "$CRASH_DETECTION_ITERS"); do
        log "  uniedge iter $i/$CRASH_DETECTION_ITERS"
        clean_uniedge_state
        if ! "$AGENT_BIN" deploy --config "$TEST_DEPLOY" >> "$RUN_LOG" 2>&1; then
            err "    deploy failed"
            echo "uniedge,$i,-1,0" >> "$out"
            continue
        fi
        local row inst_id pid
        row=$(uniedge_status_running_rows | head -1)
        inst_id=$(echo "$row" | awk '{print $1}')
        pid=$(echo "$row"     | awk '{print $2}')
        if [[ -z "$inst_id" || -z "$pid" ]]; then
            err "    cannot read instance/pid"
            echo "uniedge,$i,-1,0" >> "$out"
            pkill -KILL -f qemu-system-x86_64 2>/dev/null || true
            continue
        fi
        # Start daemon — it reconciles the running instance and starts watching the PID.
        if ! start_uniedge_daemon; then
            err "    daemon failed to start"
            echo "uniedge,$i,-1,0" >> "$out"
            pkill -KILL -f qemu-system-x86_64 2>/dev/null || true
            continue
        fi
        # Confirm watcher is live before timing.
        local watch_deadline=$(($(date +%s) + 10))
        while ! grep -q "watching $inst_id" "$DAEMON_LOG" 2>/dev/null; do
            [[ $(date +%s) -ge $watch_deadline ]] && break
            sleep 0.05
        done
        if ! grep -q "watching $inst_id" "$DAEMON_LOG" 2>/dev/null; then
            err "    daemon never started watching $inst_id"
            echo "uniedge,$i,-1,0" >> "$out"
            stop_uniedge_daemon quick || true
            pkill -KILL -f qemu-system-x86_64 2>/dev/null || true
            continue
        fi
        # T0 = instant before kill -9.
        local t0 t1 detection_ms success poll_sec elapsed_ms timeout_ms
        poll_sec=$(awk -v ms="$CRASH_POLL_MS_UNIEDGE" 'BEGIN{printf "%.3f", ms/1000}')
        timeout_ms=$((CRASH_TIMEOUT_SEC * 1000))
        t0=$(now_ns)
        kill -9 "$pid" 2>/dev/null || true
        detection_ms=-1
        success=0
        elapsed_ms=0
        while [[ "$elapsed_ms" -lt "$timeout_ms" ]]; do
            if grep -q "instance $inst_id .*exit detected" "$DAEMON_LOG" 2>/dev/null; then
                t1=$(now_ns)
                detection_ms=$(( (t1 - t0) / 1000000 ))
                success=1
                break
            fi
            sleep "$poll_sec"
            elapsed_ms=$(( ($(now_ns) - t0) / 1000000 ))
        done
        echo "uniedge,$i,$detection_ms,$success" >> "$out"
        log "    inst=$inst_id pid=$pid detection_ms=$detection_ms success=$success"
        stop_uniedge_daemon quick || true
        pkill -KILL -f qemu-system-x86_64 2>/dev/null || true
        rmdir "$CGROUP_ROOT/$inst_id" 2>/dev/null || true
    done
    sleep "$ISOLATION_SLEEP_SEC"
    ensure_isolated || abort "crit 5: not isolated before k3s phase"

    log "  starting k3s for crit 5 batch (stays up across all iterations)"
    start_k3s_service || abort "k3s failed to start for crit 5"
    for i in $(seq 1 "$CRASH_DETECTION_ITERS"); do
        log "  k3s iter $i/$CRASH_DETECTION_ITERS"
        clean_k3s_state
        if ! sudo -n k3s kubectl apply -f "$K3S_MANIFEST" >> "$RUN_LOG" 2>&1; then
            err "    apply failed"
            echo "k3s,$i,-1,0" >> "$out"
            continue
        fi
        if ! k3s_wait_label_ready_tight "app=sensor-function" 60 200; then
            err "    pod not Ready within 60s"
            echo "k3s,$i,-1,0" >> "$out"
            clean_k3s_state
            continue
        fi
        local pod cid cpid
        pod=$(k3s_pod_name_first)
        cid=$(sudo -n k3s crictl ps -q --name sensor 2>/dev/null | head -1)
        if [[ -z "$cid" ]]; then
            err "    no sensor container in crictl"
            echo "k3s,$i,-1,0" >> "$out"
            clean_k3s_state
            continue
        fi
        cpid=$(sudo -n k3s crictl inspect "$cid" 2>/dev/null \
            | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d["info"]["pid"])' 2>/dev/null)
        if [[ -z "$cpid" || ! "$cpid" =~ ^[0-9]+$ ]]; then
            err "    failed to parse container PID"
            echo "k3s,$i,-1,0" >> "$out"
            clean_k3s_state
            continue
        fi
        local t0 t1 detection_ms success poll_sec elapsed_ms timeout_ms
        poll_sec=$(awk -v ms="$CRASH_POLL_MS_K3S" 'BEGIN{printf "%.3f", ms/1000}')
        timeout_ms=$((CRASH_TIMEOUT_SEC * 1000))
        t0=$(now_ns)
        sudo -n kill -9 "$cpid" 2>/dev/null || true
        detection_ms=-1
        success=0
        elapsed_ms=0
        while [[ "$elapsed_ms" -lt "$timeout_ms" ]]; do
            local r
            r=$(sudo -n k3s kubectl get pod "$pod" \
                -o jsonpath='{.status.containerStatuses[0].ready}' 2>/dev/null)
            if [[ "$r" == "false" ]]; then
                t1=$(now_ns)
                detection_ms=$(( (t1 - t0) / 1000000 ))
                success=1
                break
            fi
            sleep "$poll_sec"
            elapsed_ms=$(( ($(now_ns) - t0) / 1000000 ))
        done
        echo "k3s,$i,$detection_ms,$success" >> "$out"
        log "    pod=$pod cpid=$cpid detection_ms=$detection_ms success=$success"
        clean_k3s_state
    done
    stop_k3s_service isolate || abort "k3s failed to stop after crit 5"
}

# ---------- summary.json ----------
compute_summary() {
    log "computing summary.json"
    UE_NS_STR="${DENSITY_UNIEDGE_NS[*]}"
    K3_NS_STR="${DENSITY_K3S_NS[*]}"
    export RESULTS_DIR DRY_RUN DEPLOY_LATENCY_ITERS CRASH_DETECTION_ITERS \
           FOOTPRINT_INSTANCE_ITERS UE_NS_STR K3_NS_STR \
           RUN_START_ISO WALL_SEC K3S_SETTLE_SEC UNIEDGE_SETTLE_SEC \
           ISOLATION_SLEEP_SEC CRASH_TIMEOUT_SEC DEPLOY_TIMEOUT_SEC
    python3 <<'PY'
import csv, json, statistics, os, platform, subprocess
from datetime import datetime, timezone
from pathlib import Path

d = Path(os.environ["RESULTS_DIR"])
dry_run = os.environ["DRY_RUN"] == "1"

def percentile(s, p):
    if not s: return None
    s = sorted(s)
    k = (p / 100) * (len(s) - 1)
    f = int(k); c = min(f + 1, len(s) - 1)
    if f == c: return float(s[f])
    return s[f] + (s[c] - s[f]) * (k - f)

def latency_stats(vals, total):
    if not vals:
        return {"n": 0, "success_rate": 0.0 if total == 0 else 0.0, "total_attempts": total}
    return {
        "n": len(vals),
        "total_attempts": total,
        "min_ms": min(vals),
        "p50_ms": round(percentile(vals, 50), 2),
        "mean_ms": round(statistics.mean(vals), 2),
        "p95_ms": round(percentile(vals, 95), 2),
        "p99_ms": round(percentile(vals, 99), 2),
        "max_ms": max(vals),
        "stddev_ms": round(statistics.stdev(vals), 2) if len(vals) > 1 else 0.0,
        "success_rate": round(len(vals) / total, 4) if total else 0.0,
    }

def footprint_stats(vals):
    if not vals: return {"n": 0}
    if len(vals) == 1:
        return {"n": 1, "rss_kb": vals[0]}
    return {
        "n": len(vals),
        "mean_kb": round(statistics.mean(vals), 2),
        "stddev_kb": round(statistics.stdev(vals), 2),
        "min_kb": min(vals),
        "max_kb": max(vals),
    }

def read_csv(name):
    p = d / name
    if not p.exists(): return []
    with p.open() as f:
        return list(csv.DictReader(f))

# 1. Idle footprint
idle = {}
for r in read_csv("footprint_idle.csv"):
    idle[r["system"]] = {"rss_kb": int(r["rss_kb"]), "timestamp_iso": r["timestamp_iso"]}

# 2. Per-instance footprint
inst = {"uniedge": [], "k3s": []}
for r in read_csv("footprint_instance.csv"):
    v = int(r["rss_kb"])
    if v >= 0:
        inst.setdefault(r["system"], []).append(v)
inst_summary = {sys_: footprint_stats(vals) for sys_, vals in inst.items()}

# 3. Deploy latency
deploy = {"uniedge": [], "k3s": []}
deploy_total = {"uniedge": 0, "k3s": 0}
for r in read_csv("deploy_latency.csv"):
    deploy_total[r["system"]] = deploy_total.get(r["system"], 0) + 1
    if r["success_bool"] == "1":
        deploy.setdefault(r["system"], []).append(int(r["duration_ms"]))
deploy_summary = {sys_: latency_stats(vals, deploy_total.get(sys_, 0)) for sys_, vals in deploy.items()}

# 4. Density
density = {"uniedge": {"results": []}, "k3s": {"results": []}}
for r in read_csv("density.csv"):
    density.setdefault(r["system"], {"results": []})["results"].append({
        "n": int(r["n_replicas"]),
        "system_used_mb": int(r["system_used_mb"]),
        "success": r["success_bool"] == "1",
        "notes": r["notes"],
    })
for sys_ in density:
    succs = [x["n"] for x in density[sys_]["results"] if x["success"]]
    density[sys_]["max_n_replicas_succeeded"] = max(succs) if succs else 0

# 5. Crash detection
crash = {"uniedge": [], "k3s": []}
crash_total = {"uniedge": 0, "k3s": 0}
for r in read_csv("crash_detection.csv"):
    crash_total[r["system"]] = crash_total.get(r["system"], 0) + 1
    if r["success_bool"] == "1":
        crash.setdefault(r["system"], []).append(int(r["detection_ms"]))
crash_summary = {sys_: latency_stats(vals, crash_total.get(sys_, 0)) for sys_, vals in crash.items()}
crash_summary["methodology"] = (
    "T0 = instant kill -9 was issued (date +%s%N). "
    f"T1_uniedge = first appearance of substring 'exit detected' for the killed instance ID in {os.environ.get('DAEMON_LOG', '/tmp/uniedge-bench-daemon.log')} (poll {os.environ.get('CRASH_POLL_MS_UNIEDGE','50')}ms). "
    "T1_k3s = first poll where 'kubectl get pod $POD -o jsonpath={.status.containerStatuses[0].ready}' returns 'false' (poll 100ms). "
    f"Both timeouts: {os.environ['CRASH_TIMEOUT_SEC']}s. "
    "K3s manifest is unmodified (replicas=1, no restartPolicy override) — measurement captures the kubelet's transition of containerStatuses[0].ready, not the deployment controller's restart action."
)

# Host info (real, read at summary time)
mem_total = 0
try:
    with open("/proc/meminfo") as f:
        for line in f:
            if line.startswith("MemTotal:"):
                mem_total = int(line.split()[1]) // 1024
                break
except Exception:
    pass

cpu_model = ""
try:
    with open("/proc/cpuinfo") as f:
        for line in f:
            if line.startswith("model name"):
                cpu_model = line.split(":", 1)[1].strip()
                break
except Exception:
    pass

cpu_count = 0
try:
    cpu_count = int(subprocess.check_output(["nproc"], text=True).strip())
except Exception:
    pass

summary = {
    "run_started_iso": os.environ["RUN_START_ISO"],
    "run_ended_iso":   datetime.now(timezone.utc).astimezone().isoformat(timespec="seconds"),
    "wall_clock_sec":  int(os.environ["WALL_SEC"]),
    "host": {
        "kernel": platform.release(),
        "cpu_model": cpu_model,
        "cpu_count": cpu_count,
        "mem_total_mb": mem_total,
        "kvm_available": os.path.exists("/dev/kvm"),
    },
    "criteria": {
        "footprint_idle":     idle,
        "footprint_instance": inst_summary,
        "deploy_latency":     deploy_summary,
        "density":            density,
        "crash_detection":    crash_summary,
    },
    "config": {
        "deploy_latency_iterations":     int(os.environ["DEPLOY_LATENCY_ITERS"]),
        "crash_detection_iterations":    int(os.environ["CRASH_DETECTION_ITERS"]),
        "footprint_instance_iterations": int(os.environ["FOOTPRINT_INSTANCE_ITERS"]),
        "density_uniedge_replicas":      [int(x) for x in os.environ["UE_NS_STR"].split()],
        "density_k3s_replicas":          [int(x) for x in os.environ["K3_NS_STR"].split()],
        "k3s_settle_sec":                int(os.environ["K3S_SETTLE_SEC"]),
        "uniedge_settle_sec":            int(os.environ["UNIEDGE_SETTLE_SEC"]),
        "isolation_sleep_sec":           int(os.environ["ISOLATION_SLEEP_SEC"]),
        "deploy_timeout_sec":            int(os.environ["DEPLOY_TIMEOUT_SEC"]),
        "crash_timeout_sec":             int(os.environ["CRASH_TIMEOUT_SEC"]),
        "dry_run":                       dry_run,
    },
}

with (d / "summary.json").open("w") as f:
    json.dump(summary, f, indent=2)
PY
}

# ---------- main ----------
should_run() {
    local n="$1" csv="$2" min_rows="$3"
    if [[ -n "$ONLY_CRITERION" && "$ONLY_CRITERION" != "$n" ]]; then
        return 1
    fi
    if [[ "$RESUME" -eq 1 && -s "$csv" ]]; then
        local rows=$(($(wc -l < "$csv") - 1))
        if [[ "$rows" -ge "$min_rows" ]]; then
            log "skipping criterion $n (resume): $csv already has $rows rows"
            return 1
        fi
    fi
    return 0
}

main() {
    preflight
    RUN_START_ISO=$(date -Iseconds)
    local run_start_epoch=$(date +%s)
    log "============ benchmark start: $RUN_START_ISO (dry_run=$DRY_RUN) ============"

    log "initial isolation: stopping any running k3s/uniedge"
    stop_uniedge_daemon isolate || abort "initial uniedge cleanup failed"
    stop_k3s_service     isolate || abort "initial k3s cleanup failed"
    ensure_isolated || abort "systems not isolated at startup"

    if should_run 1 "$RESULTS_DIR/footprint_idle.csv" 2; then
        crit1_idle
    fi
    if should_run 2 "$RESULTS_DIR/footprint_instance.csv" $((FOOTPRINT_INSTANCE_ITERS * 2)); then
        crit2_instance
    fi
    if should_run 3 "$RESULTS_DIR/deploy_latency.csv" $((DEPLOY_LATENCY_ITERS * 2)); then
        crit3_deploy_latency
    fi
    if should_run 4 "$RESULTS_DIR/density.csv" $((${#DENSITY_UNIEDGE_NS[@]} + ${#DENSITY_K3S_NS[@]})); then
        crit4_density
    fi
    if should_run 5 "$RESULTS_DIR/crash_detection.csv" $((CRASH_DETECTION_ITERS * 2)); then
        crit5_crash_detection
    fi

    WALL_SEC=$(($(date +%s) - run_start_epoch))
    export RUN_START_ISO WALL_SEC DAEMON_LOG CRASH_POLL_MS_UNIEDGE
    compute_summary
    log "============ benchmark complete in ${WALL_SEC}s ============"
}

main "$@"
