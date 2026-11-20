## agent-budget — common commands. Run `make help` to see them all.

BIN_DIR := bin
LOCALBIN := $(abspath $(BIN_DIR))
GOLANGCI_LINT ?= golangci-lint
# Agents file for `make run-proxy`. Override: make run-proxy AGENTS_FILE=my-agents.json
AGENTS_FILE ?= examples/agents.json

## Tool versions (pinned so every machine gets the same result)
KIND_VERSION             ?= v0.33.0
KUBECTL_VERSION          ?= v1.37.2
CONTROLLER_TOOLS_VERSION ?= v0.23.0
SETUP_ENVTEST_VERSION    ?= release-0.25
ENVTEST_K8S_VERSION      ?= 1.37.x

KIND           := $(LOCALBIN)/kind
KUBECTL        := $(LOCALBIN)/kubectl
CONTROLLER_GEN := $(LOCALBIN)/controller-gen
SETUP_ENVTEST  := $(LOCALBIN)/setup-envtest

.PHONY: help build test cover lint fmt run-fake run-proxy keygen clean \
	generate manifests tools envtest-assets

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | \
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

lint: ## Run golangci-lint
	$(GOLANGCI_LINT) run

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

## ---- Tools (installed into bin/, never system-wide) ----

tools: $(KIND) $(KUBECTL) $(CONTROLLER_GEN) $(SETUP_ENVTEST) ## Install all dev tools into bin/

$(KIND):
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/kind@$(KIND_VERSION)

$(CONTROLLER_GEN):
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)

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
