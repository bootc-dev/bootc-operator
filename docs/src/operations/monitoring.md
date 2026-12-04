# Monitoring

The controller exposes Prometheus metrics on an authenticated HTTPS endpoint,
port 8443, through the `bootc-operator-metrics` Service. Helm and `install.yaml`
both install the Service and the `metrics-auth` and `metrics-reader` ClusterRoles.
Neither installation creates a ServiceMonitor, scrape credentials, or a binding
for `metrics-reader`: those belong to the Prometheus administrator.

## Exposed metrics

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `bootcoperator_pool_nodes_total` | Gauge | `pool` | Total nodes in a pool |
| `bootcoperator_pool_nodes_updated` | Gauge | `pool` | Nodes running the target digest |
| `bootcoperator_pool_nodes_updating` | Gauge | `pool` | Nodes being updated |
| `bootcoperator_pool_nodes_degraded` | Gauge | `pool` | Degraded nodes |
| `bootcoperator_pool_rollout_paused` | Gauge | `pool` | Paused rollout (0 or 1) |
| `bootcoperator_node_booted_image_info` | Gauge | `node`, `pool`, `image`, `digest`, `version` | Booted OS image |

Standard controller-runtime metrics are exposed on the same endpoint.

## TLS certificate

Without a configuration, the metrics server generates a self-signed certificate.
For verified TLS, provision a `kubernetes.io/tls` Secret in the operator namespace
with `tls.crt`, `tls.key`, and a `ca.crt` that Prometheus can trust. The server
certificate must cover `bootc-operator-metrics.bootc-operator.svc`. Set the
Secret name in the cluster-scoped `BootcOperatorConfig`:

```yaml
apiVersion: node.bootc.dev/v1alpha1
kind: BootcOperatorConfig
metadata:
  name: cluster
spec:
  controller:
    metrics:
      tlsSecretRef:
        name: bootc-operator-metrics-tls
```

Restart the controller after changing the Secret **name** or adding the CR;
certificate **contents** rotate without a restart. A missing or invalid Secret
does not stop reconciliation: TLS handshakes fail until it becomes valid. There
is no fallback to a self-signed certificate once `tlsSecretRef` is configured.
The controller reads `tls.crt` and `tls.key`; only Prometheus reads `ca.crt`.

If cert-manager is installed, a CA-based issuer can create the Secret (replace
`operator-ca` with your existing CA issuer):

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: bootc-operator-metrics
  namespace: bootc-operator
spec:
  secretName: bootc-operator-metrics-tls
  dnsNames:
  - bootc-operator-metrics.bootc-operator.svc
  issuerRef:
    name: operator-ca
    kind: Issuer
```

The issuer must populate `ca.crt`. Other certificate issuers work if they
produce the same Secret keys and DNS name. cert-manager is not required by the
operator or installed by the chart.

## Prometheus discovery

Install Prometheus Operator (for example with
[kube-prometheus-stack](https://github.com/prometheus-community/helm-charts/tree/main/charts/kube-prometheus-stack)).
Configure Prometheus to discover ServiceMonitors in `bootc-operator` and to
select the ServiceMonitor's labels. Default kube-prometheus-stack installations
select ServiceMonitors with `release: <Prometheus Helm release>`; examples below
assume `release: monitoring`. Adjust the label or relax the Prometheus
`serviceMonitorSelector`. The ServiceMonitor **must** be in the operator
namespace because Prometheus Operator reads its referenced Secrets there.

### Option 1: dedicated scraper identity

Create an identity scoped to `/metrics` and a long-lived token Secret:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: bootc-metrics-scraper
  namespace: bootc-operator
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: bootc-metrics-scraper
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: bootc-operator-metrics-reader
subjects:
- kind: ServiceAccount
  name: bootc-metrics-scraper
  namespace: bootc-operator
---
apiVersion: v1
kind: Secret
metadata:
  name: bootc-metrics-scraper-token
  namespace: bootc-operator
  annotations:
    kubernetes.io/service-account.name: bootc-metrics-scraper
type: kubernetes.io/service-account-token
```

Wait for Kubernetes to populate the Secret's `token` key. Rotate by removing
`data.token` from this Secret, not by deleting the Secret; Kubernetes issues
a fresh token. Protect this long-lived Secret like any other credential.

With a configured TLS Secret, apply this ServiceMonitor in `bootc-operator`:

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: bootc-operator
  namespace: bootc-operator
  labels:
    release: monitoring
spec:
  namespaceSelector:
    matchNames: [bootc-operator]
  selector:
    matchLabels:
      app.kubernetes.io/name: bootc-operator
      app.kubernetes.io/component: controller
  endpoints:
  - port: https
    scheme: https
    authorization:
      type: Bearer
      credentials:
        name: bootc-metrics-scraper-token
        key: token
    tlsConfig:
      ca:
        secret:
          name: bootc-operator-metrics-tls
          key: ca.crt
      serverName: bootc-operator-metrics.bootc-operator.svc
```

Prometheus scrapes pod IPs, not the Service DNS name; `serverName` is needed
for verification. If `tlsSecretRef` is omitted, this dedicated-token option
can use `tlsConfig: {insecureSkipVerify: true}` instead, but verified TLS is
recommended. Never use insecure TLS with Prometheus's own identity below.

### Option 2: Prometheus scrape class

For rotating projected tokens, configure a scrape class on the Prometheus
resource (or in kube-prometheus-stack's `prometheus.prometheusSpec.scrapeClasses`):

```yaml
scrapeClasses:
- name: bootc-operator
  authorization:
    type: Bearer
    credentialsFile: /var/run/secrets/kubernetes.io/serviceaccount/token
```

Bind `bootc-operator-metrics-reader` to the Prometheus ServiceAccount (replace
its namespace and name with those of your installation):

```sh
kubectl create clusterrolebinding prometheus-bootc-metrics \
  --clusterrole=bootc-operator-metrics-reader \
  --serviceaccount=monitoring:monitoring-kube-prometheus-prometheus
```

Use the ServiceMonitor above but remove its `authorization` stanza and add
`scrapeClass: bootc-operator` under `spec`. Keep its verified
`tlsConfig` unchanged. **This option requires `tlsSecretRef` and verified TLS**:
Prometheus's own ServiceAccount token can have much broader permissions, so
never send it to an unverified endpoint. The deprecated `bearerTokenFile`
ServiceMonitor field is not used.
