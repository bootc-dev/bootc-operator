# Helm charts

## Prerequisites

- Kubernetes >= 1.34
- Helm 3

## Install

Install two Helm releases in the `bootc-operator` namespace. The
`bootc-operator-crds` chart owns the cluster-wide API definitions. The
`bootc-operator` chart installs the controller, daemon and their permissions.

For a fresh installation, replace `X.Y.Z` with a version that ships the
operator without bundled CRDs. Use the same version for both charts,
without the leading `v`. For older releases, follow the installation
instructions for that release.

1. Install the CRDs and wait for the APIs to become available.

   ```bash
   CHART_VERSION=X.Y.Z
   CHARTS=oci://ghcr.io/bootc-dev/bootc-operator/charts
   helm install bootc-operator-crds "$CHARTS/bootc-operator-crds" \
     --version "$CHART_VERSION" --namespace bootc-operator --create-namespace --wait
   ```

2. For custom settings on first startup, [apply your configuration](#configure-before-first-startup)
   before running the operator install command.

   ```bash
   helm install bootc-operator "$CHARTS/bootc-operator" \
     --version "$CHART_VERSION" --namespace bootc-operator
   ```

By default the operator chart uses the image
`ghcr.io/bootc-dev/bootc-operator:<appVersion>` defined by `Chart.yaml`.

### Install from a local checkout

```bash
make helm
helm install bootc-operator-crds ./chart/bootc-operator-crds \
  --namespace bootc-operator --create-namespace --wait
helm install bootc-operator ./chart/bootc-operator --namespace bootc-operator
```

The checked-in `appVersion` can lag behind the source. To test the current
code, use the [custom image](#custom-image) example in place of the final
command and point it at an image built from your checkout.

### Configure before first startup

Neither chart creates a `BootcOperatorConfig` instance. After installing
the CRDs and before installing the operator, check for an existing instance.

```bash
kubectl get bootcoperatorconfigs
```

If one exists, edit it. Otherwise, prepare `operator-config.yaml` using
the [configuration example](operations/configuration.md) and apply it.

```bash
kubectl apply -f operator-config.yaml
```

The controller and daemon read the configuration on their first startup.
Later configuration edits still require restarting the affected workloads. If
the CR allows extra pull-secret namespaces, provision their
[namespaced permissions](operations/configuration.md#pull-secret-namespaces)
before installing the operator.

## Custom image

Override the repository and tag to use a different image:

```bash
helm install bootc-operator ./chart/bootc-operator \
  --namespace bootc-operator \
  --set image.repository=my-registry.example.com/bootc-operator \
  --set image.tag=dev
```

## Image pull policy

The chart does not set `imagePullPolicy` by default, so Kubernetes uses
its own rules (`Always` for `:latest`, `IfNotPresent` otherwise). To
override it:

```bash
helm install bootc-operator ./chart/bootc-operator \
  --namespace bootc-operator \
  --set image.pullPolicy=Always
```

## Image pull secrets

If your registry requires authentication, create the secret first, then
pass it to the chart. The secret must be in the same namespace as the
release:

```bash
kubectl create secret docker-registry my-pull-secret \
  --namespace bootc-operator \
  --docker-server=my-registry.example.com \
  --docker-username=user \
  --docker-password=pass

helm install bootc-operator ./chart/bootc-operator \
  --namespace bootc-operator \
  --set image.repository=my-registry.example.com/bootc-operator \
  --set image.tag=dev \
  --set image.pullPolicy=Always \
  --set-json 'imagePullSecrets=[{"name":"my-pull-secret"}]'
```

Alternatively, create the secret from an existing pull secret file:

```bash
kubectl create secret generic my-pull-secret \
  --namespace bootc-operator \
  --from-file=.dockerconfigjson=$HOME/.docker/config.json \
  --type=kubernetes.io/dockerconfigjson
```

## Pool pull secret namespaces

`pullSecretNamespaces` configures extra namespaces for pool `pullSecretRef`
references. This is separate from `imagePullSecrets`, which authenticates pulling
the operator's own image. The release namespace is always allowed.

Configure the namespace list and its permissions as follows:

- **Helm:** set `pullSecretNamespaces` to existing namespace names. Helm creates
  their Secret permissions and supplies a CLI value used when the CR field is omitted.
- **BootcOperatorConfig:** its namespace list takes precedence over the Helm CLI
  value. Grant access to every namespace in that list, either through matching
  Helm values or the [RBAC example](operations/configuration.md#pull-secret-namespaces).
  The CR does not create or remove permissions.

For Helm-managed access:

```bash
helm upgrade --install bootc-operator ./chart/bootc-operator \
  --namespace bootc-operator \
  --set-json 'pullSecretNamespaces=["team-a","team-b"]'
```

See [precedence](operations/configuration.md#precedence-and-startup-failures)
for CR overrides and CLI fallback, including restricting access to the operator namespace.

## Upgrade

> **Warning** These commands assume separate releases. If your operator
> release still owns the CRDs, a direct upgrade can delete the CRDs and
> all their instances.

Upgrade the CRDs first. Use the same target version for both charts.

```bash
CHART_VERSION=X.Y.Z
CHARTS=oci://ghcr.io/bootc-dev/bootc-operator/charts
helm upgrade bootc-operator-crds "$CHARTS/bootc-operator-crds" \
  --version "$CHART_VERSION" --namespace bootc-operator --wait
helm upgrade bootc-operator "$CHARTS/bootc-operator" \
  --version "$CHART_VERSION" --namespace bootc-operator
```

## Uninstall

If you plan to remove **both** releases, delete your `BootcNodePool`
resources and wait for deletion to finish while the controller is still
running. It must clean up managed nodes and remove each pool's finalizer.

Uninstall the operator. With separate releases, this command preserves
the CRDs and all remaining instances.

```bash
helm uninstall bootc-operator --namespace bootc-operator
```

Keep the namespace while the CRD release exists. Helm stores the release
records there.

> **Warning** Uninstalling `bootc-operator-crds` deletes all `BootcNodePool`,
> `BootcNode` and `BootcOperatorConfig` instances across the cluster.

Only run the following command if you also intend to remove the APIs
and their data.

```bash
helm uninstall bootc-operator-crds --namespace bootc-operator
```

After removing both releases, you can delete the namespace if nothing else
uses it. This also removes the controller-created `bootc-pull-secrets`
Secret and any pull secrets you created there.

```bash
kubectl delete namespace bootc-operator
```

## Regenerating the chart

Most Helm templates are generated from the kustomize manifests. After
changing CRDs, RBAC rules, deployments, or service accounts under
`config/`, regenerate the chart:

```bash
make helm
```

## Values

| Key | Default | Description |
|-----|---------|-------------|
| `image.repository` | `ghcr.io/bootc-dev/bootc-operator` | Operator image repository |
| `image.tag` | `""` (uses `appVersion`) | Operator image tag |
| `image.pullPolicy` | not set | Kubernetes image pull policy |
| `imagePullSecrets` | `[]` | List of pull secret references |
| `pullSecretNamespaces` | `[]` | Extra pool pull-secret namespaces; non-empty values configure a CLI fallback and namespaced RBAC |
| `controller.extraArgs` | `[]` | Extra arguments for the controller |
| `daemon.extraArgs` | `[]` | Extra arguments for the node daemon |
