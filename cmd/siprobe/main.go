// Command siprobe runs the experiment G validation probe.
//
//	siprobe cmp     --duration 10s   run tls and sched_info methods on the same switches, print agreement JSON
//	siprobe si-only --duration 10s   attach only the candidate single-hook program (for bpf_stats cost)
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"

	"rewind/internal/siprobe"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: siprobe {cmp|si-only} [--duration 10s]")
		os.Exit(2)
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	dur := fs.Duration("duration", 10*time.Second, "run time")
	_ = fs.Parse(os.Args[2:])
	if err := rlimit.RemoveMemlock(); err != nil {
		fail(err)
	}
	spec, err := siprobe.LoadSpec()
	if err != nil {
		fail(err)
	}
	var progs []*ebpf.Program
	var accs *ebpf.Map
	switch os.Args[1] {
	case "cmp":
		var o struct {
			Accs   *ebpf.Map     `ebpf:"accs"`
			Tls    *ebpf.Map     `ebpf:"tls"`
			Lru    *ebpf.Map     `ebpf:"lru"`
			Wake   *ebpf.Program `ebpf:"cmp_wakeup"`
			WakeN  *ebpf.Program `ebpf:"cmp_wakeup_new"`
			Switch *ebpf.Program `ebpf:"cmp_switch"`
		}
		if err := spec.LoadAndAssign(&o, nil); err != nil {
			fail(err)
		}
		accs, progs = o.Accs, []*ebpf.Program{o.Wake, o.WakeN, o.Switch}
	case "si-only":
		var o struct {
			Accs *ebpf.Map     `ebpf:"accs"`
			SI   *ebpf.Program `ebpf:"si_only"`
		}
		if err := spec.LoadAndAssign(&o, nil); err != nil {
			fail(err)
		}
		accs, progs = o.Accs, []*ebpf.Program{o.SI}
	default:
		fail(fmt.Errorf("unknown mode %q", os.Args[1]))
	}
	for _, p := range progs {
		l, err := link.AttachTracing(link.TracingOptions{Program: p})
		if err != nil {
			fail(err)
		}
		defer l.Close()
	}
	// exit early on SIGINT/SIGTERM (background jobs of non-interactive shells
	// start with SIGINT ignored, so scripts should send SIGTERM)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	select {
	case <-time.After(*dur):
	case <-ctx.Done():
	}

	ncpu, _ := ebpf.PossibleCPU()
	vals := make([]siprobe.Acc, ncpu)
	if err := accs.Lookup(uint32(0), &vals); err != nil {
		fail(err)
	}
	var t siprobe.Acc
	for _, v := range vals {
		t.Switches += v.Switches
		t.Both += v.Both
		t.OnlyTls += v.OnlyTls
		t.OnlySi += v.OnlySi
		t.Neither += v.Neither
		t.SiLess += v.SiLess
		t.SiMore += v.SiMore
		t.Agree += v.Agree
		t.SumTlsNs += v.SumTlsNs
		t.SumSiNs += v.SumSiNs
		t.SiOnlyN += v.SiOnlyN
		t.LtBoth += v.LtBoth
		t.LtAgree1us += v.LtAgree1us
		t.LtOnlyTls += v.LtOnlyTls
		t.LtOnlyLru += v.LtOnlyLru
		t.LtSumAbsdiffNs += v.LtSumAbsdiffNs
		for i := range t.DiffLog2 {
			t.DiffLog2[i] += v.DiffLog2[i]
			t.TlsLog2[i] += v.TlsLog2[i]
			t.SiLog2[i] += v.SiLog2[i]
			t.SiOnlyHist[i] += v.SiOnlyHist[i]
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"mode": os.Args[1], "duration_s": dur.Seconds(), "acc": t})
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "siprobe:", err)
	os.Exit(1)
}
