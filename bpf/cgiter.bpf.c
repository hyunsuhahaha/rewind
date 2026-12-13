// SPDX-License-Identifier: GPL-2.0
/*
 * REWIND cgroup state: one BPF cgroup iterator walk instead of opening
 * 4-10 control files per cgroup (experiment K2: file reads cost ~26-120 us
 * per cgroup, 30-140 ms on a node with 1,100 cgroups).
 *
 * Reads the same kernel counters the cgroup files print:
 *   cpu.stat       nr_periods / nr_throttled / throttled_usec  <- task_group.cfs_bandwidth
 *   memory.events  max / oom / oom_kill                         <- mem_cgroup.memory_events[]
 *   memory.current                                              <- mem_cgroup.memory.usage
 *   pids.current / pids.max                                     <- pids_cgroup.counter / limit
 *   {cpu,memory,io}.pressure "some total"                       <- psi_group.total[PSI_AVGS][]
 * PSI totals here are as of the last PSI aggregation (<= 2 s old); reading
 * the .pressure file forces an aggregation, the iterator does not.
 *
 * Records go to an array map, not the seq_file: the cgroup iterator cannot
 * resume a walk across read() calls (it drops cgroup_mutex and returns
 * EOPNOTSUPP), and the 32 KiB seq buffer holds only ~128 records. Writing
 * nothing to the seq_file keeps the whole walk inside one read(); userspace
 * then fetches the records with one batch lookup. Names are resolved in
 * userspace from the cgroup id (= the cgroup directory's inode).
 */
#include "vmlinux.h"
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_core_read.h>

char LICENSE[] SEC("license") = "GPL";

#ifndef container_of
#define container_of(ptr, type, member) ((type *)((void *)(ptr) - __builtin_offsetof(type, member)))
#endif

/* keep in sync with internal/snapshot/cgiter.go */
struct cg_rec {
	__u64 id;
	__u64 parent_id;
	__u32 level;
	__u32 flags; /* bit0 cpu, bit1 memory, bit2 pids, bit3 psi */
	__u64 nr_periods;
	__u64 nr_throttled;
	__u64 throttled_ns;
	__u64 mem_usage_pages;
	__u64 mem_max_events;
	__u64 mem_high_events;
	__u64 oom;
	__u64 oom_kill;
	__u64 pids_current;
	__u64 pids_limit;
	__u64 psi_cpu_some_ns;
	__u64 psi_mem_some_ns;
	__u64 psi_io_some_ns;
};

#define MAX_CGROUPS 16384

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, MAX_CGROUPS);
	__type(key, __u32);
	__type(value, struct cg_rec);
} cg_out SEC(".maps");

/* [0] records written this walk (userspace zeroes it), [1] cgroups that did not fit */
struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, 2);
	__type(key, __u32);
	__type(value, __u32);
} cg_count SEC(".maps");

SEC("iter/cgroup")
int dump_cgroup(struct bpf_iter__cgroup *ctx)
{
	struct cgroup *cgrp = ctx->cgroup;
	__u32 zero = 0, one = 1;
	if (!cgrp)
		return 0;
	__u32 *n = bpf_map_lookup_elem(&cg_count, &zero);
	if (!n)
		return 0;
	__u32 idx = *n;
	struct cg_rec *r = bpf_map_lookup_elem(&cg_out, &idx);
	if (!r) { /* table full: count it, never drop silently */
		__u32 *over = bpf_map_lookup_elem(&cg_count, &one);
		if (over)
			*over += 1;
		return 0;
	}
	*n = idx + 1;
	__builtin_memset(r, 0, sizeof(*r));

	r->id = BPF_CORE_READ(cgrp, kn, id);
	/* parent_id is reserved, not consumed by userspace. Do not read kernfs'
	 * private parent link: it was renamed to __parent in newer kernels and
	 * made an otherwise usable iterator fail CO-RE relocation entirely. */
	r->level = BPF_CORE_READ(cgrp, level);

	struct cgroup_subsys_state *css;

	css = BPF_CORE_READ(cgrp, subsys[cpu_cgrp_id]);
	if (css) {
		struct task_group *tg = container_of(css, struct task_group, css);
		r->nr_periods = BPF_CORE_READ(tg, cfs_bandwidth.nr_periods);
		r->nr_throttled = BPF_CORE_READ(tg, cfs_bandwidth.nr_throttled);
		r->throttled_ns = BPF_CORE_READ(tg, cfs_bandwidth.throttled_time);
		r->flags |= 1;
	}
	css = BPF_CORE_READ(cgrp, subsys[memory_cgrp_id]);
	if (css) {
		struct mem_cgroup *mc = container_of(css, struct mem_cgroup, css);
		r->mem_usage_pages = BPF_CORE_READ(mc, memory.usage.counter);
		r->mem_high_events = BPF_CORE_READ(mc, memory_events[MEMCG_HIGH].counter);
		r->mem_max_events = BPF_CORE_READ(mc, memory_events[MEMCG_MAX].counter);
		r->oom = BPF_CORE_READ(mc, memory_events[MEMCG_OOM].counter);
		r->oom_kill = BPF_CORE_READ(mc, memory_events[MEMCG_OOM_KILL].counter);
		r->flags |= 2;
	}
	css = BPF_CORE_READ(cgrp, subsys[pids_cgrp_id]);
	if (css) {
		struct pids_cgroup *pc = container_of(css, struct pids_cgroup, css);
		r->pids_current = BPF_CORE_READ(pc, counter.counter);
		r->pids_limit = BPF_CORE_READ(pc, limit.counter);
		r->flags |= 4;
	}
	struct psi_group *psi = BPF_CORE_READ(cgrp, psi);
	if (psi) {
		/* total[PSI_AVGS][state], flattened [2][6] */
		r->psi_io_some_ns = BPF_CORE_READ(psi, total[PSI_IO_SOME]);
		r->psi_mem_some_ns = BPF_CORE_READ(psi, total[PSI_MEM_SOME]);
		r->psi_cpu_some_ns = BPF_CORE_READ(psi, total[PSI_CPU_SOME]);
		r->flags |= 8;
	}
	return 0;
}
