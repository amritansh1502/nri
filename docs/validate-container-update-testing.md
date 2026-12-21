# E2E Testing the Container Update Validation on a kind Cluster (Google Cloud VM)

This runbook walks through testing **every case** of the container update
validation feature (branch `validate-container-update`) end to end, on a
Kubernetes-in-Docker (kind) cluster running a containerd build with the
patched NRI adaptation, hosted on a Google Cloud VM.

It assumes zero prior setup: everything from "empty GCP project" to
"all tests pass" is described step by step.

| | |
|---|---|
| **Related design doc** | [validate-container-update.md](validate-container-update.md) |
| **Test plugin sources** | [test/e2e/](../test/e2e) (built and compile-verified with the branch) |
| **Tested cases** | All 5 `UpdateCause` values + 3 edge cases |

## How the tests map to the design

| Test | Cause / case | Rejection semantics being verified |
|---|---|---|
| Test 1 | `UPDATE_CAUSE_CREATE` | the whole create request fails |
| Test 2 | `UPDATE_CAUSE_UPDATE` | the whole update request fails (all-or-nothing batch) |
| Test 3 | `UPDATE_CAUSE_UNSOLICITED` (reject + approve) | error returned to the plugin's own RPC |
| Test 4 | `UPDATE_CAUSE_STOP` | stop proceeds, updates dropped, `UpdatesRejected` sent |
| Test 5 | `UPDATE_CAUSE_SYNCHRONIZE` (external plugin) | sync fails, plugin dropped, `UpdatesRejected` sent |
| Test 5b | `UPDATE_CAUSE_SYNCHRONIZE` (pre-installed plugin) | documents a **known gap** discovered by these tests |
| Test 6a | no validators subscribed | validation is a no-op |
| Test 6b | unknown container ID | update passes with no resolved context; validator decides |
| Test 6c | validator hangs | fail-closed on timeout; validator dropped from registry |

## Test architecture

```
┌──────────────────────── Google Cloud VM (Ubuntu 24.04) ─────────────────────────┐
│                                                                                 │
│  ┌───────────────────── kind node container "nri-control-plane" ─────────────┐  │
│  │                                                                          │  │
│  │  containerd (custom build, vendors THIS NRI branch)                      │  │
│  │    └── NRI adaptation                                                    │  │
│  │          ├── 10-mutator   (test mutating plugin, pre-installed)          │  │
│  │          └── 90-validator (test policy validator, pre-installed)         │  │
│  │                                                                          │  │
│  │  kubelet, pods: "target" (2 CPU), "trigger" (annotation-steered)         │  │
│  │  logs: /var/log/nri-mutator.log, /var/log/nri-validator.log              │  │
│  └──────────────────────────────────────────────────────────────────────────┘  │
│                                                                                 │
│  built from source on the VM:                                                   │
│    ~/nri            = this repo, branch validate-container-update              │
│    ~/src/containerd = containerd with go.mod replace => ~/nri                   │
└─────────────────────────────────────────────────────────────────────────────────┘
```

The **mutator** behaves according to the `nri-e2e.test/mode` annotation on
the pod it receives requests for. The **validator** enforces "no CPU quota
above 2 CPUs" (quota 200000 µs per 100ms period).

---

## Phase 0: Google Cloud VM and prerequisites

### 0.1 Create the VM

kind runs containers, not VMs, so **nested virtualization is NOT needed**
and no firewall ports are required (everything runs locally on the VM).

```bash
# on your laptop, with gcloud installed and authenticated
gcloud compute instances create nri-e2e \
  --zone=us-central1-a \
  --machine-type=e2-standard-8 \
  --boot-disk-size=100GB \
  --boot-disk-type=pd-balanced \
  --image-family=ubuntu-2404-lts-amd64 \
  --image-project=ubuntu-os-cloud
```

Sizing rationale: 8 vCPUs keeps the containerd build and kind comfortable
(e2-standard-4/16GB works but is slower); 100GB disk covers images, build
caches and the cluster.

Log in:

```bash
gcloud compute ssh nri-e2e --zone=us-central1-a
```

### 0.2 Install base packages

```bash
sudo apt-get update
sudo apt-get install -y curl git build-essential
```

### 0.3 Install Docker

```bash
curl -fsSL https://get.docker.com | sudo sh
sudo usermod -aG docker $USER
exit   # log back in so the docker group takes effect
gcloud compute ssh nri-e2e --zone=us-central1-a
docker run --rm hello-world   # sanity check
```

### 0.4 Install Go

Use Go 1.24 or newer (1.25.x is fine too):

```bash
GOVERSION=go1.24.5
curl -L "https://go.dev/dl/${GOVERSION}.linux-amd64.tar.gz" | sudo tar -C /usr/local -xz
echo 'export PATH=$PATH:/usr/local/go/bin:$HOME/go/bin' >> ~/.bashrc
source ~/.bashrc
go version
```

### 0.5 Install kind and kubectl

```bash
go install sigs.k8s.io/kind@v0.29.0

curl -fsSL https://dl.k8s.io/release/v1.33.1/bin/linux/amd64/kubectl \
  | sudo tee /usr/local/bin/kubectl >/dev/null
sudo chmod +x /usr/local/bin/kubectl
kubectl version --client
```

### 0.6 Get the NRI branch onto the VM

Option A, if the branch is pushed to a fork:

```bash
git clone --branch validate-container-update https://github.com/<you>/nri.git ~/nri
```

Option B, with uncommitted local changes (tar and scp from your laptop,
in the directory that contains the `nri` folder):

```bash
tar --exclude=nri/.git --exclude='nri/plugins/logger/nri-logger' \
    --exclude='nri/test/e2e/out' \
    -czf /tmp/nri.tar.gz nri
gcloud compute scp /tmp/nri.tar.gz nri-e2e:~ --zone=us-central1-a

# then on the VM:
tar xzf nri.tar.gz   # creates ~/nri
```

---

## Phase 1: Build containerd with the patched NRI

The new `ValidateContainerUpdate` / `UpdatesRejected` RPCs live in the
adaptation, which is compiled *into* containerd. So we build containerd
from source with the branch replacing its NRI dependency.

```bash
mkdir -p ~/src && cd ~/src
git clone --depth=1 https://github.com/containerd/containerd
cd containerd
go mod edit -replace github.com/containerd/nri=$HOME/nri
go mod tidy

# containerd builds from a vendor/ directory: re-sync it so it picks up
# the replaced (patched) NRI module. Without this the build fails with
# "inconsistent vendoring ... not marked as replaced in vendor/modules.txt".
go mod vendor

CGO_ENABLED=0 go build -o bin/containerd ./cmd/containerd
file bin/containerd   # should say "statically linked"
```

You can sanity-check that your branch actually got vendored (do this every
time you rebuild after switching branches in ~/nri, the vendor/ directory
is a snapshot and does not follow the checkout):

```bash
grep -A1 "^# github.com/containerd/nri" vendor/modules.txt | head -3
ls vendor/github.com/containerd/nri/pkg/adaptation/state.go   # file only on this branch
grep -c "UPDATES_REJECTED" vendor/github.com/containerd/nri/pkg/api/api.proto  # >= 1
```

If `state.go` is missing, ~/nri was not on the branch when `go mod vendor`
ran: `git checkout validate-container-update` in ~/nri, re-run
`go mod vendor`, rebuild, and re-deploy. With an upstream NRI vendored
instead, both test plugins fail to start with
`invalid plugin events: 0x8000` (mutator) and `0xe000` (validator),
because upstream does not know the two new event bits.

After rebuilding the containerd binary there is no need to recreate the
cluster: hot-swap the binary in the running node instead. Discover the
path the service actually execs through the running process (do NOT
assume it, see 2.1):

```bash
REAL_PATH=$(docker exec nri-control-plane sh -c 'readlink -f /proc/$(pidof containerd)/exe')
docker cp bin/containerd nri-control-plane:$REAL_PATH
docker exec nri-control-plane systemctl restart containerd
```

Notes:

- `CGO_ENABLED=0` produces a static binary that will run inside the kind
  node image regardless of glibc versions.
- If `go mod tidy` or the build fails because containerd's main branch
  expects a different NRI API version, check out a containerd tag whose
  `go.mod` pins `github.com/containerd/nri` closest to your branch
  (v0.12.x) and retry, for example `git checkout v2.2.2`.

---

## Phase 2: Custom kind node image and cluster

### 2.1 Bake the patched containerd into a node image

**Find the containerd binary the node's systemd service actually runs**
(the `command -v containerd` lookup can point elsewhere than the service
ExecStart, and baking the binary to the wrong path leaves the stock
containerd running, with confusing symptoms much later):

```bash
docker run --rm --entrypoint sh kindest/node:v1.33.1 \
  -c 'grep -h ExecStart /etc/systemd/system/containerd.service /lib/systemd/system/containerd.service 2>/dev/null; command -v containerd'
# note the binary path from the ExecStart= line and use it in the COPY below

cat > Dockerfile.kind <<EOF
FROM kindest/node:v1.33.1
COPY bin/containerd <the-path-from-ExecStart>
EOF

docker build -t kindest/node:nri-e2e -f Dockerfile.kind .
```

After the cluster is up, verify the RUNNING process is the patched build:

```bash
docker exec nri-control-plane sh -c 'grep -ac UpdatesRejected /proc/$(pidof containerd)/exe'
# >= 1: the running containerd contains this branch's NRI (the string comes
# from the new UpdatesRejected RPC registered by the patched api package)
```

### 2.2 Create the cluster

```bash
cd ~/nri/test/e2e
kind create cluster --config kind-config.yaml --image kindest/node:nri-e2e
kubectl get nodes    # wait for nri-control-plane Ready
docker exec nri-control-plane containerd --version
```

---

## Phase 3: Build the test plugins

The plugin sources are in `test/e2e/` in this repo (already compile-verified
against the branch):

- `mutator/` — bundles violating updates into create/update/stop responses,
  makes unsolicited update requests, and can return a violating sync batch.
- `validator/` — enforces the CPU quota policy for adjustments and updates,
  logs the full validation context, and can deliberately hang.

```bash
cd ~/nri/test/e2e
go mod tidy
CGO_ENABLED=0 go build -o out/mutator ./mutator
CGO_ENABLED=0 go build -o out/validator ./validator
```

---

## Phase 4: Deploy plugins and enable NRI

```bash
NODE=nri-control-plane

# plugin directories and logs
docker exec $NODE mkdir -p /opt/nri/plugins /etc/nri/conf.d /var/log

# plugin binaries (NN-name selects the invocation order)
docker cp out/mutator    $NODE:/opt/nri/plugins/10-mutator
docker cp out/validator  $NODE:/opt/nri/plugins/90-validator
docker exec $NODE chmod +x /opt/nri/plugins/10-mutator /opt/nri/plugins/90-validator

# plugin configurations
cat > 10-mutator.conf <<'EOF'
logFile: /var/log/nri-mutator.log
targetName: target
syncViolate: false
EOF
cat > 90-validator.conf <<'EOF'
logFile: /var/log/nri-validator.log
maxQuota: 200000
hangSeconds: 0
EOF
docker cp 10-mutator.conf  $NODE:/etc/nri/conf.d/10-mutator.conf
docker cp 90-validator.conf $NODE:/etc/nri/conf.d/90-validator.conf

# enable NRI in containerd (accept external connections for Test 5)
docker exec $NODE bash -c '
  grep -q "io.containerd.nri" /etc/containerd/config.toml ||
  printf "\n[plugins.\"io.containerd.nri.v1.nri\"]\n  disable = false\n  accept_connections = true\n" >> /etc/containerd/config.toml'
docker exec $NODE systemctl restart containerd
```

### Verify registration (Test 0: baseline)

```bash
docker exec $NODE journalctl -u containerd --no-pager -n 100 | grep -i nri
```

Expected, in order:

```
starting pre-installed NRI plugin "10-mutator"...
pre-installed NRI plugin "10-mutator" synchronization success
starting pre-installed NRI plugin "90-validator"...
pre-installed NRI plugin "90-validator" synchronization success
plugin invocation order
  #1: "10-mutator" (pre-connected:10-mutator[...])
  #2: "90-validator" (pre-connected:90-validator[...])
container update validator plugins
  "90-validator" (...)
```

The last block is the branch working: `90-validator` was placed into the
**updateValidators** registry.

```bash
docker exec $NODE cat /var/log/nri-mutator.log    # "mutator configured..."
docker exec $NODE cat /var/log/nri-validator.log  # "validator configured..."
```

Deploy the target pod and record its baseline:

```bash
kubectl apply -f target-pod.yaml
kubectl wait --for=condition=Ready pod/target --timeout=60s
./check-cpu.sh target        # -> target (<id>): 200000 100000   (= 2 CPUs)
```

---

## Phase 5: The test cases

Throughout: `NODE=nri-control-plane`. Each test creates a fresh `trigger`
pod whose `nri-e2e.test/mode` annotation steers the mutator.

### Test 1 — `UPDATE_CAUSE_CREATE`: rejection fails the create

**What it proves:** updates bundled into a create response are validated,
and a rejection fails the whole create request (design doc §7.1).

```bash
sed -i 's/mode: ".*"/mode: "create-reject"/' trigger-pod.yaml
kubectl apply -f trigger-pod.yaml
```

Verify (kubelet retries the create, so the pod stays in ContainerCreating):

```bash
kubectl get pod trigger                       # ContainerCreating (never starts)
kubectl describe pod trigger | grep -A3 Events # "Failed to create container" with:
                                              # validator "90-validator" rejected container update,
                                              # reason: policy: CPU quota 400000 exceeds maximum of 200000...
docker exec $NODE tail -n 4 /var/log/nri-validator.log
# ValidateContainerUpdate: cause=UPDATE_CAUSE_CREATE requestingPlugin="" updates=1 ...
docker exec $NODE tail -n 4 /var/log/nri-mutator.log
# CreateContainer: ... mode="create-reject" ... bundling violating update ...
./check-cpu.sh target                         # UNCHANGED: 200000 100000
kubectl delete pod trigger --force --grace-period=0
```

**Pass criteria:** pod never starts, the validator error surfaces in the
pod events, the target is untouched.

### Test 2 — `UPDATE_CAUSE_UPDATE`: rejection fails the update

**What it proves:** updates bundled into an update request are validated,
the whole batch fails (all-or-nothing), and even the *user-requested* part
of the update is left unapplied (design doc §7.2).

The simplest way to trigger a genuine `UpdateContainer` event is `crictl
update` inside the node (it calls the same CRI API kubelet uses).

```bash
sed -i 's/mode: ".*"/mode: "update-reject"/' trigger-pod.yaml
kubectl apply -f trigger-pod.yaml
kubectl wait --for=condition=Ready pod/trigger --timeout=60s

docker exec $NODE bash -c '
  CID=$(crictl ps --name work -q | head -1)
  crictl update --cpu-quota 50000 $CID'
```

Verify:

```bash
# crictl prints the rejection as the error of the CRI call, e.g.:
#   updating container ...: validator "90-validator" rejected container update,
#   reason: policy: CPU quota 400000 exceeds maximum of 200000 ...
docker exec $NODE tail -n 3 /var/log/nri-validator.log
# ValidateContainerUpdate: cause=UPDATE_CAUSE_UPDATE ...
./check-cpu.sh target    # UNCHANGED: 200000 100000 (the mutator's bundle was dropped)
./check-cpu.sh work      # UNCHANGED: 100000 100000 (kubelet's own part failed too: all-or-nothing)
kubectl delete pod trigger --grace-period=0
```

**Pass criteria:** the crictl call errors out with the validator's reason;
neither the target nor the trigger container changed.

*Alternative (optional):* a real kubelet-driven update via in-place pod
resize (`InPlacePodVerticalScaling`, beta and on by default in k8s 1.33):
`kubectl patch pod trigger --patch ...` with new CPU limits. Kubelet will
retry the failed update and log it; the cgroup stays unchanged.

### Test 3 — `UPDATE_CAUSE_UNSOLICITED`: rejection and approval

**What it proves:** unsolicited plugin updates are validated, a rejection
comes back as the error of the plugin's own RPC, and an approval is applied
(design doc §7.3).

First an approved update:

```bash
sed -i 's/mode: ".*"/mode: "unsolicited-ok"/' trigger-pod.yaml
kubectl apply -f trigger-pod.yaml
kubectl wait --for=condition=Ready pod/trigger --timeout=60s
sleep 5
docker exec $NODE tail -n 3 /var/log/nri-mutator.log
# unsolicited update (policy-compliant) APPLIED to <target-id> (quota=100000, failed=0)
./check-cpu.sh target    # CHANGED: 100000 100000  (= 1 CPU)
docker exec $NODE tail -n 2 /var/log/nri-validator.log
# ValidateContainerUpdate: cause=UPDATE_CAUSE_UNSOLICITED requestingPlugin="10-mutator" ...
kubectl delete pod trigger --grace-period=0
```

Note the validator's log line: `requestingPlugin="10-mutator"` and the
resolved pod/container are attached — this is the `updateTargets` state
tracking at work (design doc §6.4).

Then a rejected one:

```bash
sed -i 's/mode: ".*"/mode: "unsolicited-reject"/' trigger-pod.yaml
kubectl apply -f trigger-pod.yaml
kubectl wait --for=condition=Ready pod/trigger --timeout=60s
sleep 5
docker exec $NODE tail -n 3 /var/log/nri-mutator.log
# unsolicited update (policy-violating) REJECTED: validator "90-validator" rejected container update... [failed=1]
./check-cpu.sh target    # UNCHANGED: 100000 100000
kubectl delete pod trigger --grace-period=0
```

**Pass criteria:** the plugin learns the rejection synchronously from its
own call (no `UpdatesRejected` needed), the target is untouched.

### Test 4 — `UPDATE_CAUSE_STOP`: stop proceeds, updates dropped, notification sent

**What it proves:** a rejection cannot un-stop a container, so the updates
are dropped instead and subscribers are notified via `UpdatesRejected`
(design doc §7.4).

```bash
sed -i 's/mode: ".*"/mode: "stop-reject"/' trigger-pod.yaml
kubectl apply -f trigger-pod.yaml
kubectl wait --for=condition=Ready pod/trigger --timeout=60s

kubectl delete pod trigger     # SUCCEEDS - the stop is not blocked
sleep 5
docker exec $NODE tail -n 6 /var/log/nri-mutator.log
# StopContainer: pod="trigger" ... mode="stop-reject"
# UpdatesRejected notification: 1 updates, cause=UPDATE_CAUSE_STOP, containers=[<target-id>],
#   reason="validator \"90-validator\" rejected container update, ..."
docker exec $NODE tail -n 4 /var/log/nri-validator.log
# ValidateContainerUpdate: cause=UPDATE_CAUSE_STOP ...
# UpdatesRejected notification: ... (the validator is subscribed too)
./check-cpu.sh target          # UNCHANGED: 100000 100000
```

**Pass criteria:** the pod deletion succeeds, both plugins logged the
`UpdatesRejected` notification, the target is untouched.

### Test 5 — `UPDATE_CAUSE_SYNCHRONIZE` (external plugin): sync fails, plugin dropped

**What it proves:** a plugin that reconnects with a violating
reconciliation batch gets notified and is not registered (design doc §7.5).

To get a *validated* sync, the mutator must synchronize **after** the
validator is registered. That is naturally true for a plugin connecting
over the socket as an *external* plugin (the pre-installed case has a
known gap, see Test 5b). The same binary works as an external plugin.

```bash
# keep syncViolate ON this time
docker exec $NODE bash -c 'sed -i "s/syncViolate: false/syncViolate: true/" /etc/nri/conf.d/10-mutator.conf'

# move the mutator out of pre-installed plugins and restart containerd
docker exec $NODE bash -c 'mv /opt/nri/plugins/10-mutator /root/10-mutator'
docker exec $NODE systemctl restart containerd
# (the node may briefly go NotReady while containerd restarts; it recovers)
kubectl wait --for=condition=Ready node/nri-control-plane --timeout=120s

# launch the mutator as an external plugin, connecting to /var/run/nri/nri.sock
docker exec -d $NODE /bin/sh -c '/root/10-mutator >> /var/log/nri-mutator-ext.out 2>&1'
sleep 5

# verify the rejection sequence
docker exec $NODE journalctl -u containerd --no-pager -n 40 | grep -iE "synchron|plugin"
# expected: "synchronizing plugin ..." then "failed to synchronize plugin: validator ..."
docker exec $NODE tail -n 5 /var/log/nri-mutator.log
# Synchronize: ... returning violating reconciliation update ...
# UpdatesRejected notification: ... cause=UPDATE_CAUSE_SYNCHRONIZE ...
./check-cpu.sh target
# UNCHANGED: the violating batch was dropped

# restore: external mutator exits on sync failure, revert config and plugin placement
docker exec $NODE bash -c 'sed -i "s/syncViolate: true/syncViolate: false/" /etc/nri/conf.d/10-mutator.conf'
docker exec $NODE bash -c 'mv /root/10-mutator /opt/nri/plugins/10-mutator'
docker exec $NODE systemctl restart containerd
kubectl wait --for=condition=Ready node/nri-control-plane --timeout=120s
docker exec $NODE journalctl -u containerd --no-pager -n 30 | grep -c "synchronization success"  # 2 plugins
```

**Pass criteria:** the external mutator received `UpdatesRejected`
(`cause=UPDATE_CAUSE_SYNCHRONIZE`, `requestedBy` = itself, so only the
mutator is notified), failed synchronization, and was not registered.

### Test 5b — SYNCHRONIZE gap with pre-installed plugins (documents current behavior)

**This test documents a bug found while writing these tests**, so you can
decide whether to fix it before shipping the branch.

```bash
# syncViolate ON for the PRE-INSTALLED mutator, then restart containerd
docker exec $NODE bash -c 'sed -i "s/syncViolate: false/syncViolate: true/" /etc/nri/conf.d/10-mutator.conf'
docker exec $NODE systemctl restart containerd
kubectl wait --for=condition=Ready node/nri-control-plane --timeout=120s
sleep 3

docker exec $NODE tail -n 3 /var/log/nri-validator.log
# NO ValidateContainerUpdate line for the sync - the batch was NOT validated
./check-cpu.sh target
# CHANGED: 400000 100000 - the violating sync batch was APPLIED
```

**Why:** in `startPlugins` (pkg/adaptation/adaptation.go), the validator
registries (`r.updateValidators`) are populated by `sortPlugins()` only
*after* every pre-installed plugin has already synchronized. Each
pre-installed plugin's sync batch is therefore validated against an empty
validator list, i.e. not validated at all. External late connections
(Test 5) hit the validated path because by then the registries are
populated.

**Suggested fix:** populate the plugin and validator registries
(`r.plugins = plugins; r.sortPlugins()`) *before* the initial
synchronization loop, so sync-time validation sees all configured plugins.
A validator does not need to have synchronized itself to validate.
Also note the sync loop iterates plugins in directory-listing order;
sorting before the loop would make sync deterministic in index order too.

After documenting, undo the damage:

```bash
docker exec $NODE bash -c 'sed -i "s/syncViolate: true/syncViolate: false/" /etc/nri/conf.d/10-mutator.conf'
docker exec $NODE systemctl restart containerd
# the target is now running with a 4-CPU quota; reset it for the next tests
kubectl delete pod target --grace-period=0
kubectl apply -f target-pod.yaml
kubectl wait --for=condition=Ready pod/target --timeout=60s
./check-cpu.sh target        # back to 200000 100000
```

### Test 6a — edge case: no validators, validation is a no-op

**What it proves:** with no update validators subscribed, nothing changes
for existing deployments (zero overhead, zero behavior change).

```bash
docker exec $NODE bash -c 'mv /opt/nri/plugins/90-validator /root/90-validator'
docker exec $NODE systemctl restart containerd
kubectl wait --for=condition=Ready node/nri-control-plane --timeout=120s

sed -i 's/mode: ".*"/mode: "unsolicited-reject"/' trigger-pod.yaml
kubectl apply -f trigger-pod.yaml
kubectl wait --for=condition=Ready pod/trigger --timeout=60s
sleep 5
docker exec $NODE tail -n 3 /var/log/nri-mutator.log
# unsolicited update (policy-violating) APPLIED ... - no validator, no gate
./check-cpu.sh target    # CHANGED: 400000 100000

kubectl delete pod trigger --grace-period=0
docker exec $NODE bash -c 'mv /root/90-validator /opt/nri/plugins/90-validator'
docker exec $NODE systemctl restart containerd
kubectl wait --for=condition=Ready node/nri-control-plane --timeout=120s
```

**Pass criteria:** the exact same violating request that was rejected in
Test 3 now goes through; nothing else changed.

### Test 6b — edge case: update for a non-existent container

**What it proves:** an update that cannot be resolved to a tracked
container is still validated (with no pod/container context), letting the
validator reject it on its own grounds.

```bash
sed -i 's/mode: ".*"/mode: "unknown-ctr"/' trigger-pod.yaml
kubectl apply -f trigger-pod.yaml
kubectl wait --for=condition=Ready pod/trigger --timeout=60s
sleep 5
docker exec $NODE tail -n 3 /var/log/nri-mutator.log
# unsolicited update (unknown container id) REJECTED: ...
docker exec $NODE tail -n 2 /var/log/nri-validator.log
# ValidateContainerUpdate: ... resolvedPods=0 resolvedContainers=0 ...
kubectl delete pod trigger --grace-period=0
```

**Pass criteria:** the validator saw `resolvedPods=0 resolvedContainers=0`
(the `updateTargets.resolve` behavior from design doc §6.4) and rejected
the update; the plugin received the rejection.

### Test 6c — edge case: validator hangs (fail-closed + timeout)

**What it proves:** a validator that fails to answer is treated as a
rejection (fail-closed), and is then dropped from the registry
(design doc §6.8).

```bash
docker exec $NODE bash -c 'sed -i "s/hangSeconds: 0/hangSeconds: 10/" /etc/nri/conf.d/90-validator.conf'
docker exec $NODE systemctl restart containerd
kubectl wait --for=condition=Ready node/nri-control-plane --timeout=120s

sed -i 's/mode: ".*"/mode: "unsolicited-ok"/' trigger-pod.yaml   # even a COMPLIANT update must fail
kubectl apply -f trigger-pod.yaml
kubectl wait --for=condition=Ready pod/trigger --timeout=60s
sleep 8
docker exec $NODE tail -n 4 /var/log/nri-mutator.log
# unsolicited update ... REJECTED: ... (deadline exceeded / timeout error)
./check-cpu.sh target    # UNCHANGED

docker exec $NODE journalctl -u containerd --no-pager -n 80 | grep -i "closing plugin"
# the validator was dropped after the timeout
kubectl delete pod trigger --grace-period=0

# restore
docker exec $NODE bash -c 'sed -i "s/hangSeconds: 10/hangSeconds: 0/" /etc/nri/conf.d/90-validator.conf'
docker exec $NODE systemctl restart containerd
kubectl wait --for=condition=Ready node/nri-control-plane --timeout=120s
```

**Pass criteria:** even a policy-compliant update was rejected while the
validator hung (fail-closed), the validator was dropped after the timeout,
and the target was untouched.

---

## Cleanup

```bash
kind delete cluster --name nri
gcloud compute instances delete nri-e2e --zone=us-central1-a
```

## Troubleshooting

| Symptom | Fix |
|---|---|
| `docker: permission denied` on the VM | log out/in after `usermod -aG docker` |
| containerd build fails on `go mod tidy` | containerd main and your NRI branch may have drifted; check out a containerd tag pinning nri v0.12.x (e.g. `v2.2.2`) |
| containerd fails to start in the node | `docker exec nri-control-plane journalctl -u containerd --no-pager -n 50`; if it is a glibc/symbol error, rebuild with `CGO_ENABLED=0` |
| No NRI lines in the journal | the config.toml section was not appended (TOML parse error?) or `disable = true`; check `docker exec nri-control-plane containerd config dump | grep -A3 nri` |
| Plugin not registered | binary not executable (`chmod +x`), wrong name format (`NN-name`), or registration timed out (journal says so) |
| Node NotReady after a containerd restart | expected briefly; wait for recovery (`kubectl wait --for=condition=Ready node/...`) |
| `crictl update` flag errors | `docker exec nri-control-plane crictl update --help`; flags are `--cpu-quota`, `--cpu-period`, `--memory`, ... |
| Pod stuck deleting | `kubectl delete pod <name> --force --grace-period=0` |

## Files

| File | Purpose |
|---|---|
| `test/e2e/mutator/main.go` | annotation-steered mutating test plugin |
| `test/e2e/validator/main.go` | policy validator test plugin (with hang mode) |
| `test/e2e/kind-config.yaml` | kind cluster config |
| `test/e2e/target-pod.yaml` | the container whose resources get updated (2 CPUs) |
| `test/e2e/trigger-pod.yaml` | the annotation-steered trigger pod |
| `test/e2e/check-cpu.sh` | reads a container's live `cpu.max` inside the node |
