package snapshot

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"unsafe"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

// CgroupIter walks the cgroup tree with one BPF cgroup iterator (kernel 6.1+).
// cilium/ebpf v0.16 cannot pass the cgroup iterator's link options (root fd
// and walk order), so the link is created with a raw bpf(BPF_LINK_CREATE).
type CgroupIter struct {
	objs   cgiterObjects
	link   int
	rootFd int
	root   string
	paths  map[uint64]string
	keys   []uint32
	recs   []cgRec
	// Overflow: cgroups beyond the record table in the last walk (counted, not hidden).
	Overflow uint32
	Resolves int // directory walks done to resolve new cgroup ids
}

func LoadCgroupIter(root string) (*CgroupIter, error) {
	c := &CgroupIter{link: -1, rootFd: -1, root: root, paths: map[uint64]string{}}
	if err := loadCgiterObjects(&c.objs, nil); err != nil {
		return nil, fmt.Errorf("load cgroup iterator: %w", err)
	}
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		c.Close()
		return nil, err
	}
	c.rootFd = fd
	// union bpf_iter_link_info { struct { __u32 order; __u32 cgroup_fd; __u64 cgroup_id; } cgroup; }
	info := struct {
		Order, CgroupFd uint32
		CgroupID        uint64
	}{Order: 2 /* BPF_CGROUP_ITER_DESCENDANTS_PRE */, CgroupFd: uint32(fd)}
	// link_create attr: prog_fd, target_fd, attach_type, flags, iter_info, iter_info_len
	attr := struct {
		ProgFd, TargetFd, AttachType, Flags uint32
		IterInfo                            uint64
		IterInfoLen                         uint32
		_                                   [36]byte
	}{ProgFd: uint32(c.objs.DumpCgroup.FD()), AttachType: 28 /* BPF_TRACE_ITER */, IterInfo: uint64(uintptr(unsafe.Pointer(&info))), IterInfoLen: uint32(unsafe.Sizeof(info))}
	r, _, errno := unix.Syscall(unix.SYS_BPF, 28 /* BPF_LINK_CREATE */, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr))
	runtime.KeepAlive(&info)
	if errno != 0 {
		c.Close()
		return nil, fmt.Errorf("attach cgroup iterator: %w", errno)
	}
	c.link = int(r)
	return c, nil
}

func (c *CgroupIter) Close() {
	if c.link >= 0 {
		unix.Close(c.link)
	}
	if c.rootFd >= 0 {
		unix.Close(c.rootFd)
	}
	c.objs.Close()
}

func (c *CgroupIter) open() (*os.File, error) {
	attr := struct{ LinkFd, Flags uint32 }{LinkFd: uint32(c.link)}
	r, _, errno := unix.Syscall(unix.SYS_BPF, 33 /* BPF_ITER_CREATE */, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr))
	if errno != 0 {
		return nil, errno
	}
	return os.NewFile(r, "cgroup-iter"), nil
}

type cgRec struct {
	ID, ParentID              uint64
	Level, Flags              uint32
	NrPeriods, NrThrottled    uint64
	ThrottledNs, MemUsagePg   uint64
	MemMaxEv, MemHighEv       uint64
	OOM, OOMKill              uint64
	PidsCurrent, PidsLimit    uint64
	PsiCPU, PsiMem, PsiIO     uint64
}

// Cgroups returns the same CgroupStat rows as the file-based collector
// (CPUUsageUs and MemMax are not read: no cheap kernel field without an rstat flush).
func (c *CgroupIter) Cgroups() ([]CgroupStat, error) {
	if err := c.objs.CgCount.Put(uint32(0), uint32(0)); err != nil {
		return nil, err
	}
	_ = c.objs.CgCount.Put(uint32(1), uint32(0))
	f, err := c.open()
	if err != nil {
		return nil, err
	}
	var one [1]byte
	_, err = f.Read(one[:]) // runs the whole walk; the program writes nothing to the seq_file
	f.Close()
	if err != nil && err != io.EOF {
		return nil, fmt.Errorf("cgroup iterator walk: %w", err)
	}
	var n, over uint32
	if err := c.objs.CgCount.Lookup(uint32(0), &n); err != nil {
		return nil, err
	}
	_ = c.objs.CgCount.Lookup(uint32(1), &over)
	c.Overflow = over
	if n == 0 {
		return nil, nil
	}
	if cap(c.keys) < int(n) {
		c.keys, c.recs = make([]uint32, n), make([]cgRec, n)
	}
	keys, recs := c.keys[:n], c.recs[:n]
	var cur ebpf.MapBatchCursor
	got, err := c.objs.CgOut.BatchLookup(&cur, keys, recs, nil)
	if err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
		return nil, fmt.Errorf("cgroup records: %w", err)
	}
	recs = recs[:got]
	missing := false
	for i := range recs {
		if _, ok := c.paths[recs[i].ID]; !ok {
			missing = true
			break
		}
	}
	if missing {
		c.resolvePaths()
	}
	page := uint64(os.Getpagesize())
	out := make([]CgroupStat, 0, len(recs))
	for _, r := range recs {
		p, ok := c.paths[r.ID]
		if !ok {
			p = fmt.Sprintf("/(id %d, removed)", r.ID)
		}
		pl := r.PidsLimit
		if pl >= 1<<22 { // PIDS_MAX ("max")
			pl = 0
		}
		out = append(out, CgroupStat{Path: p, ID: r.ID, NrPeriods: r.NrPeriods, NrThrottled: r.NrThrottled, ThrottledUs: r.ThrottledNs / 1000,
			MemCurrent: r.MemUsagePg * page, MemMaxEvents: r.MemMaxEv, MemHighEvents: r.MemHighEv, OOM: r.OOM, OOMKill: r.OOMKill,
			PidsCurrent: r.PidsCurrent, PidsMax: pl, CPUPressureUs: r.PsiCPU / 1000, MemPressureUs: r.PsiMem / 1000, IOPressureUs: r.PsiIO / 1000})
	}
	return out, nil
}

// resolvePaths maps cgroup id (kernfs id = directory inode) to path by
// walking directories only (no control files). Runs only when an unknown
// id appears, i.e. when cgroups were created since the last walk.
func (c *CgroupIter) resolvePaths() {
	c.Resolves++
	m := make(map[uint64]string, len(c.paths)+16)
	var walk func(dir, rel string)
	walk = func(dir, rel string) {
		var st unix.Stat_t
		if unix.Stat(dir, &st) == nil {
			if rel == "" {
				m[st.Ino] = "/"
			} else {
				m[st.Ino] = rel
			}
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range ents {
			if e.IsDir() {
				walk(dir+"/"+e.Name(), rel+"/"+e.Name())
			}
		}
	}
	walk(c.root, "")
	c.paths = m
}

// CgroupIterComponent is the "cgroup" component backed by the iterator.
func CgroupIterComponent(c *CgroupIter) Component {
	return Component{Name: "cgroup", Collect: func() (any, error) { return c.Cgroups() }, Close: c.Close}
}
