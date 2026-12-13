// SPDX-License-Identifier: GPL-2.0
/*
 * REWIND state keyframes: BPF iterators over tasks and TCP sockets.
 *
 * One read() of the iterator fd walks every task / socket inside the kernel
 * and streams fixed-size binary records with bpf_seq_write. Compared with
 * walking /proc (one open+read+close per process, text formatting and
 * parsing), this replaces O(processes) syscalls with a handful of reads.
 * Chosen over procfs/sock_diag by experiment H (docs/state-snapshot.md).
 *
 * No payload, no socket buffers, no credentials: only the scheduler / socket
 * metadata that `ps` and `ss -ti` already expose.
 */
#include "vmlinux.h"
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_tracing.h>
#include <bpf/bpf_core_read.h>

char LICENSE[] SEC("license") = "GPL";

#define AF_INET 2
#define AF_INET6 10
#define TCP_TIME_WAIT 6
#define TCP_LISTEN 10
#define TCP_NEW_SYN_RECV 12

/* keep in sync with internal/snapshot/records.go */
struct task_rec {
	__u32 tid;
	__u32 tgid;
	__u32 ppid;
	__u32 state;      /* task->__state */
	__u32 exit_state;
	__u32 nr_threads; /* leader only */
	__u64 sum_exec_ns;
	__u64 start_ns;   /* boot-based; with tgid it identifies a process across pid reuse */
	__u64 rss_pages;  /* leader only: file + anon + shmem (same counters as /proc) */
	__u64 cgroup_id;
	__u64 nvcsw;
	__u64 nivcsw;
	char comm[16];
	__u32 ns_tid;     /* ids in the task's innermost pid namespace (what its /proc shows) */
	__u32 ns_tgid;
	/* leader only: file descriptors. next_fd is the lowest fd that may be
	 * free - allocation starts there, so next_fd >= RLIMIT_NOFILE is exactly
	 * the EMFILE condition, without walking the open_fds bitmap. */
	__u32 next_fd;
	__u32 max_fds;    /* allocated fd table size */
	__u64 nofile_cur; /* RLIMIT_NOFILE soft limit */
	/* network namespace (inode number, as /proc/<pid>/ns/net): sockets and
	 * /proc/net counters are per netns, so the agent walks each one */
	__u32 net_ns;
	__u32 _pad;
};

struct tcp_rec {
	__u64 sk;         /* socket address: joins keyframes with tcp_state events */
	__u8 saddr[16];
	__u8 daddr[16];
	__u16 sport;      /* host order */
	__u16 dport;      /* host order */
	__u8 family;
	__u8 state;
	__u8 full;        /* 1 = full tcp_sock (queues/rtt valid) */
	__u8 _pad;
	__u32 snd_q;      /* LISTEN: max backlog; else write_seq - snd_una */
	__u32 rcv_q;      /* LISTEN: accept backlog; else rcv_nxt - copied_seq */
	__u32 srtt_us;
	__u32 total_retrans;
	__u32 snd_cwnd;
	__u32 uid;
	__u32 _pad2;
};

/* zero-initialised scratch, avoids a large stack frame and uninit bytes */
struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, struct task_rec);
} task_scratch SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, struct tcp_rec);
} tcp_scratch SEC(".maps");

static __always_inline __u32 ns_nr(struct task_struct *t)
{
	struct pid *p = BPF_CORE_READ(t, thread_pid);
	if (!p)
		return 0;
	unsigned int level = BPF_CORE_READ(p, level);
	if (level > 31)
		return 0;
	struct upid up = {};
	bpf_probe_read_kernel(&up, sizeof(up), &p->numbers[level]);
	return up.nr;
}

SEC("iter/task")
int snap_task(struct bpf_iter__task *ctx)
{
	struct seq_file *seq = ctx->meta->seq;
	struct task_struct *t = ctx->task;
	__u32 z = 0;
	if (!t)
		return 0;
	struct task_rec *r = bpf_map_lookup_elem(&task_scratch, &z);
	if (!r)
		return 0;
	__builtin_memset(r, 0, sizeof(*r));
	r->tid = t->pid;
	r->tgid = t->tgid;
	r->ppid = BPF_CORE_READ(t, real_parent, tgid);
	r->state = t->__state;
	r->exit_state = t->exit_state;
	r->sum_exec_ns = t->se.sum_exec_runtime;
	r->start_ns = t->start_time;
	r->nvcsw = t->nvcsw;
	r->nivcsw = t->nivcsw;
	r->cgroup_id = BPF_CORE_READ(t, cgroups, dfl_cgrp, kn, id);
	bpf_probe_read_kernel_str(r->comm, sizeof(r->comm), t->comm);
	r->ns_tid = ns_nr(t);
	r->ns_tgid = ns_nr(BPF_CORE_READ(t, group_leader));
	if (t->pid == t->tgid) {
		r->nr_threads = BPF_CORE_READ(t, signal, nr_threads);
		struct mm_struct *mm = t->mm;
		if (mm) {
			/* MM_FILEPAGES=0, MM_ANONPAGES=1, MM_SHMEMPAGES=3 */
			__s64 f = BPF_CORE_READ(mm, rss_stat[0].count);
			__s64 a = BPF_CORE_READ(mm, rss_stat[1].count);
			__s64 s = BPF_CORE_READ(mm, rss_stat[3].count);
			__s64 tot = (f > 0 ? f : 0) + (a > 0 ? a : 0) + (s > 0 ? s : 0);
			r->rss_pages = tot;
		}
		struct files_struct *files = t->files;
		if (files) {
			r->next_fd = BPF_CORE_READ(files, next_fd);
			r->max_fds = BPF_CORE_READ(files, fdt, max_fds);
		}
		r->nofile_cur = BPF_CORE_READ(t, signal, rlim[7].rlim_cur); /* RLIMIT_NOFILE */
		r->net_ns = BPF_CORE_READ(t, nsproxy, net_ns, ns.inum); /* 0 once exiting (nsproxy NULL) */
	}
	bpf_seq_write(seq, r, sizeof(*r));
	return 0;
}

SEC("iter/tcp")
int snap_tcp(struct bpf_iter__tcp *ctx)
{
	struct seq_file *seq = ctx->meta->seq;
	struct sock_common *skc = ctx->sk_common;
	__u32 z = 0;
	if (!skc)
		return 0;
	struct tcp_rec *r = bpf_map_lookup_elem(&tcp_scratch, &z);
	if (!r)
		return 0;
	__builtin_memset(r, 0, sizeof(*r));
	r->sk = (__u64)skc;
	r->family = skc->skc_family;
	r->state = skc->skc_state;
	r->sport = skc->skc_num;
	r->dport = __builtin_bswap16(skc->skc_dport);
	r->uid = ctx->uid;
	if (r->family == AF_INET) {
		__builtin_memcpy(r->saddr, &skc->skc_rcv_saddr, 4);
		__builtin_memcpy(r->daddr, &skc->skc_daddr, 4);
	} else if (r->family == AF_INET6) {
		BPF_CORE_READ_INTO(&r->saddr, skc, skc_v6_rcv_saddr.in6_u.u6_addr8);
		BPF_CORE_READ_INTO(&r->daddr, skc, skc_v6_daddr.in6_u.u6_addr8);
	}
	if (r->state != TCP_TIME_WAIT && r->state != TCP_NEW_SYN_RECV) {
		struct tcp_sock *tp = bpf_skc_to_tcp_sock(skc);
		if (tp) {
			r->full = 1;
			if (r->state == TCP_LISTEN) {
				r->rcv_q = tp->inet_conn.icsk_inet.sk.sk_ack_backlog;
				r->snd_q = tp->inet_conn.icsk_inet.sk.sk_max_ack_backlog;
			} else {
				r->snd_q = tp->write_seq - tp->snd_una;
				__u32 rq = tp->rcv_nxt - tp->copied_seq;
				r->rcv_q = (__s32)rq < 0 ? 0 : rq;
			}
			r->srtt_us = tp->srtt_us >> 3;
			r->total_retrans = tp->total_retrans;
			r->snd_cwnd = tp->snd_cwnd;
		}
	}
	bpf_seq_write(seq, r, sizeof(*r));
	return 0;
}
