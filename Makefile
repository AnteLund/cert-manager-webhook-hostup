GO ?= go
IMAGE ?= ghcr.io/antelund/cert-manager-webhook-hostup
TAG ?= dev
CHART := charts/cert-manager-webhook-hostup

LOCALBIN := $(CURDIR)/bin
ENVTEST := $(LOCALBIN)/setup-envtest
ENVTEST_VERSION ?= release-0.24
ENVTEST_K8S_VERSION ?= 1.35.0

.PHONY: test conformance build image chart-lint envtest

test:
	$(GO) vet ./...
	$(GO) test -race ./...

# Needs a Hostup API key and test zone, see testdata/hostup/README.md.
conformance: envtest
	@test -n "$(TEST_ZONE_NAME)" || { echo "set TEST_ZONE_NAME, e.g. example.com." >&2; exit 1; }
	assets="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" && \
	TEST_ASSET_ETCD=$$assets/etcd \
	TEST_ASSET_KUBE_APISERVER=$$assets/kube-apiserver \
	TEST_ASSET_KUBECTL=$$assets/kubectl \
	$(GO) test -v -tags conformance -count=1 -run TestConformance .

build:
	$(GO) build -o $(LOCALBIN)/webhook .

image:
	docker build -t $(IMAGE):$(TAG) .

chart-lint:
	helm lint $(CHART)
	helm template test $(CHART) >/dev/null

envtest: $(ENVTEST)
$(ENVTEST):
	GOBIN=$(LOCALBIN) $(GO) install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(ENVTEST_VERSION)
