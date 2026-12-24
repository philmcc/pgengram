# Tests need the disposable databases from scripts/testpg.sh and FAIL (never
# skip) when they are missing.
PG_MAJOR ?= 17
CLUSTER_FILE := $(CURDIR)/.local/testpg/clusters.json
DB_ENV := PGENGRAM_TEST_CLUSTER_FILE=$(CLUSTER_FILE) PGENGRAM_REQUIRE_DB=1

# The tests of host mode, found by name so that a new one is never left out.
HOST_TESTS := $(shell sed -n 's/^func \(Test[A-Za-z0-9_]*\).*/\1/p' host_test.go host_install_test.go host_move_test.go | paste -sd'|' -)

.PHONY: build fmt-check vet test test-host verify verify-host verify-all verify-pooler

build:
	go build -o bin/pgengram ./cmd/pgengram

fmt-check:
	@unformatted="$$(gofmt -l .)"; if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi

vet:
	go vet ./...

test:
	$(DB_ENV) go test -race -count=1 ./...

# Host mode only, which is all that PostgreSQL 14 and 15 have. Verbose, so that
# the parts skipped there are named.
test-host:
	@test -n "$(HOST_TESTS)"
	$(DB_ENV) go test -race -count=1 -v -run '^($(HOST_TESTS)|TestCatalogueInvariants.*)$$' .

verify: fmt-check vet build test

verify-host:
	for major in 14 15 16 17 18; do ./scripts/testpg.sh up $$major 3 && $(MAKE) test-host || exit 1; done
	./scripts/testpg.sh down

# Every supported PostgreSQL major, one after another.
verify-all:
	for major in 16 17 18; do ./scripts/testpg.sh up $$major 3 && $(MAKE) verify || exit 1; done
	$(MAKE) verify-host

# The same tests with every scoped login going through PgBouncer in
# transaction mode, as with a managed service's pooled address.
verify-pooler:
	./scripts/testpg.sh up $(PG_MAJOR) 3 pooler
	$(MAKE) verify
	./scripts/testpg.sh down
