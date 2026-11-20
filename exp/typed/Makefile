# Experiment: the sqlc engine with storage: typed-versioned.
#
#   make generate   proto -> typed tables + migrations + queries -> sqlc -> Go
#   make test       the above, then the integration tests against Postgres
#   make bench      the read benchmarks over 20k objects
#   make clean      remove everything generated
#
# This is its own directory rather than a configuration of ../: sdm writes
# sqlc.yaml next to the config file, and sqlc compiles every query file it
# finds into one Queries type, so two layouts sharing a query directory would
# collide on the generated method names.

SDM_BIN := $(CURDIR)/.bin/sdm

PG_CONTAINER = sdm-typed-pg
PG_PORT     ?= 55433
DATABASE_URL ?= postgres://sdm:sdm@localhost:$(PG_PORT)/sdmtyped?sslmode=disable

# protoc-gen-go and sqlc are found on PATH; `sdm setup` installs both.
export PATH := $(shell go env GOPATH)/bin:$(PATH)

.PHONY: all
all: generate

# Built from the parent module: `go run ../../cmd/sdm` would resolve against
# this module's go.sum, which has none of the CLI's dependencies.
$(SDM_BIN): $(wildcard ../../cmd/sdm/*.go ../../pkg/*/*.go)
	@mkdir -p $(dir $@)
	go build -C ../.. -o $@ ./cmd/sdm

.PHONY: generate
generate: $(SDM_BIN)
	$(SDM_BIN) generate --cfg sdm.cfg.yaml
	go -C .. mod tidy
	go -C .. build ./typed/...
	go -C .. vet ./typed/...

.PHONY: test
test: generate pg-reset
	DATABASE_URL="$(DATABASE_URL)" go -C .. test ./typed/typedtest/... -count=1 -timeout 15m

.PHONY: bench
bench: generate pg-reset
	DATABASE_URL="$(DATABASE_URL)" go -C .. test ./typed/typedtest/... -run '^$$' -bench . -benchtime 200x -timeout 15m

# pg-up starts Postgres if it is not already running, and waits for it.
.PHONY: pg-up
pg-up:
	@docker inspect -f '{{.State.Running}}' $(PG_CONTAINER) 2>/dev/null | grep -q true || { \
		docker rm -f $(PG_CONTAINER) >/dev/null 2>&1 || true; \
		docker run -d --name $(PG_CONTAINER) \
			-e POSTGRES_PASSWORD=sdm -e POSTGRES_USER=sdm -e POSTGRES_DB=sdmtyped \
			-p $(PG_PORT):5432 postgres:16-alpine >/dev/null; \
	}
	@for i in $$(seq 1 60); do \
		docker exec $(PG_CONTAINER) pg_isready -U sdm -d sdmtyped >/dev/null 2>&1 && exit 0; \
		sleep 1; \
	done; echo "postgres did not become ready" >&2; exit 1

.PHONY: pg-down
pg-down:
	-docker rm -f $(PG_CONTAINER)

# pg-reset drops and recreates the database, so each run applies the
# migrations to an empty one and the read budget is measured over exactly the
# objects the benchmark seeded.
.PHONY: pg-reset
pg-reset: pg-up
	@docker exec $(PG_CONTAINER) psql -U sdm -d postgres -q -c 'DROP DATABASE IF EXISTS sdmtyped'
	@docker exec $(PG_CONTAINER) psql -U sdm -d postgres -q -c 'CREATE DATABASE sdmtyped'

.PHONY: clean
clean:
	rm -rf .bin sql sdmdb sqlc.yaml
	rm -f registry/registry.pb.go registry/sdm_helpers.go registry/registry_sdm_repo.go
