//go:build linux && dqlite

package app

import (
	"context"
	"errors"

	"gpuworks.ai/gpuworks/internal/server/batch"
)

// batchFileReplicas is batch.Replicas on a member of a control-plane
// cluster: batch files are material copied by their digest (ADR 0120
// decision 1).
type batchFileReplicas struct{ a *App }

// batchReplicas is the batch service's Replicas: nil on a server that is not
// a cluster member.
func (a *App) batchReplicas(clustered bool) batch.Replicas {
	if !clustered {
		return nil
	}
	return batchFileReplicas{a: a}
}

// Hold copies the file to a majority of the members. A member data
// directory that was never enrolled has no other member: nothing to do.
func (r batchFileReplicas) Hold(ctx context.Context, digest, path string, size int64) error {
	bundle, ok := r.a.clusterMaterialBundle()
	if !ok {
		return nil
	}
	return holdMaterialOnMajority(ctx, r.a.cfg.DataDir, r.a.store, bundle, digest, path, size, r.a.log)
}

// Fetch brings the bytes from this member's own copy or from a member that
// holds them.
func (r batchFileReplicas) Fetch(ctx context.Context, digest string, size int64, path string) error {
	bundle, ok := r.a.clusterMaterialBundle()
	if !ok {
		return &batch.NotHeldError{}
	}
	err := fetchMaterialToPath(ctx, r.a.cfg.DataDir, r.a.store, bundle, digest, size, path)
	if errors.Is(err, errMaterialNotHeld) && r.a.log != nil {
		r.a.log.WarnContext(ctx, "batch file is held by no reachable member", "digest", digest, "err", err)
	}
	return batchFetchError(err)
}

// batchFetchError is a fetch's error as the batch service reads it: a fetch
// no reachable member answered is a *batch.NotHeldError counting the members
// tried, which the service answers with BATCH_FILE_MEMBER_UNAVAILABLE.
func batchFetchError(err error) error {
	if !errors.Is(err, errMaterialNotHeld) {
		return err
	}
	notHeld := &batch.NotHeldError{Err: err}
	var tried *materialNotHeldError
	if errors.As(err, &tried) {
		notHeld.Tried = len(tried.tried)
	}
	return notHeld
}
