// Package kbpf contains the bpf2go-generated loader for bpf/rewind.bpf.c.
package kbpf

//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -cflags "-O2 -g -Wall -Werror" -target bpfel -type rw_config -type rw_hist rewind ../../bpf/rewind.bpf.c -- -I../../bpf
