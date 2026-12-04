#!/usr/bin/env bash
# Configure the operator after make deploy-bink installs its Helm chart.
set -euo pipefail

: "${KUBECONFIG:?must be set}"
: "${KUBECTL:=kubectl}"
cd "$(dirname "${BASH_SOURCE[0]}")/.."

cert_dir=$(mktemp -d)
trap 'rm -rf -- "$cert_dir"' EXIT
GOTOOLCHAIN=auto go run ./hack/metrics-cert -dir "$cert_dir"
"$KUBECTL" --kubeconfig "$KUBECONFIG" -n bootc-operator create secret generic \
    bootc-operator-metrics-tls --type=kubernetes.io/tls \
    --from-file="tls.crt=$cert_dir/tls.crt" \
    --from-file="tls.key=$cert_dir/tls.key" \
    --from-file="ca.crt=$cert_dir/ca.crt" \
    --dry-run=client -o yaml | \
    "$KUBECTL" --kubeconfig "$KUBECONFIG" apply -f -

"$KUBECTL" --kubeconfig "$KUBECONFIG" wait --for=condition=Established \
    crd/bootcoperatorconfigs.node.bootc.dev --timeout=1m
"$KUBECTL" --kubeconfig "$KUBECONFIG" apply -f config/bink/operator-config.yaml
"$KUBECTL" --kubeconfig "$KUBECONFIG" -n bootc-operator rollout restart \
    deployment/bootc-operator-controller
"$KUBECTL" --kubeconfig "$KUBECONFIG" -n bootc-operator rollout status \
    deployment/bootc-operator-controller --timeout=3m
