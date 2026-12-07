package api

import (
	"context"
	"errors"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Deleting a model's files removes its directory only when the directory is
// that model's alone. A directory GPUWorks wrote - a download, a copy, a
// cache - is. A directory an operator registered or imported is when it still
// inspects as one complete model: a forced registration may have taken a
// parent directory that holds other models, and removing it would take them
// along. Such a directory is unregistered and its files are kept.

// operatorDirectory reports whether file is a directory an operator chose,
// registered or imported, that is still on disk.
func operatorDirectory(file *store.ModelFile) bool {
	return (file.Acquisition == proto.ModelAcquireRegistered || file.Acquisition == proto.ModelAcquireImported) && file.State != proto.MFAbsent
}

// holdsOneModel reports whether dir on nodeUUID still inspects as one
// complete model; storageID, when not 0, names the storage mount dir lies
// under. An agent without the inspection never admitted a forced
// registration, so its directories are removed as before.
func (a *apiHandlers) holdsOneModel(ctx context.Context, nodeUUID, dir string, storageID uint) (bool, error) {
	in, err := a.inspectModelDir(ctx, nodeUUID, dir, storageID)
	if errors.Is(err, proto.ErrRPCUnknownMethod) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return in.Complete(), nil
}
