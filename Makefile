# Tests need the disposable databases from scripts/testpg.sh and FAIL (never
# skip) when they are missing.
PG_MAJOR ?= 17
CLUSTER_FILE := $(CURDIR)/.local/testpg/clusters.json
DB_ENV := PGENGRAM_TEST_CLUSTER_FILE=$(CLUSTER_FILE) PGENGRAM_REQUIRE_DB=1

.PHONY: build fmt-check vet test verify verify-all verify-pooler

build:
	go build -o bin/pgengram ./cmd/pgengram

fmt-check:
	@unformatted="$$(gofmt -l .)"; if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi

vet:
	go vet ./...

test:
	$(DB_ENV) go test -race -count=1 ./...

verify: fmt-check vet build test

# Every supported PostgreSQL major, one after another.
verify-all:
	for major in 16 17 18; do ./scripts/testpg.sh up $$major 3 && $(MAKE) verify || exit 1; done
	./scripts/testpg.sh down

# The same tests with every scoped login going through PgBouncer in
# transaction mode, as with a managed service's pooled address.
verify-pooler:
	./scripts/testpg.sh up $(PG_MAJOR) 3 pooler
	$(MAKE) verify
	./scripts/testpg.sh down
