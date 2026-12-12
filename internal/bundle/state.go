package bundle

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"

	"rewind/internal/snapshot"
)

// ReadKeyframes decodes state-keyframes.jsonl.gz (full or delta frames).
func ReadKeyframes(dir string) ([]*snapshot.Keyframe, error) {
	f, err := os.Open(filepath.Join(dir, "state-keyframes.jsonl.gz"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	return snapshot.Decode(gz)
}

var tcpStateNum = func() map[string]uint8 {
	m := map[string]uint8{}
	for i, n := range snapshot.TCPStateName {
		if n != "" {
			m[n] = uint8(i)
		}
	}
	return m
}()

// ReadSockEvents returns the bundle's TCP state transitions in time order and
// the timestamp of the oldest pre-incident event (event coverage starts there).
func ReadSockEvents(dir string) ([]snapshot.SockEvent, uint64, error) {
	var out []snapshot.SockEvent
	var first uint64
	for _, n := range []string{"pre-events.jsonl.gz", "post-events.jsonl.gz"} {
		f, err := os.Open(filepath.Join(dir, n))
		if err != nil {
			return nil, 0, err
		}
		gz, err := gzip.NewReader(f)
		if err != nil {
			f.Close()
			return nil, 0, err
		}
		sc := bufio.NewScanner(gz)
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		for sc.Scan() {
			var e struct {
				Ts       uint64 `json:"ts_mono_ns"`
				Type     string `json:"type"`
				SAddr    string `json:"saddr"`
				DAddr    string `json:"daddr"`
				SPort    uint16 `json:"sport"`
				DPort    uint16 `json:"dport"`
				State    string `json:"state"`
				NewState string `json:"new_state"`
				SockID   string `json:"sock_id"`
			}
			if json.Unmarshal(sc.Bytes(), &e) != nil {
				continue
			}
			if n == "pre-events.jsonl.gz" && (first == 0 || e.Ts < first) {
				first = e.Ts
			}
			if e.Type != "tcp_state" {
				continue
			}
			sk, _ := strconv.ParseUint(e.SockID, 16, 64)
			src, _ := netip.ParseAddr(e.SAddr)
			dst, _ := netip.ParseAddr(e.DAddr)
			fam := uint8(2)
			if src.Is6() {
				fam = 10
			}
			out = append(out, snapshot.SockEvent{Ts: e.Ts, Sk: sk, Family: fam, Src: src.Unmap(), Dst: dst.Unmap(),
				SPort: e.SPort, DPort: e.DPort, Old: tcpStateNum[e.State], New: tcpStateNum[e.NewState]})
		}
		gz.Close()
		f.Close()
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Ts < out[j].Ts })
	return out, first, nil
}
