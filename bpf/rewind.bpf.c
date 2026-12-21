// SPDX-License-Identifier: GPL-2.0
/*
 * REWIND kernel instrumentation.
 *
 * Three measurement families, all bounded:
 *   - CPU run-queue latency   (sched_wakeup / sched_wakeup_new / sched_switch)
 *   - Block request latency   (block_rq_insert / block_rq_issue / block_rq_complete)
 *   - TCP retransmit + state  (tcp_retransmit_skb / inet_sock_set_state)
 *
 * Every measurement updates in-kernel histograms/counters. Only events that
 * pass the policy in `config` are copied to the ring buffer. Ring-buffer
 * reservation failures are counted, never hidden.
 */
#include "vmlinux.h"
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_tracing.h>
#include <bpf/bpf_core_read.h>
#include "rewind.h"

char LICENSE[] SEC("license") = "GPL";

#define TASK_RUNNING 0
#define AF_INET 2
#define AF_INET6 10
#define IPPROTO_TCP 6
#define REQ_OP_MASK 0xff
#define SCHED_ANOMALY_NS (10ULL * 1000 * 1000 * 1000)

/* Transport only: the user-space Rolling Buffer is the history store.
 * Size is overridden by the loader (default 8 MiB). */
struct {
	__uint(type, BPF_MAP_TYPE_RINGBUF);
	__uint(max_entries, 8 << 20);
} events SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, struct rw_config);
} rw_cfg SEC(".maps");

#ifdef RW_KRING
/* Kernel history ring: the alternative to streaming every kept event to
 * user space. Layout of the inner array, indexed by
 *   (bank * ncpu + cpu) * slots + (head % slots)
 * Each CPU overwrites its own sub-ring of the active bank; the agent freezes
 * a bank by switching writers to the other one and reads it through mmap.
 * The inner array lives behind an array-of-maps so the agent can replace it
 * with one of another size without reloading the programs (BPF_F_INNER_MAP:
 * inner maps may differ in max_entries). Sized by the loader; empty until the
 * agent installs one. */
struct kr_inner {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(map_flags, BPF_F_MMAPABLE | BPF_F_INNER_MAP);
	__uint(max_entries, 1);
	__uint(key_size, sizeof(__u32));
	__uint(value_size, sizeof(struct rw_event));
};

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY_OF_MAPS);
	__uint(max_entries, 1);
	__type(key, __u32);
	__array(values, struct kr_inner);
} kr_rings SEC(".maps");

/* bank switch and in-kernel trigger state (struct rw_kr_ctl) */
struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(map_flags, BPF_F_MMAPABLE);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, struct rw_kr_ctl);
} kr_ctl SEC(".maps");

/* index bank * ncpu + cpu; resized by the loader to 2 * possible CPUs */
struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, 2);
	__type(key, __u32);
	__type(value, struct rw_kr_head);
} kr_heads SEC(".maps");
#endif

struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, RW_ST_MAX);
	__type(key, __u32);
	__type(value, __u64);
} stats SEC(".maps");

/* key 0 = sched delay, key 1 = block latency */
struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, 2);
	__type(key, __u32);
	__type(value, struct rw_hist);
} hists SEC(".maps");

struct sched_start {
	__u64 ts;
	__u32 kind;
	__u32 _pad;
};

/* Two interchangeable backends for "when did this task start waiting":
 *
 *   sched_tls  task local storage (preferred, kernel >= 6.2): the slot lives
 *              in the task itself -> no hashing, no global LRU lock shared by
 *              all CPUs, no delete on every switch, freed with the task.
 *   sched_start LRU hash keyed by tid (fallback for older kernels): every
 *              wakeup/preempt is an update and every switch a lookup+delete on
 *              one map shared by all CPUs; measured at 1-3 us per call on a
 *              12-CPU VM under context-switch load.
 *
 * The loader loads exactly one set of programs. */
struct {
	__uint(type, BPF_MAP_TYPE_TASK_STORAGE);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, int);
	__type(value, struct sched_start);
} sched_tls SEC(".maps");

/* LRU: bounded; tasks that exit while runnable are evicted automatically. */
struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 16384);
	__type(key, __u32);
	__type(value, struct sched_start);
} sched_start SEC(".maps");

/* Traced processes: tgid -> 1. Kept small (RW_TRACED_MAX) by the agent. */
struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, RW_TRACED_MAX);
	__type(key, __u32);
	__type(value, __u32);
} traced SEC(".maps");

/* Start of an uninterruptible sleep of a traced thread, by tid. Both
 * scheduler backends use it: only traced threads ever get an entry. */
struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 4096);
	__type(key, __u32);
	__type(value, struct sched_start);
} sleep_start SEC(".maps");

/* Per-thread wait rings (traced_ring mode). Not preallocated: only traced
 * threads get one (16 KiB each). The agent deletes the rings of processes it
 * stops tracing. Non-preallocated hash maps in tracing programs need the
 * BPF memory allocator (kernel >= 6.1). */
struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__uint(max_entries, 4096);
	__type(key, __u32);
	__type(value, struct rw_wring);
} wrings SEC(".maps");

/* all-zero value to create a ring from (a 16 KiB value cannot live on the stack) */
struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, struct rw_wring);
} wring_zero SEC(".maps");

struct rq_info {
	__u64 issue_ts;
	__u64 cgroup_id;
	__u64 task_start_ns;
	__u32 pid;
	__u32 tid;
	__u32 issuer_src;
	__u32 in_focus; /* issuer matched the focus filter when the request was seen */
	char comm[RW_COMM_LEN];
};

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 8192);
	__type(key, __u64);
	__type(value, struct rq_info);
} rq_infos SEC(".maps");

/* kernels < 5.14 named the field `state` */
struct task_struct___o {
	volatile long state;
} __attribute__((preserve_access_index));

static __always_inline __u32 task_state(struct task_struct *t)
{
	if (bpf_core_field_exists(t->__state))
		return BPF_CORE_READ(t, __state);
	return (__u32)BPF_CORE_READ((struct task_struct___o *)t, state);
}

static __always_inline void stat_inc(__u32 idx)
{
	__u64 *v = bpf_map_lookup_elem(&stats, &idx);
	if (v)
		*v += 1;
}

static __always_inline void stat_add(__u32 idx, __u64 n)
{
	__u64 *v = bpf_map_lookup_elem(&stats, &idx);
	if (v)
		*v += n;
}

static __always_inline struct rw_config *cfg(void)
{
	__u32 k = 0;
	return bpf_map_lookup_elem(&rw_cfg, &k);
}

static __always_inline int enabled(struct rw_config *c, int src)
{
	return c && (c->enabled_mask & (1u << src));
}

static __always_inline __u32 log2_u64(__u64 v)
{
	__u32 r = 0;
#pragma unroll
	for (int i = 0; i < 6; i++) {
		__u32 sh = 32 >> i;
		if (v >> sh) {
			v >>= sh;
			r += sh;
		}
	}
	return r;
}

static __always_inline void hist_add(__u32 key, __u64 ns)
{
	struct rw_hist *h = bpf_map_lookup_elem(&hists, &key);
	if (!h)
		return;
	__u64 us = ns / 1000;
	__u32 slot = us ? log2_u64(us) + 1 : 0; /* slot 0: <1us, slot k: [2^(k-1), 2^k) us */
	if (slot >= RW_HIST_SLOTS)
		slot = RW_HIST_SLOTS - 1;
	h->slots[slot] += 1;
}

/* policy decision for threshold-based sources */
/* full recording: kernel ring on and every measured event kept */
static __always_inline int kr_full(struct rw_config *c)
{
	return c->kr_on && c->kr_full;
}

static __always_inline int should_emit(struct rw_config *c, int src, __u64 val, __u64 thresh, __u32 sample_n)
{
	if (val >= thresh || kr_full(c))
		return 1;
	if (sample_n == 0) {
		stat_inc(src * RW_ST_PER_SRC + RW_ST_FILTERED);
		return 0;
	}
	if (sample_n == 1 || (bpf_get_prandom_u32() % sample_n) == 0)
		return 1;
	stat_inc(src * RW_ST_PER_SRC + RW_ST_SAMPLED_OUT);
	return 0;
}

#define RW_CGROUP_MAX_DEPTH 16

/* kernfs_node.parent became __parent (RCU-protected) in 6.15 */
struct kernfs_node___new {
	struct kernfs_node *__parent;
} __attribute__((preserve_access_index));
struct kernfs_node___old {
	struct kernfs_node *parent;
} __attribute__((preserve_access_index));

static __always_inline struct kernfs_node *kn_parent(struct kernfs_node *kn)
{
	struct kernfs_node___new *n = (void *)kn;
	if (bpf_core_field_exists(n->__parent))
		return BPF_CORE_READ(n, __parent);
	struct kernfs_node___old *o = (void *)kn;
	if (bpf_core_field_exists(o->parent))
		return BPF_CORE_READ(o, parent);
	return NULL;
}

/* kn is the cgroup want or one of its descendants: a pod-level focus id
 * matches the pod's container cgroups */
static __always_inline int cg_within(struct kernfs_node *kn, __u64 want)
{
	for (int i = 0; i < RW_CGROUP_MAX_DEPTH; i++) {
		if (!kn)
			return 0;
		if (BPF_CORE_READ(kn, id) == want)
			return 1;
		kn = kn_parent(kn);
	}
	return 0;
}

static __always_inline int focus_task_ok(struct rw_config *c, struct task_struct *t)
{
	if (!c->focus_tgid && !c->focus_cgroup)
		return 1;
	if (c->focus_tgid && c->focus_tgid != BPF_CORE_READ(t, tgid))
		return 0;
	if (c->focus_cgroup && !cg_within(BPF_CORE_READ(t, cgroups, dfl_cgrp, kn), c->focus_cgroup))
		return 0;
	return 1;
}

static __always_inline __u64 task_cgroup_id(struct task_struct *t)
{
	return BPF_CORE_READ(t, cgroups, dfl_cgrp, kn, id);
}

/* An event is written between ev_begin and ev_end, either into the ring
 * buffer (streamed to the agent) or into the kernel history ring. */
struct ev_tok {
	struct rw_kr_head *h; /* kernel ring slot taken; 0 = ring buffer */
};

#ifdef RW_KRING
/* Reserve the next slot of this CPU's sub-ring in the active bank. head is
 * taken atomically: a tracepoint in interrupt context can nest inside one in
 * process context on the same CPU. done is bumped once the record is
 * written (ev_end), so the agent can wait for writers still inside a bank it
 * just froze. */
static __always_inline struct rw_event *kr_begin(struct rw_config *c, struct ev_tok *t)
{
	__u32 slots = c->kr_slots;
	__u32 cpu = bpf_get_smp_processor_id();
	if (slots == 0 || cpu >= c->kr_ncpu)
		return 0;
	__u32 zero = 0;
	void *ring = bpf_map_lookup_elem(&kr_rings, &zero);
	if (!ring)
		return 0;
	struct rw_kr_ctl *k = bpf_map_lookup_elem(&kr_ctl, &zero);
	if (!k)
		return 0;
	__u32 hi = (k->bank & 1) * c->kr_ncpu + cpu;
	struct rw_kr_head *h = bpf_map_lookup_elem(&kr_heads, &hi);
	if (!h)
		return 0;
	__u64 n = __sync_fetch_and_add(&h->head, 1);
	__u32 idx = hi * slots + ((__u32)n & (slots - 1));
	struct rw_event *e = bpf_map_lookup_elem(ring, &idx);
	if (!e) {
		__sync_fetch_and_add(&h->done, 1);
		return 0;
	}
	t->h = h;
	return e;
}

/* In-kernel trigger. Counts measurements at or over the source's threshold
 * in a window of kt_window_ns (approximately: CPUs race on the window
 * restart, which can only drop hits, never invent them); the kt_count-th
 * takes the latch. Returns the control block when this measurement took it:
 * the caller records who it was and calls kt_fire, which switches writers
 * to the other bank, so the frozen bank ends at the incident onset instead
 * of when the agent gets to run. Once fired, nothing changes until the
 * agent releases the latch. */
static __always_inline struct rw_kr_ctl *kt_hit(struct rw_config *c, int src, __u64 val)
{
	if (!c->kt_on || !c->kr_on || !c->kr_slots)
		return 0;
	__u64 th = src == RW_SRC_SCHED ? c->kt_sched_ns : c->kt_block_ns;
	if (!th || val < th)
		return 0;
	__u32 zero = 0;
	struct rw_kr_ctl *k = bpf_map_lookup_elem(&kr_ctl, &zero);
	if (!k || k->latch != RW_KL_FREE)
		return 0;
	__u64 now = bpf_ktime_get_ns();
	if (now - k->win_start > c->kt_window_ns) {
		k->win_start = now;
		k->hits = 0;
	}
	if (__sync_fetch_and_add(&k->hits, 1) + 1 < c->kt_count)
		return 0;
	if (__sync_val_compare_and_swap(&k->latch, RW_KL_FREE, RW_KL_KERNEL) != RW_KL_FREE)
		return 0;
	k->value_ns = val;
	k->src = src;
	k->cpu = bpf_get_smp_processor_id();
	return k;
}

static __always_inline void kt_fire(struct rw_kr_ctl *k)
{
	__sync_fetch_and_xor(&k->bank, 1);
	k->fired_ns = bpf_ktime_get_ns(); /* last: the agent waits for it */
}
#endif

static __always_inline struct rw_event *ev_begin(struct rw_config *c, int src, struct ev_tok *t)
{
	struct rw_event *e;
	t->h = 0;
#ifdef RW_KRING
	if (c->kr_on) {
		e = kr_begin(c, t);
		if (!e)
			stat_inc(src * RW_ST_PER_SRC + RW_ST_LOST);
		return e;
	}
#endif
	e = bpf_ringbuf_reserve(&events, sizeof(*e), 0);
	if (!e) {
		stat_inc(src * RW_ST_PER_SRC + RW_ST_LOST);
		return 0;
	}
	return e;
}

static __always_inline void ev_end(int src, struct rw_event *e, struct ev_tok *t)
{
#ifdef RW_KRING
	if (t->h) {
		__sync_fetch_and_add(&t->h->done, 1);
		stat_inc(src * RW_ST_PER_SRC + RW_ST_EMITTED);
		return;
	}
#endif
	bpf_ringbuf_submit(e, 0);
	stat_inc(src * RW_ST_PER_SRC + RW_ST_EMITTED);
}

/* ------------------------------------------------------------------ */
/* CPU run-queue latency                                               */
/* ------------------------------------------------------------------ */

#define TASK_UNINTERRUPTIBLE 0x2
#define TASK_NOLOAD 0x400

/* Clock for run-queue waits. ktime mode: CLOCK_MONOTONIC. rq-clock mode:
 * the clock of the run queue t is on (t was just enqueued there, or is
 * being switched there), which the scheduler updated under the rq lock
 * moments ago: a plain memory read. Needs cfs_rq->rq (CONFIG_FAIR_GROUP_SCHED,
 * set for tasks of every class); without it the agent keeps ktime mode.
 * Returns 0 when there is no clock (the caller skips the measurement).
 * The two bases are not comparable: waits are only ever start/end pairs of
 * one base, and event timestamps are always read with bpf_ktime_get_ns(). */
static __always_inline __u64 sched_now(struct rw_config *c, struct task_struct *t)
{
	if (!c->sched_rqclock)
		return bpf_ktime_get_ns();
	/* tp_btf: direct BTF pointer loads (no probe-read helper calls) */
	struct cfs_rq *cr = t->se.cfs_rq;
	if (!cr)
		return 0;
	struct rq *rq = cr->rq;
	if (!rq)
		return 0;
	return rq->clock;
}

/* event timestamp for a wait measured as now (sched_now base) */
static __always_inline __u64 sched_mono(struct rw_config *c, __u64 now)
{
	return c->sched_rqclock ? bpf_ktime_get_ns() : now;
}

static __always_inline int is_traced(struct rw_config *c, struct task_struct *t)
{
	if (!c->traced_n)
		return 0;
	__u32 tgid = BPF_CORE_READ(t, tgid);
	return bpf_map_lookup_elem(&traced, &tgid) != 0;
}

/* prev is leaving the CPU to sleep: remember when, if it is a traced thread
 * in an uninterruptible sleep. Request latency spent here is invisible to
 * the block events when someone else issued the I/O it waits for (jbd2
 * committing the journal for an fsync, writeback by a kworker). */
static __always_inline void sleep_begin(struct rw_config *c, struct task_struct *prev, long state)
{
	if (!c->traced_n || !(state & TASK_UNINTERRUPTIBLE) || (state & TASK_NOLOAD))
		return;
	if (!is_traced(c, prev))
		return;
	__u32 tid = BPF_CORE_READ(prev, pid);
	struct sched_start v = { .ts = bpf_ktime_get_ns(),
				 .kind = BPF_CORE_READ_BITFIELD_PROBED(prev, in_iowait) ? RW_SLEEP_IOWAIT : RW_SLEEP_DSTATE };
	bpf_map_update_elem(&sleep_start, &tid, &v, BPF_ANY);
}

static __always_inline void wring_add(__u32 tid, __u32 tgid, __u64 end, __u64 len, __u32 kind)
{
	struct rw_wring *r = bpf_map_lookup_elem(&wrings, &tid);
	if (!r) {
		__u32 z = 0;
		struct rw_wring *zero = bpf_map_lookup_elem(&wring_zero, &z);
		if (!zero)
			return;
		bpf_map_update_elem(&wrings, &tid, zero, BPF_NOEXIST); /* EEXIST: another CPU won */
		r = bpf_map_lookup_elem(&wrings, &tid);
		if (!r) { /* map full */
			stat_inc(RW_SRC_SCHED * RW_ST_PER_SRC + RW_ST_LOST);
			return;
		}
		r->tgid = tgid;
	}
	/* not atomic (-mcpu=v1 has no fetch-and-add with a result): a thread's
	 * waits end one after another (woken, then run), so two CPUs writing
	 * the same ring at once is rare; it would lose one wait, not corrupt */
	__u32 h = r->head;
	__u32 i = h & (RW_WRING_LEN - 1);
	r->w[i].len_ns = len > 0xffffffffULL ? 0xffffffff : (__u32)len;
	r->w[i].kind = kind;
	r->w[i].end_ns = end;
	/* publish after the slot is written: the agent drains up to head, so a
	 * slot it reads below head is complete. The compiler barrier keeps the
	 * order in the program; x86 keeps store order for other CPUs, weakly
	 * ordered CPUs (arm64) may rarely show a stale slot (no store-release
	 * in BPF at -mcpu=v1) */
	asm volatile("" ::: "memory");
	r->head = h + 1;
}

/* p is being woken: close its sleep, if one was open */
static __always_inline void sleep_end(struct rw_config *c, struct task_struct *p)
{
	if (!c->traced_n)
		return;
	__u32 tid = BPF_CORE_READ(p, pid);
	struct sched_start *st = bpf_map_lookup_elem(&sleep_start, &tid);
	if (!st)
		return;
	__u64 now = bpf_ktime_get_ns();
	__u64 start = st->ts;
	__u32 kind = st->kind;
	bpf_map_delete_elem(&sleep_start, &tid);
	if (now < start || now - start > SCHED_ANOMALY_NS || now - start < c->traced_min_ns)
		return;
	if (c->traced_ring) {
		wring_add(tid, BPF_CORE_READ(p, tgid), now, now - start,
			  kind == RW_SLEEP_IOWAIT ? RW_WAIT_IOWAIT : RW_WAIT_DSTATE);
		return;
	}
	stat_inc(RW_SRC_SCHED * RW_ST_PER_SRC + RW_ST_SEEN);
	struct ev_tok tok;
	struct rw_event *e = ev_begin(c, RW_SRC_SCHED, &tok);
	if (!e)
		return;
	e->ts_ns = now;
	e->cgroup_id = task_cgroup_id(p);
	e->task_start_ns = BPF_CORE_READ(p, group_leader, start_time);
	e->type = RW_EV_IO_SLEEP;
	e->cpu = bpf_get_smp_processor_id();
	e->pid = BPF_CORE_READ(p, tgid);
	e->tid = tid;
	bpf_probe_read_kernel_str(e->comm, sizeof(e->comm), p->comm);
	__builtin_memset(&e->tcp, 0, sizeof(e->tcp));
	e->sched.delay_ns = now - start;
	e->sched.kind = kind;
	ev_end(RW_SRC_SCHED, e, &tok);
}

static __always_inline void sched_enqueue(__u64 now, struct task_struct *p, __u32 kind)
{
	__u32 tid = BPF_CORE_READ(p, pid);
	if (!tid || !now)
		return;
	struct sched_start v = { .ts = now, .kind = kind };
	/* overwrite: a duplicate wakeup restarts the wait from the latest enqueue */
	bpf_map_update_elem(&sched_start, &tid, &v, BPF_ANY);
}

SEC("tp_btf/sched_wakeup")
int BPF_PROG(rw_sched_wakeup, struct task_struct *p)
{
	struct rw_config *c = cfg();
	if (!enabled(c, RW_SRC_SCHED))
		return 0;
	sleep_end(c, p);
	sched_enqueue(sched_now(c, p), p, RW_SCHED_WAKEUP);
	return 0;
}

SEC("tp_btf/sched_wakeup_new")
int BPF_PROG(rw_sched_wakeup_new, struct task_struct *p)
{
	struct rw_config *c = cfg();
	if (!enabled(c, RW_SRC_SCHED))
		return 0;
	sched_enqueue(sched_now(c, p), p, RW_SCHED_WAKEUP_NEW);
	return 0;
}

/* Common tail once a wait interval [start, now] has been measured for `next`.
 * tgid / cgroup / start_time are read lazily: on the hot path (no focus filter,
 * below threshold) only the histogram and two counters are touched. */
static __always_inline void sched_measured(struct rw_config *c, struct task_struct *next, __u32 tid,
					   __u64 now, __u64 start, __u32 kind)
{
	if (now < start)
		return;
	__u64 delta = now - start;

	stat_inc(RW_SRC_SCHED * RW_ST_PER_SRC + RW_ST_SEEN);
	if (delta > SCHED_ANOMALY_NS) {
		stat_inc(RW_ST_SCHED_ANOMALY);
		return;
	}
	hist_add(0, delta);
	stat_add(RW_ST_SCHED_DELAY_SUM, delta);
#ifdef RW_KRING
	struct rw_kr_ctl *kt = kt_hit(c, RW_SRC_SCHED, delta);
	if (kt) {
		kt->tgid = BPF_CORE_READ(next, tgid);
		kt->tid = tid;
		bpf_probe_read_kernel_str(kt->comm, sizeof(kt->comm), next->comm);
		kt_fire(kt);
	}
#endif

	__u32 tgid = 0;
	__u64 cgid = 0;
	int have_ids = 0;
	if (c->focus_tgid || c->focus_cgroup) {
		tgid = BPF_CORE_READ(next, tgid);
		cgid = task_cgroup_id(next);
		have_ids = 1;
		if (!focus_task_ok(c, next)) {
			stat_inc(RW_SRC_SCHED * RW_ST_PER_SRC + RW_ST_FILTERED);
			return;
		}
	}
	/* a traced process's waits are all kept (down to traced_min_ns): the
	 * thresholds would turn most of a slow request's wait into "none".
	 * ring mode: into the thread's wait ring; the event stream keeps its
	 * usual policy. events mode: as events, below the threshold too. */
	int traced = c->traced_n && delta >= c->traced_min_ns && is_traced(c, next);
	if (traced && c->traced_ring) {
		if (!have_ids)
			tgid = BPF_CORE_READ(next, tgid);
		wring_add(tid, tgid, sched_mono(c, now), delta, RW_WAIT_RUNQ);
		traced = 0;
	}
	if (!(traced && delta < c->sched_thresh_ns) &&
	    !should_emit(c, RW_SRC_SCHED, delta, c->sched_thresh_ns, c->sched_sample_n))
		return;

	struct ev_tok tok;
	struct rw_event *e = ev_begin(c, RW_SRC_SCHED, &tok);
	if (!e)
		return;
	if (!have_ids) {
		tgid = BPF_CORE_READ(next, tgid);
		cgid = task_cgroup_id(next);
	}
	e->ts_ns = sched_mono(c, now);
	e->cgroup_id = cgid;
	e->task_start_ns = BPF_CORE_READ(next, group_leader, start_time);
	e->type = RW_EV_SCHED_LATENCY;
	e->cpu = bpf_get_smp_processor_id();
	e->pid = tgid;
	e->tid = tid;
	bpf_probe_read_kernel_str(e->comm, sizeof(e->comm), next->comm);
	__builtin_memset(&e->tcp, 0, sizeof(e->tcp)); /* largest union member */
	e->sched.delay_ns = delta;
	e->sched.kind = kind;
	ev_end(RW_SRC_SCHED, e, &tok);
}

SEC("tp_btf/sched_switch")
int BPF_PROG(rw_sched_switch, bool preempt, struct task_struct *prev, struct task_struct *next)
{
	struct rw_config *c = cfg();
	if (!enabled(c, RW_SRC_SCHED))
		return 0;

	/* prev is still runnable -> it goes back to the run queue and waits again.
	 * A preempted task stays on the run queue even if it had already set a
	 * sleeping state (set_current_state() before schedule()). */
	/* one clock read per switch: prev's re-enqueue and next's wait end
	 * happen at the same instant on the same rq */
	__u64 now = sched_now(c, prev);
	long pstate = task_state(prev);
	if (preempt || pstate == TASK_RUNNING)
		sched_enqueue(now, prev, RW_SCHED_PREEMPT);
	else
		sleep_begin(c, prev, pstate);

	__u32 tid = BPF_CORE_READ(next, pid);
	if (!tid || !now)
		return 0;
	struct sched_start *st = bpf_map_lookup_elem(&sched_start, &tid);
	if (!st)
		return 0;
	__u64 start = st->ts;
	__u32 kind = st->kind;
	bpf_map_delete_elem(&sched_start, &tid);
	sched_measured(c, next, tid, now, start, kind);
	return 0;
}

/* ---- task-local-storage backend ---- */

static __always_inline void sched_enqueue_tls(__u64 now, struct task_struct *p, __u32 kind)
{
	if (!p->pid || !now) /* idle task / no clock */
		return;
	struct sched_start *st = bpf_task_storage_get(&sched_tls, p, 0, BPF_LOCAL_STORAGE_GET_F_CREATE);
	if (!st)
		return;
	/* overwrite: a duplicate wakeup restarts the wait from the latest enqueue */
	st->ts = now;
	st->kind = kind;
}

SEC("tp_btf/sched_wakeup")
int BPF_PROG(rw_sched_wakeup_t, struct task_struct *p)
{
	struct rw_config *c = cfg();
	if (!enabled(c, RW_SRC_SCHED))
		return 0;
	sleep_end(c, p);
	sched_enqueue_tls(sched_now(c, p), p, RW_SCHED_WAKEUP);
	return 0;
}

SEC("tp_btf/sched_wakeup_new")
int BPF_PROG(rw_sched_wakeup_new_t, struct task_struct *p)
{
	struct rw_config *c = cfg();
	if (!enabled(c, RW_SRC_SCHED))
		return 0;
	sched_enqueue_tls(sched_now(c, p), p, RW_SCHED_WAKEUP_NEW);
	return 0;
}

SEC("tp_btf/sched_switch")
int BPF_PROG(rw_sched_switch_t, bool preempt, struct task_struct *prev, struct task_struct *next)
{
	struct rw_config *c = cfg();
	if (!enabled(c, RW_SRC_SCHED))
		return 0;

	__u64 now = sched_now(c, prev); /* one read per switch, see rw_sched_switch */
	if (preempt || prev->__state == TASK_RUNNING)
		sched_enqueue_tls(now, prev, RW_SCHED_PREEMPT);
	else
		sleep_begin(c, prev, prev->__state);

	__u32 tid = next->pid;
	if (!tid || !now)
		return 0;
	/* no CREATE: a task we never saw enqueued has nothing to measure */
	struct sched_start *st = bpf_task_storage_get(&sched_tls, next, 0, 0);
	if (!st || !st->ts)
		return 0;
	__u64 start = st->ts;
	__u32 kind = st->kind;
	st->ts = 0; /* consumed (instead of a map delete) */
	sched_measured(c, next, tid, now, start, kind);
	return 0;
}

SEC("tp_btf/sched_process_exit")
int BPF_PROG(rw_sched_exit, struct task_struct *p)
{
	__u32 tid = BPF_CORE_READ(p, pid);
	bpf_map_delete_elem(&sched_start, &tid);
	return 0;
}

/* ------------------------------------------------------------------ */
/* Block request issue -> complete latency                             */
/* ------------------------------------------------------------------ */

static __always_inline void fill_current(struct rw_config *c, struct rq_info *ri, __u32 src)
{
	struct task_struct *t = bpf_get_current_task_btf();
	ri->in_focus = focus_task_ok(c, t);
	__u64 pt = bpf_get_current_pid_tgid();
	ri->pid = pt >> 32;
	ri->tid = (__u32)pt;
	ri->cgroup_id = bpf_get_current_cgroup_id();
	ri->task_start_ns = BPF_CORE_READ(t, group_leader, start_time);
	ri->issuer_src = src;
	bpf_get_current_comm(ri->comm, sizeof(ri->comm));
}

/* request -> gendisk: request_queue.disk on recent kernels, request.rq_disk
 * on older ones (removed in 5.17). Field-existence relocations resolve to 0
 * on a kernel without the field instead of failing the whole object load. */
struct request___old {
	struct gendisk *rq_disk;
} __attribute__((preserve_access_index));

static __always_inline struct gendisk *rq_disk(struct request *rq)
{
	struct request_queue *q = BPF_CORE_READ(rq, q);
	if (bpf_core_field_exists(q->disk))
		return BPF_CORE_READ(q, disk);
	struct request___old *ro = (void *)rq;
	if (bpf_core_field_exists(ro->rq_disk))
		return BPF_CORE_READ(ro, rq_disk);
	return NULL;
}

SEC("tp_btf/block_rq_insert")
int BPF_PROG(rw_block_rq_insert, struct request *rq)
{
	struct rw_config *c = cfg();
	if (!enabled(c, RW_SRC_BLOCK))
		return 0;
	__u64 key = (__u64)rq;
	struct rq_info ri = {};
	fill_current(c, &ri, RW_ISSUER_INSERT);
	bpf_map_update_elem(&rq_infos, &key, &ri, BPF_ANY);
	return 0;
}

SEC("tp_btf/block_rq_issue")
int BPF_PROG(rw_block_rq_issue, struct request *rq)
{
	struct rw_config *c = cfg();
	if (!enabled(c, RW_SRC_BLOCK))
		return 0;
	__u64 key = (__u64)rq;
	__u64 now = bpf_ktime_get_ns();
	struct rq_info *ri = bpf_map_lookup_elem(&rq_infos, &key);
	if (ri) {
		ri->issue_ts = now;
		return 0;
	}
	/* no insert seen (direct issue / bypass): attribute to the issuing context */
	struct rq_info nri = {};
	fill_current(c, &nri, RW_ISSUER_ISSUE);
	nri.issue_ts = now;
	bpf_map_update_elem(&rq_infos, &key, &nri, BPF_ANY);
	return 0;
}

SEC("tp_btf/block_rq_complete")
int BPF_PROG(rw_block_rq_complete, struct request *rq, blk_status_t error, unsigned int nr_bytes)
{
	struct rw_config *c = cfg();
	if (!enabled(c, RW_SRC_BLOCK))
		return 0;
	__u64 key = (__u64)rq;
	struct rq_info *ri = bpf_map_lookup_elem(&rq_infos, &key);
	if (!ri || !ri->issue_ts) {
		stat_inc(RW_ST_BLOCK_NO_ISSUE);
		if (ri)
			bpf_map_delete_elem(&rq_infos, &key);
		return 0;
	}
	__u64 now = bpf_ktime_get_ns();
	__u64 delta = now > ri->issue_ts ? now - ri->issue_ts : 0;
	struct rq_info info = *ri;
	bpf_map_delete_elem(&rq_infos, &key);

	stat_inc(RW_SRC_BLOCK * RW_ST_PER_SRC + RW_ST_SEEN);
	hist_add(1, delta);
	stat_add(RW_ST_BLOCK_LAT_SUM, delta);
#ifdef RW_KRING
	struct rw_kr_ctl *kt = kt_hit(c, RW_SRC_BLOCK, delta);
	if (kt) {
		kt->tgid = info.pid;
		kt->tid = info.tid;
		__builtin_memcpy(kt->comm, info.comm, sizeof(kt->comm));
		kt_fire(kt);
	}
#endif

	/* the issuer, not the I/O's owner: writeback is issued by kworkers */
	if (!info.in_focus) {
		stat_inc(RW_SRC_BLOCK * RW_ST_PER_SRC + RW_ST_FILTERED);
		return 0;
	}
	if (!should_emit(c, RW_SRC_BLOCK, delta, c->block_thresh_ns, c->block_sample_n))
		return 0;

	struct ev_tok tok;
	struct rw_event *e = ev_begin(c, RW_SRC_BLOCK, &tok);
	if (!e)
		return 0;
	struct gendisk *disk = rq_disk(rq);
	__u32 major = 0, minor = 0;
	if (disk) {
		major = BPF_CORE_READ(disk, major);
		minor = BPF_CORE_READ(disk, first_minor);
	}
	e->ts_ns = now;
	e->cgroup_id = info.cgroup_id;
	e->task_start_ns = info.task_start_ns;
	e->type = RW_EV_BLOCK_LATENCY;
	e->cpu = bpf_get_smp_processor_id();
	e->pid = info.pid;
	e->tid = info.tid;
	__builtin_memcpy(e->comm, info.comm, sizeof(e->comm));
	__builtin_memset(&e->tcp, 0, sizeof(e->tcp));
	e->block.latency_ns = delta;
	e->block.sector = BPF_CORE_READ(rq, __sector);
	e->block.dev = (major << 20) | minor;
	e->block.nr_bytes = nr_bytes;
	e->block.op = BPF_CORE_READ(rq, cmd_flags) & REQ_OP_MASK;
	e->block.issuer_src = info.issuer_src;
	e->block.error = error;
	ev_end(RW_SRC_BLOCK, e, &tok);
	return 0;
}

/* ------------------------------------------------------------------ */
/* TCP                                                                  */
/* ------------------------------------------------------------------ */

static __always_inline void fill_sock(struct rw_event *e, const struct sock *sk)
{
	__u16 family = BPF_CORE_READ(sk, __sk_common.skc_family);
	e->tcp.skaddr = (__u64)sk;
	e->tcp.family = family;
	e->tcp.sport = BPF_CORE_READ(sk, __sk_common.skc_num);
	e->tcp.dport = __builtin_bswap16(BPF_CORE_READ(sk, __sk_common.skc_dport));
	e->tcp.state = BPF_CORE_READ(sk, __sk_common.skc_state);
	/* explicit sizes: BPF_CORE_READ_INTO on a u8[] would copy only 1 byte */
	if (family == AF_INET) {
		bpf_core_read(e->tcp.saddr, 4, &sk->__sk_common.skc_rcv_saddr);
		bpf_core_read(e->tcp.daddr, 4, &sk->__sk_common.skc_daddr);
	} else if (family == AF_INET6) {
		bpf_core_read(e->tcp.saddr, 16, &sk->__sk_common.skc_v6_rcv_saddr);
		bpf_core_read(e->tcp.daddr, 16, &sk->__sk_common.skc_v6_daddr);
	}
}

static __always_inline void fill_ctx_task(struct rw_event *e)
{
	/* NOTE: retransmits usually fire from timer/softirq context; this is the
	 * interrupted task, NOT necessarily the socket owner. */
	struct task_struct *t = bpf_get_current_task_btf();
	__u64 pt = bpf_get_current_pid_tgid();
	e->pid = pt >> 32;
	e->tid = (__u32)pt;
	e->task_start_ns = BPF_CORE_READ(t, group_leader, start_time);
	e->cpu = bpf_get_smp_processor_id();
	bpf_get_current_comm(e->comm, sizeof(e->comm));
}

static __always_inline __u64 sock_cgroup_id(const struct sock *sk)
{
	if (bpf_core_field_exists(sk->sk_cgrp_data.cgroup))
		return BPF_CORE_READ(sk, sk_cgrp_data.cgroup, kn, id);
	return 0;
}

SEC("tp_btf/tcp_retransmit_skb")
int BPF_PROG(rw_tcp_retransmit_skb, const struct sock *sk, const struct sk_buff *skb)
{
	struct rw_config *c = cfg();
	if (!enabled(c, RW_SRC_TCP_RETX))
		return 0;
	stat_inc(RW_SRC_TCP_RETX * RW_ST_PER_SRC + RW_ST_SEEN);
	/* SEEN above keeps the exact count (triggers, metrics); under a
	 * retransmit storm the governor thins the per-event records instead of
	 * letting ring buffer reservations fail at random */
	__u32 n = kr_full(c) ? 1 : c->tcp_retx_sample_n;
	if (n > 1 && (bpf_get_prandom_u32() % n) != 0) {
		stat_inc(RW_SRC_TCP_RETX * RW_ST_PER_SRC + RW_ST_SAMPLED_OUT);
		return 0;
	}
	struct ev_tok tok;
	struct rw_event *e = ev_begin(c, RW_SRC_TCP_RETX, &tok);
	if (!e)
		return 0;
	__builtin_memset(&e->tcp, 0, sizeof(e->tcp));
	e->ts_ns = bpf_ktime_get_ns();
	e->type = RW_EV_TCP_RETRANS;
	e->cgroup_id = sock_cgroup_id(sk);
	fill_ctx_task(e);
	fill_sock(e, sk);
	ev_end(RW_SRC_TCP_RETX, e, &tok);
	return 0;
}

SEC("tp_btf/inet_sock_set_state")
int BPF_PROG(rw_inet_sock_set_state, const struct sock *sk, const int oldstate, const int newstate)
{
	struct rw_config *c = cfg();
	if (!enabled(c, RW_SRC_TCP_STATE))
		return 0;
	if (BPF_CORE_READ(sk, sk_protocol) != IPPROTO_TCP)
		return 0;
	stat_inc(RW_SRC_TCP_STATE * RW_ST_PER_SRC + RW_ST_SEEN);
	__u32 n = kr_full(c) ? 1 : c->tcp_state_sample_n;
	if (n == 0) {
		stat_inc(RW_SRC_TCP_STATE * RW_ST_PER_SRC + RW_ST_FILTERED);
		return 0;
	}
	if (n > 1 && (bpf_get_prandom_u32() % n) != 0) {
		stat_inc(RW_SRC_TCP_STATE * RW_ST_PER_SRC + RW_ST_SAMPLED_OUT);
		return 0;
	}
	struct ev_tok tok;
	struct rw_event *e = ev_begin(c, RW_SRC_TCP_STATE, &tok);
	if (!e)
		return 0;
	__builtin_memset(&e->tcp, 0, sizeof(e->tcp));
	e->ts_ns = bpf_ktime_get_ns();
	e->type = RW_EV_TCP_STATE;
	e->cgroup_id = sock_cgroup_id(sk);
	fill_ctx_task(e);
	fill_sock(e, sk);
	e->tcp.state = oldstate;
	e->tcp.newstate = newstate;
	ev_end(RW_SRC_TCP_STATE, e, &tok);
	return 0;
}
