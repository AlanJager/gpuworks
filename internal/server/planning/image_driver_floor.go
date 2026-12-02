package planning

import (
	"errors"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ImageFloorReads is what LoadImageDriverFloor reads: the catalog row of one
// image reference, and its series when the row leaves the framework to it.
// *store.Store satisfies it.
type ImageFloorReads interface {
	ImageByRef(ref string) (*store.Image, error)
	GetImageSeries(id uint) (*store.ImageSeries, error)
}

// LoadImageDriverFloor is the driver floor the catalog states for image (ADR
// 0019, 2026-12-02 amendment), nil when the image is not in the catalog or
// states none. It reads the one row and its series.
func LoadImageDriverFloor(st ImageFloorReads, image string) (*deploy.DriverFloor, error) {
	image = strings.TrimSpace(image)
	if image == "" {
		return nil, nil
	}
	row, err := st.ImageByRef(image)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The series' framework wins over the row's, as imagecatalog.Candidates
	// reads it, so the placement and the create judge one image alike.
	framework := row.Framework
	if row.SeriesID != 0 {
		if series, seriesErr := st.GetImageSeries(row.SeriesID); seriesErr == nil {
			framework = series.Framework
		} else if !errors.Is(seriesErr, store.ErrNotFound) {
			return nil, seriesErr
		}
	}
	floor, ok := deploy.DriverFloorOf(deploy.ImageCandidate{Framework: framework, FrameworkVersion: row.FrameworkVersion, ImageRef: row.ImageRef, Source: row.Source})
	if !ok {
		return nil, nil
	}
	return &floor, nil
}

// DriverFloorRefusal is why node cannot run the image floor belongs to: its
// NVIDIA driver is proven below the floor. Nil when there is no floor, the
// node is not proven to run CUDA, or its driver is unknown. The node is named
// as the timeline names nodes: its display name, and its UUID under
// store.EventParamNodeUUIDs.
func DriverFloorRefusal(floor *deploy.DriverFloor, node *store.Node) *scheduler.Reason {
	if floor == nil || node == nil || !floor.Short(node.GPUVendor, node.Framework, node.GPUDriver) {
		return nil
	}
	params := floor.Params(node.GPUDriver)
	params["node"] = node.DisplayName()
	params[store.EventParamNodeUUIDs] = []string{node.UUID}
	return &scheduler.Reason{Code: scheduler.ReasonImageDriverTooOld, Params: params}
}
