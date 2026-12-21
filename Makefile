# Image URL to use all building/pushing image targets
IMG ?= bootc-operator:dev
IMAGE_PULL_POLICY ?=
IMAGE_PULL_SECRET ?=
CONTAINER_TOOL ?= podman
# Bink cluster settings. deploy-bink and e2e share the same cluster by default.
# To use a separate dev cluster: make deploy-bink BINK_CLUSTER_NAME=dev
BINK_CLUSTER_NAME ?= e2e
KUBECONFIG_BINK ?= ./kubeconfig-$(BINK_CLUSTER_NAME)
ARTIFACTS ?= $(abspath _output/logs)
VERSION ?= dev
GIT_COMMIT ?= $(if $(shell git status --porcelain --untracked-files=no),dirty,$(shell git rev-parse HEAD))
LDFLAGS := -X github.com/bootc-dev/bootc-operator/internal/version.Version=$(VERSION) \
           -X github.com/bootc-dev/bootc-operator/internal/version.GitCommit=$(GIT_COMMIT)
DEFAULT_KUBE_MINOR ?= 1.36
BINK_NODE_DISK_IMAGE ?= ghcr.io/bootc-dev/bink/node:v$(DEFAULT_KUBE_MINOR)-fedora-44-disk
BINK_LOCAL_REGISTRY_NODE_IMAGE ?= registry.cluster.local:5000/node
E2E_REGISTRY_USER ?= e2e-user
E2E_REGISTRY_PASSWORD ?= e2e-password
# Extra namespace deploy-bink allows pull secrets from (TestPullSecretNamespaces).
E2E_PULL_SECRET_NAMESPACE ?= bootc-e2e-pull-secrets
# TestOperatorUpgrade uses the release tag without the leading "v" for
# both chart versions. Downstream can override the two OCI refs separately.
RELEASED_OPERATOR_TAG ?= v0.2.2
RELEASED_OPERATOR_CHART ?= oci://ghcr.io/bootc-dev/bootc-operator/charts/bootc-operator
RELEASED_CRDS_CHART ?= oci://ghcr.io/bootc-dev/bootc-operator/charts/bootc-operator-crds
IMG_BINK_RELEASED ?= registry.cluster.local:5000/bootc-operator-released:latest
# YEAR defines the year value used for substituting the YEAR placeholder in the boilerplate header.
YEAR ?= $(shell date +%Y)

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

print-var-%:
	@echo $($*)

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Documentation

.PHONY: docs
docs: ## Build documentation locally (requires mdBook).
	mdbook build docs

.PHONY: docs-serve
docs-serve: ## Serve documentation locally with live reload.
	mdbook serve docs --open

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate CRD and RBAC manifests.
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: helm
helm: manifests yq ## Regenerate Helm chart from Kustomize manifests.
	YQ="$(YQ)" ./hack/sync-helm.sh

.PHONY: helm-test
helm-test: helm helm-tool ## Render the Helm chart and check the output.
	HELM="$(HELM)" YQ="$(YQ)" ./hack/test-helm.sh

.PHONY: generate
generate: controller-gen ## Generate DeepCopy method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: unit
unit: manifests generate setup-envtest ## Run unit tests (envtest). V=1 for verbose. RUN=<regex> to filter.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test $(if $(V),-v) $(if $(RUN),-run '$(RUN)') $$(go list ./... | grep -v '/test/e2e$$')

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter and go-lines
	"$(GOLANGCI_LINT)" run
	$(MAKE) go-lines

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes.
	"$(GOLANGCI_LINT)" run --fix

.PHONY: go-lines
go-lines: get-golines
	@if [ "$$("$(GOLINES_BIN)" --dry-run . | wc -l)" -gt 0 ]; then \
		echo "Run make go-lines-fix"; \
		exit 1; \
	fi

.PHONY: go-lines-fix
go-lines-fix: get-golines
	"$(GOLINES_BIN)" -w .

.PHONY: vulncheck
vulncheck: govulncheck ## Check Go code for known vulnerabilities (requires network access to the Go vulnerability database).
	"$(GOVULNCHECK)" ./...

# Give external-status observation room for provisioning without changing the daemon default.
E2E_BOOTC_POLL_INTERVAL ?= 10m

# Tests quarantined via testutil.Quarantine are skipped unless this is
# set to a truthy value (e.g. 1). Works both as a make variable
# (`make e2e E2E_RUN_QUARANTINED=1`) and via the environment. See
# CONTRIBUTING.md, "Quarantining Flaky Tests".
E2E_RUN_QUARANTINED ?=

# Restricts the e2e run to some test classes: a comma-separated list of
# parallel, disruptive and exclusive (e.g. `make e2e E2E_LANE=parallel`).
# Unset runs every test. See CONTRIBUTING.md, "Test Classes and Lanes".
E2E_LANE ?=

.PHONY: e2e
e2e: ## Run e2e tests (requires: make deploy-bink). V=1 for verbose. RUN=<regex> to filter. Set E2E_RUN_QUARANTINED=1 to also run quarantined tests. E2E_LANE=<classes> to run only some test classes.
# NB: we `cd` here instead of passing a package path to `go test` so that `-v`
# actually gives us streaming output (otherwise, it spawns a subprocess for
# each package, even though we just have one here--but I really like streaming
# output...).
	rm -rf $(ARTIFACTS)
	cd test/e2e && KUBECONFIG=$(abspath $(KUBECONFIG_BINK)) \
		E2E_PROVIDER=bink \
		E2E_BOOTC_POLL_INTERVAL=$(E2E_BOOTC_POLL_INTERVAL) \
		E2E_RUN_QUARANTINED=$(E2E_RUN_QUARANTINED) \
		E2E_LANE="$(E2E_LANE)" \
		BINK_CLUSTER_NAME=$(BINK_CLUSTER_NAME) \
		BINK_NODE_DISK_IMAGE=$(BINK_NODE_DISK_IMAGE) \
		E2E_NODE_IMAGE_REGISTRY=$(BINK_LOCAL_REGISTRY_NODE_IMAGE) \
		ARTIFACTS=$(ARTIFACTS) \
		E2E_NODE_IMAGE_DIGEST=$$(skopeo inspect --tls-verify=false --format '{{.Digest}}' docker://localhost:5000/node:latest) \
		E2E_NODE_IMAGE_UPDATE_DIGEST=$$(skopeo inspect --tls-verify=false docker://localhost:5000/node:update | jq -r '.Digest') \
		E2E_NODE_IMAGE_UPDATE2_DIGEST=$$(skopeo inspect --tls-verify=false docker://localhost:5000/node:update2 | jq -r '.Digest') \
		E2E_REGISTRY_USER=$(E2E_REGISTRY_USER) E2E_REGISTRY_PASSWORD=$(E2E_REGISTRY_PASSWORD) \
		E2E_PULL_SECRET_NAMESPACE=$(E2E_PULL_SECRET_NAMESPACE) \
		$(if $(RELEASED_OPERATOR_TAG),E2E_OPERATOR_RELEASE_TAG=$(RELEASED_OPERATOR_TAG)) \
		$(if $(RELEASED_OPERATOR_TAG),E2E_OPERATOR_RELEASED_IMG=$(IMG_BINK_RELEASED)) \
		$(if $(RELEASED_OPERATOR_CHART),E2E_OPERATOR_RELEASED_CHART=$(RELEASED_OPERATOR_CHART)) \
		$(if $(RELEASED_CRDS_CHART),E2E_RELEASED_CRDS_CHART=$(RELEASED_CRDS_CHART)) \
		go test -timeout 90m -count=1 -parallel 2 $(if $(V),-v) $(if $(RUN),-run '$(RUN)') .

# EKS e2e settings
EKS_CLUSTER_NAME ?=
EKS_NODE_GROUP ?=
AWS_REGION ?=
EKS_NODE_IMAGE_REF ?=
EKS_NODE_IMAGE_UPDATE_REF ?=
EKS_NODE_IMAGE_UPDATE2_REF ?=
EKS_REGISTRY_HOST ?=
EKS_REGISTRY_USER ?=
EKS_REGISTRY_PASSWORD ?=
EKS_IMAGE_PULL_SECRET ?=
EKS_NODE_PULL_SECRET ?=

.PHONY: e2e-eks
e2e-eks: helm ## Run e2e tests against EKS. V=1 for verbose. RUN=<regex> to filter. E2E_LANE=<classes> to run only some test classes.
	rm -rf $(ARTIFACTS)
	cd test/e2e && KUBECONFIG="$(KUBECONFIG)" \
		E2E_PROVIDER=eks \
		E2E_RUN_QUARANTINED=$(E2E_RUN_QUARANTINED) \
		E2E_LANE="$(E2E_LANE)" \
		EKS_CLUSTER_NAME="$(EKS_CLUSTER_NAME)" \
		EKS_NODE_GROUP="$(EKS_NODE_GROUP)" \
		AWS_REGION="$(AWS_REGION)" \
		E2E_NODE_IMAGE_REF="$(EKS_NODE_IMAGE_REF)" \
		E2E_NODE_IMAGE_UPDATE_REF="$(EKS_NODE_IMAGE_UPDATE_REF)" \
		E2E_NODE_IMAGE_UPDATE2_REF="$(EKS_NODE_IMAGE_UPDATE2_REF)" \
		E2E_REGISTRY_AUTH=true \
		E2E_REGISTRY_HOST="$(EKS_REGISTRY_HOST)" \
		E2E_REGISTRY_USER="$(EKS_REGISTRY_USER)" \
		E2E_REGISTRY_PASSWORD="$(EKS_REGISTRY_PASSWORD)" \
		$(if $(RELEASED_OPERATOR_TAG),E2E_OPERATOR_RELEASE_TAG=$(RELEASED_OPERATOR_TAG)) \
		$(if $(RELEASED_OPERATOR_CHART),E2E_OPERATOR_RELEASED_CHART=$(RELEASED_OPERATOR_CHART)) \
		$(if $(RELEASED_CRDS_CHART),E2E_RELEASED_CRDS_CHART=$(RELEASED_CRDS_CHART)) \
		$(if $(EKS_IMAGE_PULL_SECRET),E2E_IMAGE_PULL_SECRET=$(EKS_IMAGE_PULL_SECRET)) \
		E2E_NODE_PULL_SECRET="$(EKS_NODE_PULL_SECRET)" \
		ARTIFACTS="$(ARTIFACTS)" \
		go test -timeout 60m -count=1 -parallel 2 $(if $(V),-v) $(if $(RUN),-run '$(RUN)') .

##@ Build

.PHONY: build
build: build-manager build-daemon ## Build all binaries.

.PHONY: build-manager
build-manager: ## Build manager binary.
	go build -ldflags '$(LDFLAGS)' -o bin/manager ./cmd/controller/

.PHONY: build-daemon
build-daemon: ## Build daemon binary.
	go build -ldflags '$(LDFLAGS)' -o bin/daemon ./cmd/daemon/

.PHONY: buildimg
buildimg: ## Build container image.
	$(CONTAINER_TOOL) build \
		--build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) \
		-t $(IMG) .

.PHONY: release-manifest
release-manifest: kustomize yq ## Build install manifest and optional configuration asset (override IMG).
	"$(KUSTOMIZE)" build config/default | \
		"$(YQ)" '(select(.kind == "Deployment") | .spec.template.spec.containers[] | select(.name == "manager")).image = "$(IMG)"' | \
		"$(YQ)" '(select(.kind == "DaemonSet") | .spec.template.spec.containers[] | select(.name == "daemon")).image = "$(IMG)"' \
		> install.yaml
	cp config/samples/bootc_v1alpha1_bootcoperatorconfig.yaml operator-config.yaml

.PHONY: verify-release-manifest
verify-release-manifest: release-manifest ## Check the generated release assets.
	@cmp -s config/samples/bootc_v1alpha1_bootcoperatorconfig.yaml operator-config.yaml || \
		{ echo "operator-config.yaml differs from the validated example"; exit 1; }
	@test "$$("$(YQ)" ea '[.] | map(select(.kind == "CustomResourceDefinition" and .metadata.name == "bootcoperatorconfigs.node.bootc.dev")) | length' install.yaml)" -eq 1 || \
		{ echo "install.yaml must contain the BootcOperatorConfig CRD exactly once"; exit 1; }
	@test "$$("$(YQ)" ea '[.] | map(select(.kind == "BootcOperatorConfig")) | length' install.yaml)" -eq 0 || \
		{ echo "install.yaml must not create an administrator-owned BootcOperatorConfig"; exit 1; }

.PHONY: build-update-image
build-update-image: ## Build derived node images for update testing and push to bink registry.
	@printf 'FROM localhost:5000/node:latest\nRUN touch /usr/share/update-marker\n' | \
		podman build -t localhost:5000/node:update -f - .
	podman push --tls-verify=false localhost:5000/node:update
	@printf 'FROM localhost:5000/node:latest\nRUN touch /usr/share/update-marker-2\n' | \
		podman build -t localhost:5000/node:update2 -f - .
	podman push --tls-verify=false localhost:5000/node:update2

.PHONY: push-released-operator-image
push-released-operator-image: yq ## Copy the image of the released chart to the bink registry for upgrade testing.
	img=$$(helm template bootc-operator $(RELEASED_OPERATOR_CHART) \
		--version $(RELEASED_OPERATOR_TAG:v%=%) \
		--kube-version $(DEFAULT_KUBE_MINOR).0 | \
		$(YQ) 'select(.kind == "Deployment") | .spec.template.spec.containers[] | select(.name == "manager") | .image') && \
	test -n "$$img" && \
	podman pull "$$img" && \
	podman push --tls-verify=false "$$img" localhost:5000/bootc-operator-released:latest

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	"$(KUSTOMIZE)" build config/crd | "$(KUBECTL)" apply -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config.
	"$(KUSTOMIZE)" build config/crd | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize yq ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	"$(KUSTOMIZE)" build config/default | \
		"$(YQ)" '(select(.kind == "Deployment") | .spec.template.spec.containers[] | select(.name == "manager")).image = "$(IMG)"' | \
		"$(YQ)" '(select(.kind == "DaemonSet") | .spec.template.spec.containers[] | select(.name == "daemon")).image = "$(IMG)"' | \
		$(if $(MANAGER_EXTRA_ARGS),"$(YQ)" '(select(.kind == "Deployment") | .spec.template.spec.containers[] | select(.name == "manager")).args += [$(MANAGER_EXTRA_ARGS)]' |) \
		$(if $(IMAGE_PULL_POLICY),"$(YQ)" '(select(.kind == "Deployment" or .kind == "DaemonSet") | .spec.template.spec.containers[].imagePullPolicy) = "$(IMAGE_PULL_POLICY)"' |) \
		$(if $(IMAGE_PULL_SECRET),"$(YQ)" '(select(.kind == "Deployment" or .kind == "DaemonSet") | .spec.template.spec.imagePullSecrets) = [{"name": "$(IMAGE_PULL_SECRET)"}]' |) \
		"$(KUBECTL)" apply --server-side -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

# In-cluster image used by deploy-bink after pushing to the bink registry.
# Note the :latest tag here: this makes the pull policy be Always.
IMG_BINK ?= registry.cluster.local:5000/bootc-operator-e2e:latest

# Copy with skopeo rather than `podman push`: the node disk image booted the
# source digest, and podman 5 rewrites the manifest on push, which changes it.
.PHONY: seed-node-image
seed-node-image: ## Pull the bootc node image by digest and push to the bink registry.
	bink registry start
	podman pull $(BINK_NODE_DISK_IMAGE)
	bootc_img=$$(podman inspect --format '{{index .Config.Labels "bink.bootc-image"}}' $(BINK_NODE_DISK_IMAGE)) && \
		bootc_digest=$$(podman inspect --format '{{index .Config.Labels "bink.bootc-image-digest"}}' $(BINK_NODE_DISK_IMAGE)) && \
		podman pull "$$bootc_img@$$bootc_digest" && \
		podman tag "$$bootc_img@$$bootc_digest" localhost:5000/node:latest && \
		bootc_repo=$${bootc_img%:*} && \
		skopeo copy --preserve-digests --dest-tls-verify=false \
			"docker://$$bootc_repo@$$bootc_digest" docker://localhost:5000/node:latest

.PHONY: start-bink
start-bink: seed-node-image ## Start a bink cluster (idempotent).
	bink cluster list 2>&1 | grep -qw $(BINK_CLUSTER_NAME) || { \
		node_digest=$$(skopeo inspect --tls-verify=false --format '{{.Digest}}' docker://localhost:5000/node:latest) && \
		bink cluster start --cluster-name $(BINK_CLUSTER_NAME) --node-name controller --api-port 0 --expose $(KUBECONFIG_BINK) \
		--node-image $(BINK_NODE_DISK_IMAGE) --target-imgref $(BINK_LOCAL_REGISTRY_NODE_IMAGE)@$$node_digest \
		--registry-user $(E2E_REGISTRY_USER) --registry-password $(E2E_REGISTRY_PASSWORD); }
	kubectl --kubeconfig $(KUBECONFIG_BINK) wait --for=condition=Ready node/controller --timeout=5m

.PHONY: deploy-bink
deploy-bink: start-bink helm ## Deploy to a bink cluster (requires: buildimg).
	$(MAKE) build-update-image
	$(if $(RELEASED_OPERATOR_TAG),$(MAKE) push-released-operator-image)
	podman push --tls-verify=false $(IMG) localhost:5000/bootc-operator-e2e:latest
	helm upgrade --install bootc-operator-crds ./chart/bootc-operator-crds \
		--kubeconfig $(abspath $(KUBECONFIG_BINK)) \
		--create-namespace --namespace bootc-operator --wait
	kubectl --kubeconfig $(KUBECONFIG_BINK) create namespace $(E2E_PULL_SECRET_NAMESPACE) \
		--dry-run=client -o yaml | kubectl --kubeconfig $(KUBECONFIG_BINK) apply -f -
	img="$(IMG_BINK)" && \
	helm upgrade --install bootc-operator ./chart/bootc-operator \
		--kubeconfig $(abspath $(KUBECONFIG_BINK)) \
		--namespace bootc-operator \
		--set-string image.repository="$${img%:*}" \
		--set-string image.tag="$${img##*:}" \
		--set-string image.pullPolicy=Always \
		--set-json 'pullSecretNamespaces=["$(E2E_PULL_SECRET_NAMESPACE)"]' \
		--set-string 'daemon.extraArgs[0]=--bootc-poll-interval=$(E2E_BOOTC_POLL_INTERVAL)'
	KUBECONFIG="$(abspath $(KUBECONFIG_BINK))" \
		KUBECTL="$(KUBECTL)" ./hack/deploy-bink.sh

.PHONY: gather-bink
gather-bink: ## Gather diagnostic logs from the bink cluster.
	KUBECONFIG=$(abspath $(KUBECONFIG_BINK)) \
		hack/gather-logs.sh $(ARTIFACTS)/gather-bink controller

.PHONY: teardown-bink
teardown-bink: ## Tear down the bink cluster.
	bink cluster stop --remove-data --cluster-name $(BINK_CLUSTER_NAME)
	rm -f $(KUBECONFIG_BINK)

##@ Dependencies

LOCALBIN ?= $(shell pwd -P)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

KUBECTL ?= kubectl
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
GOLINES_BIN = $(LOCALBIN)/golines
GOVULNCHECK = $(LOCALBIN)/govulncheck
YQ ?= $(LOCALBIN)/yq
HELM ?= $(LOCALBIN)/helm

KUSTOMIZE_VERSION ?= v5.8.1
CONTROLLER_TOOLS_VERSION ?= v0.20.1
GOLANGCI_LINT_VERSION ?= v2.11.4
GOVULNCHECK_VERSION ?= v1.9.0
YQ_VERSION ?= v4.53.2
HELM_VERSION ?= v3.19.0

# ENVTEST_VERSION is the version of controller-runtime release branch to fetch the envtest setup script (i.e. release-0.20)
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?([0-9]+)\.([0-9]+).*/release-\1.\2/')
# ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

.PHONY: govulncheck
govulncheck: $(GOVULNCHECK) ## Download govulncheck locally if necessary.
$(GOVULNCHECK): $(LOCALBIN)
	$(call go-install-tool,$(GOVULNCHECK),golang.org/x/vuln/cmd/govulncheck,$(GOVULNCHECK_VERSION))

.PHONY: get-golines
get-golines: $(GOLINES_BIN) ## Download golines locally if necessary.
$(GOLINES_BIN): $(LOCALBIN)
	$(call go-install-tool,$(GOLINES_BIN),github.com/golangci/golines,latest)

.PHONY: yq
yq: $(YQ) ## Download yq locally if necessary.
$(YQ): $(LOCALBIN)
	$(call go-install-tool,$(YQ),github.com/mikefarah/yq/v4,$(YQ_VERSION))

.PHONY: helm-tool
helm-tool: $(HELM) ## Download helm locally if necessary.
$(HELM): $(LOCALBIN)
	$(call go-install-tool,$(HELM),helm.sh/helm/v3/cmd/helm,$(HELM_VERSION))

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
#
# If the target binary already exists as a regular file (not a symlink), it
# is assumed to be pre-installed by the caller (e.g. a hermetic/offline CI
# build that sets CONTROLLER_GEN= or YQ= to a binary it already provisioned),
# so it is used as-is and no download/version check is performed. The symlink
# managed by this macro for the default LOCALBIN-based path is excluded from
# this check so that bumping the pinned version still triggers a re-download
# there.
define go-install-tool
@binary="$(1)"; \
versioned_binary="$(1)-$(3)"; \
package="$(2)@$(3)"; \
[ -f "$$binary" ] && [ ! -L "$$binary" ] && exit 0; \
[ -f "$$versioned_binary" ] && [ "$$(readlink -- "$$binary" 2>/dev/null)" = "$$versioned_binary" ] || { \
set -e; \
echo "Downloading $$package"; \
rm -f "$$binary"; \
GOBIN="$(LOCALBIN)" go install $$package; \
mv "$(LOCALBIN)/$$(basename "$$binary")" "$$versioned_binary"; \
}; \
ln -sf "$$(realpath "$$versioned_binary")" "$$binary"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef
