export GOFLAGS ?= -buildvcs=false

.PHONY: build test test-race vet fmt fmt-check clean

VERSION ?= unknown
GIT_COMMIT ?= unknown
BUILD_TIME ?= unknown
BIN_DIR ?= bin

build:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.buildVersion=$(VERSION) -X main.gitCommit=$(GIT_COMMIT) -X main.buildTime=$(BUILD_TIME)" -o $(BIN_DIR)/skiff-coordinator ./cmd/skiff-coordinator
	printf '%s\n' "$(VERSION)" > $(BIN_DIR)/skiff-coordinator.version

clean:
	rm -rf $(BIN_DIR)

fmt:
	gofmt -w .

test:
	go test -count=1 ./...

test-race:
	go test -race -count=1 ./...

vet:
	go vet ./...

fmt-check:
	@test -z "$$(gofmt -l .)" || (gofmt -l . && exit 1)
