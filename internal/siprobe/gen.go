// Package siprobe is a validation probe for experiment G: deriving run-queue
// delay from the kernel's sched_info at sched_switch only. Not used by the agent.
package siprobe

//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -cflags "-O2 -g -Wall -Werror" -target bpfel -type acc siprobe ../../bpf/siprobe.bpf.c -- -I../../bpf

import "github.com/cilium/ebpf"

// Acc is the per-CPU accumulator shared with the BPF side.
type Acc = siprobeAcc

// LoadSpec returns the probe's collection spec.
func LoadSpec() (*ebpf.CollectionSpec, error) { return loadSiprobe() }
