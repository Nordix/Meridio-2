################################################################################
##@ General
################################################################################

.PHONY: default
# No single "run everything" target exists: suites claim overlapping VLANs and
# ASNs (see suites/README.md), so they cannot all be deployed at once. Pick a
# per-suite target (make <suite>) or an IP-family aggregate (make ipv4).
default: help

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-37s\033[0m%s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } END { printf "\n" }' $(MAKEFILE_LIST)

################################################################################
# Variables
################################################################################

SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

# Inherit from parent or set defaults
REGISTRY ?= registry.nordix.org/cloud-native/meridio-2
VERSION ?= latest
KUBECTL ?= kubectl
KIND ?= kind

# E2E specific
CLUSTER_NAME ?= kind
KUBERNETES_WORKERS ?= 4
BREAKOUT_NETWORK ?= kind-breakout

# Tool versions
MULTUS_VERSION ?= v4.1.2
WHEREABOUTS_VERSION ?= v0.8.0

# Memory for the Multus daemon, overriding the 50Mi upstream ships. Set as both
# request and limit so the scheduler reserves the real footprint and the daemon
# stays well below its request, which keeps it off the eviction shortlist under
# node memory pressure. The value is headroom rather than a measured peak.
MULTUS_MEMORY ?= 256Mi

# Suites deployed per IP family by the CI aggregate targets. Listed in the same
# order as the ##@ sections below: IPv4, IPv6, dual-stack.
SUITES_IPV4 ?= bfd-detection md5 pod-cache-label sctp-multihoming separate-appnetwork-v4 separate-static-appnetwork shared-appnetwork tcp-ao ipv4-simple
SUITES_IPV6 ?= separate-appnetwork-v6 client-v6
SUITES_DS ?= dual-stack-simple shared-appnetwork-ds

# Test flags (e.g., make test-ipv4 GINKGO_FLAGS="--junit-report=report.xml")
#
# GINKGO_FLAGS is appended last, so it can also narrow a suite run down to a
# single spec by text for quick local reproduction, at any depth of the tree:
#   make test-md5 GINKGO_FLAGS='--focus="key rotation"'
GINKGO_FLAGS ?=

# Ginkgo invocation shared by every test-* target.
#
# Suite selection is by label filter, not by --focus on spec text: spec text is
# report output and gets reworded, labels are the contract between the Makefile
# and the spec trees. --fail-on-empty turns a selector that matches nothing into
# a failure instead of a green run of zero specs.
# See test/e2e/CONVENTIONS.md.
GINKGO ?= go run github.com/onsi/ginkgo/v2/ginkgo
GINKGO_OPTS ?= -v --tags=e2e --fail-on-empty

# Paths
PROJECT_ROOT := $(shell cd ../.. && pwd)
LOCALBIN ?= $(PROJECT_ROOT)/bin
KUSTOMIZE ?= $(LOCALBIN)/kustomize

################################################################################
##@ Cluster setup
################################################################################

.PHONY: cluster
cluster: kustomize multus cni-plugins whereabouts cert-manager gateway-api kind-network vpn-gateway rp-filter ## Setup cluster dependencies.

.PHONY: kustomize
kustomize: ## Install kustomize from parent Makefile.
	$(MAKE) -C $(PROJECT_ROOT) kustomize

.PHONY: multus
multus: ## Install Multus CNI.
	@$(KUBECTL) get daemonset -n kube-system kube-multus-ds >/dev/null 2>&1 || { \
		$(KUBECTL) apply -f https://raw.githubusercontent.com/k8snetworkplumbingwg/multus-cni/$(MULTUS_VERSION)/deployments/multus-daemonset.yml; \
		$(KUBECTL) -n kube-system set resources daemonset kube-multus-ds -c kube-multus \
			--requests=memory=$(MULTUS_MEMORY) --limits=memory=$(MULTUS_MEMORY); \
		$(KUBECTL) rollout status daemonset kube-multus-ds -n kube-system --timeout=300s; \
	}

.PHONY: cni-plugins
cni-plugins: ## Install CNI plugins.
	@$(KUBECTL) get daemonset -n kube-system install-cni-plugins >/dev/null 2>&1 || { \
		curl -sL https://raw.githubusercontent.com/k8snetworkplumbingwg/multus-cni/master/e2e/templates/cni-install.yml.j2 | \
		sed '/^\s*wget / s/$$/ || { echo "wget failed"; exit 1; }/' | \
		$(KUBECTL) apply -f -; \
		$(KUBECTL) rollout status daemonset install-cni-plugins -n kube-system --timeout=300s; \
	}

.PHONY: whereabouts
whereabouts: ## Install Whereabouts IPAM.
	@$(KUBECTL) get daemonset -n kube-system whereabouts >/dev/null 2>&1 || { \
		$(KUBECTL) apply \
		-f https://raw.githubusercontent.com/k8snetworkplumbingwg/whereabouts/$(WHEREABOUTS_VERSION)/doc/crds/daemonset-install.yaml \
		-f https://raw.githubusercontent.com/k8snetworkplumbingwg/whereabouts/$(WHEREABOUTS_VERSION)/doc/crds/whereabouts.cni.cncf.io_ippools.yaml \
		-f https://raw.githubusercontent.com/k8snetworkplumbingwg/whereabouts/$(WHEREABOUTS_VERSION)/doc/crds/whereabouts.cni.cncf.io_overlappingrangeipreservations.yaml; \
		$(KUBECTL) rollout status daemonset whereabouts -n kube-system --timeout=300s; \
	}

.PHONY: gateway-api
gateway-api: ## Install Gateway API CRDs.
	@$(KUBECTL) get crd gateways.gateway.networking.k8s.io >/dev/null 2>&1 || \
		$(KUBECTL) apply -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.5.0/standard-install.yaml

.PHONY: cert-manager
cert-manager: ## Install cert-manager.
	@$(KUBECTL) get deployment -n cert-manager cert-manager >/dev/null 2>&1 || { \
		$(KUBECTL) apply -f https://github.com/cert-manager/cert-manager/releases/download/v1.16.2/cert-manager.yaml; \
		$(KUBECTL) wait --for=condition=Available --timeout=300s -n cert-manager deployment/cert-manager; \
		$(KUBECTL) wait --for=condition=Available --timeout=300s -n cert-manager deployment/cert-manager-webhook; \
		$(KUBECTL) wait --for=condition=Available --timeout=300s -n cert-manager deployment/cert-manager-cainjector; \
	}

.PHONY: kind-network
kind-network: ## Setup kind bridge network.
	@docker network inspect $(BREAKOUT_NETWORK) >/dev/null 2>&1 || { \
		docker network create $(BREAKOUT_NETWORK) --driver=bridge \
			--subnet=172.19.0.0/16 \
			--gateway=172.19.0.1 \
			--ipv6 --subnet=fc00:dead:beef::/48 \
			--opt com.docker.network.bridge.name=br-meridio; \
		for i in $$(seq 0 $(KUBERNETES_WORKERS)); do \
			node=$$($(KIND) get nodes --name $(CLUSTER_NAME) | sed -n "$$((i+1))p"); \
			[ -n "$$node" ] && docker network connect $(BREAKOUT_NETWORK) $$node || true; \
		done; \
	}

.PHONY: vpn-gateway
vpn-gateway: ## Deploy VPN gateway container.
	@docker ps --filter name=vpn-gateway --format '{{.Names}}' | grep -q vpn-gateway || { \
		cd $(PROJECT_ROOT)/hack/vpn-gateway && \
		docker compose build && \
		docker compose up -d; \
	}

.PHONY: rp-filter
rp-filter: ## Configure rp_filter=2 on all Kind nodes.
	@echo "Configuring rp_filter=2 on all nodes..."; \
	for node in $$($(KIND) get nodes --name $(CLUSTER_NAME)); do \
		docker exec $$node sh -c ' \
			sysctl -w net.ipv4.conf.all.rp_filter=2 && \
			sysctl -w net.ipv4.conf.default.rp_filter=2 && \
			echo "net.ipv4.conf.all.rp_filter=2" >> /etc/sysctl.conf && \
			echo "net.ipv4.conf.default.rp_filter=2" >> /etc/sysctl.conf \
		'; \
	done

.PHONY: cluster-cleanup
cluster-cleanup: ## Cleanup cluster dependencies.
	cd $(PROJECT_ROOT)/hack/vpn-gateway && docker compose down 2>/dev/null || true
	docker network rm $(BREAKOUT_NETWORK) 2>/dev/null || true

################################################################################
# Helper functions
################################################################################

# run-specs: Run the spec trees selected by a Ginkgo label filter.
# Args: $(1)=label filter expression, $(2)=extra ginkgo flags (optional)
#
# Per-suite targets pass a single suite label ("suite:md5") for local
# reproduction; the CI aggregate targets pass an IP-family label ("ipv4") plus
# -p to run every suite of that family in parallel.
define run-specs
	cd $(PROJECT_ROOT)/test/e2e && $(GINKGO) $(GINKGO_OPTS) $(2) --label-filter='$(1)' $(GINKGO_FLAGS)
endef

# deploy-suite: Deploy a test suite
# Args: $(1)=namespace, $(2)=suite-dir, $(3)=suite-label, $(4)=sllbr-deployments, $(5)=lb-template (optional)
#
# The controller-manager is rolled twice on purpose: the kustomize output does
# not carry MERIDIO_TEMPLATE_PATH or the templates-override volume, so both are
# applied afterwards with `set env` and `patch`, each creating a ReplicaSet.
#
# The readiness gate below therefore uses `rollout status`, not
# `wait --for=condition=Available`. Available is satisfied by a single ready Pod
# of *any* generation, so it can fire while the final ReplicaSet is still coming
# up: in the failure this was taken from, cert-manager issued the webhook cert
# late, the original Pod became Ready first, and the gate plus the webhook
# dry-run probe were both served by that outgoing Pod. Three seconds later it
# was terminated as the rollout completed, its endpoint was withdrawn, and the
# next L34Route in routing.yaml reached the Service with no ready endpoint --
# kube-proxy rejects that, which surfaces as "connection refused" 4ms after the
# previous route was admitted.
#
# `rollout status` waits for the Deployment to be complete (new ReplicaSet fully
# available, old ones scaled to zero), so Endpoints holds only the surviving Pod
# before any suite manifest is applied.
define deploy-suite
	@NS=$(1); \
	SUITE_DIR=$(2); \
	SUITE_LABEL=$(3); \
	LB_TEMPLATE=$(if $(5),$(5),$(PROJECT_ROOT)/config/templates/lb-deployment.yaml); \
	$(KUBECTL) create namespace $$NS --dry-run=client -o yaml | $(KUBECTL) apply -f -; \
	$(KUBECTL) label namespace $$NS e2e-suite=$$SUITE_LABEL --overwrite; \
	$(KUBECTL) apply -f suites/common/gatewayclass.yaml; \
	sed 's|registry.nordix.org/cloud-native/meridio-2|$(REGISTRY)|g; s|:latest|:$(VERSION)|g' \
		$$LB_TEMPLATE | \
		$(KUBECTL) create configmap lb-template-override-$$SUITE_LABEL --from-file=lb-deployment.yaml=/dev/stdin -n $$NS --dry-run=client -o yaml | \
		$(KUBECTL) apply -f -; \
	cd $$SUITE_DIR && $(KUSTOMIZE) edit set image controller-manager=$(REGISTRY)/controller-manager:$(VERSION); \
	cd $$SUITE_DIR && $(KUSTOMIZE) build . | $(KUBECTL) apply -f -; \
	$(KUBECTL) set env deployment/meridio-2-controller-manager-$$SUITE_LABEL -n $$NS MERIDIO_TEMPLATE_PATH=/templates-override; \
	if ! $(KUBECTL) get deployment meridio-2-controller-manager-$$SUITE_LABEL -n $$NS -o jsonpath='{.spec.template.spec.volumes[*].name}' | grep -q templates-override; then \
		$(KUBECTL) patch deployment meridio-2-controller-manager-$$SUITE_LABEL -n $$NS --type=json -p='[{"op":"add","path":"/spec/template/spec/containers/0/volumeMounts/-","value":{"name":"templates-override","mountPath":"/templates-override"}},{"op":"add","path":"/spec/template/spec/volumes/-","value":{"name":"templates-override","configMap":{"name":"lb-template-override-'$$SUITE_LABEL'"}}}]'; \
	fi; \
	$(KUBECTL) rollout status --timeout=600s -n $$NS deployment/meridio-2-controller-manager-$$SUITE_LABEL; \
	$(KUBECTL) wait --for=condition=Ready --timeout=60s -n $$NS certificate/meridio-2-serving-cert-$$SUITE_LABEL; \
	timeout=60; elapsed=0; \
	until $(KUBECTL) get endpoints -n $$NS meridio-2-webhook-service-$$SUITE_LABEL -o jsonpath='{.subsets[*].addresses[*].ip}' | grep -q .; do \
		sleep 1; elapsed=$$((elapsed + 1)); \
		if [ $$elapsed -ge $$timeout ]; then echo "Timeout waiting for webhook endpoint"; exit 1; fi; \
	done; \
	timeout=30; elapsed=0; \
	until $(KUBECTL) apply --dry-run=server -n $$NS -f - >/dev/null 2>&1 <<< '{"apiVersion":"meridio-2.nordix.org/v1alpha1","kind":"L34Route","metadata":{"name":"webhook-probe"},"spec":{"parentRefs":[{"name":"probe"}],"destinationCIDRs":["0.0.0.0/32"],"protocols":["TCP"],"destinationPorts":["1"],"priority":1}}'; do \
		sleep 1; elapsed=$$((elapsed + 1)); \
		if [ $$elapsed -ge $$timeout ]; then echo "Timeout waiting for webhook to be ready"; exit 1; fi; \
	done; \
	$(KUBECTL) apply -f $$SUITE_DIR/rbac.yaml; \
	$(KUBECTL) apply -f $$SUITE_DIR/nad.yaml -n $$NS; \
	$(KUBECTL) apply -f $$SUITE_DIR/gateway.yaml -n $$NS; \
	$(KUBECTL) apply -f $$SUITE_DIR/dg.yaml -n $$NS; \
	$(KUBECTL) apply -f $$SUITE_DIR/routing.yaml -n $$NS; \
	timeout=300; elapsed=0; \
	until $(foreach dep,$(4),$(KUBECTL) get deployment $(dep) -n $$NS >/dev/null 2>&1 &&) true; do \
		sleep 1; elapsed=$$((elapsed + 1)); \
		if [ $$elapsed -ge $$timeout ]; then echo "Timeout waiting for deployments: $(4)"; exit 1; fi; \
	done; \
	$(KUBECTL) wait --for=condition=Available --timeout=600s -n $$NS $(foreach dep,$(4),deployment/$(dep)); \
	sed 's|registry.nordix.org/cloud-native/meridio-2/network-sidecar:latest|$(REGISTRY)/network-sidecar:$(VERSION)|g; s|registry.nordix.org/cloud-native/meridio-2/example-target:latest|$(REGISTRY)/example-target:$(VERSION)|g' $$SUITE_DIR/targets.yaml | $(KUBECTL) apply -n $$NS -f -; \
	$(KUBECTL) wait --for=condition=Available --timeout=600s -n $$NS $$($(KUBECTL) get deployment -n $$NS -l app -o name | grep target); \
	echo "Waiting for all pods to be ready in namespace $$NS..."; \
	timeout=300; elapsed=0; \
	until [ $$($(KUBECTL) get pods -n $$NS --field-selector=status.phase!=Succeeded,status.phase!=Failed -o json | jq -r '.items[] | select(.status.phase=="Running" and ([.status.conditions[] | select(.type=="Ready" and .status=="True")] | length) > 0) | .metadata.name' | wc -l) -eq $$($(KUBECTL) get pods -n $$NS --field-selector=status.phase!=Succeeded,status.phase!=Failed --no-headers | wc -l) ]; do \
		sleep 2; elapsed=$$((elapsed + 2)); \
		if [ $$elapsed -ge $$timeout ]; then \
			echo "Timeout waiting for all pods to be ready. Current state:"; \
			$(KUBECTL) get pods -n $$NS; \
			exit 1; \
		fi; \
	done; \
	echo "All pods ready in namespace $$NS"
endef

################################################################################
##@ IPv4 suites
################################################################################
#
# One suite per deployable topology, then the suites that reuse the shared
# ipv4-simple topology. Every suite is runnable on its own:
#   make <suite>            deploy + test
#   make test-<suite>       test only (--label-filter='suite:<suite>')
#

#-------------------------------------------------------------------------------
# bfd-detection
#-------------------------------------------------------------------------------


# Standalone single-gateway suite (VLAN 1300, gw-bfd). The GatewayRouter starts
# with BFD enabled; the test compares BGP-down detection time with BFD (~0.9s)
# against the BGP hold timer (~15s) by patching the router at runtime, and
# restores BFD afterwards.

.PHONY: bfd-detection
bfd-detection: deploy-bfd-detection test-bfd-detection ## Deploy and test bfd-detection suite.

.PHONY: deploy-bfd-detection
deploy-bfd-detection: cluster ## Deploy bfd-detection topology.
	$(call deploy-suite,e2e-bfd-detection,$(shell pwd)/suites/bfd-detection,bfd-detection,sllbr-gw-bfd)

.PHONY: test-bfd-detection
test-bfd-detection: ## Run e2e tests for bfd-detection suite.
	$(call run-specs,suite:bfd-detection)

.PHONY: undeploy-bfd-detection
undeploy-bfd-detection: ## Undeploy bfd-detection topology.
	@NS=e2e-bfd-detection; \
	$(KUBECTL) delete validatingwebhookconfiguration meridio-2-validating-webhook-configuration-bfd-detection --ignore-not-found=true; \
	$(KUBECTL) delete namespace $$NS --ignore-not-found=true

#-------------------------------------------------------------------------------
# md5 (deprecated, RFC2385)
#-------------------------------------------------------------------------------


# Deprecated: MD5 (RFC2385) is a weak, legacy BGP authentication mechanism with
# no key rotation, superseded by TCP-AO (RFC5925). This suite guards the
# deprecated MD5 path. gw-md1 peers on VLAN 1400 (ASN 64523) and gw-md2 on VLAN
# 1500 (ASN 64524); the simulated DCGW (vpn-gateway) matches with a `password`
# line per peer (see hack/vpn-gateway/bird-gw.conf).

.PHONY: md5
md5: deploy-md5 test-md5 ## Deploy and test md5 suite (deprecated).

.PHONY: deploy-md5
deploy-md5: cluster ## Deploy md5 topology (deprecated).
	$(call deploy-suite,e2e-md5,$(shell pwd)/suites/md5,md5,sllbr-gw-md1 sllbr-gw-md2)

.PHONY: test-md5
test-md5: ## Run e2e tests for md5 suite (deprecated).
	$(call run-specs,suite:md5)

.PHONY: undeploy-md5
undeploy-md5: ## Undeploy md5 topology (deprecated).
	@NS=e2e-md5; \
	$(KUBECTL) delete validatingwebhookconfiguration meridio-2-validating-webhook-configuration-md5 --ignore-not-found=true; \
	$(KUBECTL) delete namespace $$NS --ignore-not-found=true

#-------------------------------------------------------------------------------
# pod-cache-label
#-------------------------------------------------------------------------------


.PHONY: pod-cache-label
pod-cache-label: deploy-pod-cache-label test-pod-cache-label ## Deploy and test pod-cache-label suite.

.PHONY: deploy-pod-cache-label
deploy-pod-cache-label: cluster ## Deploy pod-cache-label topology.
	$(call deploy-suite,e2e-pod-cache-label,$(shell pwd)/suites/pod-cache-label,pod-cache-label,sllbr-gw-pcl)

.PHONY: test-pod-cache-label
test-pod-cache-label: ## Run e2e tests for pod-cache-label suite.
	$(call run-specs,suite:pod-cache-label)

.PHONY: undeploy-pod-cache-label
undeploy-pod-cache-label: ## Undeploy pod-cache-label topology.
	@NS=e2e-pod-cache-label; \
	$(KUBECTL) delete validatingwebhookconfiguration meridio-2-validating-webhook-configuration-pod-cache-label --ignore-not-found=true; \
	$(KUBECTL) delete namespace $$NS --ignore-not-found=true

#-------------------------------------------------------------------------------
# sctp-multihoming
#-------------------------------------------------------------------------------


.PHONY: sctp-multihoming
sctp-multihoming: deploy-sctp-multihoming test-sctp-multihoming ## Deploy and test sctp-multihoming suite.

.PHONY: deploy-sctp-multihoming
deploy-sctp-multihoming: cluster ## Deploy sctp-multihoming topology.
	$(call deploy-suite,e2e-sctp-multihoming,$(shell pwd)/suites/sctp-multihoming,sctp-multihoming,sllbr-sctp-gw1 sllbr-sctp-gw2)

.PHONY: test-sctp-multihoming
test-sctp-multihoming: ## Run e2e tests for sctp-multihoming suite.
	$(call run-specs,suite:sctp-multihoming)

.PHONY: undeploy-sctp-multihoming
undeploy-sctp-multihoming: ## Undeploy sctp-multihoming topology.
	@NS=e2e-sctp-multihoming; \
	$(KUBECTL) delete validatingwebhookconfiguration meridio-2-validating-webhook-configuration-sctp-multihoming --ignore-not-found=true; \
	$(KUBECTL) delete namespace $$NS --ignore-not-found=true

#-------------------------------------------------------------------------------
# separate-appnetwork-v4
#-------------------------------------------------------------------------------


.PHONY: separate-appnetwork-v4
separate-appnetwork-v4: deploy-separate-appnetwork-v4 test-separate-appnetwork-v4 ## Deploy and test separate-appnetwork-v4 suite.

.PHONY: deploy-separate-appnetwork-v4
deploy-separate-appnetwork-v4: cluster ## Deploy separate-appnetwork-v4 topology.
	$(call deploy-suite,e2e-separate-appnetwork-v4,$(shell pwd)/suites/separate-appnetwork-v4,separate-appnet-v4,sllbr-gw-a1 sllbr-gw-a2)

.PHONY: test-separate-appnetwork-v4
test-separate-appnetwork-v4: ## Run e2e tests for separate-appnetwork-v4 suite.
	$(call run-specs,suite:separate-appnetwork-v4)

.PHONY: undeploy-separate-appnetwork-v4
undeploy-separate-appnetwork-v4: ## Undeploy separate-appnetwork-v4 topology.
	@NS=e2e-separate-appnetwork-v4; \
	$(KUBECTL) delete validatingwebhookconfiguration meridio-2-validating-webhook-configuration-separate-appnet-v4 --ignore-not-found=true; \
	$(KUBECTL) delete namespace $$NS --ignore-not-found=true

#-------------------------------------------------------------------------------
# separate-static-appnetwork
#-------------------------------------------------------------------------------


.PHONY: separate-static-appnetwork
separate-static-appnetwork: deploy-separate-static-appnetwork test-separate-static-appnetwork ## Deploy and test separate-static-appnetwork suite.

.PHONY: deploy-separate-static-appnetwork
deploy-separate-static-appnetwork: cluster ## Deploy separate-static-appnetwork topology.
	$(call deploy-suite,e2e-separate-static-appnetwork,$(shell pwd)/suites/separate-static-appnetwork,sep-static-net,sllbr-gw-a1 sllbr-gw-a2)

.PHONY: test-separate-static-appnetwork
test-separate-static-appnetwork: ## Run e2e tests for separate-static-appnetwork suite.
	$(call run-specs,suite:separate-static-appnetwork)

.PHONY: undeploy-separate-static-appnetwork
undeploy-separate-static-appnetwork: ## Undeploy separate-static-appnetwork topology.
	@NS=e2e-separate-static-appnetwork; \
	$(KUBECTL) delete validatingwebhookconfiguration meridio-2-validating-webhook-configuration-sep-static-net --ignore-not-found=true; \
	$(KUBECTL) delete namespace $$NS --ignore-not-found=true

#-------------------------------------------------------------------------------
# shared-appnetwork
#-------------------------------------------------------------------------------


.PHONY: shared-appnetwork
shared-appnetwork: deploy-shared-appnetwork test-shared-appnetwork ## Deploy and test shared-appnetwork suite.

.PHONY: deploy-shared-appnetwork
deploy-shared-appnetwork: cluster ## Deploy shared-appnetwork topology.
	$(call deploy-suite,e2e-shared-appnetwork,$(shell pwd)/suites/shared-appnetwork,shared-appnet,sllbr-gw-b1 sllbr-gw-b2)

.PHONY: test-shared-appnetwork
test-shared-appnetwork: ## Run e2e tests for shared-appnetwork suite.
	$(call run-specs,suite:shared-appnetwork)

.PHONY: undeploy-shared-appnetwork
undeploy-shared-appnetwork: ## Undeploy shared-appnetwork topology.
	@NS=e2e-shared-appnetwork; \
	$(KUBECTL) delete validatingwebhookconfiguration meridio-2-validating-webhook-configuration-shared-appnet --ignore-not-found=true; \
	$(KUBECTL) delete namespace $$NS --ignore-not-found=true

#-------------------------------------------------------------------------------
# tcp-ao
#-------------------------------------------------------------------------------


.PHONY: tcp-ao
tcp-ao: deploy-tcp-ao test-tcp-ao ## Deploy and test tcp-ao suite.

.PHONY: deploy-tcp-ao
deploy-tcp-ao: cluster ## Deploy tcp-ao topology.
	$(call deploy-suite,e2e-tcp-ao,$(shell pwd)/suites/tcp-ao,tcp-ao,sllbr-gw-t1 sllbr-gw-t2)

.PHONY: test-tcp-ao
test-tcp-ao: ## Run e2e tests for tcp-ao suite.
	$(call run-specs,suite:tcp-ao)

.PHONY: undeploy-tcp-ao
undeploy-tcp-ao: ## Undeploy tcp-ao topology.
	@NS=e2e-tcp-ao; \
	$(KUBECTL) delete validatingwebhookconfiguration meridio-2-validating-webhook-configuration-tcp-ao --ignore-not-found=true; \
	$(KUBECTL) delete namespace $$NS --ignore-not-found=true

#-------------------------------------------------------------------------------
# ipv4-simple  [shared topology; also reused by the suites below]
#-------------------------------------------------------------------------------


.PHONY: ipv4-simple
ipv4-simple: deploy-ipv4-simple test-ipv4-simple ## Deploy and test ipv4-simple suite.

.PHONY: deploy-ipv4-simple
deploy-ipv4-simple: cluster ## Deploy ipv4-simple topology.
	$(call deploy-suite,e2e-ipv4-simple,$(shell pwd)/suites/ipv4-simple,ipv4-simple,sllbr-gw-m1)

.PHONY: test-ipv4-simple
test-ipv4-simple: ## Run e2e tests for ipv4-simple suite.
	$(call run-specs,suite:ipv4-simple)

.PHONY: undeploy-ipv4-simple
undeploy-ipv4-simple: ## Undeploy ipv4-simple topology.
	@NS=e2e-ipv4-simple; \
	$(KUBECTL) delete validatingwebhookconfiguration meridio-2-validating-webhook-configuration-ipv4-simple --ignore-not-found=true; \
	$(KUBECTL) delete namespace $$NS --ignore-not-found=true

#-------------------------------------------------------------------------------
# any-port  [reuses ipv4-simple]
#-------------------------------------------------------------------------------


# Regression test for issue #262 (fixed in #266): an L34Route with
# destinationPorts ["any"] must program a working all-ports match in the data
# plane, not just be admitted. Reuses the ipv4-simple topology; the spec patches
# route-m1 at runtime and restores the baseline via DeferCleanup, so the tree is
# Serial with respect to the other suites sharing that route.

.PHONY: any-port
any-port: deploy-any-port test-any-port ## Deploy and test any-port suite.

.PHONY: deploy-any-port
deploy-any-port: deploy-ipv4-simple ## Deploy ipv4-simple topology (shared).

.PHONY: test-any-port
test-any-port: ## Run e2e tests for any-port suite (destinationPorts "any").
	$(call run-specs,suite:any-port)

.PHONY: undeploy-any-port
undeploy-any-port: undeploy-ipv4-simple ## Undeploy ipv4-simple topology (shared).

#-------------------------------------------------------------------------------
# bgp  [reuses ipv4-simple]
#-------------------------------------------------------------------------------


.PHONY: bgp
bgp: deploy-bgp test-bgp ## Deploy and test bgp suite.

.PHONY: deploy-bgp
deploy-bgp: deploy-ipv4-simple ## Deploy ipv4-simple topology (shared).

.PHONY: test-bgp
test-bgp: ## Run e2e tests for bgp suite (VIP advertisement).
	$(call run-specs,suite:bgp)

.PHONY: undeploy-bgp
undeploy-bgp: undeploy-ipv4-simple ## Undeploy ipv4-simple topology (shared).

#-------------------------------------------------------------------------------
# low-mtu  [reuses ipv4-simple]
#-------------------------------------------------------------------------------


.PHONY: low-mtu
low-mtu: deploy-low-mtu test-low-mtu ## Deploy and test low-mtu suite.

.PHONY: deploy-low-mtu
deploy-low-mtu: deploy-ipv4-simple ## Deploy ipv4-simple topology (shared).

.PHONY: test-low-mtu
test-low-mtu: ## Run e2e tests for low-mtu suite (PMTU discovery).
	$(call run-specs,suite:low-mtu)

.PHONY: undeploy-low-mtu
undeploy-low-mtu: undeploy-ipv4-simple ## Undeploy ipv4-simple topology (shared).

#-------------------------------------------------------------------------------
# non-default-bgp  [reuses ipv4-simple]
#-------------------------------------------------------------------------------


# Verifies the LB router accepts non-default/specific BGP routes (not just the
# default route) and installs them into the kernel breakout table. Reuses the
# ipv4-simple topology; the simulated DCGW (vpn-gateway) announces specific
# blackhole prefixes from hack/vpn-gateway/bird-filler-net.conf alongside the
# default route (see hack/vpn-gateway/bird-gw.conf).

.PHONY: non-default-bgp
non-default-bgp: deploy-non-default-bgp test-non-default-bgp ## Deploy and test non-default-bgp suite.

.PHONY: deploy-non-default-bgp
deploy-non-default-bgp: deploy-ipv4-simple ## Deploy ipv4-simple topology (shared).

.PHONY: test-non-default-bgp
test-non-default-bgp: ## Run e2e tests for non-default-bgp suite (route acceptance).
	$(call run-specs,suite:non-default-bgp)

.PHONY: undeploy-non-default-bgp
undeploy-non-default-bgp: undeploy-ipv4-simple ## Undeploy ipv4-simple topology (shared).

#-------------------------------------------------------------------------------
# resiliency  [reuses ipv4-simple]
#-------------------------------------------------------------------------------


.PHONY: resiliency
resiliency: deploy-resiliency test-resiliency ## Deploy and test resiliency suite.

.PHONY: deploy-resiliency
deploy-resiliency: deploy-ipv4-simple ## Deploy ipv4-simple topology (shared).

.PHONY: test-resiliency
test-resiliency: ## Run e2e tests for resiliency suite (process recovery).
	$(call run-specs,suite:resiliency)

.PHONY: undeploy-resiliency
undeploy-resiliency: undeploy-ipv4-simple ## Undeploy ipv4-simple topology (shared).

#-------------------------------------------------------------------------------
# traffic-exclusion  [reuses ipv4-simple]
#-------------------------------------------------------------------------------


.PHONY: traffic-exclusion
traffic-exclusion: deploy-traffic-exclusion test-traffic-exclusion ## Deploy and test traffic-exclusion suite.

.PHONY: deploy-traffic-exclusion
deploy-traffic-exclusion: deploy-ipv4-simple ## Deploy ipv4-simple topology (shared).

.PHONY: test-traffic-exclusion
test-traffic-exclusion: ## Run e2e tests for traffic-exclusion suite (NotReady targets).
	$(call run-specs,suite:traffic-exclusion)

.PHONY: undeploy-traffic-exclusion
undeploy-traffic-exclusion: undeploy-ipv4-simple ## Undeploy ipv4-simple topology (shared).

################################################################################
##@ IPv6 suites
################################################################################

#-------------------------------------------------------------------------------
# separate-appnetwork-v6
#-------------------------------------------------------------------------------


.PHONY: separate-appnetwork-v6
separate-appnetwork-v6: deploy-separate-appnetwork-v6 test-separate-appnetwork-v6 ## Deploy and test separate-appnetwork-v6 suite.

.PHONY: deploy-separate-appnetwork-v6
deploy-separate-appnetwork-v6: cluster ## Deploy separate-appnetwork-v6 topology.
	$(call deploy-suite,e2e-separate-appnetwork-v6,$(shell pwd)/suites/separate-appnetwork-v6,separate-appnet-v6,sllbr-gw-v6a1 sllbr-gw-v6a2)

.PHONY: test-separate-appnetwork-v6
test-separate-appnetwork-v6: ## Run e2e tests for separate-appnetwork-v6 suite.
	$(call run-specs,suite:separate-appnetwork-v6)

.PHONY: undeploy-separate-appnetwork-v6
undeploy-separate-appnetwork-v6: ## Undeploy separate-appnetwork-v6 topology.
	@NS=e2e-separate-appnetwork-v6; \
	$(KUBECTL) delete validatingwebhookconfiguration meridio-2-validating-webhook-configuration-separate-appnet-v6 --ignore-not-found=true; \
	$(KUBECTL) delete namespace $$NS --ignore-not-found=true

#-------------------------------------------------------------------------------
# client-v6
#-------------------------------------------------------------------------------

# Target-initiated (client) traffic over IPv6: application Pods connect from the
# VIP to an external server simulated on the VPN gateway (fd00:200:90::100).
# gw-c6 peers on VLAN 1600 (ASN 64525). Part of SUITES_IPV6.

.PHONY: client-v6
client-v6: deploy-client-v6 test-client-v6 ## Deploy and test client-v6 suite.

.PHONY: deploy-client-v6
deploy-client-v6: cluster ## Deploy client-v6 topology.
	$(call deploy-suite,e2e-client-v6,$(shell pwd)/suites/client-v6,client-v6,sllbr-gw-c6)

.PHONY: test-client-v6
test-client-v6: ## Run e2e tests for client-v6 suite.
	$(call run-specs,suite:client-v6)

.PHONY: undeploy-client-v6
undeploy-client-v6: ## Undeploy client-v6 topology.
	@NS=e2e-client-v6; \
	$(KUBECTL) delete validatingwebhookconfiguration meridio-2-validating-webhook-configuration-client-v6 --ignore-not-found=true; \
	$(KUBECTL) delete namespace $$NS --ignore-not-found=true

################################################################################
##@ Dual-stack suites
################################################################################

#-------------------------------------------------------------------------------
# dual-stack-simple
#-------------------------------------------------------------------------------


.PHONY: dual-stack-simple
dual-stack-simple: deploy-dual-stack-simple test-dual-stack-simple ## Deploy and test dual-stack-simple suite.

.PHONY: deploy-dual-stack-simple
deploy-dual-stack-simple: cluster ## Deploy dual-stack-simple topology.
	$(call deploy-suite,e2e-dual-stack-simple,$(shell pwd)/suites/dual-stack-simple,dual-stack-simple,sllbr-gw-ds)

.PHONY: test-dual-stack-simple
test-dual-stack-simple: ## Run e2e tests for dual-stack-simple suite.
	$(call run-specs,suite:dual-stack-simple)

.PHONY: undeploy-dual-stack-simple
undeploy-dual-stack-simple: ## Undeploy dual-stack-simple topology.
	@NS=e2e-dual-stack-simple; \
	$(KUBECTL) delete validatingwebhookconfiguration meridio-2-validating-webhook-configuration-dual-stack-simple --ignore-not-found=true; \
	$(KUBECTL) delete namespace $$NS --ignore-not-found=true

#-------------------------------------------------------------------------------
# readiness-gates  [reuses dual-stack-simple]
#-------------------------------------------------------------------------------


.PHONY: readiness-gates
readiness-gates: deploy-readiness-gates test-readiness-gates ## Deploy and test readiness-gates suite.

.PHONY: deploy-readiness-gates
deploy-readiness-gates: deploy-dual-stack-simple ## Deploy dual-stack-simple topology (shared).

.PHONY: test-readiness-gates
test-readiness-gates: ## Run e2e tests for readiness-gates suite.
	$(call run-specs,suite:readiness-gates)

.PHONY: undeploy-readiness-gates
undeploy-readiness-gates: undeploy-dual-stack-simple ## Undeploy dual-stack-simple topology (shared).

#-------------------------------------------------------------------------------
# robustness  [reuses dual-stack-simple]
#-------------------------------------------------------------------------------


.PHONY: robustness
robustness: deploy-robustness test-robustness ## Deploy and test robustness suite.

.PHONY: deploy-robustness
deploy-robustness: deploy-dual-stack-simple ## Deploy dual-stack-simple topology (shared).

.PHONY: test-robustness
test-robustness: ## Run e2e tests for robustness suite (fault injection).
	$(call run-specs,suite:robustness)

.PHONY: undeploy-robustness
undeploy-robustness: undeploy-dual-stack-simple ## Undeploy dual-stack-simple topology (shared).

#-------------------------------------------------------------------------------
# shared-appnetwork-ds  [shared topology; also reused by scaling and node-drain]
#-------------------------------------------------------------------------------


# NOTE: shared-appnetwork-ds reuses VLAN 300/400 + ASN 64514/64515 (with an IPv6
# overlay). It is therefore mutually exclusive with the IPv4 shared-appnetwork
# suite and cannot be deployed at the same time.

.PHONY: shared-appnetwork-ds
shared-appnetwork-ds: deploy-shared-appnetwork-ds test-shared-appnetwork-ds ## Deploy and test shared-appnetwork-ds suite.

.PHONY: deploy-shared-appnetwork-ds
deploy-shared-appnetwork-ds: cluster ## Deploy shared-appnetwork-ds topology.
	$(call deploy-suite,e2e-shared-appnetwork-ds,$(shell pwd)/suites/shared-appnetwork-ds,shared-appnet-ds,sllbr-gw-bds1 sllbr-gw-bds2)

.PHONY: test-shared-appnetwork-ds
test-shared-appnetwork-ds: ## Run e2e tests for shared-appnetwork-ds suite.
	$(call run-specs,suite:shared-appnetwork-ds)

.PHONY: undeploy-shared-appnetwork-ds
undeploy-shared-appnetwork-ds: ## Undeploy shared-appnetwork-ds topology.
	@NS=e2e-shared-appnetwork-ds; \
	$(KUBECTL) delete validatingwebhookconfiguration meridio-2-validating-webhook-configuration-shared-appnet-ds --ignore-not-found=true; \
	$(KUBECTL) delete namespace $$NS --ignore-not-found=true

#-------------------------------------------------------------------------------
# scaling  [reuses shared-appnetwork-ds]
#-------------------------------------------------------------------------------


# Endpoint Scaling reuses the shared-appnetwork-ds topology (like low-mtu reuses
# ipv4-simple). The spec is Serial and carries the 'dual-stack' label, so it runs
# as part of the dual-stack suite on the dual-stack runner. These targets are
# kept for running the scaling tests standalone locally.

.PHONY: scaling
scaling: deploy-scaling test-scaling ## Deploy and test scaling suite.

.PHONY: deploy-scaling
deploy-scaling: deploy-shared-appnetwork-ds ## Deploy shared-appnetwork-ds topology (shared).

.PHONY: test-scaling
test-scaling: ## Run e2e tests for scaling suite.
	$(call run-specs,suite:scaling)

.PHONY: undeploy-scaling
undeploy-scaling: undeploy-shared-appnetwork-ds ## Undeploy shared-appnetwork-ds topology (shared).

#-------------------------------------------------------------------------------
# node-drain  [reuses shared-appnetwork-ds]
#-------------------------------------------------------------------------------


# Node Drain reuses the shared-appnetwork-ds topology (like Endpoint Scaling).
# The spec is Serial and carries the 'dual-stack' label, so it runs as part of
# the dual-stack suite on the dual-stack runner. It requires a cluster with at
# least 4 worker nodes (the default Kind cluster config provides 4). These
# targets are kept for running the node-drain test standalone locally.

.PHONY: node-drain
node-drain: deploy-node-drain test-node-drain ## Deploy and test node-drain suite.

.PHONY: deploy-node-drain
deploy-node-drain: deploy-shared-appnetwork-ds ## Deploy shared-appnetwork-ds topology (shared).

.PHONY: test-node-drain
test-node-drain: ## Run e2e tests for node-drain suite.
	$(call run-specs,suite:node-drain)

.PHONY: undeploy-node-drain
undeploy-node-drain: undeploy-shared-appnetwork-ds ## Undeploy shared-appnetwork-ds topology (shared).

################################################################################
##@ CI aggregates
################################################################################
#
# Used by .github/workflows/e2e.yaml: one runner per IP family deploys every
# suite of that family and runs them with --label-filter=<family> -p.
#

#-------------------------------------------------------------------------------
# ipv4  (all IPv4 suites)
#-------------------------------------------------------------------------------


.PHONY: ipv4
ipv4: deploy-ipv4 test-ipv4 ## Deploy and test all IPv4 suites.

.PHONY: deploy-ipv4
deploy-ipv4: ## Deploy all IPv4 suites.
	@for suite in $(SUITES_IPV4); do $(MAKE) deploy-$$suite || exit 1; done

.PHONY: test-ipv4
test-ipv4: ## Run e2e tests for all IPv4 suites (parallel).
	$(call run-specs,ipv4,-p)

.PHONY: undeploy-ipv4
undeploy-ipv4: ## Undeploy all IPv4 suites.
	@for suite in $(SUITES_IPV4); do $(MAKE) undeploy-$$suite; done

#-------------------------------------------------------------------------------
# ipv6  (all IPv6 suites)
#-------------------------------------------------------------------------------


.PHONY: ipv6
ipv6: deploy-ipv6 test-ipv6 ## Deploy and test all IPv6 suites.

.PHONY: deploy-ipv6
deploy-ipv6: ## Deploy all IPv6 suites.
	@for suite in $(SUITES_IPV6); do $(MAKE) deploy-$$suite || exit 1; done

.PHONY: test-ipv6
test-ipv6: ## Run e2e tests for all IPv6 suites (parallel).
	$(call run-specs,ipv6,-p)

.PHONY: undeploy-ipv6
undeploy-ipv6: ## Undeploy all IPv6 suites.
	@for suite in $(SUITES_IPV6); do $(MAKE) undeploy-$$suite; done

#-------------------------------------------------------------------------------
# dual-stack  (all dual-stack suites)
#-------------------------------------------------------------------------------


.PHONY: dual-stack
dual-stack: deploy-dual-stack test-dual-stack ## Deploy and test all dual-stack suites.

.PHONY: deploy-dual-stack
deploy-dual-stack: ## Deploy all dual-stack suites.
	@for suite in $(SUITES_DS); do $(MAKE) deploy-$$suite || exit 1; done

.PHONY: test-dual-stack
test-dual-stack: ## Run e2e tests for all dual-stack suites (parallel).
	$(call run-specs,dual-stack,-p)

.PHONY: undeploy-dual-stack
undeploy-dual-stack: ## Undeploy all dual-stack suites.
	@for suite in $(SUITES_DS); do $(MAKE) undeploy-$$suite; done

################################################################################
##@ OpenShift CRC
################################################################################

#-------------------------------------------------------------------------------
# openshift-crc
#-------------------------------------------------------------------------------


# OpenShift CRC registry configuration.
# OCP_REGISTRY_HOST: external route hostname for docker push (from host).
# OCP_NAMESPACE: namespace where images and workloads are deployed.
# Derived:
#   OCP_PUSH_REGISTRY: used for docker tag/push (external route).
#   OCP_INTERNAL_REGISTRY: used by pods to pull images (cluster-internal service).
# OCP_USE_NORDIX: if true, pull controller-manager/stateless-load-balancer/router/
#   network-sidecar/example-target directly from registry.nordix.org instead of
#   building and pushing them to the CRC internal registry. vpn-gateway has no
#   published image and is always built/pushed locally regardless of this flag.
OCP_REGISTRY_HOST ?= default-route-openshift-image-registry.apps-crc.testing
OCP_NAMESPACE ?= meridio-2
OCP_PUSH_REGISTRY = $(OCP_REGISTRY_HOST)/$(OCP_NAMESPACE)
OCP_INTERNAL_REGISTRY = image-registry.openshift-image-registry.svc:5000/$(OCP_NAMESPACE)
OCP_USE_NORDIX ?= false
ifeq ($(OCP_USE_NORDIX),true)
OCP_IMAGES ?= vpn-gateway
else
OCP_IMAGES ?= controller-manager stateless-load-balancer router network-sidecar example-target vpn-gateway
endif

.PHONY: crc-registry-login
crc-registry-login: ## Trust CRC registry CA and docker login (needs sudo).
	@echo "Extracting CRC registry CA..."
	@$(KUBECTL) get secret -n openshift-ingress-operator router-ca -o jsonpath='{.data.tls\.crt}' | base64 -d > /tmp/crc-ca.crt
	@$(KUBECTL) get secret -n openshift-ingress router-certs-default -o jsonpath='{.data.tls\.crt}' | base64 -d >> /tmp/crc-ca.crt
	@echo "Installing CA into /etc/docker/certs.d/$(OCP_REGISTRY_HOST) (requires sudo)..."
	@sudo mkdir -p /etc/docker/certs.d/$(OCP_REGISTRY_HOST)
	@sudo cp /tmp/crc-ca.crt /etc/docker/certs.d/$(OCP_REGISTRY_HOST)/ca.crt
	@echo "Logging in to $(OCP_REGISTRY_HOST)..."
	@docker login -u kubeadmin -p "$$($(KUBECTL) whoami -t)" $(OCP_REGISTRY_HOST)
	@echo "Registry login complete"

.PHONY: push-images-openshift-crc
push-images-openshift-crc: ## Tag and push all images to CRC internal registry (requires docker login).
	@echo "Ensuring namespace $(OCP_NAMESPACE) exists..."
	@$(KUBECTL) create namespace $(OCP_NAMESPACE) --dry-run=client -o yaml | $(KUBECTL) apply -f -
	@echo "Creating ImageStreams in namespace $(OCP_NAMESPACE)..."
	@for img in $(OCP_IMAGES); do \
		$(KUBECTL) create imagestream $$img -n $(OCP_NAMESPACE) 2>/dev/null || true; \
	done
	@echo "Building VPN gateway (not covered by root Makefile)..."
	@docker build -t vpn-gateway:$(VERSION) $(PROJECT_ROOT)/hack/vpn-gateway/
	@echo "Tagging and pushing images to $(OCP_PUSH_REGISTRY)..."
	@for img in $(OCP_IMAGES); do \
		docker tag $$img:$(VERSION) $(OCP_PUSH_REGISTRY)/$$img:$(VERSION); \
		docker push $(OCP_PUSH_REGISTRY)/$$img:$(VERSION); \
	done
	@echo "All images pushed to $(OCP_PUSH_REGISTRY)"

.PHONY: deploy-openshift-crc
deploy-openshift-crc: kustomize cert-manager push-images-openshift-crc ## Deploy openshift-crc topology (requires CRC prerequisites + pushed images).
ifneq ($(OCP_USE_NORDIX),true)
deploy-openshift-crc: REGISTRY = $(OCP_INTERNAL_REGISTRY)
endif
deploy-openshift-crc:
	@echo "Deploying OpenShift CRC suite (namespace: $(OCP_NAMESPACE))..."
	@NS=$(OCP_NAMESPACE); \
	$(KUBECTL) apply -f suites/openshift-crc/namespace.yaml; \
	$(KUBECTL) apply -f suites/openshift-crc/scc.yaml; \
	$(KUBECTL) apply -f suites/openshift-crc/rbac.yaml -n $$NS; \
	$(KUBECTL) adm policy add-scc-to-user meridio-lb -z meridio-2-stateless-load-balancer-ocp -n $$NS; \
	$(KUBECTL) adm policy add-scc-to-user meridio-sidecar -z meridio-2-network-sidecar -n $$NS; \
	$(KUBECTL) adm policy add-scc-to-user privileged -z vpn-gateway -n $$NS
	@echo "Deploying VPN gateway pod (must be up before LB readiness gates can clear)..."
	@NS=$(OCP_NAMESPACE); \
	$(KUBECTL) apply -f suites/openshift-crc/nad.yaml -n $$NS; \
	sed 's|registry.nordix.org/cloud-native/meridio-2|$(OCP_INTERNAL_REGISTRY)|g; s|:latest|:$(VERSION)|g' \
		suites/openshift-crc/vpn-gateway.yaml | $(KUBECTL) apply -n $$NS -f -; \
	timeout=120; elapsed=0; \
	until $(KUBECTL) get pod vpn-gateway -n $$NS -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null | grep -q "True"; do \
		sleep 2; elapsed=$$((elapsed + 2)); \
		if [ $$elapsed -ge $$timeout ]; then echo "Timeout waiting for vpn-gateway pod"; exit 1; fi; \
	done; \
	echo "VPN gateway ready"
	$(call deploy-suite,$(OCP_NAMESPACE),$(shell pwd)/suites/openshift-crc,ocp,sllbr-gw-ocp,$(shell pwd)/suites/openshift-crc/lb-deployment.yaml)
	@echo "OpenShift CRC suite deployed successfully"

.PHONY: test-openshift-crc
test-openshift-crc: export E2E_VPN_GATEWAY_EXEC = $(KUBECTL) exec -n $(OCP_NAMESPACE) vpn-gateway --
test-openshift-crc: ## Run e2e tests for openshift-crc suite.
	$(call run-specs,suite:openshift-crc)

.PHONY: undeploy-openshift-crc
undeploy-openshift-crc: ## Undeploy openshift-crc topology.
	@NS=$(OCP_NAMESPACE); \
	$(KUBECTL) delete validatingwebhookconfiguration meridio-2-validating-webhook-configuration-ocp --ignore-not-found=true; \
	$(KUBECTL) delete -f suites/openshift-crc/scc.yaml --ignore-not-found=true; \
	$(KUBECTL) delete namespace $$NS --ignore-not-found=true
