package store

import "gpuworks.ai/gpuworks/internal/storagerules"

// EffectiveMountOptions is what an agent passes to mount -o for the
// storage's options now, defaults included: the value a node's reported
// StorageNodeState.MountOptions is compared with (ADR 0116).
func (s *Storage) EffectiveMountOptions() (string, error) {
	return storagerules.EffectiveMountOptions(s.MountOptions)
}
