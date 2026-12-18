SHELL := /bin/bash

IMG ?= ghcr.io/openeverest/plugin-duckdb:dev
CONTROLLER_GEN_VERSION ?= v0.23.0
CONTROLLER_GEN ?= $(CURDIR)/bin/controller-gen-$(CONTROLLER_GEN_VERSION)
CHART_DIR ?= charts/plugin-duckdb

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z0-9-]+:.*?##/ { printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

$(CONTROLLER_GEN):
	@mkdir -p $(dir $@)
	GOBIN=$(dir $@) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION)
	@mv $(dir $@)/controller-gen $@

.PHONY: generate
generate: $(CONTROLLER_GEN) ## Generate DeepCopy code, CRD, and RBAC.
	$(CONTROLLER_GEN) object paths="./api/..."
	$(CONTROLLER_GEN) crd paths="./api/..." output:crd:artifacts:config=$(CHART_DIR)/crds
	$(CONTROLLER_GEN) rbac:roleName=plugin-duckdb-controller paths="./..." output:rbac:dir=config/rbac

.PHONY: fmt
fmt: ## Format Go code.
	gofmt -w api cmd internal

.PHONY: test
test: ## Run Go tests.
	go test -race ./...

.PHONY: test-conformance
test-conformance: ## Run the DuckDB/DuckLake release conformance suite against a configured cluster.
	@test -n "$(CONFORMANCE_CONFIG)" || (echo "CONFORMANCE_CONFIG is required"; exit 1)
	go run ./test/conformance -config "$(CONFORMANCE_CONFIG)" \
		-evidence "$${CONFORMANCE_EVIDENCE:-conformance-evidence.json}"

.PHONY: conformance-validate
conformance-validate: ## Validate the portable fixture/config contract without a cluster.
	go run ./test/conformance -validate-only -config test/conformance/config.example.json

.PHONY: conformance-gate
conformance-gate: ## Require complete release evidence from all journeys.
	@test -n "$(CONFORMANCE_EVIDENCE)" || (echo "CONFORMANCE_EVIDENCE is required"; exit 1)
	go run ./test/conformance -check-evidence "$(CONFORMANCE_EVIDENCE)"

.PHONY: lint
lint: ## Run vet, generated frontend type checks, and Helm lint.
	go vet ./...
	npm run build
	helm lint $(CHART_DIR)

.PHONY: build
build: generate ## Build controller and optional plugin backend.
	go build -o bin/plugin-duckdb-controller ./cmd/controller
	go build -o bin/plugin-duckdb-backend ./cmd/plugin-backend
	go build -o bin/plugin-duckdb-runtime ./cmd/runtime
	go build -o bin/plugin-duckdb-job-runner ./cmd/job-runner
	go build -o bin/plugin-duckdb-duckdb-launcher ./cmd/duckdb-launcher
	go build -o bin/plugin-duckdb-activation-gateway ./cmd/activation-gateway

.PHONY: helm-template
helm-template: generate ## Render the chart in standalone and OpenEverest modes.
	helm template plugin-duckdb $(CHART_DIR) \
		--api-versions security.openshift.io/v1/SecurityContextConstraints \
		--set openeverest.enabled=false > /tmp/plugin-duckdb-standalone.yaml
	helm template plugin-duckdb $(CHART_DIR) \
		--api-versions security.openshift.io/v1/SecurityContextConstraints \
		--set openeverest.enabled=true > /tmp/plugin-duckdb-openeverest.yaml
	@for manifest in /tmp/plugin-duckdb-standalone.yaml /tmp/plugin-duckdb-openeverest.yaml; do \
		! grep -Eq '^[[:space:]]+(runAsUser|runAsGroup|fsGroup):' $$manifest || \
			{ echo "chart sets fixed pod IDs in $$manifest"; exit 1; }; \
		grep -A1 'resources: \["secrets"\]' $$manifest | \
			grep -q 'verbs: \["get", "list", "watch", "create", "update", "patch", "delete"\]' || \
			{ echo "controller Secret RBAC is incomplete in $$manifest"; exit 1; }; \
		grep -A1 'resources: \["leases"\]' $$manifest | \
			grep -q 'verbs: \["get", "list", "watch", "create", "update", "patch", "delete"\]' || \
			{ echo "controller writer Lease RBAC is incomplete in $$manifest"; exit 1; }; \
		grep -A1 'resources: \["duckdbendpoints/finalizers", "duckdbjobs/finalizers"\]' $$manifest | \
			grep -q 'verbs: \["update"\]' || \
			{ echo "controller finalizer RBAC is incomplete in $$manifest"; exit 1; }; \
		grep -q 'field-manager=plugin-duckdb-crds' $$manifest || \
			{ echo "chart does not reconcile CRDs on upgrade in $$manifest"; exit 1; }; \
		grep -q 'duckdbjobs.yaml: |' $$manifest || \
			{ echo "chart does not embed the DuckDBJob CRD in $$manifest"; exit 1; }; \
	done
	@grep -q '^USER 65532:65532$$' Dockerfile || \
		{ echo "plugin image must declare a non-root user"; exit 1; }
	rm /tmp/plugin-duckdb-standalone.yaml /tmp/plugin-duckdb-openeverest.yaml

.PHONY: docker-build
docker-build: ## Build the container image.
	docker build -t $(IMG) .

.PHONY: k3d-cluster-up
k3d-cluster-up: ## Create the local k3d cluster.
	k3d cluster create --config ./dev/k3d_config.yaml

.PHONY: k3d-cluster-down
k3d-cluster-down: ## Delete the local k3d cluster.
	k3d cluster delete --config ./dev/k3d_config.yaml

.PHONY: k3d-cluster-reset
k3d-cluster-reset: k3d-cluster-down k3d-cluster-up ## Recreate the local k3d cluster.

.PHONY: dev-up
dev-up: k3d-cluster-up ## Create the k3d cluster and start Tilt (dev/Tiltfile).
	tilt up -f dev/Tiltfile

.PHONY: dev-down
dev-down: ## Remove what Tilt deployed (keeps the cluster).
	tilt down -f dev/Tiltfile

.PHONY: dev-destroy
dev-destroy: k3d-cluster-down ## Delete the k3d cluster and everything in it.

.PHONY: verify
verify: generate ## Verify generated artifacts and formatting.
	@test -z "$$(gofmt -l api cmd internal)" || (echo "Go files need gofmt"; gofmt -l api cmd internal; exit 1)
	@git diff --exit-code -- api $(CHART_DIR)/crds config/rbac
