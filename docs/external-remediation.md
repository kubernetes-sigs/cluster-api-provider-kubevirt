# External remediation: restart instead of replace

By default, when a Cluster API `MachineHealthCheck` marks a Machine unhealthy,
the Machine is deleted and a replacement is created — a full node rebuild
(image pull, kubeadm join, addon rollout). For faults that a reboot fixes,
CAPK offers a cheaper first step through Cluster API's
[external remediation](https://cluster-api.sigs.k8s.io/tasks/automated-machine-management/healthchecking)
mechanism: restart the VirtualMachineInstance backing the Machine, and only
fall back to replacement if that does not help.

## How it works

1. A `MachineHealthCheck` with `spec.remediation.templateRef` pointing at a
   `KubevirtRemediationTemplate` creates a `KubevirtRemediation` object
   (named after the Machine, owned by it) instead of deleting the Machine.
2. The KubevirtRemediation controller deletes the Machine's
   VirtualMachineInstance, unless it is a control plane Machine, which goes
   straight to step 5. Because the VMs of the CAPK cluster templates run
   with `runStrategy: Always`, the KubeVirt VM controller immediately
   recreates the VMI — same VirtualMachine, same disks, same node name. This
   is the API-level equivalent of a power cycle.
3. If the node passes its health check again, the MachineHealthCheck
   controller deletes the `KubevirtRemediation` object (or the controller
   does, if the MachineHealthCheck leaves it behind) and nothing else
   happens.
4. If the Machine is still unhealthy after `timeoutSeconds`, the controller
   restarts the VMI again, up to `retryLimit` times.
5. When the retry budget is exhausted, or a restart cannot bring the node
   back (see [Requirements](#requirements-and-caveats)), the controller sets
   `OwnerRemediated=False` on the Machine. Its owner (MachineSet or
   KubeadmControlPlane) then replaces the Machine, as it would without
   external remediation.

## Enabling the controller

The KubevirtRemediation controller is opt-in. Install the
`KubevirtRemediation` and `KubevirtRemediationTemplate` CRDs first, then start
the CAPK manager with `--enable-remediation=true`, i.e. add the flag to the
args of the `manager` container in the `capk-controller-manager` Deployment
(`config/manager/manager.yaml` when building from source):

```yaml
args:
  - "--leader-elect"
  - "--feature-gates=MachinePool=false"
  - "--enable-remediation=true"
```

The order matters for installations that manage CRDs separately from the
controller image: a manager that watches a kind whose CRD is missing fails its
cache sync and stops, taking the other CAPK controllers down with it. With the
flag unset (the default) the manager does not watch the remediation kinds and
runs fine without the CRDs.

## Usage

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
kind: KubevirtRemediationTemplate
metadata:
  name: worker-restart
  namespace: default
  labels:
    clusterctl.cluster.x-k8s.io/move: ""
spec:
  template:
    spec:
      strategy:
        type: Reboot
        retryLimit: 2
        timeoutSeconds: 300
---
apiVersion: cluster.x-k8s.io/v1beta2
kind: MachineHealthCheck
metadata:
  name: worker-healthcheck
  namespace: default
spec:
  clusterName: my-cluster
  selector:
    matchLabels:
      cluster.x-k8s.io/deployment-name: my-workers
  checks:
    unhealthyNodeConditions:
      - type: Ready
        status: "False"
        timeoutSeconds: 300
      - type: Ready
        status: Unknown
        timeoutSeconds: 300
  remediation:
    templateRef:
      apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
      kind: KubevirtRemediationTemplate
      name: worker-restart
```

Nothing owns the template, so the `clusterctl.cluster.x-k8s.io/move` label is
needed for `clusterctl move` to take it along.

## Requirements and caveats

- The VirtualMachine must use `runStrategy: Always` (as all templates in
  `templates/` do). Under any other run strategy a deleted VMI is not
  recreated, so the Machine is handed back right away.
- The node's state must live on persistent storage (`dataVolume` /
  `persistentVolumeClaim`, as in `templates/cluster-template-persistent-storage.yaml`).
  A node rebooted from the pristine image of a `containerDisk` or `ephemeral`
  volume cannot rejoin, so such a VM is handed back right away; for most
  templates in `templates/`, remediation degrades to plain replacement.
  `emptyDisk` and `hostDisk` volumes are not inspected and must not hold node
  state.
- Pausing is honored: while `Cluster.spec.paused` is set, or the Machine or
  the KubevirtRemediation has the `cluster.x-k8s.io/paused` annotation, the
  controller neither restarts nor hands back. The MachineHealthCheck is
  paused as well, so the controller waits one more minute after the `Paused`
  conditions turn `False`, for it to re-evaluate the Machine. The paused
  annotation on the Cluster object pauses neither the MachineHealthCheck nor
  remediation.
- The `cluster.x-k8s.io/skip-remediation` annotation on the Machine is
  honored like a pause, with the same minute of grace after it is removed.
  The `RemediationSkipped` condition of the KubevirtRemediation tracks it.
- A request is left alone while it or the KubevirtMachine of its Machine
  carries an annotation passed with `--exclude-annotations`.
- A Machine whose `HealthCheckSucceeded` condition turned `True` after the
  request was created has recovered: the controller deletes the request,
  which a short-circuited MachineHealthCheck leaves behind. An older `True`
  is only trusted after the boot window of a restart, and a Machine is only
  handed back while the condition is `False`.
- The controller removes the `ExternallyRemediated` condition, which the
  MachineHealthCheck sets with the request, once the request of a recovered
  Machine is gone, or when it hands the Machine back.
- The restart is a shutdown of the guest: the node is neither cordoned nor
  drained first, just as when a node fails.
- Transient errors, such as an unreachable infrastructure cluster, are
  retried and never hand the Machine back on their own.
- Requests are expected as the MachineHealthCheck creates them: named after
  the Machine, owned by it, and labelled with `cluster.x-k8s.io/cluster-name`.
- `timeoutSeconds` only has to outlast a normal boot of the node.
- Control plane Machines are not restarted. The controller hands them back to
  their owner (for example KubeadmControlPlane) right away, whose remediation
  guards etcd quorum, so a MachineHealthCheck of control plane Machines with
  this template behaves as without one.
