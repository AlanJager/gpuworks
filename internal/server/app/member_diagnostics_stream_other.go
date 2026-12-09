//go:build !linux || !dqlite

package app

import (
	"context"
	"io"

	"gpuworks.ai/gpuworks/internal/server/diagnostics"
)

// streamMemberBundle has no member to stream from on a server without the
// cluster runtime.
func (a *App) streamMemberBundle(context.Context, uint64, string) (io.ReadCloser, int64, error) {
	return nil, 0, ErrNotClusterMember
}

// bundleRouteMembers has no members on a server without the cluster
// runtime.
func (a *App) bundleRouteMembers(context.Context) ([]diagnostics.ClusterMember, error) {
	return nil, ErrNotClusterMember
}
