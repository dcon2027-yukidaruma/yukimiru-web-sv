.PHONY: lint fmt-check build test-unit test-integration test-e2e
COVERAGE_DIR := coverage

lint:
	go vet ./...

fmt-check:
	@test -z "$$(gofmt -l cmd internal)" || (gofmt -l cmd internal; exit 1)

build:
	go build ./cmd/yukimiru-api

# Measure statement coverage for the entire API/domain/storage package.
# Binary startup and telemetry wiring live in cmd and are built and vetted.
define coverage
	mkdir -p $(COVERAGE_DIR)
	YUKIMIRU_TEST_SUITE=$(1) go test -count=1 -race ./internal/api -run '$(2)' -covermode=atomic -coverprofile=$(COVERAGE_DIR)/$(1).out
	go tool cover -func=$(COVERAGE_DIR)/$(1).out
	go tool cover -func=$(COVERAGE_DIR)/$(1).out | awk '/^total:/ {n=$$3+0; found=1; if (n<80) exit 1} END {if (!found) exit 1}'
endef

test-unit:
	go test -race ./internal/cloudflare
	$(call coverage,unit,^TestUnit)

test-integration:
	$(call coverage,integration,^TestIntegration)

test-e2e:
	$(call coverage,e2e,^TestE2E)
