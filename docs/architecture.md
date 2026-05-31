# Hybrid E2C Orchestrator for Unikernel Function Deployments

**Edge-Native Orchestration with Kubernetes Cloud Integration**

*Architecture Document — February 2026 (Final)*

---

## Table of Contents

1. [Executive Summary](#1-executive-summary)
2. [Architecture Overview](#2-architecture-overview)
3. [Tier 1: Edge Orchestration Plane](#3-tier-1-edge-orchestration-plane)
4. [Tier 2: Integration Layer](#4-tier-2-integration-layer)
5. [Tier 3: Cloud Control Plane](#5-tier-3-cloud-control-plane)
6. [Communication Architecture](#6-communication-architecture)
7. [Unikernel Lifecycle Management](#7-unikernel-lifecycle-management)
8. [Local Scaling](#8-local-scaling)
9. [Offloading](#9-offloading)
10. [Edge Autonomy and Resilience](#10-edge-autonomy-and-resilience)
11. [Comparison: Hybrid vs. Pure Kubernetes](#11-comparison-hybrid-vs-pure-kubernetes)
12. [Lessons from Reference Papers](#12-lessons-from-reference-papers)
13. [Scope and Boundaries](#13-scope-and-boundaries)
14. [Future Extensibility](#14-future-extensibility)

---

## 1. Executive Summary

This document presents the architecture for a hybrid Edge-to-Cloud (E2C) orchestrator specialized for deploying and managing unikernel-based functions across the computing continuum. Existing orchestration tools like Kubernetes are designed for stable, homogeneous cloud environments and are unsuitable for the heterogeneous, resource-constrained, and intermittently connected nature of edge computing infrastructure.

The proposed solution separates concerns into three tiers: a lightweight Edge Orchestration Plane that runs natively on edge devices (~7–11MB RAM in Go, ~3–5MB in Rust), an Integration Layer in the cloud that bridges edge and Kubernetes using the Virtual Kubelet pattern and an MQTT broker, and a Cloud Control Plane that leverages standard Kubernetes for cloud workloads and unified visibility.

Communication between edge and cloud uses MQTT v5 with IETF Semantic Definition Format (SDF) for semantic interoperability. Each edge agent maintains a local persistent store for state that survives restarts and disconnection, enabling autonomous operation.

The orchestrator handles deployment, scaling, monitoring, healing, and teardown of unikernel functions. Scaling up and down is fully autonomous at the edge — the cloud sets the scaling policy, the edge enforces it locally. Cross-node placement decisions (including offloading when a device lacks resources) are the cloud's responsibility via the Continuum Scheduler. Request routing to function instances is an application-level concern outside the orchestrator's scope.

The architecture follows a hub-and-spoke model: the cloud is the coordination hub, edge agents are independent spokes, and MQTT is the connection. Each edge agent operates autonomously on its local device and communicates only with the cloud through the MQTT broker. There is no direct communication between edge devices.

---

## 2. Architecture Overview

### 2.1 Design Philosophy

- **Edge-Native, Cloud-Integrated:** The edge orchestrator is designed from first principles for edge constraints — not adapted from cloud tooling. Kubernetes integration is additive, not foundational.
- **Edge Autonomy with Centralized Intent Propagation:** The cloud expresses intent ("run this function on this node with these constraints"). The edge autonomously fulfills that intent, including scaling and self-healing, without requiring ongoing centralized coordination. Initial deployment and cross-node placement are centralized. Local execution, scaling, monitoring, and healing are autonomous.
- **Minimal Footprint:** The edge agent targets 7–11MB RAM (Go) or 3–5MB (Rust) — an order of magnitude lighter than K3s — so it does not dwarf the unikernels it manages.
- **Unikernel-First Lifecycle:** The entire lifecycle (build, deploy, boot, monitor, scale, teardown) is designed around unikernel semantics (VMM interaction, diskless images, single-address-space), not container semantics.
- **Hub-and-Spoke Communication:** Edge agents communicate exclusively with the cloud Integration Layer via MQTT. There is no edge-to-edge communication. Each agent is an isolated, autonomous unit.

### 2.2 Three-Tier Architecture

| Tier | Name | Location | Primary Role |
|------|------|----------|--------------|
| 1 | Edge Orchestration Plane | Each edge device | Lightweight unikernel lifecycle management, local scaling, autonomous operation |
| 2 | Integration Layer | Cloud (alongside K8s) | MQTT broker, translation between edge-native and Kubernetes semantics via Virtual Kubelet |
| 3 | Cloud Control Plane | Kubernetes cluster (any cloud) | Cloud workload management, unified visibility, cross-node scheduling |

### 2.3 Data Flow

```
┌─────────────────────────────────────────────────────┐
│  TIER 3 — CLOUD CONTROL PLANE (Kubernetes)          │
│  K8s API Server │ etcd │ Continuum Scheduler │ CRDs │
│  Observability Stack │ Unikernel Image Registry     │
└──────────────────────┬──────────────────────────────┘
                       │ K8s API (gRPC/REST)
┌──────────────────────┴──────────────────────────────┐
│  TIER 2 — INTEGRATION LAYER (Cloud)                 │
│  MQTT Broker │ Virtual Kubelet(s) │ Edge Node        │
│  Watcher (Operator) │ Protocol Translator │          │
│  SDF Registry                                       │
└──────────────────────┬──────────────────────────────┘
                       │ MQTT v5 + SDF (TLS)
         ┌─────────────┼─────────────┐
         │             │             │
         ▼             ▼             ▼
┌──────────────┐┌──────────────┐┌──────────────┐
│ TIER 1       ││ TIER 1       ││ TIER 1       │
│ Edge Agent   ││ Edge Agent   ││ Edge Agent   │
│ Local Store  ││ Local Store  ││ Local Store  │
│ VMM Interface││ VMM Interface││ VMM Interface│
│ Autoscaler   ││ Autoscaler   ││ Autoscaler   │
│ ┌──────────┐ ││ ┌──────────┐ ││ ┌──────────┐ │
│ │Unikraft  │ ││ │Unikraft  │ ││ │Unikraft  │ │
│ │instances │ ││ │instances │ ││ │instances │ │
│ └──────────┘ ││ └──────────┘ ││ └──────────┘ │
│ Edge Node 1  ││ Edge Node 2  ││ Edge Node N  │
└──────────────┘└──────────────┘└──────────────┘
```

---

## 3. Tier 1: Edge Orchestration Plane

The Edge Orchestration Plane runs directly on each edge device as a single lightweight daemon and provides unikernel lifecycle management without depending on cloud connectivity for local operations.

### 3.1 Edge Agent (UniEdge Agent)

A lightweight daemon written in Go or Rust that manages the local unikernel lifecycle: pulling images, invoking the VMM (QEMU/Firecracker for Unikraft), monitoring health, and enforcing resource limits. The agent communicates exclusively through an MQTT client — it has no HTTP server and no direct communication with other edge devices. Target footprint: 7–11MB RAM (Go) or 3–5MB (Rust) as a single binary.

| Component | Go Estimate | Rust Estimate | Notes |
|-----------|-------------|---------------|-------|
| Runtime / base binary | 5–7MB | 1–2MB | Go GC + goroutine stacks; Rust has no runtime |
| MQTT client | 0.5–1MB | 0.2–0.5MB | Eclipse Paho or equivalent |
| Local persistent store | 0.5–1MB | 0.3–0.5MB | Embedded KV store (BoltDB / sled) |
| VMM Interface | 0.5MB | 0.3MB | Thin wrapper, does not embed VMM |
| Local Scheduler | 0.3MB | 0.2MB | Constraint-satisfaction over local state |
| Autoscaler | 0.3MB | 0.2MB | Event-driven monitoring loop |
| Health check client | 0.2MB | 0.1MB | Simple HTTP polling of local instances |
| Hardware inventory | negligible | negligible | One-time read of /proc and /sys |
| **Total** | **~7–11MB** | **~3–5MB** | |

### 3.2 Local Scheduler

Makes autonomous scheduling decisions for workloads on the local device using a constraint-satisfaction model that considers local CPU, RAM, and device capabilities. When local resources are insufficient for a deployment or scale-up, the agent reports this via MQTT telemetry — the cloud handles cross-node placement.

### 3.3 Local Persistent Store

An embedded key-value store (BoltDB in Go, sled in Rust) that persists state to disk. It stores deployed function state, replica counts, scaling policies (cached from cloud), deployment manifests, health status, restart counts, and queued telemetry. The store ensures the agent can resume operations after a crash or reboot — it reads the store to know what functions should be running and what policies apply, then reconciles with the actual VMM process state.

This is a single-writer local store, not a distributed data structure. The agent is the sole reader and writer. The cloud receives state through MQTT telemetry, not by reading this store.

### 3.4 VMM Interface

An abstraction layer over the Virtual Machine Monitor that supports Unikraft images via QEMU/KVM or Firecracker. It handles image caching (Edge Cache), boot, shutdown, snapshotting, and resource isolation through cgroups and namespaces for the VMM process.

**Edge Cache:** A local directory on the device's filesystem storing previously pulled Unikraft images. On deployment, the cache is checked before pulling from the registry. Images are retained after teardown for future use and evicted under storage pressure using least-recently-used policy.

### 3.5 MQTT Communication Module

A lightweight publish/subscribe client (~0.5–1MB, e.g., Eclipse Paho) for all communication between the edge agent and the Integration Layer. It carries deployment commands (cloud → edge), status and telemetry (edge → cloud), and is the agent's only communication interface.

### 3.6 Autoscaler

An event-driven scaling engine that monitors local request rates and resource utilization, and scales unikernel function instances up or down on the local device. It enforces scaling policies received from the cloud during initial deployment (min/max replicas, burst threshold, scale-to-zero settings). Scaling decisions are fully autonomous — the cloud is informed after the fact via telemetry. When the autoscaler determines that scaling beyond local capacity is needed, it reports this through MQTT; the cloud handles cross-node placement. See Section 8 for detailed mechanics.

---

## 4. Tier 2: Integration Layer

The Integration Layer runs in the cloud alongside the Kubernetes cluster. It hosts the MQTT broker and resolves the paradigm mismatch between edge-native orchestration and Kubernetes.

### 4.1 MQTT Broker

A production-grade MQTT v5 broker (e.g., EMQX, VerneMQ). This is the central communication hub for all edge-to-cloud traffic. All edge agents connect to this broker. All orchestration commands, telemetry, and status flow through it. Deployed as a Kubernetes StatefulSet for high availability.

### 4.2 Unikernel Virtual Kubelet

Adapted from the Virtual Kubelet pattern validated by the FITA framework. Each edge node is registered as a virtual node in the Kubernetes cluster. The Virtual Kubelet translates Kubernetes Pod lifecycle events into unikernel orchestration commands published over MQTT, and reports edge node status, resource capacity, and function health back to Kubernetes. Approximate footprint: 50–100MB per instance.

### 4.3 Edge Node Watcher (Operator)

A Kubernetes Operator that monitors MQTT announce and unregister topics. It automatically creates and destroys Virtual Kubelet instances as edge nodes join or leave the network, and maintains CRD objects (EdgeNode, UnikernelFunction, EdgeCluster) in the Kubernetes API.

### 4.4 Protocol Translator

Converts between Kubernetes-native semantics (Pods, Deployments, Services) and edge-native semantics (unikernel functions, VMM commands). Embedded within the Virtual Kubelet logic.

### 4.5 SDF Registry

Maintains semantic definitions (IETF SDF format) of edge device capabilities, sensor types, and unikernel function interfaces. Used by the Continuum Scheduler for capability-aware placement decisions. Inspired by NextGenGW's approach to abstracting device heterogeneity.

---

## 5. Tier 3: Cloud Control Plane

Standard Kubernetes extended with custom resources and scheduling capabilities for cross-continuum awareness.

### 5.1 Custom Resource Definitions

- **UnikernelFunction:** Defines a unikernel workload (image, resource requirements, placement constraints, scaling policy)
- **EdgeNode:** Represents an edge device's capabilities, status, and available resources
- **ContinuumDeployment:** Spans edge and cloud with placement rules for each tier
- **EdgeCluster:** Groups of edge nodes forming a logical cluster

### 5.2 Continuum Scheduler Extension

A custom Kubernetes scheduler plugin that evaluates where workloads should run across the continuum. It filters edge nodes by hard constraints (architecture, capabilities, resource availability), scores by soft preferences (proximity, available headroom), and binds functions to target nodes. It also handles cross-node placement when an edge device reports insufficient capacity — see Section 9.

### 5.3 Observability Stack

Prometheus and Grafana for unified monitoring. Edge agents push metrics over MQTT; the Integration Layer converts to Prometheus-compatible endpoints. Single dashboard for cloud containers and edge unikernels.

### 5.4 Unikernel Image Registry

OCI-compatible registry storing pre-built Unikraft images. Supports multi-architecture images for heterogeneous edge hardware (x86, ARM/aarch64). Edge agents pull from here, caching images locally in the Edge Cache.

### 5.5 Admission Webhook

A ValidatingAdmissionWebhook that ensures only UnikernelFunction workloads (originating from the orchestrator's controller) are scheduled on edge nodes. Edge nodes are tainted with `e2c.io/unikernel-only: NoSchedule`, and only the Virtual Kubelet controller injects the matching toleration. The webhook provides an additional enforcement layer.

---

## 6. Communication Architecture

MQTT v5 is the sole communication protocol between edge agents and the cloud. There is no direct communication between edge devices. The architecture follows a hub-and-spoke model: the MQTT broker in the cloud is the hub, each edge agent is an independent spoke.

### 6.1 Communication Layers

| Layer | Protocol | Purpose |
|-------|----------|---------|
| Edge → Cloud | MQTT v5, QoS 1 | Telemetry, status, node announce, capacity reports |
| Cloud → Edge | MQTT v5, QoS 2 | Deployment commands, policy updates |
| Cloud internal | K8s API (gRPC/REST) | Virtual Kubelet and Operator interactions with Kubernetes API |

### 6.2 Topic Structure (SDF-aligned)

```
edge/{node_id}/announce          # Node registration
edge/{node_id}/unregister        # Node deregistration
edge/{node_id}/status            # Health and function status
edge/{node_id}/telemetry         # Metrics (CPU, memory, request rates, replica counts)
cloud/deploy/{function_id}       # Deployment commands (cloud → edge)
cloud/policy/{node_id}           # Scaling policy updates
cloud/schedule/{node_id}         # Scheduling decisions
```

### 6.3 Why MQTT

- **Lightweight clients:** <1MB RAM, critical for edge agents running alongside sub-10MB unikernel workloads
- **Pub/sub decoupling:** Edge nodes connect only to the broker, not to each other or to Kubernetes directly
- **Built-in QoS:** QoS 1 (at-least-once) for telemetry; QoS 2 (exactly-once) for critical deployment commands
- **MQTT v5 features:** Response topics, shared subscriptions, and message expiry enable request/reply patterns
- **Proven at scale:** Millions of concurrent connections per broker
- **Validated by references:** NextGenGW demonstrates SDF integration with MQTT; FITA validates MQTT as an effective bridge between Kubernetes and constrained devices

---

## 7. Unikernel Lifecycle Management

The orchestrator manages the following lifecycle stages:

| Stage | Location | Description |
|-------|----------|-------------|
| **Build** | Cloud CI/CD | Unikraft images compiled via `kraft` CLI; architecture-specific images stored in OCI registry with metadata |
| **Distribute** | Registry → Edge Cache | ~1MB images pulled on first deployment and cached locally for future use |
| **Schedule** | Continuum Scheduler (cloud) | Evaluates node constraints and selects target edge device |
| **Deploy** | Virtual Kubelet → MQTT → Edge Agent | Command delivered via MQTT; agent validates, reserves resources, acquires image |
| **Boot** | Edge Agent → VMM | VMM invoked with Unikraft image; 3–40ms boot; cgroup isolation applied |
| **Monitor** | Edge Agent → MQTT → Cloud | Continuous VM health checks; metrics published via MQTT telemetry |
| **Scale** | Edge Agent (local, autonomous) | Event-driven scaling within the device; cloud informed after the fact |
| **Update** | Cloud → MQTT → Edge Agent | Rolling update: boot new version, health check, drain old instance, teardown |
| **Teardown** | Edge Agent | VMM process shutdown; resources reclaimed; local store updated |

---

## 8. Local Scaling

Scaling is fully autonomous at the edge. The cloud defines the policy; the edge enforces it.

### 8.1 How It Works

During initial deployment, the cloud delivers a scaling policy to the Edge Agent via MQTT:

```
scaling_policy: {
  min_replicas: 1,
  max_replicas: 10,
  scale_to_zero: false,
  burst_threshold_rps: 50,
  cooldown_seconds: 60
}
```

The agent caches this policy in the local persistent store. From this point, the autoscaler operates independently.

**Scale-up:** The autoscaler monitors the incoming request rate to locally running function instances. When the rate exceeds the burst threshold (e.g., 80 rps against a 50 rps threshold), it calculates the needed instances (`ceil(80/50) = 2`), verifies local resources are available via the Local Scheduler, and boots additional unikernel instances on the same device. Each new instance is a separate VMM process with its own cgroup isolation, listening on a different port. The agent distributes incoming requests across local instances. Total scale-up time: ~20–50ms (cache hit).

**Scale-down:** When the request rate drops below the threshold for the configured cooldown period, the autoscaler tears down excess instances, respecting `min_replicas`. Resources are reclaimed immediately.

**Cloud notification:** After any scaling event, the agent publishes the new replica count via MQTT telemetry on the next cycle (~10s). The Virtual Kubelet translates this into Kubernetes status updates. The cloud sees the change but did not participate in the decision.

### 8.2 Multiple Replicas on One Device

Scaling creates multiple unikernel VM instances on the same device:

```
edge-node-042 (2GB RAM)
├── Edge Agent (PID 1001, ~10MB)
├── sensor-aggregator instance-001 (PID 14523, 32MB, port 8080)
├── sensor-aggregator instance-002 (PID 14587, 32MB, port 8081)
└── sensor-aggregator instance-003 (PID 14601, 32MB, port 8082)
```

This is viable because unikernel instances are small. At 32MB each, 10 instances use 320MB — 16% of a 2GB device.

### 8.3 When Local Scaling Is Insufficient

If the autoscaler determines more instances are needed but local resources are exhausted, the agent reports its capacity status through MQTT telemetry. The cloud handles cross-node placement — see Section 9.

---

## 9. Offloading

Offloading occurs when an edge device cannot accommodate a deployment or scale beyond its local capacity. It is a cloud-level scheduling decision.

### 9.1 Offloading During Deployment

The Continuum Scheduler selects a target edge node. If the Edge Agent determines it lacks resources, it reports via MQTT:

```
Topic:   edge/{node_id}/status
Payload: {
  "function_id": "image-processor",
  "status": "unschedulable",
  "reason": "insufficient_memory",
  "required_mb": 512,
  "available_mb": 200
}
```

The Virtual Kubelet translates this into a Kubernetes Pod status (Unschedulable). The Continuum Scheduler re-evaluates and selects a different edge node, or places the function in the cloud.

### 9.2 Offloading During Scaling

The autoscaler needs more instances but local resources are exhausted. The agent continues running at maximum local capacity and reports via telemetry:

```
Topic:   edge/{node_id}/telemetry
Payload: {
  "function_id": "sensor-aggregator",
  "current_replicas": 5,
  "desired_replicas": 8,
  "status": "at_capacity",
  "request_rate_rps": 400
}
```

The Continuum Scheduler deploys additional instances of the same function on other edge nodes that have capacity. Each target node receives its own independent deployment command.

### 9.3 Request Routing After Offloading

When a function runs on multiple edge devices, directing traffic to the new instances is an application-level concern outside the orchestrator's scope. Options include reconfiguring traffic sources, DNS-based routing, external load balancers, or MQTT shared subscriptions for IoT workloads. See Section 13.

---

## 10. Edge Autonomy and Resilience

Edge nodes operate independently when disconnected from the cloud.

**What works during disconnection:**

- **Autonomous scaling:** The autoscaler continues enforcing the cached scaling policy, scaling up and down based on local demand.
- **Local self-healing:** Crashed unikernel instances are detected (VMM process exit) and restarted in 3–40ms.
- **Policy enforcement:** Scaling policies, deployment manifests, and configuration cached in the local persistent store remain effective.
- **Agent restart recovery:** If the agent itself crashes, it reads the local persistent store on restart to know what should be running and reconciles.

**What does not work during disconnection:**

- New deployments from the cloud cannot reach the agent.
- Cross-node offloading cannot be initiated (the cloud cannot receive capacity reports or make new scheduling decisions).
- Telemetry and status updates queue locally until reconnection.

**On reconnection:**

The agent publishes its current state via MQTT. The cloud receives it and updates Kubernetes accordingly. If there are pending deployment commands or policy updates, the agent receives and processes them. The agent's local state is authoritative for what is running; the cloud's commands are authoritative for what should be running. Any drift is reconciled by the agent executing pending cloud commands.

---

## 11. Comparison: Hybrid vs. Pure Kubernetes

| Concern | Pure Kubernetes (K3s) | Hybrid Architecture |
|---------|----------------------|---------------------|
| **Resource Overhead** | K3s agent: ~75–100MB/node, server: ~512MB+. 25–50% of 2GB device. | Edge Agent: ~7–11MB (Go) or ~3–5MB (Rust). Under 1% of 2GB device. |
| **Connectivity** | Kubelet degrades when disconnected. No new deploys, scaling, or reconciliation. | Autonomous scaling, self-healing, and policy enforcement during disconnection. |
| **Scheduling Latency** | API Server → Scheduler → etcd → Kubelet → CRI → VMM. Hundreds of ms. | Cloud → MQTT → Edge Agent → VMM. Deployment in hundreds of ms; local scaling in tens of ms. |
| **Scaling Speed** | HPA polls 15–30s. Not designed for subsecond burst. | Event-driven, <100ms reaction. 100 instances in <1s (unikernel characteristic). |
| **Scaling Autonomy** | Requires API server connectivity for HPA decisions. | Fully local. Cloud sets policy, edge enforces autonomously. |
| **Unikernel Fit** | CRI expects containers. Custom shim or Virtual Kubelet loses native features. | Purpose-built VMM Interface. No translation layers for edge execution. |
| **Ecosystem** | Full K8s ecosystem access. | Cloud tier retains full K8s ecosystem. Edge workloads visible via Virtual Kubelet. |

---

## 12. Lessons from Reference Papers

### 12.1 FITA (Far-Edge IoT Device Management)

**Adopted:** Virtual Kubelet pattern for representing edge nodes in Kubernetes; Edge Node Watcher Operator for automatic device registration via MQTT announce topics; OCI-compatible artifact storage for unikernel images; mapping device capabilities as Kubernetes node labels.

**Adapted:** FITA targets Class 2 microcontrollers running Zephyr RTOS; our edge devices run Linux with VMM support. The Virtual Kubelet → MQTT → device pattern is directly applicable.

### 12.2 NextGenGW (MQTT + SDF Framework)

**Adopted:** SDF-over-MQTT topic hierarchy for semantically structured communication; Abstraction Layer pattern normalizing heterogeneous device protocols; discovery mechanism via MQTT announce topics.

**Adapted:** NextGenGW focuses on IoT device interoperability. We adapt the communication architecture for orchestration commands rather than device data exchange.

### 12.3 Are Unikernels Ready for Serverless on the Edge?

**Adopted:** Unikernels are viable edge execution environments with 3–40ms cold start times; up to 8.4x fewer boot instructions than Linux microVMs; statically compiled languages (Go, Rust) maximize benefits; 100 concurrent cold starts complete in under 1 second; scale-to-zero is natural.

**Applied:** Performance data informs autoscaler design — subsecond reaction time is viable because underlying boot times support it.

### 12.4 Edge Intelligence (DCCS Research)

**Adopted:** MAPE-K framework as the autonomic computing model — the Edge Agent embodies the Monitor–Analyze–Plan–Execute loop with the local persistent store as the Knowledge base.

**Future path:** Deep Reinforcement Learning for resource allocation and DeepSLOs for adaptive provisioning are future enhancement directions.

---

## 13. Scope and Boundaries

### 13.1 What the Orchestrator Does

- Deploys unikernel functions from cloud to edge devices via MQTT
- Scales function instances up and down autonomously on each edge device
- Monitors function health and device resource utilization
- Self-heals crashed instances locally
- Provides unified visibility of edge workloads through Kubernetes CRDs and Virtual Kubelets
- Makes cross-node placement decisions through the Continuum Scheduler

### 13.2 What the Orchestrator Does Not Do

- **Request routing:** How traffic reaches function instances is an application-level concern. The orchestrator deploys functions and reports where they are running. For IoT workloads, MQTT shared subscriptions are a natural pattern; for HTTP workloads, external load balancers or DNS-based routing apply.
- **Edge-to-edge communication:** Edge agents do not communicate with each other. All communication flows through the MQTT broker in the cloud.
- **Fully decentralized scheduling:** Cross-node placement decisions are centralized in the Continuum Scheduler. Edge nodes handle local scaling autonomously but do not coordinate with each other.
- **Service discovery:** No EdgeService abstraction is provided. Clients must be configured to reach function endpoints through application-level mechanisms.

### 13.3 Future Scope

- Serverless/FaaS platform extension (Event Gateway, Function Chaining, Warm Pool Manager)
- Far-edge device support (microcontrollers, sensors via gateway pattern)
- Service discovery abstraction (EdgeService CRD)
- Edge-to-edge communication for peer coordination

---

## 14. Future Extensibility

The architecture is designed with future extension in mind without compromising the current scope.

- **Serverless Platform:** The autoscaler already supports scale-to-zero. Adding an Event Gateway, external state management, and function chaining would layer on top of the existing infrastructure.
- **Far-Edge Gateway Pattern:** Edge nodes could serve as gateways to far-edge devices (microcontrollers, sensors), with an Extender module translating between the orchestration protocol and device protocols (LwM2M, CoAP, BLE).
- **embServe Integration:** For Class 2 microcontrollers that cannot run unikernels, embServe's service-oriented runtime could be integrated as an alternative execution environment.
- **WebAssembly Runtime:** For far-edge devices too constrained for unikernels but capable of Wasm, a WASI-compatible runtime could be managed alongside unikernels.

---

*End of Document*
