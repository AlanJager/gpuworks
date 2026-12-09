//go:build !linux || !dqlite

package app

import "gpuworks.ai/gpuworks/internal/server/batch"

// batchReplicas is nil on a server without the cluster runtime: every batch
// file is on its own disk.
func (a *App) batchReplicas(bool) batch.Replicas { return nil }
