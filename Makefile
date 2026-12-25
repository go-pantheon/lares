GOCMD=GO111MODULE=on CGO_ENABLED=0 go
GOBUILD=${GOCMD} build

.PHONY: init
# Install repository hooks with the existing toolchain
init:
	python3 -B tools/quality.py install

.PHONY: install-generators
# Download and install optional code generation tools
install-generators:
	go install google.golang.org/protobuf/cmd/protoc-gen-go@latest
	go install github.com/envoyproxy/protoc-gen-validate@latest
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest
	go install github.com/go-kratos/kratos/cmd/protoc-gen-go-http/v3@v3.0.0-20260626125723-668db92c2c00
	go install github.com/go-kratos/kratos/cmd/protoc-gen-go-errors/v3@v3.0.0-20260626125723-668db92c2c00
	go install github.com/grpc-ecosystem/grpc-gateway/v2/protoc-gen-openapiv2@latest

.PHONY: generate
# Generate all
generate: proto api wire

# Only service directories provide a Makefile. Shared packages live in app/internal.
SERVICES := $(patsubst %/Makefile,%,$(wildcard app/*/Makefile))
TARGETS := $(if $(app),app/$(app),$(SERVICES))

.PHONY: version build start stop
# Show the generated version
version:
# Build all services or select one with app=account
build:
# Stop and rebuild before starting services
start: stop build
# Stop selected services
stop:

version build start stop:
	@set -e; for service in $(TARGETS); do \
		echo "$@: $$service"; \
		(cd "$$service" && $(MAKE) $@); \
	done

.PHONY: wire
# Generate wire
wire:
	@mkdir -p bin
	GOWORK=off go build -mod=readonly -modfile=tools/wire.mod -o bin/wire github.com/google/wire/cmd/wire
	GOWORK=off ./bin/wire $(or $(WIRE_TARGET),./app/*/cmd/server)

.PHONY: proto
# Generate internal proto struct
proto:
	buf generate

.PHONY: api
# Generate API
api:
	buf generate --template=buf.gen.server.yaml

.PHONY: run
# Run app
run:
	@if [ -z "$(app)" ]; then \
  	echo "error: app must exist. ex: app=account"; \
	else \
		echo "run: app/$(app)" && cd app/$(app) && $(MAKE) run; \
	fi

.PHONY: log
# Tail app service log file. Must use app=app_name to tail specific service.
log:
	@if [ -z "$(app)" ]; then \
  	echo "error: app must exist. ex: app=account"; \
	else \
		echo "log: app/$(app)" && cd app/$(app) && $(MAKE) log; \
	fi

.PHONY: test
# Run tests with race detector.
test:
	go test -race -cover ./...

.PHONY: vet
# Run go vet
vet:
	go vet ./...

.PHONY: license-check
license-check: export GOPROXY := off
license-check: export GONOPROXY := none
license-check: export GOTOOLCHAIN := local
# Check dependency licenses using the local module cache
license-check:
	python3 -B tools/quality.py licenses

.PHONY: license-report
# Generate local license reports
license-report:
	./.hack/licenses-generate

.PHONY: lint
# Run lint
lint:
	golangci-lint run ./...

# Show help
help:
	@echo ''
	@echo 'Usage:'
	@echo ' make [target]'
	@echo ''
	@echo 'Targets:'
	@awk '/^[a-zA-Z\-\_0-9]+:/ { \
	helpMessage = match(lastLine, /^# (.*)/); \
		if (helpMessage) { \
			helpCommand = substr($$1, 0, index($$1, ":")-1); \
			helpMessage = substr(lastLine, RSTART + 2, RLENGTH); \
			printf "\033[36m%-22s\033[0m %s\n", helpCommand,helpMessage; \
		} \
	} \
	{ lastLine = $$0 }' $(MAKEFILE_LIST)

.DEFAULT_GOAL := help
