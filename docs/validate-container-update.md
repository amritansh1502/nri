# NRI Validation Design Proposal: From Adjustment Validation to Update Validation

| | |
|---|---|
| **Status** | Draft / Under Review |
| **Scope** | Both validation mechanisms of NRI: the existing **adjustment validation**, and the proposed **update validation** |
| **Existing API** | `ValidateContainerAdjustment` (NRI v0.10.0) |
| **Proposed APIs** | `ValidateContainerUpdate`, `UpdatesRejected`, `UpdateCause` |
| **Proposed events** | `VALIDATE_CONTAINER_UPDATE` (15), `UPDATES_REJECTED` (16) |

## Table of Contents

1. [What is NRI? (background for complete beginners)](#1-what-is-nri)
2. [How NRI works today](#2-how-nri-works-today)
3. [Proposal I (existing): adjustment validation](#3-proposal-i-existing-adjustment-validation)
4. [The problem that remains](#4-the-problem-that-remains)
5. [Proposal II (this branch): update validation](#5-proposal-ii-this-branch-update-validation)
6. [Detailed design of the new pieces (with examples)](#6-detailed-design-of-the-new-pieces-with-examples)
7. [Case-by-case: how every update path is covered (with examples)](#7-case-by-case-how-every-update-path-is-covered-with-examples)
8. [Putting it all together: one full lifecycle walkthrough](#8-putting-it-all-together-one-full-lifecycle-walkthrough)
9. [Edge cases and how they are handled](#9-edge-cases-and-how-they-are-handled)
10. [Alternatives considered and rejected](#10-alternatives-considered-and-rejected)
11. [Summary of changes](#11-summary-of-changes)

---

## 1. What is NRI?

If you have never heard of NRI before, this section is for you. If you
have, skim it and move on to [section 3](#3-proposal-i-existing-adjustment-validation).

### 1.1 Containers and runtimes

When Kubernetes wants to run a container, it does not create the container
itself. A component called the **container runtime** (usually
**containerd** or **CRI-O**) does the actual work: it takes a description
of the container (image, CPU/memory limits, mounts, environment variables,
security settings, ...) and turns it into a real, running process.

### 1.2 The extension problem

Different vendors, sites and workloads need slightly different behavior at
the moment a container is born, runs, or dies:

- pin a container to certain CPUs for low-latency workloads,
- inject an extra network device into specific pods,
- rebalance CPU shares between containers as node load changes,
- attach monitoring hooks to containers that ask for them.

The runtimes cannot hard-code every such need. Instead, both major runtimes
adopted the same plugin interface for it: **NRI, the Node Resource
Interface**.

### 1.3 NRI in one sentence

> NRI lets third-party **plugins** observe and modify container lifecycles
> inside OCI-compatible runtimes, through a well-defined, protobuf-based
> interface, without changing the runtime itself.

### 1.4 The three parties

```
┌──────────────┐    CRI requests      ┌────────────────────┐   ttRPC over    ┌─────────┐
│ containerd / │ ───────────────────► │ NRI adaptation     │ ◄─────────────► │ NRI     │
│ CRI-O        │  (create/start/...)  │ (inside runtime)   │  unix sockets   │ plugins │
└──────────────┘ ◄─────────────────── └────────────────────┘                 └─────────┘
                 adjusted requests
```

- **The runtime** (containerd / CRI-O) embeds the **NRI adaptation** library
  (`pkg/adaptation`). It relays every container lifecycle event to plugins
  and applies what the plugins request.
- **NRI plugins** are separate programs, named `NN-name` (e.g. `10-fixcpu`).
  The numeric prefix `NN` is the plugin's **index** and defines the order in
  which plugins are consulted. The runtime launches them from
  `/opt/nri/plugins/`, or they connect on their own via
  `/var/run/nri.sock`.
- **The protocol** (`pkg/api`, protobuf over ttRPC) defines the messages:
  pods, containers, events, and the changes a plugin may request.

### 1.5 Events a plugin can subscribe to

A plugin declares, during its configuration, which events it wants:

| Event | When | Plugin can respond with |
|---|---|---|
| `RUN_POD_SANDBOX` | a pod sandbox is starting | nothing (observe only) |
| `CREATE_CONTAINER` | a container is about to be created | **adjustments** to the new container, **updates** to other running containers |
| `POST_CREATE_CONTAINER` | container created (notification) | nothing |
| `START_CONTAINER` | container about to start | nothing |
| `POST_START_CONTAINER` | container started | nothing |
| `UPDATE_CONTAINER` | an update is applied to a running container | **updates** to other running containers |
| `POST_UPDATE_CONTAINER` | update applied (notification) | nothing |
| `STOP_CONTAINER` | a container is stopping | **updates** to other running containers |
| `REMOVE_CONTAINER` | a container is being removed | nothing |
| `VALIDATE_CONTAINER_ADJUSTMENT` | see section 3 | **approve / reject** |
| `VALIDATE_CONTAINER_UPDATE` 🆕 | see section 5 | **approve / reject** |
| `UPDATES_REJECTED` 🆕 | see section 5 | nothing (notification) |

### 1.6 The two kinds of changes a plugin can make

This distinction is the heart of both proposals, so it is worth being
precise:

- An **adjustment** (`ContainerAdjustment`) changes the container that is
  *about to be created*. It modifies the container spec (resources, mounts,
  env, hooks, ...) before the runtime creates it. Adjustments can only
  happen at `CREATE_CONTAINER` time.

  **Example:** kubelet asks for a container with 4 CPUs; plugin
  `10-fixcpu` adjusts it down to 2 CPUs *before it is created*.

- An **update** (`ContainerUpdate`) changes an *already running* container,
  most importantly its Linux resources (CPU shares, memory limits, CPU
  set). An update identifies its target by container ID. Updates can be
  requested from five places (section 2.2).

  **Example:** plugin `10-fixcpu` notices the node is overloaded and
  updates a running container from 4 CPUs to 1 CPU *while it runs*.

### 1.7 Plugins are powerful, and therefore trusted

NRI plugins effectively run with runtime privileges: they can rewrite a
container's resources and environment. That power is the point of NRI, but
it is also a risk: a buggy or misconfigured plugin can break isolation,
starve workloads, or violate cluster policy.

This risk is the motivation for **both** proposals in this document.

---

## 2. How NRI works today

### 2.1 Plugin lifecycle

1. The runtime scans `/opt/nri/plugins/` for executables named `NN-name`.
2. Each plugin is launched with a pre-connected socket. It **registers**
   itself, is **configured** (receiving its config file, answering with the
   events it wants), and is **synchronized** (receiving the full list of
   pods and containers currently running, so a restarted plugin can catch
   up and reply with updates to reconcile any containers it manages).
3. External plugins may connect at any time via `/var/run/nri.sock` and go
   through the same routine.
4. After that, the runtime relays every subscribed event to the plugin, in
   index order, and merges all plugin responses into a single answer that
   is applied to the container.

### 2.2 Where changes to containers come from: the complete picture

All plugin-requested changes flow through one of these paths:

| # | Change type | Source | Example |
|---|---|---|---|
| A | **adjustment** | `CreateContainer` response only | plugin modifies the new container's spec |
| 1 | **update** | `CreateContainer` response | while creating a container, a plugin also tightens an existing sidecar's resources |
| 2 | **update** | `UpdateContainer` response | a plugin reacts to a kubelet-initiated update of container X by also updating container Y |
| 3 | **update** | `StopContainer` response | a container is dying; its plugin gives the freed resources to another container |
| 4 | **update** | `Synchronize` response | a plugin (re)connects and reconciles the resources of the containers it manages |
| 5 | **update** | Unsolicited `UpdateContainers` RPC | a daemon-like plugin, on its own initiative at any time, asks the runtime to change a running container (e.g. in reaction to node load) |

Proposal I covers row **A**. Proposal II covers rows **1-5**.

---

## 3. Proposal I (existing): adjustment validation

> This section documents the mechanism shipped in NRI v0.10.0
> (`ValidateContainerAdjustment`). It is included here because Proposal II
> builds directly on it, and because a reader should be able to understand
> the complete validation story from this one document.

### 3.1 Motivation

Mutating plugins can rewrite almost any part of a container's spec:
mounts, env, hooks, namespaces, sysctls, seccomp, resources. Nothing stood
between a plugin's answer and the container's actual creation. A buggy or
malicious plugin could silently weaken a container's security posture, and
no component in the system could enforce a policy like *"no plugin may
inject OCI hooks"* or *"no container may exceed 2 CPUs"*.

### 3.2 The mechanism

After all mutating plugins have answered a `CreateContainer` request, the
adaptation merges their adjustments into one combined result, then calls
every plugin subscribed to `VALIDATE_CONTAINER_ADJUSTMENT`:

```protobuf
rpc ValidateContainerAdjustment(ValidateContainerAdjustmentRequest)
    returns (ValidateContainerAdjustmentResponse);

message ValidateContainerAdjustmentRequest {
    PodSandbox           pod        = 1;  // pod of the container
    Container            container  = 2;  // the container, in its pristine state
    ContainerAdjustment  adjust     = 3;  // the combined pending adjustments
    repeated ContainerUpdate update = 4;  // pending updates to other containers
    OwningPlugins        owners     = 5;  // which plugin owns which field change
    repeated PluginInstance plugins = 6;  // all plugins consulted
}

message ValidateContainerAdjustmentResponse {
    bool   reject = 1;
    string reason = 2;
}
```

A concrete (simplified) request, as a validator sees it:

```json
{
  "pod": { "id": "pod-123", "name": "nginx-pod", "namespace": "prod" },
  "container": { "id": "ctr-abc", "name": "nginx", "linux": { "resources": { "cpu": { "shares": 1024 } } } },
  "adjust": {
    "linux": { "resources": { "cpu": { "limit": 2 } } },
    "env": [{ "key": "INJECTED_BY", "value": "10-fixcpu" }]
  },
  "update": [
    { "containerId": "sidecar-xyz", "linux": { "resources": { "cpu": { "limit": 1 } } } }
  ],
  "owners": { "ctr-abc": { "LinuxResources.CPU.Limit": "10-fixcpu", "Env": "10-fixcpu" } },
  "plugins": [{ "name": "fixcpu", "index": "10" }]
}
```

Key properties:

- The validator sees the **combined** changes of all plugins, not each
  plugin's answer separately; policy applies to the final state.
- **Ownership** information (`owners`) lets a validator enforce
  *identity-based* policy: "only `10-fixcpu` may touch CPU limits".
- The container is given in its **pristine state** (as received from the
  orchestrator), so the validator can compare before/after.
- If **any** validator returns `reject: true`, container creation
  **fails**, nothing is applied, and kubelet gets the error
  (**transactional / fail-closed**).

### 3.3 How a validator plugin is written

Using the stub library, a validator is just a Go type with one method:

```go
type policyValidator struct{}

func (v *policyValidator) ValidateContainerAdjustment(
    ctx context.Context,
    req *api.ValidateContainerAdjustmentRequest,
) error {
    if limit := req.GetAdjust().GetLinux().GetResources().GetCPU().GetLimit(); limit > 2 {
        return fmt.Errorf("policy: CPU limit %d exceeds maximum of 2", limit)
    }
    return nil // nil = approve
}

func main() {
    v := &policyValidator{}
    s, _ := stub.New(v, stub.WithPluginName("policy"), stub.WithPluginIdx("90"))
    s.Run(context.Background())
}
```

Implementing the method **auto-subscribes** the plugin to the event; no
explicit event list needed.

### 3.4 What Proposal I solved, and its boundary

Proposal I gave cluster administrators a complete policy gate for
**container creation**. But notice row A vs. rows 1-5 in the table of
section 2.2: `ValidateContainerAdjustment` only fires at create time, and
its purpose is to validate the *adjustment*.

The **updates** bundled into that same create response are passed along in
the request for context, but they are **not semantically covered by the
rejection**: the API's contract, its cause-blindness, and its single
create-time invocation point mean updates from rows 1-5 escape it entirely.
That gap is the subject of Proposal II.

---

## 4. The problem that remains

### 4.1 In one sentence

> Changes that plugins make to *already running* containers are applied
> without any validation, even though a validation mechanism exists for
> container creation, so every policy that validation plugins enforce can
> be circumvented via updates to running containers.

### 4.2 The problem across the full container lifecycle

**CreateContainer → the gap is already open at birth.**
Kubelet asks for a new container. Mutating plugins answer with an adjustment
*and* updates to *other* running containers. The adjustment is validated;
the bundled updates are not. If any update violates policy, it is applied.

```
kubelet ──► CreateContainer ──► plugins ──┬─ Adjust(new ctr)  ──► validated ✅
                                          └─ Update(other)   ──► NOT validated ❌ ──► applied
```

**UpdateContainer → a policy escape hatch.**
Kubelet updates a container's resources. A plugin sees this event and
piggybacks its own updates to unrelated running containers. Nothing
validates them.

**StopContainer → last-moment changes.**
A container stops; a plugin frees its resources by boosting another
container. This happens during teardown, unvalidated.

**RemoveContainer → the problem persists to the very end.**
Removal itself carries no updates, but the container being removed may have
been running with plugin-updated resources its whole life. Any of those
updates slipped past validation.

**Synchronize → an unvalidated burst.**
A plugin restarts and immediately reconciles dozens of containers with a
batch of updates. All applied unvalidated. This is also the moment a
freshly *upgraded* or *misconfigured* plugin does the most damage: a bad
config now affects every container it manages at once.

**Unsolicited updates → the wide-open door.**
A daemon plugin can call the runtime's `UpdateContainers` RPC at any moment,
for any container, with no lifecycle event involved at all. There is no
hook where a policy could intervene.

### 4.3 Concrete failure scenario

1. The cluster runs a validator plugin (`90-policy`) enforcing *"no
   container may hold more than 2 CPUs"* via `ValidateContainerAdjustment`.
   It works: every new container is checked.
2. A mutating plugin `10-fixcpu` wants to give a workload 4 CPUs. It cannot
   do this at create time; `90-policy` would reject.
3. So `10-fixcpu` simply waits until the container runs, then issues an
   unsolicited update: `UpdateContainers{nginx: 4 CPUs}`.
4. The runtime applies it. `90-policy` never hears about it.

The existing validation is a door lock that only covers one of five doors.

### 4.4 A second, subtler problem: validators lack context

Suppose we *did* forward unsolicited updates to a validator as-is. An
unsolicited update carries only a container ID and new resource values.
To make a decision, a policy validator typically also needs:

- **which pod** the container belongs to (pod name, namespace, labels,
  annotations; policy is often namespace-based),
- **the container's current state** (its pristine resources, *before* the
  update is applied, so the validator can compute the delta),
- **which plugin** requested the change (policy is often identity-based).

None of that is in an unsolicited update message, and the adaptation,
being a stateless relay, did not keep any of it. So a second problem is
that the *information* a validator needs does not exist anywhere in the
adaptation today. Every validator would have to re-implement pod/container
tracking from the event stream, which is error-prone duplication.

### 4.5 What is *not* a problem (scope limits)

- The **runtime itself** (kubelet-initiated CRI updates) is not covered.
  NRI plugins validate *plugins*, not the orchestrator.
- Validation is a **veto mechanism**; it does not *transform* updates.
  Validators approve or reject; they cannot rewrite the values.

---

## 5. Proposal II (this branch): update validation

### 5.1 Goals and non-goals

**Goals**

1. Give validation plugins the ability to **approve or reject updates to
   already running containers**, symmetric to `ValidateContainerAdjustment`.
2. Cover **all five** update sources with one coherent mechanism.
3. Give validators the **context** they need (pod, pristine container
   state, requesting plugin, cause) without every plugin re-implementing
   state tracking.
4. Define **sane rejection semantics per source**: what happens to the
   triggering request, and how the requester learns about the rejection.
5. **Backward compatibility**: old plugins, old validators and old runtimes
   keep working unchanged.

**Non-goals**

- Validating orchestrator (CRI-initiated) updates.
- Letting validators modify updates (validate-only, not mutate).
- Batch granularity finer than "all updates of one request" (see 6.5).

### 5.2 The proposal in one picture

Introduce a **second validation phase** for updates, mirroring the existing
adjustment validation, plus a **notification** for the cases where a
rejection cannot be reported as a plain error:

```
                              ┌───────────────────────────────────┐
   plugin responses ──────►   │  collect pending updates          │
   (create / update / stop /  ├───────────────────────────────────┤
    sync)                     │  🆕 ValidateContainerUpdate        │
   unsolicited requests ──►   │     (all validators, in parallel, │
                              │      each can REJECT)             │
                              ├───────────────────────────────────┤
                              │  approved ──► apply updates       │
                              │  rejected ──► semantics per cause │
                              │        ├─ fail the request        │
                              │        └─ drop + 🆕 UpdatesRejected│
                              └───────────────────────────────────┘
```

Three protocol additions (`pkg/api/api.proto`):

- **`ValidateContainerUpdate`**: a new RPC on the Plugin service. Called
  with the pending updates plus full context; the validator answers
  approve/reject (+ reason).
- **`UpdateCause`**: an enum telling the validator *where* the updates
  came from: `CREATE`, `UPDATE`, `STOP`, `UNSOLICITED`, `SYNCHRONIZE`.
- **`UpdatesRejected`**: a new *notification* RPC for the causes where a
  rejection cannot ride back on a pending request: *"your updates were
  rejected, here is what and why"*.

And one runtime-side addition:

- **`updateTargets`** (`pkg/adaptation/state.go`): minimal pod/container
  bookkeeping inside the adaptation, so unsolicited updates can be resolved
  to their full context.

The guiding principle behind all rejection semantics:

> **If nothing irreversible has happened yet, fail the request.**
> **If something irreversible already happened, drop the updates and
> notify.**

---

## 6. Detailed design of the new pieces (with examples)

Each new piece below comes with its definition, a concrete example, and
the reasoning behind the design.

### 6.1 🆕 The `UpdateCause` enum

```protobuf
enum UpdateCause {
    UPDATE_CAUSE_CREATE      = 0; // bundled into a CreateContainer response
    UPDATE_CAUSE_UPDATE      = 1; // bundled into an UpdateContainer response
    UPDATE_CAUSE_STOP        = 2; // bundled into a StopContainer response
    UPDATE_CAUSE_UNSOLICITED = 3; // a plugin's own UpdateContainers request
    UPDATE_CAUSE_SYNCHRONIZE = 4; // bundled into a Synchronize response
}
```

**Example.** A validator that allows generous limits only when resources
are being freed by a dying container:

```go
func (v *policyValidator) ValidateContainerUpdate(
    ctx context.Context, req *api.ValidateContainerUpdateRequest,
) error {
    for _, u := range req.GetUpdate() {
        newLimit := u.GetLinux().GetResources().GetCPU().GetLimit()
        if newLimit > 2 && req.GetCause() != api.UpdateCause_UPDATE_CAUSE_STOP {
            return fmt.Errorf("policy: %s raised to %d CPUs, max is 2",
                u.GetContainerId(), newLimit)
        }
    }
    return nil
}
```

**Why a closed enum baked into the request?** These five are the *only*
ways the current protocol lets a plugin update a running container. Naming
them explicitly means the validator has one authoritative place for update
policy ("one hook, one enumeration of origins") instead of inferring the
origin from context. It also lets the *runtime* use the cause to pick the
rejection semantics (section 7).

### 6.2 🆕 The `ValidateContainerUpdate` RPC

```protobuf
rpc ValidateContainerUpdate(ValidateContainerUpdateRequest)
    returns (ValidateContainerUpdateResponse);

message ValidateContainerUpdateRequest {
    repeated PodSandbox      pods              = 1;  // pods of the updated containers
    repeated Container       containers        = 2;  // those containers, pristine state
    repeated ContainerUpdate update            = 3;  // the pending updates
    string                   requesting_plugin = 4;  // who requested them (if a single plugin)
    UpdateCause              cause             = 5;  // where they originate from
    repeated PluginInstance  plugins           = 6;  // all plugins consulted
}

message ValidateContainerUpdateResponse {
    bool   reject = 1;
    string reason = 2;
}
```

**Example.** `10-fixcpu` calls `UpdateContainers` unsolicited, asking to
raise nginx from 1 to 4 CPUs. The adaptation resolves the target from its
tracked state (section 6.4) and every update validator receives:

```json
{
  "pods": [
    { "id": "pod-123", "name": "nginx-pod", "namespace": "prod",
      "labels": { "app": "nginx", "tier": "frontend" } }
  ],
  "containers": [
    { "id": "nginx-abc", "name": "nginx", "podSandboxId": "pod-123",
      "linux": { "resources": { "cpu": { "limit": 1 } } } }
  ],
  "update": [
    { "containerId": "nginx-abc", "linux": { "resources": { "cpu": { "limit": 4 } } } }
  ],
  "requesting_plugin": "10-fixcpu",
  "cause": "UPDATE_CAUSE_UNSOLICITED",
  "plugins": [
    { "name": "fixcpu", "index": "10" },
    { "name": "policy", "index": "90" }
  ]
}
```

Compare this with the raw update the plugin actually sent,
`{containerId: "nginx-abc", cpu: 4}`, and the value of `updateTargets`
becomes obvious: **the validator now has the pod, the namespace, the
labels, and the pristine limits it needs to decide.**

**Why `pods` + `containers` (pristine state)?** A validator needs the
surrounding world (namespace, labels, annotations, current limits) to
apply a policy. Sending the container's state *as of before the update*
lets the validator compute the delta ("this raises CPU from 1 to 4") and
evaluate policy against both endpoints. Pods are included because most real
policies (namespace, tenant, workload labels) are pod-scoped.

**Why `requesting_plugin`?** For unsolicited updates and synchronization
there is exactly one requester, and policy is often identity-based ("plugin
X may never touch memory limits"). For updates bundled into
create/update/stop responses the updates may come from several plugins, so
no single requester is named (the field is empty); instead the `plugins`
list carries everyone who was consulted.

**Why `plugins` (all consulted plugins)?** Same rationale as in
`ValidateContainerAdjustment`: validators can enforce "mandatory plugin"
policies ("the resource-manager plugin must have processed this container")
by checking who participated.

**Why a flat approve/reject response, not per-update verdicts?** See 6.5.

### 6.3 🆕 The `UpdatesRejected` notification

```protobuf
rpc UpdatesRejected(UpdatesRejectedRequest) returns (Empty);

message UpdatesRejectedRequest {
    repeated ContainerUpdate rejected = 1; // the updates that were refused
    UpdateCause              cause     = 2; // where they came from
    string                   reason    = 3; // why validation rejected them
}
```

**Example.** nginx stops; `10-fixcpu` bundles `Update{worker: 4 CPUs}`
into its `StopContainer` response; `90-policy` rejects it. Every plugin
subscribed to `UPDATES_REJECTED` receives:

```json
{
  "rejected": [
    { "containerId": "worker-def", "linux": { "resources": { "cpu": { "limit": 4 } } } }
  ],
  "cause": "UPDATE_CAUSE_STOP",
  "reason": "validator \"90-policy\" rejected container update, reason: policy: CPU limit 4 exceeds maximum of 2"
}
```

A plugin can use this to reconcile (e.g. stop believing the worker got the
CPUs, and re-plan):

```go
func (p *fixcpu) UpdatesRejected(ctx context.Context, req *api.UpdatesRejectedRequest) error {
    for _, u := range req.GetRejected() {
        p.markUnapplied(u.GetContainerId())   // fix our internal model
        p.alert("update for %s rejected (%s): %s",
            u.GetContainerId(), req.GetCause(), req.GetReason())
    }
    return nil
}
```

**Why a dedicated notification at all?** In two of the five cases (STOP,
SYNCHRONIZE) there is **no pending request whose failure the requester
would see** (section 7). Without this notification, a plugin whose updates
were silently dropped would believe they were applied, and its internal model
of the world would diverge from the runtime's, possibly forever.
`UpdatesRejected` closes that loop.

Note the asymmetry with the other three causes: for CREATE, UPDATE and
UNSOLICITED the rejection *is* delivered as the error of a pending request,
so sending an extra notification would be redundant duplication.

### 6.4 🆕 Runtime-side state tracking: `updateTargets`

The adaptation was a stateless relay. It now keeps the minimal state needed
to resolve an update's target:

- **`trackPod` / `trackContainer`**: record pods and containers as they
  pass through relayed requests (`RunPodSandbox`, `CreateContainer`, ...).
- **`trackState`**: record full state dumps received during
  `Synchronize`.
- **`forgetPod` / `forgetContainer`**: drop state on `RemovePodSandbox` /
  `RemoveContainer`. Removing a pod also drops its containers, since the
  runtime does not have to relay a `RemoveContainer` for each.
- **`resolve(updates)`**: map a list of updates to (unique) pods and
  containers.

**Example.** A short timeline of the notebook's contents on a node:

| Runtime event | What the adaptation records |
|---|---|
| startup `Synchronize` (state dump: pod-123, nginx-abc, sidecar-xyz) | `pods = {pod-123}`, `ctrs = {nginx-abc, sidecar-xyz}` |
| `RunPodSandbox(pod-456)` | `pods = {pod-123, pod-456}` |
| `CreateContainer(pod-456, worker-def)` | `ctrs = {nginx-abc, sidecar-xyz, worker-def}` |
| plugin calls `UpdateContainers{nginx-abc: 4 CPUs}` | `resolve` → pod-123 + nginx-abc attached to the validation request |
| `StopContainer(nginx-abc)` | **no change**; a stopped container must still resolve for stop-time updates |
| `RemoveContainer(nginx-abc)` | `ctrs = {sidecar-xyz, worker-def}` |
| `RemovePodSandbox(pod-456)` | pod-456 **and** worker-def are dropped together |

**Why track this in the adaptation, not in each validator?**

1. It is needed *to build the validation request itself*; without it an
   unsolicited update cannot be attributed to a pod at all.
2. Doing it once in the adaptation avoids every validator independently
   re-deriving the same state from the event stream, logic that is easy
   to get wrong (e.g. handling a plugin that missed events, or a runtime
   restart).
3. The tracked state has exactly the right freshness for the purpose:
   containers reflect their state *as of the last request they were seen
   in*, i.e. **before** the pending updates were applied. That is the
   pristine baseline a validator wants.

**Key subtlety: a stopped container stays tracked.** State is dropped only
at *removal*, not at *stop*. Updates bundled into a `StopContainer`
response still need to resolve (the stopping container is context for the
validator, even though it is not itself an update target anymore).

### 6.5 Batching: all-or-nothing per request

All updates that a single runtime request accumulates (one merged create /
update / stop / sync / unsolicited batch) are validated **as one batch**,
and a rejection rejects the **whole batch**.

**Example.** `10-fixcpu` reacts to nginx stopping with a redistribution:
take 2 CPUs from `sidecar-xyz`, give 2 CPUs to `worker-def`. If `90-policy`
rejects the worker half, **both halves are dropped**; the batch is never
applied partially.

**Why?** Updates in one batch are not independent: a plugin often shifts
resources *between* containers. Applying the approved half (taking from the
sidecar) while dropping the rejected half (giving to the worker) would
produce exactly the imbalance the plugin was trying to fix: the sidecar
would lose CPUs for nothing. Partial application is harder to reason about
than a clean failure. It also matches the transactional semantics already
established by `ValidateContainerAdjustment`.

### 6.6 Validators cannot mutate what they see

The runtime clones every update (`proto.Clone`) before building the
validation request.

**Why?** Relay marshals the messages anyway, but the clone guarantees a
validator can never, even accidentally (via shared memory or future
protocol features), affect the updates that get applied if it approves.
**Validation observes; it never edits.**

### 6.7 Validators run in parallel; one reject wins

All subscribed update validators are called concurrently; the first
rejection (or failure) decides the outcome.

**Why parallel rather than sequential-in-index-order like mutation
events?**

- Validation is a **read-only veto**: unlike mutating plugins, validators
  cannot change what the next validator sees, so there is no semantic need
  for ordering.
- It keeps the added latency bounded: roughly one round-trip to the slowest
  validator, rather than the sum of all validators' latencies, on top of
  every create/update/stop of every container.

Validators are still sorted by index for deterministic logging and stable
error reporting.

### 6.8 Validator failure is fail-closed

If a validator *fails* (crashes, times out, connection lost) rather than
explicitly rejecting, the outcome is the same as a rejection: validation
fails.

**Why?** A validator that cannot answer must be treated as "would have
objected"; otherwise killing the validator process becomes a way to
disable policy. (A fatally-broken validator connection is dropped from the
registry, so a permanently dead validator does not brick the node; but a
*live* validator that fails is honored.) This mirrors the fail-closed
behavior of adjustment validation.

### 6.9 🆕 Subscribing: two new events, auto-wired by the stub

Two new event bits are added to the `Event` enumeration:

```
VALIDATE_CONTAINER_UPDATE = 15
UPDATES_REJECTED          = 16
LAST                      = 17   // moved from 15
```

A plugin opts in by implementing the matching interface; the stub library
(`pkg/stub`) wires it up automatically, exactly like `ValidateContainerAdjustment`:

```go
// Implement this → subscribed to VALIDATE_CONTAINER_UPDATE.
type ValidateContainerUpdateInterface interface {
    ValidateContainerUpdate(context.Context, *api.ValidateContainerUpdateRequest) error
}

// Implement this → subscribed to UPDATES_REJECTED.
type UpdatesRejectedInterface interface {
    UpdatesRejected(context.Context, *api.UpdatesRejectedRequest) error
}
```

**A complete example validator plugin:**

```go
package main

import (
    "context"
    "fmt"

    "github.com/containerd/nri/pkg/api"
    "github.com/containerd/nri/pkg/stub"
)

type policyValidator struct{}

// Existing Proposal I handler: validates container creation.
func (v *policyValidator) ValidateContainerAdjustment(
    ctx context.Context, req *api.ValidateContainerAdjustmentRequest,
) error {
    return checkLimit(req.GetAdjust().GetLinux().GetResources().GetCPU().GetLimit())
}

// 🆕 Proposal II handler: validates updates to running containers.
func (v *policyValidator) ValidateContainerUpdate(
    ctx context.Context, req *api.ValidateContainerUpdateRequest,
) error {
    for _, u := range req.GetUpdate() {
        if err := checkLimit(u.GetLinux().GetResources().GetCPU().GetLimit()); err != nil {
            return fmt.Errorf("update for %s: %w", u.GetContainerId(), err)
        }
    }
    return nil
}

func checkLimit(v int64) error {
    if v > 2 {
        return fmt.Errorf("policy: CPU limit %d exceeds maximum of 2", v)
    }
    return nil
}

func main() {
    v := &policyValidator{}
    s, err := stub.New(v,
        stub.WithPluginName("policy"),
        stub.WithPluginIdx("90"),   // validators conventionally run late
    )
    if err != nil {
        panic(err)
    }
    s.Run(context.Background())
}
```

Returning an `error` from `ValidateContainerUpdate` means *reject* (the
error text becomes the rejection reason). The same handlers exist for
in-process **builtin plugins** (`pkg/adaptation/builtin`), so runtimes can
ship policy validators compiled in.

**Why two separate events instead of one?** A plugin may want to *validate*
without caring to *be notified*, and vice versa; e.g. a pure reconciler
that only wants to hear about its own rejected updates should not have to
act as a validator. Separation keeps both roles independently subscribable,
and lets the adaptation maintain `updateValidators` as a registry distinct
from `validators` (a plugin can be either, both, or neither).

### 6.10 Backward compatibility

- **Old mutating plugins**: nothing changes. Validation happens in the
  adaptation; a mutating plugin never sees it.
- **Old validators** (adjustment-only): unchanged. For compatibility, the
  updates bundled into a create response are *also* still passed through
  `ValidateContainerAdjustment` as before; plugins written against the
  original API see the same request they always did. The new update
  validation is an additional gate, not a replacement.
- **Old runtimes embedding a newer NRI**: if no plugin subscribes to
  `VALIDATE_CONTAINER_UPDATE`, the validation phase is a no-op (the list of
  update validators is empty → return immediately, zero extra round-trips).
- **New plugins on old runtimes**: the stub subscribes the new events; an
  old runtime ignores unknown event bits in the configure response, and a
  validator that is never called simply approves everything by default.
- **Protocol**: adding RPCs and enum values is a backward-compatible
  protobuf/ttRPC change.

---

## 7. Case-by-case: how every update path is covered (with examples)

The central design question of this proposal is: **what does a rejection
mean for each of the five causes?** The answer differs, and the differences
are the heart of the design. Setup for all examples: mutating plugin
`10-fixcpu`, validator `90-policy` enforcing *"no container above 2 CPUs"*.

### 7.1 Cause `CREATE`: updates bundled into container creation

**Flow.** `CreateContainer` is relayed to mutating plugins; their bundled
updates are merged into the response. Before the response is returned:

1. The merged updates are validated with `cause = CREATE`.
2. If rejected → **the entire create request fails**; kubelet receives the
   error. Nothing is created, no other container is updated.
3. If approved → the (still existing) adjustment validation runs, then the
   container is created and the updates applied.

**Example.** Kubelet creates nginx (4 CPUs). `10-fixcpu` answers with
`Adjust{nginx: 2 CPUs}` and `Update{worker: 4 CPUs}`. `90-policy` receives
the update with `cause: CREATE` and rejects it (worker over limit) → **the
whole pod creation fails** with
`validator "90-policy" rejected container update, reason: policy: CPU limit 4 exceeds maximum of 2`.
Kubelet surfaces the error; nothing was created or changed.

**Why fail the request?** At this point *nothing has happened yet*. The
container does not exist; failing is free. Failing gives the orchestrator a
clean, retryable error, the normal Kubernetes way of handling a rejected
pod.

**Why validate updates *before* adjustment validation?** So that a single
validator hook is the one place for *update* policy, regardless of cause:
same validator code, same request shape, same target resolution for
creates, updates, stops, syncs and unsolicited updates. Adjustment
validation still runs afterwards for plugins written against the original
API (see 6.10).

### 7.2 Cause `UPDATE`: updates bundled into an update request

**Flow.** Kubelet asks to update container X; plugins may bundle updates to
other containers into their replies. The merged set is validated with
`cause = UPDATE`. On rejection → **the update request fails entirely**.
The resources of all involved containers are left untouched.

**Example.** Kubelet raises nginx to 2 CPUs (allowed). `10-fixcpu` uses the
event to also bundle `Update{worker: 4 CPUs}`. `90-policy` rejects the
batch → the whole `UpdateContainer` request fails, **including the
kubelet-initiated nginx change**. Kubelet retries later; the retry will
succeed unless `10-fixcpu` bundles the offending update again (in which
case the plugin is visibly at fault, which is exactly what we want).

**Why fail the request (and the kubelet part with it)?** The batch is
all-or-nothing (6.5): a validator rejecting the batch is stating that
*this combined change must not happen*. Half-applying it would mean
applying changes the validator never approved.

### 7.3 Cause `UNSOLICITED`: a plugin's own update request

**Flow.** A plugin calls the runtime service's `UpdateContainers` RPC.
Before applying, the adaptation validates with `cause = UNSOLICITED` and
`requesting_plugin` set. On rejection → **the error is returned as the
result of the plugin's own RPC call**. No `UpdatesRejected` notification is
sent; it would be pure duplication.

**Example.** `10-fixcpu` calls `UpdateContainers{nginx: 4 CPUs}`. The
adaptation resolves nginx via `updateTargets`, asks `90-policy`, which
rejects. `10-fixcpu`'s call returns:

```
rpc error: validator "90-policy" rejected container update,
           reason: policy: CPU limit 4 exceeds maximum of 2
```

The plugin learns of the rejection **synchronously, in the call it made**.

**Why an error on the pending call?** Unlike every other cause, there *is*
a pending request whose failure means exactly "your updates were not
applied". The plugin's state stays consistent with zero extra machinery.

### 7.4 Cause `STOP`: updates bundled into a container stopping

**Flow.** A container is stopping; plugins may bundle updates (e.g.
redistribute the dying container's resources). On rejection:

- **the stop proceeds anyway**: you cannot un-stop a container; failing
  the stop request would achieve nothing except confusing the orchestrator
  (the container is going down regardless);
- **the rejected updates are dropped** (`Update` is stripped from the
  response before it is applied);
- **`UpdatesRejected` is sent** to subscribed plugins, carrying the rejected
  updates, the cause, and the rejection reason.

**Example.** nginx stops. `10-fixcpu` bundles `Update{worker: 4 CPUs}`
into its `StopContainer` response. `90-policy` rejects. Outcome:
nginx **still stops**, the worker update is **dropped**, and `10-fixcpu`
receives the `UpdatesRejected` message shown in section 6.3 so it can
re-plan.

**Why not fail the request?** Because the request (stopping a container)
will succeed no matter what the validator says. The only choice is what
happens to the *updates*, and silently dropping them without telling anyone
would leave plugins with a wrong world model. This is the exact asymmetry
that justifies the existence of the `UpdatesRejected` RPC.

### 7.5 Cause `SYNCHRONIZE`: updates at plugin (re)registration

**Flow.** During synchronization, a plugin returns a reconciliation batch
of updates. On rejection:

- the plugin is **notified** via `UpdatesRejected` first (so it can tell a
  policy rejection apart from an infrastructure failure),
- then synchronization **fails**, and the established behavior for any
  sync failure applies: the plugin is not registered.

**Example.** `10-fixcpu` restarts with a buggy config that reconciles every
container to 4 CPUs. Its sync reply is validated (`cause: SYNCHRONIZE`) →
`90-policy` rejects. `10-fixcpu` receives `UpdatesRejected` with the
reason, then fails synchronization and **is not registered**. The node's
containers keep their correct resources; the misconfiguration is contained
at attach time instead of being sprayed across the node.

**Why drop the plugin?** Sync-time updates are special: the batch is the
plugin's *claim* about how it wants the world to look, made at the moment
it (re)attaches. If that claim violates policy, registering the plugin
would leave it running while its whole reconciliation was refused: the
plugin's model and the runtime's would disagree for its entire lifetime.
The existing NRI contract already drops any plugin whose synchronization
fails (oversized messages, protocol errors, ...); a policy rejection is one
more such failure, with the twist that the plugin is told the *reason*
first.

### 7.6 Summary table

| Cause | Rejected: the triggering request... | Rejected: the updates... | The requester learns via... |
|---|---|---|---|
| `CREATE` | **fails** (create errors out) | not applied | the create error |
| `UPDATE` | **fails** (update errors out) | not applied | the update error |
| `STOP` | **proceeds** (stop completes) | dropped | 🆕 `UpdatesRejected` |
| `UNSOLICITED` | **fails** (plugin's RPC errors out) | not applied | its own RPC error |
| `SYNCHRONIZE` | **fails** (plugin not registered) | dropped | 🆕 `UpdatesRejected`, then sync failure |

---

## 8. Putting it all together: one full lifecycle walkthrough

Setup: `10-fixcpu` (mutating, subscribed to create/update/stop events) and
`90-policy` (validator for both adjustments and updates, 2-CPU limit).

**1. Startup.** The runtime launches both plugins; each registers, is
configured (subscribing its events), and is synchronized. `updateTargets`
records the full state dump. Both plugins are registered;
`90-policy` lands in both validator registries (`validators` and
`updateValidators`).

**2. Create.** Kubelet creates nginx with a 4-CPU limit:

```
kubelet ──► CreateContainer ──► 10-fixcpu ──► {Adjust: nginx 2 CPUs,
                                               Update: sidecar 1 CPU}
                    │
                    ▼ merge responses
         🆕 validate updates  (90-policy, cause: CREATE)   → approved
            validate adjustment (90-policy)                → approved
                    │
                    ▼
        containerd creates nginx (2 CPUs); sidecar updated to 1 ✅
```

**3. Run.** `10-fixcpu` monitors load and calls
`UpdateContainers{nginx: 1 CPU}`. The adaptation resolves nginx's pod and
pristine state, validates (cause: `UNSOLICITED`, requester: `10-fixcpu`) →
approved → applied.

**4. Stop.** The pod is deleted. `StopContainer(nginx)`:
`10-fixcpu` bundles `Update{worker: 4 CPUs}`; `90-policy` rejects; the stop
proceeds, the update is dropped, `UpdatesRejected` goes out.

**5. Remove.** `RemoveContainer(nginx)` and `RemovePodSandbox` relay to
plugins; `updateTargets` forgets the pod and its containers.

**What changed vs. a world without Proposal II:** steps 3 and 4 would have
applied the 4-CPU update with no check, and no one, not the validator, not
the requesting plugin, would ever know a policy was violated.

---

## 9. Edge cases and how they are handled

| Edge case | Behavior |
|---|---|
| **No update validators are subscribed** | Validation is skipped entirely (empty `updateValidators` list → immediate return). Zero added latency for existing deployments. |
| **A request carries no updates** | Nothing to validate; skipped. Post-events and plain relays never trigger validation. |
| **Unsolicited update names an unknown container ID** | `targets.resolve` skips it: the update is passed to validators without pod/container context for that ID. A validator sees an update with no resolved container and can reject it on those grounds. |
| **A validator connection dies mid-validation** | The RPC error is treated as a validation failure (fail-closed, 6.8); the broken validator is dropped from the registry by the regular closed-plugin cleanup. |
| **Two plugins update the same container in one batch** | Already an error in the existing merge logic; validation never sees it. |
| **A validator subscribes to both adjustment and update validation** | Both phases run for creates; the plugin is in both registries simultaneously (`validators` and `updateValidators` are maintained separately). |
| **A plugin subscribes only to `UPDATES_REJECTED`** | It never acts as a validator; it is purely a reconciler observing dropped updates. |
| **Stopped containers** | Remain tracked until *removal*; stop-time updates must still resolve (6.4). |
| **Pod removal** | Drops the pod *and* its containers from tracking, since the runtime need not relay `RemoveContainer` per container. |
| **Runtime restart / state before first sync** | `trackState` is fed by the runtime's state dump at startup, so targets are known before any plugin connects. |

---

## 10. Alternatives considered and rejected

**A. Validate updates by extending `ValidateContainerAdjustment`.**
Rejected: adjustment validation happens only at create time, with a
create-shaped request (single pod/container/adjustment). Updates happen in
five places with different cardinalities (batches, multiple targets, no
pending create). Forcing all of that through one RPC produces a request
shape that fits none of the cases, and old validators would suddenly
receive traffic they never asked for.

**B. Per-update (instead of per-batch) validation verdicts.**
Rejected: partial application of a resource redistribution batch is worse
than a clean failure (6.5).

**C. Sequential validator invocation in index order, like mutating plugins.**
Rejected for latency, unnecessary for semantics (validators cannot affect
each other's input since they only veto; 6.7).

**D. Have each validator track pod/container state itself.**
Rejected: duplicates fragile state-tracking logic in every validator, and
the state would not be available *to build the request* in the first place
(6.4).

**E. Report *every* rejection via `UpdatesRejected`, for uniformity.**
Rejected: for CREATE/UPDATE/UNSOLICITED the rejection already reaches the
requester as the error of a pending request; an extra notification would be
duplicated information and double work. The notification exists precisely
and only for the two causes where no pending request exists (STOP,
SYNCHRONIZE).

**F. Let validators *modify* updates (validate-and-fix).**
Rejected: two plugins mutating the same field was already declared an error
by the merge semantics; validator mutation would reintroduce that class of
conflicts into the validation phase. Validators observe and veto; that is
all.

---

## 11. Summary of changes

| Area | Change |
|---|---|
| `pkg/api/api.proto` | New `ValidateContainerUpdate` + `UpdatesRejected` RPCs, `ValidateContainerUpdateRequest/Response`, `UpdatesRejectedRequest`, `UpdateCause` enum; events `VALIDATE_CONTAINER_UPDATE` (15), `UPDATES_REJECTED` (16); `LAST` moved to 17. Generated ttRPC/vtproto bindings regenerated. |
| `pkg/api/event.go` | Event names and `ParseEventMask` entries for the two new events. |
| `pkg/api/validate.go` | `AddPlugin` helper and `ValidationResult` (rejection→error) for the new request/response types. |
| `pkg/adaptation/adaptation.go` | `updateValidators` registry; `validateContainerUpdate()` (clone, resolve targets, parallel fan-out, fail on first error); `notifyUpdatesRejected()`; rejection semantics wired into `CreateContainer`, `UpdateContainer`, `StopContainer`, `updateContainers` (unsolicited) and `plugin.synchronize`. |
| `pkg/adaptation/state.go` (new) | `updateTargets`: pod/container tracking (`trackPod/trackContainer/trackState`, `forgetPod/forgetContainer`, `resolve`). |
| `pkg/adaptation/plugin.go` | Per-plugin `ValidateContainerUpdate` / `UpdatesRejected` relaying with timeout, metrics, fail-closed error handling, drop-on-fatal-failure. |
| `pkg/adaptation/plugin_type.go` | Type dispatch (ttrpc / builtin / WASM) for the two new RPCs. |
| `pkg/adaptation/builtin/plugin.go` | `ValidateContainerUpdate` / `UpdatesRejected` handlers for in-process plugins. |
| `pkg/stub/stub.go` | `ValidateContainerUpdateInterface`, `UpdatesRejectedInterface`; auto-subscription of the new events; handler plumbing; returning an error = reject. |

---

*Together, the two proposals make NRI's validation story complete: every
change a plugin can make to a container (at creation **and** afterwards)
passes through a policy gate, with rejection semantics matched to what the
runtime can and cannot undo.*
