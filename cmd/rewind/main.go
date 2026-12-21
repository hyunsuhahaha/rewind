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
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"rewind/internal/analysis"
	"rewind/internal/api"
	"rewind/internal/bundle"
	"rewind/internal/capture"
	"rewind/internal/console"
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
	case "console":
		os.Exit(consoleCmd(os.Args[2:], log))
	case "analyze":
		os.Exit(analyzeCmd(os.Args[2:]))
	case "verify":
		os.Exit(verifyCmd(os.Args[2:]))
	case "materialize":
		os.Exit(materializeCmd(os.Args[2:]))
	case "check":
		os.Exit(check())
	case "version":
		fmt.Println(version)
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: rewind {check|agent|serve|console|analyze|verify|materialize|version} [flags]")
	os.Exit(2)
}

func agent(args []string, log *slog.Logger) int {
	fs := flag.NewFlagSet("agent", flag.ExitOnError)
	dir := fs.String("bundle-dir", "/var/lib/rewind/bundles", "incident bundle directory")
	listen := fs.String("listen", "127.0.0.1:9090", "API / metrics / dashboard listen address")
	tokenFile := fs.String("control-token-file", "", "file holding the bearer token required to change controls or trigger; without it only loopback clients may")
	allowHosts := fs.String("allow-host", "", "comma-separated host names accepted in the Host header besides IP literals and localhost (DNS-rebinding guard)")
	readTokenFile := fs.String("read-token-file", "", "file holding the bearer token required from non-loopback clients to read the API, dashboard and metrics (/readyz stays open)")
	policyPath := fs.String("policy", "", "capture policy JSON (defaults built in)")
	ringMB := fs.Int("ringbuf-mb", 8, "BPF ring buffer size (MiB, power of two)")
	schedClock := fs.String("sched-clock", "auto", "clock for run-queue waits: auto (rq when the clocksource is slow to read, e.g. acpi_pm in a VM)|ktime|rq (the scheduler's rq clock)")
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
	kfOn := fs.Bool("keyframes", true, "record state keyframes (process + TCP socket tables)")
	kfMethod := fs.String("keyframe-method", "auto", "keyframe collection: auto|iter|procfs")
	kfHostNS := fs.Bool("keyframe-host-netns-only", false, "read sockets and /proc/net counters of the agent's network namespace only (the behaviour before per-netns collection; for comparison)")
	kfEvery := fs.Int("keyframe-every", 2, "keyframe every N seconds in normal mode (0 = only at triggers)")
	kfEveryCap := fs.Int("keyframe-every-capture", 1, "keyframe every N seconds while capturing")
	kfMB := fs.Int("keyframe-mb", 32, "memory budget for keyframes (MiB)")
	kfDelta := fs.Bool("keyframe-delta", true, "store keyframes in bundles as row-level deltas")
	kfMemDelta := fs.Bool("keyframe-mem-delta", true, "hold keyframe history in memory as row-level deltas")
	seal := fs.Bool("seal", true, "persist incidents as raw seals (no decoding on the node at incident time) and materialise bundles later")
	sealMode := fs.String("seal-mode", "auto", "how to seal: auto (per incident from measured pressure: hold in memory while the disk is saturated, raw otherwise) | raw | compress")
	features := fs.String("features", "", "feature flags on at start, comma separated: trace_ingest (accept OTel spans at /v1/traces and join them with kernel evidence), trace_trigger (a slow span freezes the evidence). Runtime: PATCH /api/control; read: POST /ofrep/v1/evaluate/flags")
	traceTrigMs := fs.Int("trace-trigger-ms", 1000, "trace_trigger: span duration that freezes the evidence")
	traceSpans := fs.Int("trace-spans", 100000, "trace_ingest: spans held in memory (oldest dropped first)")
	traceWaitsDrain := fs.Duration("trace-waits-drain", time.Second, "trace_waits ring mode: copy the kernel's wait rings into the agent this often and keep them for the retention (0: read only when spans arrive)")
	traceWaitsMode := fs.String("trace-waits-mode", "ring", "trace_waits: ring (per-thread wait rings in the kernel, summed when spans arrive) | events (every wait sent as an event)")
	sealHold := fs.Duration("seal-hold-max", 120*time.Second, "auto mode: longest time evidence is held in memory while the disk is saturated (0 = never hold; compressed seal instead)")
	sealCompress := fs.Bool("seal-compress", false, "same as --seal-mode=compress")
	matQuiet := fs.Duration("materialize-quiet", 60*time.Second, "materialise pending seals after the recorder has been in Normal this long (0 = only when opened or via `rewind materialize`)")
	matLow := fs.Bool("materialize-low-priority", true, "materialise in the background at nice 19 and the idle I/O class")
	history := fs.String("history", "user", "where pre-incident history is kept: user (events streamed through the BPF ring buffer into the agent's rolling buffer) | kernel (per-CPU overwrite rings in the kernel, copied out only at a trigger; kernel >= 5.12). Runtime: PATCH /api/control {\"history\":{...}}")
	historyRec := fs.String("history-record", "sampled", "kernel history: sampled (policy thresholds and sampling) | full (every measured event) | auto (full while the ring holds --history-auto-target)")
	krMB := fs.Int("kernel-ring-mb", 32, "kernel history ring per bank (MiB; two banks are allocated, split across CPUs)")
	krMaxMB := fs.Int("kernel-ring-max-mb", 512, "largest kernel ring (both banks, MiB) the console may configure; also capped at 1/4 of node memory. BPF map memory is charged to the agent's memory cgroup")
	krAuto := fs.Duration("history-auto-target", 60*time.Second, "history auto mode: history to keep in full mode")
	ktSched := fs.Int("kernel-trigger-sched-us", 0, "in-kernel trigger (needs --history kernel): run-queue wait threshold, µs; 0 = not a trigger source. With a threshold set the BPF program freezes the kernel ring itself at the incident onset, without waiting for the agent")
	ktBlock := fs.Int("kernel-trigger-block-us", 0, "in-kernel trigger: block I/O latency threshold, µs; 0 = not a trigger source")
	ktCount := fs.Int("kernel-trigger-count", 20, "in-kernel trigger: measurements at or over a threshold that fire it ...")
	ktWin := fs.Duration("kernel-trigger-window", 100*time.Millisecond, "... within this window")
	krLoad := fs.String("kernel-ring", "auto", "load the BPF object with the kernel history ring: auto (only with --history kernel) | on (also with --history user, so the console can switch to kernel at runtime) | off. The ring object was measured slower than the plain one in user mode on a switch-heavy load (docs/kernel-ring.md), so it is not loaded unless needed")
	_ = fs.Parse(args)
	initHist := capture.HistoryControls{Store: *history, Record: *historyRec, KernelMB: *krMB,
		Trigger: capture.KernelTrigger{On: *ktSched > 0 || *ktBlock > 0, SchedUs: *ktSched, BlockUs: *ktBlock, Count: *ktCount, WindowMs: int(*ktWin / time.Millisecond)}}
	if !initHist.Trigger.On {
		initHist.Trigger = capture.KernelTrigger{SchedUs: 50_000, Count: *ktCount, WindowMs: int(*ktWin / time.Millisecond)}
	}
	if err := initHist.Validate(); err != nil {
		log.Error("--history", "err", err)
		return 2
	}
	var noKR bool
	switch *krLoad {
	case "auto":
		noKR = *history != capture.HistoryKernel
	case "on":
	case "off":
		noKR = true
		if *history == capture.HistoryKernel {
			log.Error("--history kernel needs --kernel-ring auto or on")
			return 2
		}
	default:
		log.Error("--kernel-ring must be auto, on or off", "got", *krLoad)
		return 2
	}
	on := splitList(*features)
	for _, f := range on {
		known := false
		for _, d := range capture.FeatureDefs {
			if d.Name == f {
				known = true
				if d.Requires != "" && !slices.Contains(on, d.Requires) {
					log.Error("--features: "+f+" requires "+d.Requires, "got", *features)
					return 2
				}
			}
		}
		if !known {
			log.Error("--features: unknown feature", "name", f)
			return 2
		}
	}
	switch *sealMode {
	case capture.SealModeAuto, capture.SealModeRaw, capture.SealModeCompress:
	default:
		log.Error("--seal-mode must be auto, raw or compress", "got", *sealMode)
		return 2
	}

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
		RingBufBytes: uint32(*ringMB) << 20, SchedBackend: *schedBackend, SchedClock: *schedClock, ContinuousDump: *dump, DisableTriggers: *noAuto,
		Keyframes: capture.KeyframeConfig{Enabled: *kfOn && *dump == "", Method: *kfMethod, HostNetNSOnly: *kfHostNS, EveryNormal: *kfEvery, EveryCapture: *kfEveryCap,
			MaxBytes: *kfMB << 20, Delta: *kfDelta, MemDelta: *kfMemDelta},
		Seal: capture.SealConfig{Enabled: *seal && *dump == "", Mode: *sealMode, Compress: *sealCompress, HoldMax: *sealHold,
			MaterializeQuiet: *matQuiet, LowPriority: *matLow},
		Features: splitList(*features), TraceTriggerMs: *traceTrigMs, TraceSpans: *traceSpans, TraceWaitsEvents: *traceWaitsMode == "events", TraceWaitsDrain: *traceWaitsDrain,
		KRing: capture.KRingConfig{Initial: initHist,
			MaxBytes: uint64(*krMaxMB) << 20, AutoTarget: *krAuto}, NoKRing: noKR}, log)
	if err != nil {
		log.Error("start recorder", "err", err)
		return 1
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(rec.Collector(), collectors.NewGoCollector())
	token, err := readToken(*tokenFile)
	if err != nil {
		log.Error("control token", "err", err)
		return 1
	}
	readTok, err := readToken(*readTokenFile)
	if err != nil {
		log.Error("read token", "err", err)
		return 1
	}
	if !isLoopbackListen(*listen) {
		if token == "" {
			log.Warn("listening beyond loopback without --control-token-file: remote clients cannot change controls", "listen", *listen)
		}
		if readTok == "" {
			log.Warn("listening beyond loopback without --read-token-file: any client that reaches this address can read process lists, socket tables and bundles", "listen", *listen)
		}
	}
	srv := (&api.Server{Root: *dir, Live: rec, Registry: reg, Log: log, Token: token, ReadToken: readTok, AllowedHosts: splitList(*allowHosts),
		Materialize: materializer(lim)}).Serve(*listen)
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
	readTokenFile := fs.String("read-token-file", "", "file holding the bearer token required from non-loopback clients (bundles hold process lists, command names and socket tables)")
	insecure := fs.Bool("insecure-no-read-token", false, "allow listening beyond loopback without --read-token-file")
	allowHosts := fs.String("allow-host", "", "comma-separated host names accepted in the Host header besides IP literals and localhost (DNS-rebinding guard)")
	_ = fs.Parse(args)
	readTok, err := readToken(*readTokenFile)
	if err != nil {
		log.Error("read token", "err", err)
		return 1
	}
	if !openReadsOK(log, *listen, readTok, *insecure) {
		return 2
	}
	srv := (&api.Server{Root: *dir, Log: log, ReadToken: readTok, AllowedHosts: splitList(*allowHosts),
		Materialize: materializer(bundle.DefaultLimits(*dir))}).Serve(*listen)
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

func analyzeBundle(d string) (any, string, error) {
	res, err := analysis.Dir(d)
	return res, res.Verdict, err
}

// materializer opens pending raw seals on demand (API).
func materializer(lim bundle.Limits) func(string) (string, error) {
	return func(p string) (string, error) {
		d, _, err := bundle.Materialize(lim, p, analyzeBundle)
		return d, err
	}
}

// materializeCmd turns every pending raw seal in a bundle dir into a bundle.
// It can run on another machine after copying the .rwseal files.
func materializeCmd(args []string) int {
	fs := flag.NewFlagSet("materialize", flag.ExitOnError)
	dir := fs.String("bundle-dir", "/var/lib/rewind/bundles", "directory holding sealed-incident-*.rwseal files")
	minFreeMB := fs.Uint64("min-free-mb", 1024, "never write if free disk would fall below this (MiB)")
	_ = fs.Parse(args)
	lim := bundle.DefaultLimits(*dir)
	lim.MinFreeBytes = *minFreeMB << 20
	dirs, errs := bundle.MaterializeAll(lim, analyzeBundle)
	for _, d := range dirs {
		fmt.Println(d)
	}
	for _, e := range errs {
		fmt.Fprintln(os.Stderr, e)
	}
	return boolToCode(len(errs) > 0)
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

func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func readToken(path string) (string, error) { return api.ReadTokenFile(path) }

// openReadsOK refuses (serve, console) a listener beyond loopback without a
// read token unless the operator explicitly accepts unauthenticated reads.
func openReadsOK(log *slog.Logger, listen, readTok string, insecure bool) bool {
	if readTok != "" || isLoopbackListen(listen) {
		return true
	}
	if insecure {
		log.Warn("listening beyond loopback without --read-token-file: any client that reaches this address can read everything served", "listen", listen)
		return true
	}
	log.Error("refusing to listen beyond loopback without --read-token-file (or pass --insecure-no-read-token)", "listen", listen)
	return false
}

func isLoopbackListen(addr string) bool {
	h, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// consoleCmd runs the fleet console: no root, no BPF; it only talks to agents' APIs.
func consoleCmd(args []string, log *slog.Logger) int {
	fs := flag.NewFlagSet("console", flag.ExitOnError)
	var agents multiFlag
	fs.Var(&agents, "agent", "managed agent as name=http://host:port[,token-file] (repeatable)")
	listen := fs.String("listen", "127.0.0.1:9092", "console listen address")
	tokenFile := fs.String("token-file", "", "bearer token required for console changes (else loopback only)")
	readTokenFile := fs.String("read-token-file", "", "bearer token required from non-loopback clients to read the console (the --token-file token also reads)")
	insecure := fs.Bool("insecure-no-read-token", false, "allow listening beyond loopback without --read-token-file")
	consoleHosts := fs.String("allow-host", "", "comma-separated host names accepted in the Host header besides IP literals and localhost")
	dir := fs.String("audit-dir", "/var/lib/rewind/console", "console audit log directory")
	_ = fs.Parse(args)
	if len(agents) == 0 {
		log.Error("at least one --agent is required")
		return 2
	}
	c := &console.Console{Dir: *dir, Log: log}
	for _, s := range agents {
		a, err := console.ParseAgent(s)
		if err != nil {
			log.Error("agent", "err", err)
			return 2
		}
		c.Agents = append(c.Agents, a)
	}
	token, err := readToken(*tokenFile)
	if err != nil {
		log.Error("token", "err", err)
		return 1
	}
	c.Token = token
	if c.ReadToken, err = readToken(*readTokenFile); err != nil {
		log.Error("read token", "err", err)
		return 1
	}
	if !openReadsOK(log, *listen, c.ReadToken, *insecure) {
		return 2
	}
	srv := &http.Server{Addr: *listen, Handler: api.SecHeaders(api.HostGuard(c.Handler(api.UI()), splitList(*consoleHosts))), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("console listen", "err", err)
		}
	}()
	log.Info("rewind console running", "listen", *listen, "agents", len(c.Agents))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	return boolToCode(srv.Close() != nil)
}
