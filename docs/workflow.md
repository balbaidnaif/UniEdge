# E2C Orchestration Workflow: Cloud to Edge

**Detailed End-to-End Deployment and Scaling Flow**

*Final — February 2026*

---

## Overview

This document traces the orchestration workflows from cloud to edge. It covers five flows: edge node registration, function deployment, local scaling, offloading, and self-healing. All communication between edge agents and the cloud uses MQTT via the Integration Layer. There is no direct communication between edge devices.

---

## Part 1: Edge Node Registration

Before any function can be deployed, edge devices must register with the system.

### Step 1 — Edge Agent Starts

The Edge Agent daemon launches on the edge device. It initializes the local persistent store (reading any previously saved state to resume operations if this is a restart), the VMM Interface (verifying QEMU/Firecracker availability and checking `/dev/kvm`), and connects to the MQTT broker in the cloud Integration Layer. It runs a hardware inventory by reading `/proc/cpuinfo`, `/proc/meminfo`, and `/sys/` entries to determine what the device can offer.

### Step 2 — Agent Publishes Announce Message

```
Topic:   edge/{node_id}/announce
QoS:     1 (at-least-once)
Payload: {
  "node_id": "edge-node-042",
  "architecture": "aarch64",
  "cpu_cores": 4,
  "ram_mb": 2048,
  "available_ram_mb": 1920,
  "capabilities": ["kvm", "sensor:temperature"],
  "vmm": ["qemu", "firecracker"],
  "agent_version": "0.3.1",
  "timestamp": "2026-02-21T10:00:00Z"
}
```

### Step 3 — Edge Node Watcher Detects the Announce

The Edge Node Watcher (Kubernetes Operator) in the Integration Layer subscribes to `edge/+/announce`. On receiving the message, it creates an `EdgeNode` CRD in the Kubernetes API and spawns a dedicated Virtual Kubelet instance for this edge node.

### Step 4 — Virtual Kubelet Registers as Kubernetes Node

The Virtual Kubelet registers a new node in Kubernetes with the device's capacity, architecture, and capabilities as labels. A taint (`e2c.io/unikernel-only: NoSchedule`) prevents standard container workloads from being scheduled on it. The Admission Webhook provides additional enforcement.

```
$ kubectl get nodes
NAME              STATUS   ROLES    AGE
cloud-worker-1    Ready    worker   30d
cloud-worker-2    Ready    worker   30d
edge-node-042     Ready    edge     10s
```

### Step 5 — SDF Registry Updates

The SDF Registry records the device's capabilities in IETF SDF format, making its properties available for capability-aware scheduling.

### Registration Complete

The edge device is now visible in Kubernetes and ready to receive deployments.

---

## Part 2: Function Deployment (Cloud → Edge)

### Phase A: Build and Publish

The developer compiles a Unikraft image via `kraft` CLI or CI/CD, producing an architecture-specific binary (~1MB). The image is pushed to the OCI-compatible registry with metadata annotations (architecture, minimum RAM, VMM compatibility, health endpoint).

### Phase B: Deployment Request

#### Step B1 — User Applies UnikernelFunction Manifest

```yaml
apiVersion: e2c.io/v1
kind: UnikernelFunction
metadata:
  name: sensor-aggregator
spec:
  image: oci://registry.e2c.io/functions/sensor-aggregator:v1.0
  runtime:
    vmm: qemu
    memory: 32Mi
    cpuMillis: 500
  placement:
    tier: edge
    nodeSelector:
      capability.sensor: temperature
      arch: aarch64
  scaling:
    minReplicas: 1
    maxReplicas: 10
    scaleToZero: false
    burstThreshold: 50
    cooldownSeconds: 60
  health:
    endpoint: /health
    intervalSeconds: 10
    failureThreshold: 3
```

```
$ kubectl apply -f sensor-aggregator.yaml
```

#### Step B2 — Continuum Scheduler Evaluates Placement

The Continuum Scheduler filters edge nodes by hard constraints (architecture, capabilities, sufficient resources), scores remaining candidates by soft preferences (proximity, available headroom), and selects the target node. It binds the UnikernelFunction to the selected node via the Kubernetes API.

Example evaluation:

```
Filter by hard constraints:
  edge-node-017: ✗ (x86, no temp sensor)
  edge-node-028: ✗ (aarch64, no temp sensor)
  edge-node-042: ✓ (aarch64, temp sensor, 1920MB available)
  edge-node-051: ✓ (aarch64, temp sensor, 1800MB available)

Score by soft preferences:
  edge-node-042: score 85 (more available RAM)
  edge-node-051: score 72

Decision: Deploy to edge-node-042
```

#### Step B3 — Virtual Kubelet Translates and Publishes

The Virtual Kubelet for edge-node-042 detects the binding via Kubernetes watch/informer. The Protocol Translator converts Kubernetes semantics into an edge deployment command and publishes it via MQTT.

```
Topic:   cloud/deploy/sensor-aggregator
QoS:     2 (exactly-once — critical command)
Payload: {
  "command": "deploy",
  "function_id": "sensor-aggregator",
  "target_node": "edge-node-042",
  "image": "oci://registry.e2c.io/functions/sensor-aggregator:v1.0",
  "config": {
    "vmm": "qemu",
    "memory_mb": 32,
    "cpu_millis": 500,
    "port": 8080
  },
  "scaling": {
    "min_replicas": 1,
    "max_replicas": 10,
    "scale_to_zero": false,
    "burst_threshold_rps": 50,
    "cooldown_seconds": 60
  },
  "health": {
    "endpoint": "/health",
    "interval_sec": 10,
    "failure_threshold": 3
  }
}
```

### Phase C: Edge Execution

#### Step C1 — Edge Agent Receives Command

The agent validates the command, records the deployment intent and scaling policy in the local persistent store, and checks local resources via the Local Scheduler. If sufficient, it proceeds to image acquisition. If insufficient, it reports `unschedulable` via MQTT — see Part 4.

#### Step C2 — Image Acquisition

The VMM Interface checks the Edge Cache:

- **Cache hit:** Image found locally. Verify checksum. Proceed to boot. (~5ms)
- **Cache miss with connectivity:** Pull from OCI registry (~1.2MB). Verify, store in cache, proceed. (~1–5s depending on network)
- **Cache miss without connectivity:** Mark deployment as `pending-image` in local store. Retry on reconnection.

#### Step C3 — VMM Boot

The VMM Interface constructs the VMM command (QEMU/Firecracker), creates a cgroup for resource isolation (memory limit, CPU quota), and starts the process. Unikraft boots in 3–40ms. Instance state is recorded in the local persistent store.

```
qemu-system-aarch64 \
  -kernel sensor-aggregator_v1.0.unikraft \
  -m 32M \
  -netdev user,id=net0,hostfwd=tcp::8080-:8080 \
  -device virtio-net-device,netdev=net0 \
  -nographic -nodefaults

cgroup: /sys/fs/cgroup/uniedge/sensor-agg-001/
  memory.max = 33554432 (32MB)
  cpu.max = 500000 1000000 (500m)
```

#### Step C4 — Health Check

The agent probes the configured health endpoint (`GET http://localhost:8080/health`). On success, the instance is marked `running` in the local store. On repeated failure (3 consecutive), the agent restarts the instance. After multiple restart failures, it marks the instance as `crash-loop` and reports via MQTT.

### Phase D: Status Reporting

#### Step D1 — Agent Reports via MQTT

```
Topic:   edge/edge-node-042/status
QoS:     1
Payload: {
  "node_id": "edge-node-042",
  "functions": [{
    "function_id": "sensor-aggregator",
    "instances": 1,
    "status": "running",
    "memory_used_mb": 12
  }],
  "node_resources": {
    "available_ram_mb": 1908
  }
}
```

#### Step D2 — Virtual Kubelet Updates Kubernetes

The Virtual Kubelet translates the MQTT status into Kubernetes API updates: Pod status, Node status, and UnikernelFunction CRD status.

```
$ kubectl get unikernelfunctions
NAME                READY   STATUS    NODE             AGE
sensor-aggregator   1/1     Running   edge-node-042    30s
```

### Deployment Complete

The function is running on the edge device. The cloud has full visibility. The agent will now autonomously scale and heal without further cloud involvement.

---

## Part 3: Local Scaling

Scaling is fully autonomous at the edge. The cloud is informed after the fact.

### Scale-Up Example

Traffic to `sensor-aggregator` on edge-node-042 spikes to 80 requests/sec. The burst threshold is 50 rps.

1. **Autoscaler detects:** Request rate (80 rps) exceeds threshold (50 rps).
2. **Autoscaler calculates:** `ceil(80/50) = 2` instances needed. Currently running 1. Need 1 more.
3. **Local Scheduler checks:** 32MB RAM required. 1908MB available. Sufficient.
4. **VMM Interface boots:** Image from Edge Cache (hit). QEMU starts with new cgroup. Unikraft boots in ~15ms. Health check passes.
5. **Local store updated:** replica count = 2.
6. **Result:** Two instances running on the same device, each in its own cgroup, on different ports.

```
edge-node-042
├── Edge Agent (~10MB)
├── sensor-aggregator instance-001 (32MB, port 8080)
└── sensor-aggregator instance-002 (32MB, port 8081)
```

7. **Cloud notification:** On next telemetry cycle (~10s), agent publishes `replicas: 2` via MQTT. Virtual Kubelet updates Kubernetes. The cloud did not participate in the decision.

Total scale-up time: ~20–50ms.

### Scale-Down Example

Traffic drops to 5 rps. After 60 seconds of sustained low traffic (cooldown period):

1. **Autoscaler detects:** 5 rps is within one instance's capacity.
2. **Autoscaler decides:** Scale to 1 (respecting `minReplicas: 1`).
3. **Agent tears down:** instance-002's VMM process is shut down. Cgroup removed. Resources reclaimed.
4. **Local store updated:** replica count = 1.
5. **Cloud notification:** Next telemetry cycle reports `replicas: 1`.

### Scaling During Cloud Disconnection

The autoscaler operates identically during disconnection. It has the scaling policy cached in the local persistent store, the image cached in the Edge Cache, local resource visibility, and the VMM. Scaling up and down continues without interruption. The only difference: the cloud does not see the replica count change until connectivity resumes and the agent publishes its current state.

---

## Part 4: Offloading (Cloud-Initiated)

Offloading occurs when an edge device cannot accommodate a workload. It is a cloud scheduling decision. All offloading flows require cloud connectivity — they cannot occur during disconnection.

### Scenario A: Deployment Rejected

The Continuum Scheduler selects edge-node-042 for `image-processor` (requires 512MB). The agent has only 200MB available.

1. **Agent receives** deploy command via MQTT.
2. **Local Scheduler:** Insufficient resources.
3. **Agent reports** via MQTT:
   ```
   Topic:   edge/edge-node-042/status
   Payload: {
     "function_id": "image-processor",
     "status": "unschedulable",
     "reason": "insufficient_memory",
     "required_mb": 512,
     "available_mb": 200
   }
   ```
4. **Virtual Kubelet** translates to Kubernetes: Pod status = Unschedulable.
5. **Continuum Scheduler** re-evaluates and selects edge-node-051 (800MB free).
6. **New deploy command** sent to edge-node-051 via MQTT. Standard deployment flow proceeds on that device independently.

### Scenario B: Scaling Beyond Local Capacity

Edge-node-042 is running `sensor-aggregator` at 5 replicas (160MB used). The autoscaler wants 8 replicas but only 10MB RAM remains.

1. **Autoscaler detects:** Need 8 instances but only resources for 5 locally.
2. **Agent continues running** 5 instances (max local capacity).
3. **Agent reports** via MQTT telemetry:
   ```
   Topic:   edge/edge-node-042/telemetry
   Payload: {
     "function_id": "sensor-aggregator",
     "current_replicas": 5,
     "desired_replicas": 8,
     "status": "at_capacity",
     "request_rate_rps": 400
   }
   ```
4. **Continuum Scheduler** deploys additional `sensor-aggregator` instances on other edge nodes with capacity.
5. **Each target node** receives its own independent deploy command and manages instances locally.

### Request Routing After Offloading

When the same function runs on multiple edge devices, directing traffic to the new instances is an application-level responsibility outside the orchestrator's scope. The orchestrator reports where instances are running. Routing options (MQTT shared subscriptions, DNS, external load balancer, source reconfiguration) are chosen based on the application's needs.

---

## Part 5: Rolling Update

When a new version of a function is published:

1. Developer pushes v2.0 to the OCI registry.
2. User updates the UnikernelFunction manifest: `image: .../sensor-aggregator:v2.0`
3. Continuum Scheduler and Virtual Kubelet publish an update command via MQTT to edge-node-042.
4. Edge Agent executes a rolling update:
   - Pull v2.0 image (or use Edge Cache if already cached).
   - Boot new instance with v2.0 on a new port.
   - Health check on new instance.
   - **If passes:** Drain traffic from v1.0 instance. Teardown v1.0 instance. Update local store. Report success via MQTT.
   - **If fails:** Teardown failed v2.0 instance. Keep v1.0 running. Report rollback via MQTT.
5. Total update time (success): ~50–100ms. Zero downtime.

---

## Part 6: Self-Healing

1. VMM process (running `sensor-aggregator` instance-001) exits unexpectedly.
2. Edge Agent detects process exit (~1ms via process monitor callback).
3. Agent updates local store: instance-001 status = `crashed`, increments restart counter.
4. Agent boots replacement from Edge Cache (~15ms). New cgroup created. Health check passes.
5. Agent updates local store: new instance status = `running`.
6. Total downtime: ~20–50ms.
7. Cloud informed on next MQTT telemetry cycle (~10s).
8. If restart count exceeds threshold (e.g., 5 within 10 minutes): mark as `crash-loop`, publish alert via MQTT, await cloud intervention.

---

## End-to-End Timeline Summary

| Phase | Typical Duration |
|-------|------------------|
| Node Registration (agent start → K8s node visible) | ~2–5 seconds |
| Build and Publish (compile → push to registry) | ~30s–5min (CI/CD) |
| Scheduling (kubectl apply → node selected) | ~100–500ms |
| Command Delivery (K8s → Virtual Kubelet → MQTT → Edge Agent) | ~100–300ms |
| Image Acquisition (cache hit / cache miss) | ~5ms / ~1–5s |
| VMM Boot (Unikraft) | ~3–40ms |
| Health Verification | ~10–50ms |
| Status visible in Kubernetes | next telemetry cycle (~10s) |
| **Total deployment (cache hit)** | **~500ms–2s** |
| **Local scale-up (cache hit)** | **~20–50ms** |
| **Self-healing (restart)** | **~20–50ms** |
| **Rolling update** | **~50–100ms** |

---

*End of Document*
