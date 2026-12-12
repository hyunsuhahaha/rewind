// SPDX-License-Identifier: GPL-2.0
/*
 * Validation probe (experiment G, not part of the agent):
 * can run-queue delay be derived from the kernel's own schedstat bookkeeping
 * at sched_switch alone, without a wakeup hook and without per-task state?
 *
 *   tls method : wakeup/preempt stamps bpf_ktime_get_ns() in task storage,
 *                switch computes now - stamp            (what the agent does)
 *   si  method : switch computes rq->clock - next->sched_info.last_queued
 *                (rq reached via next->se.cfs_rq->rq)
 *                (both scheduler clock; kernel resets last_queued in
 *                sched_info_arrive, which runs after this tracepoint)
 *
 * Program set "cmp" runs both on the same switches and records agreement.
 * Program "si_only" is the candidate production hot path, for cost measurement.
 */
#include "vmlinux.h"
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_tracing.h>
#include <bpf/bpf_core_read.h>

char LICENSE[] SEC("license") = "GPL";

#define TASK_RUNNING 0
#define NB 40

struct stamp {
	__u64 ts;
};

struct {
	__uint(type, BPF_MAP_TYPE_TASK_STORAGE);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, int);
	__type(value, struct stamp);
} tls SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 16384);
	__type(key, __u32);
	__type(value, __u64);
} lru SEC(".maps");

struct acc {
	__u64 switches;     /* next != idle */
	__u64 both;         /* both methods produced a delay */
	__u64 only_tls;     /* tls had a stamp, last_queued was 0 */
	__u64 only_si;      /* last_queued set, no tls stamp */
	__u64 neither;
	__u64 si_less;      /* si < tls - 10us : si missed part of the wait (e.g. migration) */
	__u64 si_more;      /* si > tls + 10us */
	__u64 agree;        /* |si - tls| <= 10us */
	__u64 sum_tls_ns;
	__u64 sum_si_ns;
	__u64 diff_log2[NB]; /* log2(|si - tls| ns) */
	__u64 tls_log2[NB];  /* log2(us) histograms of each method (both cases) */
	__u64 si_log2[NB];
	__u64 si_only_hist[NB]; /* si_only program histogram */
	__u64 si_only_n;
	/* lru (agent fallback) vs tls (agent default) on the same switches */
	__u64 lt_both, lt_agree_1us, lt_only_tls, lt_only_lru;
	__u64 lt_sum_absdiff_ns;
};

struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, struct acc);
} accs SEC(".maps");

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

static __always_inline __u32 slot_us(__u64 ns)
{
	__u64 us = ns / 1000;
	__u32 s = us ? log2_u64(us) + 1 : 0;
	return s < NB ? s : NB - 1;
}

static __always_inline void stamp(struct task_struct *p)
{
	if (!p->pid)
		return;
	struct stamp *s = bpf_task_storage_get(&tls, p, 0, BPF_LOCAL_STORAGE_GET_F_CREATE);
	__u64 now = bpf_ktime_get_ns();
	if (s)
		s->ts = now;
	__u32 tid = p->pid;
	bpf_map_update_elem(&lru, &tid, &now, BPF_ANY);
}

SEC("tp_btf/sched_wakeup")
int BPF_PROG(cmp_wakeup, struct task_struct *p)
{
	stamp(p);
	return 0;
}

SEC("tp_btf/sched_wakeup_new")
int BPF_PROG(cmp_wakeup_new, struct task_struct *p)
{
	stamp(p);
	return 0;
}

static __always_inline __u64 si_delay(struct task_struct *next, int *ok)
{
	__u64 lq = next->sched_info.last_queued;
	*ok = 0;
	if (!lq)
		return 0;
	/* this CPU's rq: next is being switched in here, so its sched entity's
	 * cfs_rq (set for every class on migration/enqueue) belongs to this rq.
	 * (cilium/ebpf v0.16 cannot resolve the per-cpu `runqueues` ksym.) */
	struct cfs_rq *cr = next->se.cfs_rq;
	if (!cr)
		return 0;
	struct rq *rq = cr->rq;
	if (!rq)
		return 0;
	__u64 clk = rq->clock;
	if (clk < lq)
		return 0;
	*ok = 1;
	return clk - lq;
}

SEC("tp_btf/sched_switch")
int BPF_PROG(cmp_switch, bool preempt, struct task_struct *prev, struct task_struct *next)
{
	if (prev->__state == TASK_RUNNING)
		stamp(prev);
	if (!next->pid)
		return 0;
	__u32 k = 0;
	struct acc *a = bpf_map_lookup_elem(&accs, &k);
	if (!a)
		return 0;
	a->switches++;

	__u64 now = bpf_ktime_get_ns();
	__u64 dt = 0;
	int have_tls = 0;
	struct stamp *s = bpf_task_storage_get(&tls, next, 0, 0);
	if (s && s->ts && now >= s->ts) {
		dt = now - s->ts;
		have_tls = 1;
		s->ts = 0;
	}
	__u32 ntid = next->pid;
	__u64 *ls = bpf_map_lookup_elem(&lru, &ntid);
	int have_lru = 0;
	__u64 dl = 0;
	if (ls && now >= *ls) {
		dl = now - *ls;
		have_lru = 1;
	}
	if (ls)
		bpf_map_delete_elem(&lru, &ntid);
	if (have_tls && have_lru) {
		a->lt_both++;
		__u64 d = dl > dt ? dl - dt : dt - dl;
		a->lt_sum_absdiff_ns += d;
		if (d <= 1000)
			a->lt_agree_1us++;
	} else if (have_tls) {
		a->lt_only_tls++;
	} else if (have_lru) {
		a->lt_only_lru++;
	}

	int have_si;
	__u64 ds = si_delay(next, &have_si);

	if (have_tls && have_si) {
		a->both++;
		a->sum_tls_ns += dt;
		a->sum_si_ns += ds;
		__u64 diff = ds > dt ? ds - dt : dt - ds;
		__u32 b = diff ? log2_u64(diff) : 0;
		if (b < NB)
			a->diff_log2[b]++;
		if (diff <= 10000)
			a->agree++;
		else if (ds < dt)
			a->si_less++;
		else
			a->si_more++;
		__u32 st = slot_us(dt), ss = slot_us(ds);
		a->tls_log2[st]++;
		a->si_log2[ss]++;
	} else if (have_tls) {
		a->only_tls++;
	} else if (have_si) {
		a->only_si++;
	} else {
		a->neither++;
	}
	return 0;
}

/* candidate production hot path: one hook, no per-task state */
SEC("tp_btf/sched_switch")
int BPF_PROG(si_only, bool preempt, struct task_struct *prev, struct task_struct *next)
{
	if (!next->pid)
		return 0;
	int ok;
	__u64 ds = si_delay(next, &ok);
	if (!ok)
		return 0;
	__u32 k = 0;
	struct acc *a = bpf_map_lookup_elem(&accs, &k);
	if (!a)
		return 0;
	a->si_only_n++;
	a->si_only_hist[slot_us(ds)]++;
	return 0;
}
