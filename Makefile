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

web:
	cd web && npm install --no-audit --no-fund && npm run build
	rm -rf internal/api/dist && cp -r web/dist internal/api/dist

build:
	mkdir -p $(BIN)
	CGO_ENABLED=0 $(GO) build -o $(BIN)/rewind ./cmd/rewind
	CGO_ENABLED=0 $(GO) build -o $(BIN)/rwbench ./cmd/rwbench

test:
	$(GO) test ./...

clean:
	rm -rf $(BIN) internal/kbpf/rewind_bpfel.* web/dist
