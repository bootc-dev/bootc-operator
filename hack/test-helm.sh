#!/usr/bin/env bash
# Verify operator chart packaging and RBAC.
# Run: make helm-test

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
CHART_DIR="$REPO_ROOT/chart/bootc-operator"
CRD_CHART_DIR="$REPO_ROOT/chart/bootc-operator-crds"
HELM="${HELM:-helm}"
YQ="${YQ:-yq}"
NS=bootc-operator
SA=test-bootc-operator-controller

fail() { echo "FAIL: $*" >&2; exit 1; }

# A go-installed helm lacks build-time version info and assumes Kubernetes
# v1.20, which the chart's kubeVersion constraint rejects.
render() {
    "$HELM" template test "$CHART_DIR" --namespace "$NS" --kube-version 1.34.0 "$@"
}

# check MANIFESTS FLAG_ARGUMENTS NAMESPACES...
#   Asserts the namespace flag arguments in order (empty means absent), each namespace has
#   exactly one secret-reading Role bound to the controller ServiceAccount,
#   and that no ClusterRole (controller or daemon) grants access to secrets.
check() {
    local manifests="$1" flag="$2"; shift 2
    local want got roles
    want=$(printf '%s\n' "$@" | sort)

    got=$(echo "$manifests" | "$YQ" -N 'select(.kind == "Deployment") |
        .spec.template.spec.containers[0].args[] | select(test("^--pull-secret-namespaces="))')
    [ "$got" = "$flag" ] || fail "controller flag is [$got]"

    roles=$(echo "$manifests" | "$YQ" -N 'select(.kind == "Role") |
        select(.rules | any_c(.resources | any_c(. == "secrets"))) |
        .metadata.namespace + "/" + .metadata.name' | sort)
    [ "$(echo "$roles" | cut -d/ -f1)" = "$want" ] || fail "secret Roles: [$roles]"

    got=$(echo "$manifests" | "$YQ" -N 'select(.kind == "RoleBinding") |
        select(.subjects | any_c(.name == "'"$SA"'" and .namespace == "'"$NS"'")) |
        .metadata.namespace + "/" + .roleRef.name' | sort)
    # The leader election binding has no namespace in the template.
    got=$(echo "$got" | grep -v '^/')
    [ "$got" = "$roles" ] || fail "controller RoleBindings [$got], want [$roles]"

    got=$(echo "$manifests" | "$YQ" -N 'select(.kind == "ClusterRole") |
        select(.rules | any_c(.resources | any_c(. == "secrets"))) | .metadata.name')
    [ -z "$got" ] || fail "ClusterRoles grant secrets access: [$got]"
}

check_chart_separation() (
    # A local dependency build from an older checkout can leave a subchart
    # in charts/. Helm loads such archives even without a declared dependency.
    tmp=$(mktemp -d)
    trap 'rm -rf -- "$tmp"' EXIT
    cp -R "$CHART_DIR" "$tmp/operator"
    mkdir -p "$tmp/operator/charts"
    "$HELM" package "$CRD_CHART_DIR" -d "$tmp/operator/charts" >/dev/null
    "$HELM" package "$tmp/operator" -d "$tmp" >/dev/null

    version=$("$YQ" '.version' "$CHART_DIR/Chart.yaml")
    archive="$tmp/bootc-operator-$version.tgz"
    files=$(tar -tzf "$archive")
    [[ "$files" != *"/charts/bootc-operator-crds/"* ]] || fail "operator package contains the CRD chart"

    for chart in "$CHART_DIR" "$archive"; do
        kinds=$("$HELM" template test "$chart" --kube-version 1.34.0 --include-crds |
            "$YQ" -N '.kind | select(. == "CustomResourceDefinition" or . == "Deployment" or . == "DaemonSet")' |
            sort)
        [ "$kinds" = $'DaemonSet\nDeployment' ] || fail "unexpected workloads or CRDs in $chart: [$kinds]"
    done
)

check_chart_separation

check "$(render)" "" "$NS"
# Duplicates and the release namespace itself must not produce extra RBAC.
check "$(render --set "pullSecretNamespaces={team-a,$NS,team-b,team-a}")" \
    "--pull-secret-namespaces=$NS,team-a,team-b" "$NS" team-a team-b

# Explicit extra arguments follow Helm-derived flags; CR fields still take precedence.
check "$(render --set-string 'controller.extraArgs[0]=--pull-secret-namespaces=')" \
    "--pull-secret-namespaces=" "$NS"
check "$(render --set 'pullSecretNamespaces={team-a}' \
    --set-string 'controller.extraArgs[0]=--pull-secret-namespaces=')" \
    "$(printf '%s\n' "--pull-secret-namespaces=$NS,team-a" "--pull-secret-namespaces=")" "$NS" team-a

for bad in "pullSecretNamespaces=team-a" "pullSecretNamespaces={team-a,}" \
    "pullSecretNamespaces={Team-A}"; do
    if render --set "$bad" >/dev/null 2>&1; then fail "accepted --set $bad"; fi
done
echo "ok"
