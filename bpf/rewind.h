/* SPDX-License-Identifier: GPL-2.0 */
/*
 * Shared definitions between the eBPF programs and the Go agent.
 * The Go side decodes rw_event by fixed offsets (internal/event/record.go);
 * any change here MUST bump EventSchemaVersion there.
 */
#ifndef __REWIND_H
#define __REWIND_H

#define RW_COMM_LEN 16
#define RW_HIST_SLOTS 32

/* event types */
enum rw_event_type {
	RW_EV_SCHED_LATENCY = 1,
	RW_EV_BLOCK_LATENCY = 2,
	RW_EV_TCP_RETRANS   = 3,
	RW_EV_TCP_STATE     = 4,
	RW_EV_IO_SLEEP      = 5, /* traced thread: uninterruptible sleep (sched payload: delay = sleep, kind = rw_sleep_kind) */
};

/* sources (index into enable mask + stats block) */
enum rw_source {
	RW_SRC_SCHED     = 0,
	RW_SRC_BLOCK     = 1,
	RW_SRC_TCP_RETX  = 2,
	RW_SRC_TCP_STATE = 3,
	RW_SRC_MAX       = 4,
};

/* per-source counters: stats[src*RW_ST_PER_SRC + k] */
enum rw_stat_kind {
	RW_ST_SEEN        = 0, /* tracepoint fired and produced a measurement */
	RW_ST_FILTERED    = 1, /* dropped by policy (below threshold, focus mismatch) */
	RW_ST_SAMPLED_OUT = 2, /* below threshold and lost the sampling draw */
	RW_ST_EMITTED     = 3, /* successfully submitted to the ring buffer */
	RW_ST_LOST        = 4, /* bpf_ringbuf_reserve failed (kernel-side loss) */
	RW_ST_PER_SRC     = 5,
};

/* extra counters after the per-source block */
enum rw_stat_extra {
	RW_ST_SCHED_ANOMALY   = 20, /* delay > 10s: stale entry / pid reuse, discarded */
	RW_ST_BLOCK_NO_ISSUE  = 21, /* completion without a matching issue */
	RW_ST_SCHED_DELAY_SUM = 22, /* sum of all measured sched delays (ns) */
	RW_ST_BLOCK_LAT_SUM   = 23, /* sum of all measured block latencies (ns) */
	RW_ST_MAX             = 24,
};

enum rw_sched_kind {
	RW_SCHED_WAKEUP     = 1,
	RW_SCHED_WAKEUP_NEW = 2,
	RW_SCHED_PREEMPT    = 3, /* was running, preempted, re-queued while still runnable */
};

enum rw_sleep_kind {
	RW_SLEEP_IOWAIT = 1, /* io_schedule(): waiting for I/O it (or someone) issued */
	RW_SLEEP_DSTATE = 2, /* other uninterruptible sleep (journal commit, page lock, mutex in the kernel) */
};

#define RW_TRACED_MAX 64

/* traced_ring mode: each traced thread's waits go to its own ring in the
 * map `wrings` instead of the event ring buffer. The agent reads a thread's
 * ring when that thread's spans arrive and sums the waits inside each span:
 * no per-wait wakeup, decode or buffering in user space. */
#define RW_WRING_LEN 1024 /* power of two */
enum rw_wait_kind {
	RW_WAIT_RUNQ   = 1, /* run-queue wait */
	RW_WAIT_IOWAIT = 2, /* uninterruptible sleep in io_schedule() */
	RW_WAIT_DSTATE = 3, /* other uninterruptible sleep */
};
struct rw_wait {
	__u64 end_ns; /* bpf_ktime_get_ns() when the wait ended */
	__u32 len_ns;
	__u32 kind;
};
struct rw_wring {
	__u32 tgid;
	__u32 head; /* total waits written; slot = head % RW_WRING_LEN */
	struct rw_wait w[RW_WRING_LEN];
};

enum rw_block_issuer_src {
	RW_ISSUER_INSERT = 1, /* task seen at block_rq_insert (closer to submitter) */
	RW_ISSUER_ISSUE  = 2, /* task seen at block_rq_issue (often a kworker / plug flusher) */
};

struct rw_sched_payload {
	__u64 delay_ns;
	__u32 kind;
	__u32 _pad;
};

struct rw_block_payload {
	__u64 latency_ns;
	__u64 sector;
	__u32 dev;        /* kernel dev_t: major << 20 | minor */
	__u32 nr_bytes;   /* bytes reported by block_rq_complete */
	__u32 op;         /* REQ_OP_* (cmd_flags & REQ_OP_MASK) */
	__u32 issuer_src; /* rw_block_issuer_src */
	__u32 error;
	__u32 _pad;
};

struct rw_tcp_payload {
	__u64 skaddr;      /* kernel socket pointer, used only as an ephemeral id */
	__u8  saddr[16];   /* IPv4 uses the first 4 bytes */
	__u8  daddr[16];
	__u16 sport;       /* host byte order */
	__u16 dport;       /* host byte order */
	__u8  family;      /* AF_INET=2, AF_INET6=10 */
	__u8  state;       /* TCP state at retransmit / old state on transition */
	__u8  newstate;    /* only for RW_EV_TCP_STATE */
	__u8  _pad;
};

/*
 * Fixed-size 104-byte record. Header fields describe the task the measurement
 * is attributed to; see docs/limitations.md for what that means per type.
 */
struct rw_event {
	__u64 ts_ns;          /* bpf_ktime_get_ns(): CLOCK_MONOTONIC */
	__u64 cgroup_id;      /* cgroup v2 id (kernfs node id), 0 if unknown */
	__u64 task_start_ns;  /* group leader start_time (monotonic ns) -> stable identity */
	__u32 type;           /* rw_event_type */
	__u32 cpu;
	__u32 pid;            /* tgid */
	__u32 tid;
	char  comm[RW_COMM_LEN];
	union {
		struct rw_sched_payload sched;
		struct rw_block_payload block;
		struct rw_tcp_payload   tcp;
	};
};

struct rw_config {
	__u64 sched_thresh_ns;  /* always emit sched events with delay >= this */
	__u64 block_thresh_ns;  /* always emit block events with latency >= this */
	__u32 sched_sample_n;   /* below threshold: emit 1/N (0 = never) */
	__u32 block_sample_n;
	__u32 tcp_state_sample_n; /* emit 1/N of TCP state transitions (0 = never, 1 = all) */
	__u32 enabled_mask;     /* bit per rw_source */
	__u32 focus_tgid;       /* 0 = no focus; else only emit sched/block events of this tgid */
	__u32 tcp_retx_sample_n; /* emit 1/N of retransmits (0/1 = all); raised by the overhead governor */
	__u64 focus_cgroup;     /* 0 = no focus; else only emit events of this cgroup */
	/* traced processes (requests come with OTel spans, see map `traced`):
	 * their run-queue waits >= traced_min_ns are emitted regardless of the
	 * thresholds, and their uninterruptible sleeps become RW_EV_IO_SLEEP. */
	__u32 traced_n;         /* entries in `traced`; 0 skips every lookup */
	__u32 traced_min_ns;
	__u32 traced_ring;      /* 1: traced waits go to `wrings`, not to the event ring buffer */
	/* 1: time run-queue waits with the scheduler's own rq clock
	 * (sched_clock) instead of bpf_ktime_get_ns(). bpf_ktime_get_ns() reads
	 * the clocksource; a slow one (acpi_pm, hpet: VMs without a usable TSC)
	 * costs microseconds per read, paid on every switch and wakeup. */
	__u32 sched_rqclock;
	/* Kernel history ring (object built with -DRW_KRING, kernel >= 5.12; see
	 * kr_begin in rewind.bpf.c). The plain object ignores these fields. */
	__u32 kr_on;    /* 1: events go to the kernel ring instead of the ring buffer */
	__u32 kr_full;  /* 1: record every measured event (thresholds/sampling bypassed) */
	__u32 kr_ncpu;  /* CPUs the ring is laid out for */
	__u32 kr_slots; /* records per CPU per bank, a power of two */
	/* In-kernel trigger (kernel ring only, see kt_hit): kt_count measurements
	 * at or over a threshold within kt_window_ns freeze the ring from inside
	 * the program that measured the last one, without waiting for the agent.
	 * The bank being written lives in kr_ctl, not here: the agent rewrites
	 * this struct whole and must not undo a switch the kernel made. */
	__u32 kt_on;
	__u32 kt_count;
	__u64 kt_sched_ns;  /* run-queue wait threshold; 0 = not a trigger source */
	__u64 kt_block_ns;  /* block I/O latency threshold; 0 = not a trigger source */
	__u64 kt_window_ns;
};

/* kr_ctl.latch: who froze the bank that is not being written */
enum rw_kr_latch {
	RW_KL_FREE   = 0, /* nobody: the in-kernel trigger is armed */
	RW_KL_KERNEL = 1, /* the in-kernel trigger fired */
	RW_KL_AGENT  = 2, /* the agent froze it (trigger it evaluated, manual, ...) */
};

/* Ring control, one entry, mmapped by the agent. Only the holder of the
 * latch writes bank; the agent takes the latch with a compare-and-swap on
 * the mapping, the kernel with one in kt_hit, so a swap by one can never be
 * undone by the other. fired_ns is written last by the kernel trigger. */
struct rw_kr_ctl {
	__u64 bank;      /* bank being written (0/1) */
	__u64 latch;     /* rw_kr_latch */
	__u64 fired_ns;  /* kernel trigger: bpf_ktime_get_ns() at the swap; 0 until done */
	__u64 value_ns;  /* the measurement that fired it */
	__u64 win_start; /* start of the current counting window */
	__u64 hits;      /* measurements at or over the threshold in the window */
	__u32 src;       /* rw_source of that measurement */
	__u32 cpu;
	__u32 tgid;
	__u32 tid;
	char  comm[RW_COMM_LEN];
};

/* reservation (head) and completion (done) counts of one CPU's sub-ring in
 * one bank. A record is complete once done has caught up with head. */
struct rw_kr_head {
	__u64 head;
	__u64 done;
	__u64 _pad[6]; /* one cache line per CPU: heads are hot in full recording */
};

struct rw_hist {
	__u64 slots[RW_HIST_SLOTS]; /* log2(microseconds) buckets */
};

#endif
