package snapshot

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"net/netip"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// Procfs collects keyframes the conventional way: one /proc/<pid>/stat read
// per process, and the text tables /proc/net/tcp{,6}.
type Procfs struct {
	Root     string // "/proc"
	buf      []byte
	pageSize uint64
	tickNs   uint64
	// bootOff: CLOCK_BOOTTIME - CLOCK_MONOTONIC (time spent suspended), see startNs
	bootOff uint64
}

func NewProcfs() *Procfs {
	return &Procfs{Root: "/proc", buf: make([]byte, 4096), pageSize: uint64(os.Getpagesize()), tickNs: 1e9 / 100}
}

func (p *Procfs) readFile(path string) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	n := 0
	for {
		if n == len(p.buf) {
			p.buf = append(p.buf, make([]byte, len(p.buf))...)
		}
		m, err := unix.Read(fd, p.buf[n:])
		if m > 0 {
			n += m
		}
		if err != nil {
			return nil, err
		}
		if m == 0 {
			return p.buf[:n], nil
		}
	}
}

func atou(b []byte) uint64 {
	v, _ := strconv.ParseUint(string(b), 10, 64)
	return v
}

// Processes reads /proc/<pid>/stat for every process.
func (p *Procfs) Processes() ([]Process, Cost, error) {
	c := Cost{Method: "procfs", StartNs: MonoNow()}
	t0 := time.Now()
	d, err := os.Open(p.Root)
	if err != nil {
		return nil, c, err
	}
	names, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		return nil, c, err
	}
	sys := 3 + len(names)/64 // open, getdents batches, close
	p.bootOff = nextBootOffset(p.bootOff, bootOffset(), p.tickNs)
	out := make([]Process, 0, len(names))
	for _, n := range names {
		if n[0] < '0' || n[0] > '9' {
			continue
		}
		b, err := p.readFile(p.Root + "/" + n + "/stat")
		sys += 3
		if err != nil {
			continue // exited between readdir and read
		}
		c.Bytes += len(b)
		l, r := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
		if l < 0 || r < 0 || r+2 >= len(b) {
			continue
		}
		f := bytes.Fields(b[r+2:]) // f[0] = field 3 (state)
		if len(f) < 22 {
			continue
		}
		pid := atou(b[:l-1])
		out = append(out, Process{
			PID: uint32(pid), Comm: string(b[l+1 : r]), State: string(f[0]),
			PPID: uint32(atou(f[1])), CPUNs: (atou(f[11]) + atou(f[12])) * p.tickNs,
			Threads: uint32(atou(f[17])), StartNs: p.startNs(atou(f[19])),
			RSSBytes: atou(f[21]) * p.pageSize,
		})
	}
	c.EndNs = MonoNow()
	c.Wall = time.Since(t0)
	c.Records, c.Syscalls = len(out), sys
	return out, c, nil
}

// startNs converts /proc/<pid>/stat starttime (clock ticks since boot on
// CLOCK_BOOTTIME, which counts suspend) to CLOCK_MONOTONIC ns, the clock of
// task->start_time that the iterator and kernel events report. Granularity
// is one tick (10 ms); a suspend after the process started makes the result
// late by that suspend's length (the kernel keeps no per-task offset).
func (p *Procfs) startNs(ticks uint64) uint64 {
	b := ticks * p.tickNs
	if b < p.bootOff {
		return 0
	}
	return b - p.bootOff
}

// bootOffset reads CLOCK_BOOTTIME - CLOCK_MONOTONIC, bracketing the boottime
// read with two monotonic reads.
func bootOffset() uint64 {
	var m1, b, m2 unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &m1)
	_ = unix.ClockGettime(unix.CLOCK_BOOTTIME, &b)
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &m2)
	mono := (uint64(m1.Nano()) + uint64(m2.Nano())) / 2
	if bt := uint64(b.Nano()); bt > mono {
		return bt - mono
	}
	return 0
}

// nextBootOffset keeps the previous offset unless the clocks moved apart by
// at least a tick (a suspend): read-to-read jitter must not change StartNs,
// or every process would look new in each keyframe.
func nextBootOffset(prev, now, tickNs uint64) uint64 {
	if now > prev+tickNs/2 || prev > now+tickNs/2 {
		return now
	}
	return prev
}

// Sockets parses /proc/net/tcp and /proc/net/tcp6.
func (p *Procfs) Sockets() ([]Socket, Cost, error) {
	c := Cost{Method: "procfs", StartNs: MonoNow()}
	t0 := time.Now()
	var out []Socket
	for _, f := range []string{"/net/tcp", "/net/tcp6"} {
		fh, err := os.Open(p.Root + f)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(fh)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		first := true
		for sc.Scan() {
			line := sc.Bytes()
			c.Bytes += len(line) + 1
			if first {
				first = false
				continue
			}
			fs := bytes.Fields(line)
			if len(fs) < 10 {
				continue
			}
			var s Socket
			s.Src, s.SPort = parseHexAddr(fs[1])
			s.Dst, s.DPort = parseHexAddr(fs[2])
			st, _ := strconv.ParseUint(string(fs[3]), 16, 8)
			s.State = uint8(st)
			if q := bytes.IndexByte(fs[4], ':'); q > 0 {
				tx, _ := strconv.ParseUint(string(fs[4][:q]), 16, 32)
				rx, _ := strconv.ParseUint(string(fs[4][q+1:]), 16, 32)
				s.SendQ, s.RecvQ = uint32(tx), uint32(rx)
			}
			s.UID = uint32(atou(fs[7]))
			s.Inode = uint32(atou(fs[9]))
			s.Family = unix.AF_INET
			if f == "/net/tcp6" {
				s.Family = unix.AF_INET6
			}
			s.Full = s.State != 6 && s.State != 3
			out = append(out, s)
		}
		fh.Close()
		c.Syscalls += 3 + c.Bytes/4096 // seq_file returns about a page per read
	}
	c.EndNs = MonoNow()
	c.Wall = time.Since(t0)
	c.Records = len(out)
	return out, c, nil
}

// parseHexAddr decodes "0100007F:1F90" (v4) or 32-hex-digit v6 addresses as
// printed by /proc/net/tcp: each 32-bit word is in host (little-endian) order.
func parseHexAddr(b []byte) (netip.Addr, uint16) {
	i := bytes.IndexByte(b, ':')
	if i < 0 {
		return netip.Addr{}, 0
	}
	port, _ := strconv.ParseUint(string(b[i+1:]), 16, 16)
	raw := make([]byte, i/2)
	hex.Decode(raw, b[:i])
	for w := 0; w+4 <= len(raw); w += 4 {
		raw[w], raw[w+1], raw[w+2], raw[w+3] = raw[w+3], raw[w+2], raw[w+1], raw[w]
	}
	var a netip.Addr
	if len(raw) == 4 {
		a = netip.AddrFrom4([4]byte(raw))
	} else if len(raw) == 16 {
		a = netip.AddrFrom16([16]byte(raw)).Unmap()
	}
	return a, uint16(port)
}
