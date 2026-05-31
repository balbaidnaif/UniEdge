#!/bin/bash
# Apply the file capabilities the agent needs to place QEMU into per-instance
# cgroup v2 directories under /sys/fs/cgroup/uniedge/.
#
# Why both caps:
#   - CAP_SYS_ADMIN: required for cgroup v2 management operations.
#   - CAP_DAC_OVERRIDE: the kernel's cgroup migration check ends in
#     inode_permission(MAY_WRITE) on the COMMON ANCESTOR's cgroup.procs.
#     The common ancestor of (the agent's user.slice cgroup) and
#     (uniedge/<id>) is the system root cgroup, whose cgroup.procs is
#     root-owned. CAP_DAC_OVERRIDE bypasses the DAC check there.
#
# File caps live on the inode, so this MUST be re-applied after every
# `go build` that produces a new binary file.
set -euo pipefail
BIN="${1:-./uniedge-agent}"
if [[ ! -x "$BIN" ]]; then
    echo "error: $BIN is not an executable file" >&2
    exit 1
fi
sudo setcap "cap_sys_admin,cap_dac_override+eip" "$BIN"
echo "applied:"
getcap "$BIN"
