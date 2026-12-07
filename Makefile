VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo dev)

.PHONY: build test vet lint-chart snapshot

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/pdns-proxy ./cmd/pdns-proxy

test:
	go test -race ./...

vet:
	go vet ./...

lint-chart:
	helm lint charts/pdns-proxy

# Local release dry run (binaries and images, nothing is published).
snapshot:
	IMAGE_REPO=ghcr.io/serverscom/pdns-proxy goreleaser release --snapshot --clean
