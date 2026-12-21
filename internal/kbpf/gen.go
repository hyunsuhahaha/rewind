// Package kbpf contains the bpf2go-generated loader for bpf/rewind.bpf.c.
package kbpf

//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -cflags "-O2 -g -Wall -Werror" -target bpfel -type rw_config -type rw_hist rewind ../../bpf/rewind.bpf.c -- -I../../bpf

// rewindkr: the same programs with the kernel history ring (-DRW_KRING). Its
// fetch-and-add atomics need kernel >= 5.12, so it is a separate object and
// the plain one stays loadable on older kernels.
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -cflags "-O2 -g -Wall -Werror -DRW_KRING" -target bpfel -type rw_config -type rw_hist -type rw_kr_head -type rw_kr_ctl rewindkr ../../bpf/rewind.bpf.c -- -I../../bpf
