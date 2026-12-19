// tracedemo: a small instrumented service for experiment Q (trace join).
//
// Workers serve synthetic requests of two kinds, each one span exported to
// an OTLP/HTTP JSON endpoint (the REWIND agent) like an OTel SDK batch
// exporter would:
//
//	compute  busy-loop for -compute-ms of CPU (waits for a CPU under contention)
//	fsync    write -fsync-kb and fsync (waits for the disk under saturation)
//
// Ground truth for every request goes to -truth (JSONL): the thread's
// run-queue wait during the request from /proc/thread-self/schedstat (the
// kernel's own per-thread accounting, independent of REWIND's events) and
// the fsync time. Workers are locked to OS threads (-lock-thread) so the
// thread id identifies the request; -emit-tid=false drops thread.id from the
// spans, which makes REWIND join per process instead of per thread.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

type truth struct {
	TraceID    string `json:"trace_id"`
	SpanID     string `json:"span_id"`
	Kind       string `json:"kind"`
	TID        int    `json:"tid"`
	StartNs    int64  `json:"start_unix_ns"`
	EndNs      int64  `json:"end_unix_ns"`
	RunDelayNs int64  `json:"run_delay_ns"` // schedstat: time runnable but not running
	FsyncNs    int64  `json:"fsync_ns,omitempty"`
	// run-queue wait inside fsync: fsync time minus this is the time the
	// thread was off the CPU waiting for I/O (and locks)
	FsyncRunDelayNs int64 `json:"fsync_run_delay_ns,omitempty"`
}

func runDelay() int64 {
	b, err := os.ReadFile("/proc/thread-self/schedstat")
	if err != nil {
		return -1
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return -1
	}
	v, _ := strconv.ParseInt(f[1], 10, 64)
	return v
}

func id(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func spin(d time.Duration) {
	end := time.Now().Add(d)
	x := 0
	for time.Now().Before(end) {
		for i := 0; i < 1000; i++ {
			x += i * i
		}
	}
	_ = x
}

func main() {
	otlp := flag.String("otlp", "http://127.0.0.1:9090/v1/traces", "OTLP/HTTP JSON traces endpoint")
	dur := flag.Duration("duration", 60*time.Second, "how long to send load")
	workers := flag.Int("workers", 8, "worker threads")
	rate := flag.Int("rate", 200, "requests per second (total, alternating kinds)")
	computeMs := flag.Int("compute-ms", 3, "CPU per compute request")
	fsyncKB := flag.Int("fsync-kb", 16, "bytes written before each fsync")
	dir := flag.String("dir", os.TempDir(), "directory for the fsync file")
	exportEvery := flag.Duration("export-every", time.Second, "span batch interval (OTel BatchSpanProcessor default: 5s)")
	sleeps := flag.Int("sleeps", 0, "compute requests: split the CPU work with this many short sleeps (each wake-up is a run-queue wait under contention)")
	sleepUs := flag.Int("sleep-us", 100, "length of each -sleeps sleep")
	fsyncN := flag.Int("fsync-n", 1, "fsync requests: write+fsync this many times (each fsync is one or more I/O sleeps)")
	lock := flag.Bool("lock-thread", true, "lock each worker to an OS thread (thread.id identifies the request)")
	emitTID := flag.Bool("emit-tid", true, "put thread.id on spans (false: REWIND joins per process)")
	truthPath := flag.String("truth", "", "ground-truth JSONL output")
	service := flag.String("service", "tracedemo", "service.name")
	flag.Parse()

	host, _ := os.Hostname()
	pid := os.Getpid()
	var tf *os.File
	if *truthPath != "" {
		var err error
		if tf, err = os.Create(*truthPath); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer tf.Close()
	}
	data := bytes.Repeat([]byte{0xab}, *fsyncKB<<10)

	var mu sync.Mutex
	var pending []map[string]any
	var truths []truth
	jobs := make(chan string, 1024)
	var wg sync.WaitGroup
	for w := 0; w < *workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			if *lock {
				runtime.LockOSThread()
			}
			tid := unix.Gettid()
			f, err := os.OpenFile(filepath.Join(*dir, fmt.Sprintf("tracedemo-%d-%d.dat", pid, w)), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			defer os.Remove(f.Name())
			defer f.Close()
			for kind := range jobs {
				t := truth{TraceID: id(16), SpanID: id(8), Kind: kind, TID: tid}
				rd0 := runDelay()
				t.StartNs = time.Now().UnixNano()
				switch kind {
				case "compute":
					d := time.Duration(*computeMs) * time.Millisecond
					spin(d / time.Duration(*sleeps+1))
					for i := 0; i < *sleeps; i++ {
						time.Sleep(time.Duration(*sleepUs) * time.Microsecond)
						spin(d / time.Duration(*sleeps+1))
					}
				case "fsync":
					for i := 0; i < max(*fsyncN, 1); i++ {
						_, _ = f.WriteAt(data, 0)
						r0, s := runDelay(), time.Now()
						_ = f.Sync()
						t.FsyncNs += time.Since(s).Nanoseconds()
						t.FsyncRunDelayNs += runDelay() - r0
					}
				}
				t.EndNs = time.Now().UnixNano()
				t.RunDelayNs = runDelay() - rd0
				attrs := []map[string]any{{"key": "demo.kind", "value": map[string]any{"stringValue": kind}}}
				if *emitTID {
					attrs = append(attrs, map[string]any{"key": "thread.id", "value": map[string]any{"intValue": strconv.Itoa(tid)}})
				}
				sp := map[string]any{"traceId": t.TraceID, "spanId": t.SpanID, "name": kind, "kind": 2,
					"startTimeUnixNano": strconv.FormatInt(t.StartNs, 10), "endTimeUnixNano": strconv.FormatInt(t.EndNs, 10),
					"attributes": attrs, "status": map[string]any{}}
				mu.Lock()
				pending = append(pending, sp)
				truths = append(truths, t)
				mu.Unlock()
			}
		}(w)
	}

	codes := map[int]int{}
	sent := 0
	export := func() {
		mu.Lock()
		batch, tr := pending, truths
		pending, truths = nil, nil
		mu.Unlock()
		if tf != nil {
			enc := json.NewEncoder(tf)
			for _, t := range tr {
				_ = enc.Encode(t)
			}
		}
		if len(batch) == 0 {
			return
		}
		res := map[string]any{"attributes": []map[string]any{
			{"key": "service.name", "value": map[string]any{"stringValue": *service}},
			{"key": "host.name", "value": map[string]any{"stringValue": host}},
			{"key": "process.pid", "value": map[string]any{"intValue": strconv.Itoa(pid)}},
		}}
		body, _ := json.Marshal(map[string]any{"resourceSpans": []any{map[string]any{"resource": res,
			"scopeSpans": []any{map[string]any{"scope": map[string]any{"name": "tracedemo"}, "spans": batch}}}}})
		resp, err := http.Post(*otlp, "application/json", bytes.NewReader(body))
		code := -1
		if err == nil {
			code = resp.StatusCode
			resp.Body.Close()
		}
		codes[code]++
		sent += len(batch)
	}
	stop := make(chan struct{})
	exported := make(chan struct{})
	go func() { // batch exporter: every second, like the SDK's BatchSpanProcessor (default 5 s)
		t := time.NewTicker(*exportEvery)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				export()
			case <-stop:
				export()
				close(exported)
				return
			}
		}
	}()
	tick := time.NewTicker(time.Second / time.Duration(max(*rate, 1)))
	end := time.After(*dur)
	n := 0
loop:
	for {
		select {
		case <-tick.C:
			kind := "compute"
			if n%2 == 1 {
				kind = "fsync"
			}
			n++
			select {
			case jobs <- kind:
			default: // workers saturated: the request is dropped, not queued forever
			}
		case <-end:
			break loop
		}
	}
	tick.Stop()
	close(jobs)
	wg.Wait()
	close(stop)
	<-exported
	out, _ := json.Marshal(map[string]any{"requests": n, "spans_sent": sent, "export_status": codes, "pid": pid})
	fmt.Println(string(out))
}
