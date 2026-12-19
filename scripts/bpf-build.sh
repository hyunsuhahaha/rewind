#!/usr/bin/env bash
# Compile a BPF program the way bpf2go does (same flags, stripped DWARF, BTF
# kept), for hosts where `go generate` cannot run clang (Windows checkout +
# WSL). The Go bindings (*_bpfel.go) are not regenerated: when maps,
# programs or -type structs change, update them by hand or run go generate
# on a Linux host. usage: scripts/bpf-build.sh rewind internal/kbpf
set -euo pipefail
name=${1:?name}; pkg=${2:?package dir}
cd "$(dirname "$0")/.."
clang -O2 -mcpu=v1 -O2 -g -Wall -Werror -I bpf -Wunused-command-line-argument -target bpfel \
  -c "bpf/$name.bpf.c" -o "$pkg/${name}_bpfel.o" -fno-ident -fdebug-prefix-map="$PWD/bpf=../../bpf" \
  -fdebug-compilation-dir . -g -D__BPF_TARGET_MISSING='"GCC error \"The eBPF is using target specific macros, please provide -target that is not bpf, bpfel or bpfeb\""'
llvm-strip -g "$pkg/${name}_bpfel.o"
ls -l "$pkg/${name}_bpfel.o"
