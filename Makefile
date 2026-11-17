proto-gen:
	@export PATH=$(shell go env GOPATH)/bin:$$PATH && \
	buf generate --path sdmprotos/annotations.proto

build:
	go build -o $(shell go env GOPATH)/bin/sdm cmd/sdm/main.go
	go build -o $(shell go env GOPATH)/bin/protoc-gen-sdm ./cmd/protoc-gen-sdm

# exp runs the sqlc pipeline experiment end to end — proto to SQL to typed Go,
# then asserted against a Postgres in Docker. See exp/README.md.
exp:
	$(MAKE) -C exp demo

exp-clean:
	$(MAKE) -C exp clean
	-$(MAKE) -C exp pg-down
