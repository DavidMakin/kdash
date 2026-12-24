VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
PREFIX  ?= $(HOME)/.local

.PHONY: build install test lint release screenshots clean

build:
	go build -ldflags '$(LDFLAGS)' -o kdash .

install:
	go build -ldflags '$(LDFLAGS)' -o $(PREFIX)/bin/kdash .

test:
	go test -race ./...

lint:
	go vet ./...
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "run gofmt -w ."; exit 1; }

release: lint test
	@for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do \
		out=dist/kdash-$(VERSION)-$${target%/*}-$${target#*/}; \
		echo $$out; \
		CGO_ENABLED=0 GOOS=$${target%/*} GOARCH=$${target#*/} go build -ldflags '$(LDFLAGS)' -o $$out . || exit 1; \
	done
	@cd dist && sha256sum kdash-$(VERSION)-* > SHA256SUMS

screenshots: build
	uv run --with pyte --with pillow docs/demo/capture.py </dev/null

clean:
	rm -rf kdash dist
