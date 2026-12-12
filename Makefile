SHELL := /bin/bash
BPFTOOL ?= $(shell ls /usr/lib/linux-tools/*/bpftool 2>/dev/null | head -1)
GO ?= go
BIN := bin

.PHONY: all vmlinux generate build web test clean

all: generate web build

bpf/vmlinux.h:
	$(BPFTOOL) btf dump file /sys/kernel/btf/vmlinux format c > $@

vmlinux: bpf/vmlinux.h

generate: bpf/vmlinux.h
	cd internal/kbpf && $(GO) generate ./...
	cd internal/siprobe && $(GO) generate ./...
	cd internal/snapshot && $(GO) generate ./...

web:
	cd web && npm install --no-audit --no-fund && npm run build
	rm -rf internal/api/dist && cp -r web/dist internal/api/dist

build:
	mkdir -p $(BIN)
	CGO_ENABLED=0 $(GO) build -buildvcs=false -o $(BIN)/rewind ./cmd/rewind
	CGO_ENABLED=0 $(GO) build -buildvcs=false -o $(BIN)/rwbench ./cmd/rwbench
	CGO_ENABLED=0 $(GO) build -buildvcs=false -o $(BIN)/siprobe ./cmd/siprobe
	CGO_ENABLED=0 $(GO) build -buildvcs=false -o $(BIN)/snapbench ./cmd/snapbench

test:
	$(GO) test ./...

clean:
	rm -rf $(BIN) internal/kbpf/rewind_bpfel.* web/dist
