.PHONY: lint fmt-check build test-unit test-cloudflare test-api-unit test-integration test-e2e
COVERAGE_DIR := coverage

lint:
	go vet ./...

fmt-check:
	@test -z "$$(gofmt -l cmd internal)" || (gofmt -l cmd internal; exit 1)

build:
	go build ./cmd/yukimiru-api

# Measure each package separately. Compare raw counts before rounding percentages.
define coverage
	mkdir -p $(COVERAGE_DIR)
	YUKIMIRU_TEST_SUITE=$(1) go test -count=1 -race ./internal/$(2) $(if $(3),-run '$(3)') -covermode=atomic -coverprofile=$(COVERAGE_DIR)/$(1).out
	go tool cover -func=$(COVERAGE_DIR)/$(1).out
	@awk 'NR > 1 { total += $$2; if ($$3 > 0) covered += $$2 } \
		END { if (!total || 100 * covered < 80 * total) { \
			print "$(1) coverage below 80%:", covered+0, "/", total+0; exit 1 \
		} }' $(COVERAGE_DIR)/$(1).out
endef

test-unit: test-cloudflare test-api-unit
	go test -race ./cmd/...

test-cloudflare:
	$(call coverage,cloudflare,cloudflare)

test-api-unit:
	$(call coverage,unit,api,^TestUnit)

test-integration:
	$(call coverage,integration,api,^TestIntegration)

test-e2e:
	$(call coverage,e2e,api,^TestE2E)
