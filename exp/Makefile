# Experiment: the full sdm pipeline on the sqlc engine.
#
#   make generate   proto -> schema SQL + query SQL -> sqlc -> Go
#   make demo       the above, then run it against a throwaway Postgres
#   make clean      remove everything generated

# This directory is its own Go module, so the CLI is built from the parent
# module rather than run with `go run` from here — `go run ../cmd/sdm` would
# resolve against this module's go.sum, which has none of the CLI's own
# dependencies. An absolute -o because `go -C` moves the working directory.
SDM_BIN := $(CURDIR)/.bin/sdm

PG_CONTAINER = sdm-exp-pg
PG_PORT     ?= 55432
DATABASE_URL ?= postgres://sdm:sdm@localhost:$(PG_PORT)/sdmexp?sslmode=disable

# protoc-gen-go and sqlc are found on PATH; `sdm setup` installs both.
export PATH := $(shell go env GOPATH)/bin:$(PATH)

.PHONY: all
all: generate

$(SDM_BIN): $(wildcard ../cmd/sdm/*.go ../pkg/*/*.go)
	@mkdir -p $(dir $@)
	go build -C .. -o $@ ./cmd/sdm

.PHONY: generate
generate: $(SDM_BIN)
	$(SDM_BIN) generate --cfg sdm.cfg.yaml
	$(SDM_BIN) generate --cfg drafts/sdm.cfg.yaml
	go mod tidy
	go build ./...
	go vet ./...

.PHONY: demo
demo: generate pg-reset
	DATABASE_URL="$(DATABASE_URL)" go run ./cmd/demo
	DATABASE_URL="$(DATABASE_URL)" go run ./drafts/cmd/draftdemo

# pg-up starts Postgres if it is not already running, and waits for it.
.PHONY: pg-up
pg-up:
	@docker inspect -f '{{.State.Running}}' $(PG_CONTAINER) 2>/dev/null | grep -q true || { \
		docker rm -f $(PG_CONTAINER) >/dev/null 2>&1 || true; \
		docker run -d --name $(PG_CONTAINER) \
			-e POSTGRES_PASSWORD=sdm -e POSTGRES_USER=sdm -e POSTGRES_DB=sdmexp \
			-p $(PG_PORT):5432 postgres:16-alpine >/dev/null; \
	}
	@for i in $$(seq 1 60); do \
		docker exec $(PG_CONTAINER) pg_isready -U sdm -d sdmexp >/dev/null 2>&1 && exit 0; \
		sleep 1; \
	done; echo "postgres did not become ready" >&2; exit 1

.PHONY: pg-down
pg-down:
	-docker rm -f $(PG_CONTAINER)

# pg-reset drops and recreates the database, so each demo run starts clean —
# the demos assert on version counts, which a second run over the same data
# would push past what they expect.
.PHONY: pg-reset
pg-reset: pg-up
	@docker exec $(PG_CONTAINER) psql -U sdm -d postgres -q -c 'DROP DATABASE IF EXISTS sdmexp'
	@docker exec $(PG_CONTAINER) psql -U sdm -d postgres -q -c 'CREATE DATABASE sdmexp'

.PHONY: clean
clean:
	rm -rf .bin
	rm -rf sql sdmdb sqlc.yaml shop/*.pb.go shop/sdm_helpers.go shop/*_sdm_repo.go
	rm -rf drafts/sql drafts/sdmdb drafts/sqlc.yaml \
		drafts/ledger/*.pb.go drafts/ledger/sdm_helpers.go drafts/ledger/*_sdm_repo.go
