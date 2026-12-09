//go:build linux && dqlite

package app

import (
	"context"
	"errors"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// clusterMaterialHolder is memberdata.Holder on a member of a control-plane
// cluster: material is copied by its digest to a majority of the members and
// fetched from a member that holds it (ADR 0095, ADR 0115, ADR 0120 decision
// 1). Business code reaches it only through memberdata.Materials.
type clusterMaterialHolder struct {
	a *App
	// bundle is this member's enrollment identity when the caller has it
	// already; nil reads it at each call.
	bundle *enrollmentBundle
}

// materialHolder is the holder behind the server's memberdata.Materials: nil
// on a server that is not a cluster member.
func (a *App) materialHolder(clustered bool) memberdata.Holder {
	if !clustered {
		return nil
	}
	return clusterMaterialHolder{a: a}
}

func (h clusterMaterialHolder) enrollment() (*enrollmentBundle, bool) {
	if h.bundle != nil {
		return h.bundle, true
	}
	return h.a.clusterMaterialBundle()
}

// Hold copies the file to a majority of the members. A member data
// directory that was never enrolled has no other member: nothing to do.
func (h clusterMaterialHolder) Hold(ctx context.Context, digest, path string, size int64) error {
	bundle, ok := h.enrollment()
	if !ok {
		return nil
	}
	return holdMaterialOnMajority(ctx, h.a.cfg.DataDir, h.a.store, bundle, digest, path, size, h.a.log)
}

// Fetch brings the bytes from this member's own copy or from a member that
// holds them.
func (h clusterMaterialHolder) Fetch(ctx context.Context, digest string, size int64, path string) error {
	bundle, ok := h.enrollment()
	if !ok {
		return &memberdata.NotHeldError{}
	}
	err := fetchMaterialToPath(ctx, h.a.cfg.DataDir, h.a.store, bundle, digest, size, path)
	if errors.Is(err, errMaterialNotHeld) && h.a.log != nil {
		h.a.log.WarnContext(ctx, "material is held by no reachable member", "digest", digest, "err", err)
	}
	return materialFetchError(err)
}

// materialFetchError is a fetch's error as memberdata reports it: a fetch no
// reachable member answered is a *memberdata.NotHeldError counting the
// members tried, which the batch service answers with
// BATCH_FILE_MEMBER_UNAVAILABLE.
func materialFetchError(err error) error {
	if !errors.Is(err, errMaterialNotHeld) {
		return err
	}
	notHeld := &memberdata.NotHeldError{Err: err}
	var tried *materialNotHeldError
	if errors.As(err, &tried) {
		notHeld.Tried = len(tried.tried)
	}
	return notHeld
}
