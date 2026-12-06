package planning

import (
	"fmt"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// L1MemoryLimitRefusal is why an L1 sleep of the named instances may not
// proceed under their container memory limits, nil when it may (ADR 0121
// decision 11). An L1 sleep moves an instance's share of the weights into
// its engine's host memory, which its memory cgroup charges, on top of the
// CPU KV tier the engine already holds there and the engine process's own
// host memory; above the limit the kernel kills the engine. weightBytes and
// tierBytes are the deployment's, and each rank of a multi-node replica holds
// its own share of both; processBytes is each rank's own
// (deploy.EngineProcessHostBytes, 0 while no engine profile states it). An instance
// launched without a memory limit, already asleep, filling no replica, or
// already holding the host buffer of an earlier L1 sleep is not refused.
// node names an instance's node in the refusal.
func L1MemoryLimitRefusal(weightBytes, tierBytes, processBytes int64, named []store.Instance, node func(*store.Instance) string) *SleepRefusal {
	if weightBytes <= 0 {
		return nil
	}
	for i := range named {
		in := &named[i]
		if in.SleepLevel > 0 || !proto.InstanceFillsReplica(in.State) || in.L1HostBufferHeld {
			continue
		}
		limit := in.MemoryLimit()
		if limit <= 0 {
			continue
		}
		need := deploy.L1SleepHostNeedBytes(weightBytes, tierBytes, processBytes, in.NNodes)
		if need > limit {
			return &SleepRefusal{Code: messages.ErrorSleepMemoryLimitInsufficient, Params: map[string]any{
				"node":      node(in),
				"limit_gib": fmt.Sprintf("%.1f", float64(limit)/(1<<30)),
				"need_gib":  fmt.Sprintf("%.1f", float64(need)/(1<<30)),
			}}
		}
	}
	return nil
}
