#!/bin/bash
# Experiment C — TCP packet loss on an isolated veth pair / network namespace.
# netem is applied ONLY to the dedicated veth (rwveth0), never a real interface.
EXP=c_tcp_loss
source "$(dirname "$0")/lib.sh"
WARMUP=${WARMUP:-40}
LOSS_S=${LOSS_S:-40}
LOSS=${LOSS:-8%}
NS=rwexp

cleanup_net() { ip netns del $NS 2>/dev/null; ip link del rwveth0 2>/dev/null; }
cleanup_net
CLEANUP_HOOKS+=("pkill -f 'rwbench tcp'" "cleanup_net")
ip netns add $NS
ip link add rwveth0 type veth peer name rwveth1
ip link set rwveth1 netns $NS
ip addr add 10.203.0.1/24 dev rwveth0 && ip link set rwveth0 up
ip netns exec $NS ip addr add 10.203.0.2/24 dev rwveth1
ip netns exec $NS ip link set rwveth1 up
ip netns exec $NS ip link set lo up

start_agent
TOTAL=$((WARMUP + LOSS_S + 20))
timeout $((TOTAL + 10)) ip netns exec $NS "$RWBENCH" tcpsink --listen 10.203.0.2:9500 --duration ${TOTAL}s &
sleep 1
timeout $((TOTAL + 10)) "$RWBENCH" tcpsend --connect 10.203.0.2:9500 --duration ${TOTAL}s > "$OUT/ground_truth_sender.json" &
log "traffic flowing without loss; warmup ${WARMUP}s"
sleep "$WARMUP"
T0=$(date +%s.%N)
log "inject: netem loss $LOSS delay 10ms on rwveth0 for ${LOSS_S}s"
tc qdisc add dev rwveth0 root netem loss "$LOSS" delay 10ms
R=$(wait_incident $((LOSS_S + 90)) "$T0") || { log "no incident persisted"; exit 1; }
log "incident: $R (id state detect_latency_s)"
sleep $((LOSS_S > 30 ? 5 : 1))
tc qdisc del dev rwveth0 root 2>/dev/null
wait_jobs
echo "{\"injected_at_unix\": $T0, \"injector\": \"tc netem loss $LOSS delay 10ms on rwveth0 (10.203.0.1 -> 10.203.0.2:9500)\", \"detect_latency_s\": ${R##* }, \"expected_category\": \"network\"}" > "$OUT/ground_truth.json"
scrape_metrics metrics.prom
collect_bundle "${R%% *}"
