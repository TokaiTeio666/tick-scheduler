# tick-scheduler developer tasks. On Windows use Git Bash / WSL, or run the
# underlying commands directly (see README).
GO ?= go
PROTO_DIR := api/proto
GEN_DIR := gen

.PHONY: help fmt vet build test test-race test-integration bench proto \
        kustomize-build validate dashboards rules drill-1 drill-2 drill-3 drill-4 drill-all ci

help:
	@echo "targets: fmt vet build test test-race test-integration bench proto kustomize-build validate ci"
	@echo "drills : drill-1 (leader failover) drill-2 (worker kill) drill-3 (etcd raft leader) drill-4 (postgres switchover) drill-all"

fmt:
	$(GO) fmt ./...

vet:
	$(GO) vet ./...

build:
	$(GO) build -o bin/ ./cmd/...

test:
	$(GO) test -count=1 ./...

test-race:
	$(GO) test -race -count=1 ./...

# Requires TICK_TEST_PG_DSN and TICK_TEST_ETCD_ENDPOINT (see deploy/compose or CI).
test-integration:
	$(GO) test -tags=integration -count=1 ./...

bench:
	$(GO) run ./test/bench/materialize -schedules 50000 -materializers 4 -batch 200 -out hack/bench/results/latest.json

proto:
	protoc --proto_path=$(PROTO_DIR) \
		--go_out=. --go_opt=module=github.com/TokaiTeio666/tick-scheduler \
		--go-grpc_out=. --go-grpc_opt=module=github.com/TokaiTeio666/tick-scheduler \
		$(PROTO_DIR)/tick/v1/worker.proto

kustomize-build:
	kustomize build deploy/kustomize/overlays/dev > /dev/null
	kustomize build deploy/kustomize/overlays/prod > /dev/null

rules:
	promtool check rules deploy/observability/prometheus/rules/*.yaml
	promtool check config deploy/observability/prometheus/prometheus.yml

dashboards:
	./scripts/ci/validate-dashboards.sh

validate: kustomize-build rules dashboards

ci: vet test test-race test-integration validate

drill-1:
	./hack/drills/01-scheduler-leader-failover.sh

drill-2:
	./hack/drills/02-worker-kill.sh

drill-3:
	./hack/drills/03-etcd-raft-leader-failure.sh

drill-4:
	./hack/drills/04-postgres-primary-switch.sh

drill-all:
	./hack/drills/run-all.sh
