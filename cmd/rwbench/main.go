// Command rwbench generates measurable test workloads for REWIND experiments.
// Its output is GROUND TRUTH for experiments and must never be fed to the
// investigation engine.
//
//	rwbench http    --duration 30s --conns 32 --work-us 200   in-process HTTP server + clients, latency percentiles
//	rwbench victim  --duration 30s --period 1ms               periodic sleeper measuring wakeup overshoot
//	rwbench tcpsink --listen :9500                            TCP sink
//	rwbench tcpsend --connect host:9500 --duration 30s        TCP sender (for netem loss experiments)
package main

import (
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

type result struct {
	Mode        string  `json:"mode"`
	DurationS   float64 `json:"duration_s"`
	Count       int     `json:"count"`
	Errors      int64   `json:"errors"`
	Throughput  float64 `json:"throughput_per_s"`
	P50Us       float64 `json:"p50_us"`
	P95Us       float64 `json:"p95_us"`
	P99Us       float64 `json:"p99_us"`
	MaxUs       float64 `json:"max_us"`
	Bytes       int64   `json:"bytes,omitempty"`
	StartedUnix float64 `json:"started_unix"`
}

func pct(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	i := int(p*float64(len(v))+0.5) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(v) {
		i = len(v) - 1
	}
	return v[i]
}

func finish(mode string, start time.Time, lat []float64, errs int64, bytes int64) {
	sort.Float64s(lat)
	d := time.Since(start).Seconds()
	r := result{Mode: mode, DurationS: d, Count: len(lat), Errors: errs, Throughput: float64(len(lat)) / d,
		P50Us: pct(lat, .5), P95Us: pct(lat, .95), P99Us: pct(lat, .99), Bytes: bytes, StartedUnix: float64(start.UnixNano()) / 1e9}
	if len(lat) > 0 {
		r.MaxUs = lat[len(lat)-1]
	}
	_ = json.NewEncoder(os.Stdout).Encode(r)
}

// writeTimeline aggregates per-request samples into 1-second buckets.
func writeTimeline(path string, start time.Time, n int, at func(int) (int, float64)) {
	buckets := map[int][]float64{}
	maxSec := 0
	for i := 0; i < n; i++ {
		s, v := at(i)
		buckets[s] = append(buckets[s], v)
		maxSec = max(maxSec, s)
	}
	f, err := os.Create(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	defer f.Close()
	fmt.Fprintln(f, "unix,sec,count,p50_us,p99_us,max_us")
	for s := 0; s <= maxSec; s++ {
		b := buckets[s]
		sort.Float64s(b)
		mx := 0.0
		if len(b) > 0 {
			mx = b[len(b)-1]
		}
		fmt.Fprintf(f, "%d,%d,%d,%.0f,%.0f,%.0f\n", start.Unix()+int64(s), s, len(b), pct(b, .5), pct(b, .99), mx)
	}
}

func work(us int) [32]byte {
	var h [32]byte
	deadline := time.Now().Add(time.Duration(us) * time.Microsecond)
	buf := make([]byte, 1024)
	for time.Now().Before(deadline) {
		h = sha256.Sum256(append(buf[:0], h[:]...))
	}
	return h
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: rwbench {http|victim|tcpsink|tcpsend} [flags]")
		os.Exit(2)
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	dur := fs.Duration("duration", 30*time.Second, "run time (hard limit)")
	conns := fs.Int("conns", 32, "concurrent clients (http)")
	workUs := fs.Int("work-us", 200, "CPU work per request in µs (http)")
	period := fs.Duration("period", time.Millisecond, "sleep period (victim)")
	listen := fs.String("listen", ":9500", "listen address (tcpsink)")
	connect := fs.String("connect", "", "address (tcpsend)")
	timeline := fs.String("timeline", "", "http: write per-second throughput/latency CSV to this file")
	_ = fs.Parse(os.Args[2:])

	switch os.Args[1] {
	case "http":
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			panic(err)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			h := work(*workUs)
			w.Write(h[:8])
		})
		srv := &http.Server{Handler: mux}
		go srv.Serve(ln)
		url := "http://" + ln.Addr().String() + "/"
		tr := &http.Transport{MaxIdleConnsPerHost: *conns, MaxConnsPerHost: *conns}
		cl := &http.Client{Transport: tr, Timeout: 10 * time.Second}
		type pt struct {
			sec int32
			us  float32
		}
		var mu sync.Mutex
		var lat []float64
		var pts []pt
		var errs atomic.Int64
		start := time.Now()
		stop := start.Add(*dur)
		var wg sync.WaitGroup
		for i := 0; i < *conns; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				local := make([]float64, 0, 1<<16)
				var lp []pt
				for time.Now().Before(stop) {
					t := time.Now()
					resp, err := cl.Get(url)
					if err != nil {
						errs.Add(1)
						continue
					}
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					us := float64(time.Since(t).Microseconds())
					local = append(local, us)
					if *timeline != "" {
						lp = append(lp, pt{int32(time.Since(start) / time.Second), float32(us)})
					}
				}
				mu.Lock()
				lat = append(lat, local...)
				pts = append(pts, lp...)
				mu.Unlock()
			}()
		}
		wg.Wait()
		if *timeline != "" {
			writeTimeline(*timeline, start, len(pts), func(i int) (int, float64) { return int(pts[i].sec), float64(pts[i].us) })
		}
		finish("http", start, lat, errs.Load(), 0)
	case "victim":
		start := time.Now()
		var lat []float64
		for time.Since(start) < *dur {
			t := time.Now()
			time.Sleep(*period)
			over := time.Since(t) - *period
			lat = append(lat, float64(over.Microseconds()))
		}
		finish("victim_overshoot", start, lat, 0, 0)
	case "tcpsink":
		ln, err := net.Listen("tcp", *listen)
		if err != nil {
			panic(err)
		}
		go func() { time.Sleep(*dur + 5*time.Second); os.Exit(0) }()
		for {
			c, err := ln.Accept()
			if err != nil {
				continue
			}
			go func() { io.Copy(io.Discard, c); c.Close() }()
		}
	case "tcpsend":
		start := time.Now()
		var lat []float64
		var bytes int64
		var errs int64
		buf := make([]byte, 16<<10)
		for time.Since(start) < *dur {
			c, err := net.DialTimeout("tcp", *connect, 3*time.Second)
			if err != nil {
				errs++
				time.Sleep(200 * time.Millisecond)
				continue
			}
			end := time.Now().Add(2 * time.Second)
			for time.Now().Before(end) && time.Since(start) < *dur {
				t := time.Now()
				c.SetWriteDeadline(time.Now().Add(5 * time.Second))
				n, err := c.Write(buf)
				bytes += int64(n)
				if err != nil {
					errs++
					break
				}
				lat = append(lat, float64(time.Since(t).Microseconds()))
			}
			c.Close()
		}
		finish("tcpsend_write", start, lat, errs, bytes)
	default:
		fmt.Fprintln(os.Stderr, "unknown mode")
		os.Exit(2)
	}
}
