# Uses the local Go toolchain when there is one, otherwise runs Go in Docker.
GO_IMAGE ?= golang:1.27
ifeq ($(shell command -v go 2>/dev/null),)
GO := docker run --rm -u $(shell id -u):$(shell id -g) -e HOME=/tmp -e GOFLAGS=-buildvcs=false \
	-v $(HOME)/.cache/thorswapapi-go:/tmp/go -e GOCACHE=/tmp/go/build -e GOMODCACHE=/tmp/go/mod \
	-v $(CURDIR):/src -w /src $(GO_IMAGE) go
else
GO := go
endif

.PHONY: test vet fmt build docker aliases

test: ## unit and end-to-end tests with the race detector
	@mkdir -p $(HOME)/.cache/thorswapapi-go
	$(GO) test -race -count=1 ./...

vet:
	@mkdir -p $(HOME)/.cache/thorswapapi-go
	$(GO) vet ./...

fmt:
	@mkdir -p $(HOME)/.cache/thorswapapi-go
	$(GO) fmt ./...

build:
	@mkdir -p $(HOME)/.cache/thorswapapi-go
	CGO_ENABLED=0 $(GO) build -o bin/thorswapapi ./cmd/thorswapapi

docker:
	docker build -t thorswapapi:latest .

aliases: ## refresh the THORChain <-> 1Click asset id table
	python3 scripts/gen_aliases.py > internal/assets/aliases.json
