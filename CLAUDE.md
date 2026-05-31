# UniEdge Agent — Project Context for Claude Code

**This file is the source of truth. When it conflicts with anything in `docs/`, this file wins.**

## What this is
Edge-native orchestrator for Unikraft unikernels. Single Go binary, MQTT-driven, runs on edge devices. Research prototype comparing orchestration overhead vs K3s.

Author: Naif Balbaid. Advisor: Dr. Yahya Osais. Course: MX619, KFUPM.

## Environment (verified on this EC2 — do not guess or assume)

- **Host:** AWS EC2 `t3.medium` (2 vCPU, 4 GB RAM, Ubuntu 24.04.4 LTS, kernel 6.17.0, x86_64)
- **Simulates:** 2GB-class edge device (e.g. Raspberry Pi 4 4GB). The extra 2GB on t3.medium is headroom for benchmarking, not part of the "edge device" footprint in the paper.
- **No KVM available.** QEMU runs in TCG software emulation. NEVER add `-enable-kvm` or `-cpu host`. Documented as a limitation; orchestration-overhead comparison vs K3s remains valid.
- **TCG CPU model:** use `-cpu qemu64,+pdpe1gb,+rdrand,+rdseed,-vmx,-svm` (same flags kraft uses). `+pdpe1gb` is REQUIRED — Unikraft's x86_64 paging init panics without 1 GiB pages, and `qemu64` defaults omit them. The other flags match kraft's reference config. This is NOT `-cpu host`; the CPU is still fully software-emulated.
- **Cgroup v2** confirmed. Use `memory.max` and `cpu.max`. NEVER use v1 syntax (`memory.limit_in_bytes`).
- **Cgroup root:** `/sys/fs/cgroup/uniedge/` (already chowned to `ubuntu`)
- **Go:** 1.22.4
- **Go module path:** `github.com/balbaidnaif/uniedge-agent` (verified — check `go.mod`)
- **Architecture (for implementation):** x86_64 only. Agent code is arch-agnostic; mention in paper.

## Verified working unikernel (use this, not `httpreply`)
- **App:** `unikraft.org/httpbingo:2.13.4` (go-httpbin, 33MB kernel)
- **Cached at:** `/home/ubuntu/uniedge-cache/httpbingo_v1.0` (use this absolute path)
- **Listens on:** port 8080 inside the VM
- **Command kraft uses:** `/bin/go-httpbin`
- **`httpreply` example is BROKEN** (`weak main() called`). Ignore any reference to it in older plan docs.

## Exact QEMU command that boots on this host

This is the authoritative template. Any VMM module must reproduce this shape:
qemu-system-x86_64 
-kernel /home/ubuntu/uniedge-cache/httpbingo_v1.0 
-append "/bin/go-httpbin" 
-cpu qemu64,+pdpe1gb,+rdrand,+rdseed,-vmx,-svm 
-m 64M 
-netdev user,id=net0,hostfwd=tcp::<HOST_PORT>-:8080 
-device virtio-net-pci,netdev=net0 
-serial stdio 
-nographic -nodefaults -no-reboot -vga none

Note: memory is **64M**, matching what kraft actually used for the verified boot. The architecture doc shows 32M in worked examples — that target is for future optimization, not Day 1.

`<HOST_PORT>` is allocated dynamically by the agent.

**Why `-cpu` and `-serial stdio` are mandatory:**
- Without `-cpu ...+pdpe1gb`, the unikernel panics in `libukplat_native` paging init (`1GiB pages not supported`). `qemu64`'s default feature set doesn't expose `pdpe1gb`. KVM hosts would inherit it via `-cpu host`, but TCG won't — so we enable it by feature flag (still fully emulated, still no host passthrough).
- Without `-serial stdio`, the kernel has no serial device to write to: `-nodefaults` suppresses the default serial, and `-nographic` alone can't bring it back. Without serial, `~/uniedge-logs/<instance_id>.log` is empty.

## Design decisions (locked)

- **Language:** Go. Target agent RSS: 7–11MB (aspirational, may land at 15–20MB which is still ~100× lighter than K3s).
- **Persistent store:** BoltDB at `~/uniedge-agent/uniedge.db`. Buckets: `functions`, `instances`, `policies`.
- **Instance ID format:** `{function_id}-{4-char-hex}` (e.g. `httpbingo-a3f2`). Retry on collision. Used as BoltDB key, cgroup dir name, log prefix, MQTT sub-topic.
- **Port allocation:** Dynamic, range 8080–9079. In-memory `sync.Mutex`-guarded allocator. On agent startup, reconcile by marking ports of running instances as allocated. Required for Day 4 scaling.
- **Image cache:** `~/uniedge-cache/`. Simple file-existence check. No eviction in v1.
- **Cgroup root:** `/sys/fs/cgroup/uniedge/<instance_id>/`.
- **Log dir:** `~/uniedge-logs/<instance_id>.log` (stdout+stderr of each QEMU process).

## K3s baseline (already recorded, do not re-run unless benchmark day)
- **K3s idle RSS:** ~1.66 GB (~1,704,176 KB) — 43% of t3.medium RAM just for orchestrator
- **Comparison container:** `sensor-function:v1.0`, imported into K3s containerd
- **Manifest:** `~/baseline-container/k3s-deploy.yaml` (32Mi mem limit, 500m CPU)
- **File:** `~/results/k3s_footprint.txt`
- **K3s is stopped by default.** Only restart for benchmark comparisons. Never run K3s and the agent concurrently during benchmarks.

## Benchmarking discipline
- All CSVs go to `~/results/`
- Header format: `iteration,<metric_name>_ms`
- Run UniEdge and K3s benchmarks sequentially, never concurrently
- Discard first ~10 iterations as warm-up
- Build time is NOT part of any comparison — only deploy/boot/scale/heal/recover times matter

## What NOT to do
- No `-enable-kvm` or `-cpu host` in any QEMU command
- No `httpreply` references — use `httpbingo`
- No `github.com/yourusername/...` — use `github.com/balbaidnaif/...`
- No cgroup v1 syntax
- No `qemu-system-aarch64` — we're on x86_64
- No relative paths in QEMU `-kernel` arg
- No concurrent agent + K3s during benchmarks
- No committing binaries, `uniedge.db`, `~/results/`, or `~/uniedge-cache/` contents

## Reference docs (read for architecture understanding, but CLAUDE.md overrides)
- `docs/architecture.md` — Hybrid E2C orchestrator architecture (3-tier, MQTT, edge autonomy)
- `docs/workflow.md` — End-to-end request flow (deploy, scale, heal, update)
- `docs/day1_brief.md` — Today's scoped task with checkpoint criteria

## How to collaborate
- Read `CLAUDE.md` and `docs/day1_brief.md` first, in that order.
- Build modules in the order specified in the brief.
- Run `go build` and `go test` after each module.
- Before deviating from decisions locked in this file, ask me.
- After each module, report the file created and any warnings encountered.
