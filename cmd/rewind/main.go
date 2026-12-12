// Command rewind is the REWIND infrastructure flight recorder.
//
//	rewind check                      kernel feature check (run before anything else)
//	rewind agent [flags]              run the recorder + investigation API
//	rewind serve [flags]              serve bundles from disk (no eBPF, no root)
//	rewind analyze <bundle-dir>       run the investigation engine, print JSON
//	rewind verify  <bundle-dir>       verify checksums and raw/aggregate consistency
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"rewind/internal/analysis"
	"rewind/internal/api"
	"rewind/internal/bundle"
	"rewind/internal/capture"
	"rewind/internal/event"
	"rewind/internal/kbpf"
	"rewind/internal/rolling"
)

var version = "0.1.0-mvp"

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	switch os.Args[1] {
	case "agent":
		os.Exit(agent(os.Args[2:], log))
	case "serve":
		os.Exit(serve(os.Args[2:], log))
	case "analyze":
		os.Exit(analyzeCmd(os.Args[2:]))
	case "verify":
		os.Exit(verifyCmd(os.Args[2:]))
	case "check":
		os.Exit(check())
	case "version":
		fmt.Println(version)
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: rewind {check|agent|serve|analyze|verify|version} [flags]")
	os.Exit(2)
}

func agent(args []string, log *slog.Logger) int {
	fs := flag.NewFlagSet("agent", flag.ExitOnError)
	dir := fs.String("bundle-dir", "/var/lib/rewind/bundles", "incident bundle directory")
	listen := fs.String("listen", "127.0.0.1:9090", "API / metrics / dashboard listen address")
	policyPath := fs.String("policy", "", "capture policy JSON (defaults built in)")
	ringMB := fs.Int("ringbuf-mb", 8, "BPF ring buffer size (MiB, power of two)")
	schedBackend := fs.String("sched-backend", "auto", "wait-start storage for sched hooks: auto|tls (task storage, kernel>=6.2)|lru")
	preMB := fs.Int("pre-mb", 32, "pre-incident rolling buffer budget (MiB)")
	postMB := fs.Int("post-mb", 32, "post-incident buffer budget (MiB)")
	retention := fs.Duration("retention", 120*time.Second, "max age of pre-incident history")
	captureDur := fs.Duration("capture", 0, "override capture duration")
	cooldown := fs.Duration("cooldown", 0, "override cooldown")
	maxTotalMB := fs.Int64("max-total-mb", 1024, "global cap for all bundles (MiB)")
	maxIncMB := fs.Int64("max-incident-mb", 128, "cap per bundle (MiB)")
	minFreeMB := fs.Uint64("min-free-mb", 1024, "never persist if free disk would fall below this (MiB)")
	dump := fs.String("continuous-dump", "", "BASELINE MODE: record every event continuously to this .jsonl.gz (no incidents)")
	noAuto := fs.Bool("no-auto-trigger", false, "disable automatic triggers (manual only)")
	printPolicy := fs.Bool("print-policy", false, "print the effective policy and exit")
	_ = fs.Parse(args)

	pol, err := capture.LoadPolicy(*policyPath)
	if err != nil {
		log.Error("policy", "err", err)
		return 1
	}
	if *captureDur > 0 {
		pol.CaptureDuration.Duration = *captureDur
	}
	if *cooldown > 0 {
		pol.Cooldown.Duration = *cooldown
	}
	if *printPolicy {
		b, _ := json.MarshalIndent(pol, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	rc := rolling.DefaultConfig(event.RecordSize)
	rc.PreBudgetBytes, rc.PostBudgetBytes, rc.Retention = *preMB<<20, *postMB<<20, *retention
	lim := bundle.DefaultLimits(*dir)
	lim.MaxTotalBytes, lim.MaxIncidentBytes, lim.MinFreeBytes = *maxTotalMB<<20, *maxIncMB<<20, *minFreeMB<<20
	if err := os.MkdirAll(*dir, 0o750); err != nil {
		log.Error("bundle dir", "err", err)
		return 1
	}
	rec, err := capture.New(capture.Config{AgentVersion: version, Policy: pol, Rolling: rc, Limits: lim,
		RingBufBytes: uint32(*ringMB) << 20, SchedBackend: *schedBackend, ContinuousDump: *dump, DisableTriggers: *noAuto}, log)
	if err != nil {
		log.Error("start recorder", "err", err)
		return 1
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(rec.Collector(), collectors.NewGoCollector())
	srv := (&api.Server{Root: *dir, Live: rec, Registry: reg, Log: log}).Serve(*listen)
	log.Info("rewind agent running", "listen", *listen, "bundles", *dir, "policy", pol.Version, "trigger_policy", pol.Trigger.Version(), "continuous", *dump != "")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	err = rec.Run(ctx)
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
	if err != nil {
		log.Error("recorder", "err", err)
		return 1
	}
	return 0
}

func serve(args []string, log *slog.Logger) int {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dir := fs.String("bundle-dir", "/var/lib/rewind/bundles", "incident bundle directory")
	listen := fs.String("listen", "127.0.0.1:9091", "listen address")
	_ = fs.Parse(args)
	srv := (&api.Server{Root: *dir, Log: log}).Serve(*listen)
	log.Info("serving bundles", "listen", *listen, "dir", *dir)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	return boolToCode(srv.Close() != nil)
}

func boolToCode(b bool) int {
	if b {
		return 1
	}
	return 0
}

func analyzeCmd(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: rewind analyze <bundle-dir>")
		return 2
	}
	res, err := analysis.Dir(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	b, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(b))
	return 0
}

func verifyCmd(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: rewind verify <bundle-dir>")
		return 2
	}
	r := bundle.Verify(args[0])
	b, _ := json.MarshalIndent(r, "", "  ")
	fmt.Println(string(b))
	return boolToCode(!r.OK)
}

// check reports kernel capabilities explicitly; nothing is assumed.
func check() int {
	ok := true
	row := func(name string, pass bool, detail string) {
		mark := "OK  "
		if !pass {
			mark = "FAIL"
			ok = false
		}
		fmt.Printf("[%s] %-28s %s\n", mark, name, detail)
	}
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	b, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	fmt.Printf("kernel %s\n", strings.TrimSpace(string(b)))
	row("BTF (/sys/kernel/btf/vmlinux)", exists("/sys/kernel/btf/vmlinux"), "required for CO-RE and tp_btf")
	row("PSI (/proc/pressure)", exists("/proc/pressure/cpu") && exists("/proc/pressure/io"), "trigger signals")
	cg, _ := os.ReadFile("/proc/self/mounts")
	row("cgroup v2", strings.Contains(string(cg), "cgroup2 /sys/fs/cgroup"), "cgroup ids in events")
	for _, tp := range []string{"sched/sched_wakeup", "sched/sched_wakeup_new", "sched/sched_switch", "block/block_rq_insert",
		"block/block_rq_issue", "block/block_rq_complete", "tcp/tcp_retransmit_skb", "sock/inet_sock_set_state"} {
		row("tracepoint "+tp, exists("/sys/kernel/tracing/events/"+tp) || exists("/sys/kernel/debug/tracing/events/"+tp), "")
	}
	k, err := kbpf.Load(kbpf.Options{})
	if err != nil {
		row("eBPF load + verifier", false, err.Error())
		return 1
	}
	row("eBPF load + verifier", true, "sched backend "+k.Backend+" "+k.BackendNote)
	att, failed := k.Attach()
	row("tp_btf attach", len(failed) == 0, fmt.Sprintf("%d attached", len(att)))
	for n, e := range failed {
		row("  attach "+n, false, e.Error())
	}
	for m, v := range k.MapMemory() {
		fmt.Printf("       map %-12s memlock %d bytes\n", m, v)
	}
	k.Close()
	if ok {
		fmt.Println("all required features available")
		return 0
	}
	return 1
}
