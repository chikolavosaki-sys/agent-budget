## agent-budget — common commands. Run `make help` to see them all.

BIN_DIR := bin
LOCALBIN := $(abspath $(BIN_DIR))
GOLANGCI_LINT ?= golangci-lint
HELM ?= helm
# Agents file for `make run-proxy`. Override: make run-proxy AGENTS_FILE=my-agents.json
AGENTS_FILE ?= examples/agents.json
# Container image and local cluster used by the kind-* targets.
IMG          ?= agent-budget:dev
KIND_CLUSTER ?= agent-budget
# What kind-deploy installs: config/default, or config/observability (adds
# Prometheus, Jaeger and Grafana).
DEPLOY_DIR   ?= config/default
# Throwaway Valkey for `make test-valkey` (Docker, localhost only).
VALKEY_IMAGE ?= valkey/valkey:9.2.2
VALKEY_PORT  ?= 6379
# Always talk to the kind cluster, never to whatever kubectl points at.
KUBECTL_KIND  = $(KUBECTL) --context kind-$(KIND_CLUSTER)

## Tool versions (pinned so every machine gets the same result)
KIND_VERSION             ?= v0.33.0
KUBECTL_VERSION          ?= v1.37.2
CONTROLLER_TOOLS_VERSION ?= v0.23.0
SETUP_ENVTEST_VERSION    ?= release-0.25
ENVTEST_K8S_VERSION      ?= 1.37.x
GOVULNCHECK_VERSION      ?= v1.11.0
ENVOY_GATEWAY_VERSION    ?= v1.10.1
CERT_MANAGER_VERSION     ?= v1.21.4

KIND           := $(LOCALBIN)/kind
KUBECTL        := $(LOCALBIN)/kubectl
CONTROLLER_GEN := $(LOCALBIN)/controller-gen
SETUP_ENVTEST  := $(LOCALBIN)/setup-envtest
GOVULNCHECK    := $(LOCALBIN)/govulncheck

.PHONY: help build test cover lint fmt run-fake run-proxy keygen clean \
	generate manifests tools envtest-assets \
	docker-build kind-up kind-down kind-load kind-secrets kind-deploy kind-undeploy demo \
	demo-observe kind-ports valkey-up valkey-down test-valkey e2e vulncheck check-manifests playground \
	edge-install kind-edge-secrets demo-edge

help: ## Show this help
	@grep -E '^[a-zA-Z0-9_-]+:.*?## ' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2}'

build: ## Build all binaries into bin/
	go build -o $(BIN_DIR)/ ./cmd/...

test: envtest-assets ## Run unit tests (and envtest controller tests) with the race detector
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" \
		go test -race ./...

cover: envtest-assets ## Run tests and show a coverage report
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" \
		go test -race -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out

valkey-up: ## Start a throwaway Valkey on 127.0.0.1:$(VALKEY_PORT) (Docker); data is lost when it stops
	docker run -d --rm --name agent-budget-valkey -p 127.0.0.1:$(VALKEY_PORT):6379 $(VALKEY_IMAGE)
	@until docker exec agent-budget-valkey valkey-cli ping >/dev/null 2>&1; do sleep 0.2; done

valkey-down: ## Stop the throwaway Valkey
	docker rm -f agent-budget-valkey

test-valkey: ## Run the meter tests against a real Valkey: valkey-up, tests, valkey-down
	$(MAKE) valkey-up
	VALKEY_ADDR=127.0.0.1:$(VALKEY_PORT) go test -race -count=1 ./internal/meter/; \
		status=$$?; $(MAKE) valkey-down; exit $$status

lint: ## Run golangci-lint
	$(GOLANGCI_LINT) run

vulncheck: $(GOVULNCHECK) ## Report known vulnerabilities (Go vulnerability database) that our code really reaches
	$(GOVULNCHECK) ./...

check-manifests: $(KUBECTL) ## Render every kustomize directory under config/, so broken YAML fails here and not on a cluster
	@for d in config/*/; do \
		[ -f "$$d/kustomization.yaml" ] || continue; \
		$(KUBECTL) kustomize "$$d" >/dev/null || { echo "FAIL $$d does not render"; exit 1; }; \
		echo "ok   $$d renders"; \
	done

fmt: ## Format all Go code
	gofmt -w .

run-fake: build ## Start the fake LLM on :9090
	./$(BIN_DIR)/fakellm

run-proxy: build ## Start the proxy on :8080 in front of the fake LLM, with the demo agents
	UPSTREAM_URL=http://localhost:9090 AGENTS_FILE="$(AGENTS_FILE)" ./$(BIN_DIR)/proxy

keygen: build ## Print a new virtual key and its hash for the agents file
	./$(BIN_DIR)/proxy keygen

## ---- Kubernetes API ----

generate: $(CONTROLLER_GEN) ## Generate DeepCopy code for the API types
	$(CONTROLLER_GEN) object paths="./api/..."

manifests: $(CONTROLLER_GEN) ## Generate the CRD and RBAC YAML into config/
	$(CONTROLLER_GEN) crd rbac:roleName=agent-budget-proxy paths="./..." \
		output:crd:artifacts:config=config/crd output:rbac:artifacts:config=config/rbac

## ---- Local Kubernetes (kind = Kubernetes in Docker) ----

docker-build: ## Build the container image (proxy + fakellm)
	docker build -t $(IMG) .

kind-up: $(KIND) ## Create the local kind cluster (does nothing if it exists)
	@$(KIND) get clusters | grep -qx '$(KIND_CLUSTER)' || $(KIND) create cluster --name $(KIND_CLUSTER)

kind-down: $(KIND) ## Delete the local kind cluster
	$(KIND) delete cluster --name $(KIND_CLUSTER)

kind-load: $(KIND) docker-build ## Build the image and copy it into the kind cluster
	$(KIND) load docker-image $(IMG) --name $(KIND_CLUSTER)

kind-secrets: $(KUBECTL) ## Create the Valkey and Grafana password Secrets in kind if they do not exist (never printed)
	@# Create the namespace only if missing: config/default owns its labels.
	@$(KUBECTL_KIND) get namespace agent-budget >/dev/null 2>&1 || $(KUBECTL_KIND) create namespace agent-budget >/dev/null
	@$(KUBECTL_KIND) -n agent-budget get secret agent-budget-valkey >/dev/null 2>&1 || \
		$(KUBECTL_KIND) -n agent-budget create secret generic agent-budget-valkey \
			--from-literal=password="$$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
	@$(KUBECTL_KIND) -n agent-budget get secret grafana-admin >/dev/null 2>&1 || \
		$(KUBECTL_KIND) -n agent-budget create secret generic grafana-admin \
			--from-literal=password="$$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')" >/dev/null

kind-deploy: $(KUBECTL) kind-secrets ## Install DEPLOY_DIR (default: CRD, proxy, Valkey, fake LLM) into kind, then wait until ready
	$(KUBECTL_KIND) apply -k $(DEPLOY_DIR)
	@# Restart our pods so they use the image just loaded (the tag stays the same).
	$(KUBECTL_KIND) -n agent-budget rollout restart deployment agent-budget-proxy fakellm
	$(KUBECTL_KIND) -n agent-budget rollout status statefulset agent-budget-valkey --timeout=180s
	$(KUBECTL_KIND) -n agent-budget rollout status deployment --timeout=180s

kind-undeploy: $(KUBECTL) ## Remove everything kind-deploy installed
	$(KUBECTL_KIND) delete -k $(DEPLOY_DIR) --ignore-not-found

demo: kind-up kind-load kind-deploy ## Cluster + image + install + sample TokenBudgets, in one go
	$(KUBECTL_KIND) apply -f config/samples/tokenbudgets.yaml
	$(KUBECTL_KIND) get tokenbudgets

e2e: build ## End-to-end checks on kind: RBAC, NetworkPolicy, Pod Security, Grafana login, HTTPS front door, playground, no dropped call during a rollout, two replicas (restarts pods: demo cluster only)
	$(MAKE) demo-edge
	KUBECTL="$(KUBECTL_KIND)" hack/check-rbac.sh
	KUBECTL="$(KUBECTL_KIND)" hack/check-netpol.sh
	KUBECTL="$(KUBECTL_KIND)" hack/check-podsecurity.sh
	KUBECTL="$(KUBECTL_KIND)" GRAFANA_PATH=/grafana hack/check-grafana.sh
	KUBECTL="$(KUBECTL_KIND)" hack/check-edge.sh
	KUBECTL="$(KUBECTL_KIND)" KIND=1 hack/check-playground.sh
	KUBECTL="$(KUBECTL_KIND)" KIND=1 hack/check-rollout.sh
	$(KUBECTL_KIND) apply --dry-run=server -k config/cloud >/dev/null && echo "ok   config/cloud is accepted by the API server (dry run)"
	hack/prove-m5.sh

edge-install: $(KUBECTL) ## Install Envoy Gateway and cert-manager into kind (needs helm), and the kind GatewayClass
	$(HELM) upgrade --install eg oci://docker.io/envoyproxy/gateway-helm --version $(ENVOY_GATEWAY_VERSION) \
		--kube-context kind-$(KIND_CLUSTER) -n envoy-gateway-system --create-namespace --wait --timeout 5m
	$(HELM) upgrade --install cert-manager oci://quay.io/jetstack/charts/cert-manager --version $(CERT_MANAGER_VERSION) \
		--kube-context kind-$(KIND_CLUSTER) -n cert-manager --create-namespace \
		-f config/edge/cert-manager-values.yaml --wait --timeout 5m
	$(KUBECTL_KIND) apply -f config/edge/gatewayclass-kind.yaml

kind-edge-secrets: $(KUBECTL) kind-secrets ## oauth2-proxy Secret in kind: placeholder GitHub OAuth app, random cookie secret (never printed)
	@$(KUBECTL_KIND) -n agent-budget get secret oauth2-proxy >/dev/null 2>&1 || \
		$(KUBECTL_KIND) -n agent-budget create secret generic oauth2-proxy \
			--from-literal=client-id=kind-placeholder --from-literal=client-secret=kind-placeholder \
			--from-literal=cookie-secret="$$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')" >/dev/null

demo-edge: kind-up kind-load edge-install kind-edge-secrets ## Like demo-observe, plus HTTPS, a GitHub login and a rate limit in front (config/edge)
	$(MAKE) kind-deploy DEPLOY_DIR=config/edge
	$(KUBECTL_KIND) -n agent-budget wait --for=condition=Programmed gateway/agent-budget --timeout=180s
	$(KUBECTL_KIND) -n agent-budget wait --for=condition=Ready certificate/agent-budget-tls --timeout=180s
	$(KUBECTL_KIND) apply -f config/samples/tokenbudgets.yaml
	$(MAKE) playground

playground: build $(KUBECTL) ## Public demo page on kind: playground key + daily TokenBudget (then https://agent-budget.test/playground/)
	KUBECTL="$(KUBECTL_KIND)" hack/playground-setup.sh

demo-observe: ## Like demo, plus Prometheus, Jaeger and a Grafana dashboard (then: make kind-ports)
	$(MAKE) demo DEPLOY_DIR=config/observability

kind-ports: $(KUBECTL) ## Open proxy :8080, Grafana :3000, Jaeger :16686, Prometheus :9091 on localhost (Ctrl+C stops)
	@echo "proxy http://localhost:8080  grafana http://localhost:3000  jaeger http://localhost:16686  prometheus http://localhost:9091"
	@trap 'kill 0' INT TERM EXIT; \
	$(KUBECTL_KIND) -n agent-budget port-forward svc/agent-budget-proxy 8080:8080 >/dev/null & \
	$(KUBECTL_KIND) -n agent-budget port-forward svc/grafana 3000:3000 >/dev/null & \
	$(KUBECTL_KIND) -n agent-budget port-forward svc/jaeger 16686:16686 >/dev/null & \
	$(KUBECTL_KIND) -n agent-budget port-forward svc/prometheus 9091:9090 >/dev/null & \
	wait

## ---- Tools (installed into bin/, never system-wide) ----

tools: $(KIND) $(KUBECTL) $(CONTROLLER_GEN) $(SETUP_ENVTEST) $(GOVULNCHECK) ## Install all dev tools into bin/

$(KIND):
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/kind@$(KIND_VERSION)

$(CONTROLLER_GEN):
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)

$(GOVULNCHECK):
	GOBIN=$(LOCALBIN) go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)

$(SETUP_ENVTEST):
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(SETUP_ENVTEST_VERSION)

$(KUBECTL):
	mkdir -p $(LOCALBIN)
	curl -fsSLo $(KUBECTL) https://dl.k8s.io/release/$(KUBECTL_VERSION)/bin/linux/amd64/kubectl
	curl -fsSL https://dl.k8s.io/release/$(KUBECTL_VERSION)/bin/linux/amd64/kubectl.sha256 | \
		awk '{print $$1"  $(KUBECTL)"}' | sha256sum --check
	chmod +x $(KUBECTL)

envtest-assets: $(SETUP_ENVTEST) ## Download the kube-apiserver + etcd binaries envtest needs
	$(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) >/dev/null

clean: ## Remove build output (keeps downloaded tools)
	rm -f $(BIN_DIR)/proxy $(BIN_DIR)/fakellm coverage.out
