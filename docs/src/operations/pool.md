# Managing a pool

## Creating a pool

A `BootcNodePool` tells the operator which nodes to manage and what OS image
they should be running. Create one by applying a manifest to your cluster:

```yaml
apiVersion: node.bootc.dev/v1alpha1
kind: BootcNodePool
metadata:
  name: workers
spec:
  nodeSelector:
    matchLabels:
      node-role.kubernetes.io/worker: ""
  image:
    ref: ghcr.io/bootc-dev/bink/node:latest
```

The `nodeSelector` field follows the standard Kubernetes label selector format.
Each node can belong to at most one pool, if a node matches multiple selectors,
the affected pools are marked `Degraded` with reason `NodeConflict`.

The image in ref can be specified by digest or by tag. If it is specified by tag
the bootc-operator controller will periodically checks for update. If a new image
version under that tag is detected, then a rollout is started by patching the new
digest in the bootc node spec.

Once the pool exists, the operator creates a `BootcNode` for each matching node
and begins staging the image.

## Updating the OS image

To roll out a new OS image across the pool, update `spec.image.ref` to a new
digest:

```shell
kubectl patch bootcnodepool workers --type merge -p \
  '{"spec":{"image":{"ref":"ghcr.io/bootc-dev/bink/node@sha256:newdigest..."}}}'
```

The operator stages the new image on each node, drains workloads, and reboots
nodes according to the rollout settings. Nodes that are already running the
target digest are left untouched.

### Controlling rollout concurrency

The disruptive part of a rollout (draining and rebooting nodes) is limited by
`spec.rollout.maxUnavailable`. It accepts an integer or percentage and defaults
to `1`. Image staging is non-disruptive and can proceed on all nodes in the pool
before a reboot slot is available.

The controller considers all staged nodes when filling available reboot slots.
A node that is temporarily deferred does not consume a slot, so another
eligible staged node can continue. Nodes that already hold a slot continue to
be reconciled regardless of the remaining capacity.

### Reboot policy

`spec.disruption.rebootPolicy` is `RebootOnly` by default. `AllowSoftReboot`
uses a userspace-only restart when the update allows it, but requires a bootc
that supports it on every node of the pool. If a node lacks it, the pool is
`Degraded` with reason `SoftRebootUnsupported` and no new nodes start their
reboot. Switch the pool to `RebootOnly` or upgrade bootc on those nodes.

## Monitoring a rollout

The `BootcNodePool` status shows the overall rollout progress:

```shell
kubectl get bootcnodepool workers
```

The columns `Nodes`, `Updated`, `Updating`, and `Degraded` give a quick
summary. For more detail:

```shell
kubectl get bootcnodepool workers -o yaml
```

```yaml
status:
  targetDigest: sha256:9ce7d6d15b8558c226b4c41f3b27bf1722897b0c8a66c7a84a2877bca8d049f7
  nodeCount: 10
  updatedCount: 7
  updatingCount: 2
  degradedCount: 1
  conditions:
  - type: UpToDate
    status: "False"
    reason: RolloutInProgress
    message: "7/10 updated; 2 staging, 1 rebooting"
```

The `UpToDate` condition is `True` when all nodes in the pool are running
the target digest.

Individual node progress is available through `BootcNode` resources:

```shell
kubectl get bootcnodes
```

Each `BootcNode` status reflects the output of `bootc status` on that node:
the booted image, any staged image, and the rollback entry.

## Pausing and resuming

To pause a rollout (nodes already staging will complete, but no new reboots
start):

```shell
kubectl patch bootcnodepool workers --type merge -p '{"spec":{"rollout":{"paused":true}}}'
```

To resume:

```shell
kubectl patch bootcnodepool workers --type merge -p '{"spec":{"rollout":{"paused":false}}}'
```

## Using a pull secret

If the OS image is hosted in a private registry that requires authentication,
create a Kubernetes Secret of type `kubernetes.io/dockerconfigjson` and
reference it from the pool:

```shell
kubectl create secret docker-registry my-pull-secret \
  --namespace=bootc-operator \
  --docker-server=registry.example.com \
  --docker-username=user \
  --docker-password=pass
```

```yaml
apiVersion: node.bootc.dev/v1alpha1
kind: BootcNodePool
metadata:
  name: workers
spec:
  nodeSelector:
    matchLabels:
      node-role.kubernetes.io/worker: ""
  image:
    ref: registry.example.com/my-org/node:latest
  pullSecretRef:
    name: my-pull-secret
    namespace: bootc-operator
```

The operator uses the secret in two places:

- **Tag resolution**: the controller authenticates against the registry when
  resolving a tag to a digest.
- **Node pull**: the daemon writes the credentials to `/run/ostree/auth.json`
  on each managed node, which is the highest-priority path in bootc's auth
  search order. Because `/run` is a tmpfs, the credentials do not persist
  across reboots; the daemon re-writes them on every reconcile.

If the referenced secret is missing or does not contain the
`.dockerconfigjson` key, the pool is marked `Degraded` with reason
`SecretError` and no nodes are created or updated until the secret is
available.

The operator watches the secret for changes. When the secret content is
updated (for example, after a credential rotation), the new credentials are
automatically propagated to all managed nodes without requiring any change
to the pool.

## Rolling back

To roll back, change `spec.image.ref` to the previous digest. Nodes already
running that image are left alone. Nodes that were updated go through the
usual drain and reboot cycle to return to the previous image, in the same
rollout slots as an update.

How a node returns to the previous image depends on
`spec.rollout.deployedImagePolicy`. It applies when the desired image is still
deployed on the node as its rollback entry (see `status.rollback` of the
`BootcNode`). Images that are booted, staged or not on the node are handled as
for any update.

| Policy             | What the node does                                  | `/etc`                                              |
|--------------------|-----------------------------------------------------|-----------------------------------------------------|
| `Rollback` (default) | `bootc rollback`, then a reboot                   | Restored from the previous deployment               |
| `Redeploy`         | `bootc switch`, creating a new deployment           | The current `/etc` is merged into the new deployment |

```yaml
spec:
  rollout:
    deployedImagePolicy: Redeploy
```

Things to know before choosing:

- **`/etc` changes are lost with `Rollback`.** The previous deployment boots
  again with the `/etc` it had before the update. Anything written to `/etc`
  since then is gone, for example kubeadm certificate renewals or static pod
  manifests on control-plane nodes. Use `Redeploy` to keep them. The node
  events of a rollback mention this.
- **`Redeploy` needs the ostree backend.** On composefs, `bootc switch` refuses
  an image that is already deployed, which is why `Rollback` is the default.
  Nodes that can not redeploy report the `RedeployDeployedImage` feature as
  missing in `status.bootcFeatures`. They refuse the update, report `Degraded`,
  and the pool is `Degraded` with reason `RedeployUnsupported` naming them,
  until the policy is changed to `Rollback`.
- **Soft reboots apply to rollbacks.** With `AllowSoftReboot`, a rollback with
  `Rollback` is a soft reboot when possible, like an update. If a rollback was
  already queued, for example by a daemon that crashed before rebooting, the
  node does a full reboot.
- **Only the previous deployment counts.** Pinned and other deployments are not
  used: the policy only looks at the rollback entry. Other images are staged
  with `bootc switch`.
- **The default changed.** Rolling back used to always use `bootc switch`. Pools
  created before `deployedImagePolicy` existed now behave as `Rollback`. Set
  `Redeploy` to keep the previous behavior on ostree nodes.
- **Upgrading the operator.** A daemon that predates the field does not report
  `RedeployDeployedImage`, so a `Redeploy` pool can briefly show
  `RedeployUnsupported` until the daemon is updated. Such a daemon simply runs
  `bootc switch`, which works on ostree.

A node whose booted image is the desired image is idle: the daemon cancels a
queued rollback (for example, left by an interrupted rollback after the pool was
reverted) so the next boot stays on the desired image.
