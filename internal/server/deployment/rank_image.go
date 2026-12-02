package deployment

import (
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// rankImage resolves the runtime image a launch runs on one node: the catalog
// resolution of the requested (or template) image against that node's hardware.
// Evaluate shows it, create preflights and persists it, so every stage judges
// the image the launch will actually use rather than the request's raw field.
func (s *Service) rankImage(engine string, selection templateSelection, requested string, node *store.Node) deploy.ImageResolution {
	target := deploymentImageTarget(engine, "", node)
	target.Override = requested
	target.TrustedOverride = templateOwnsImage(selection, requested)
	return imagecatalog.Resolve(s.d.Store, target)
}

// admitImagePlatforms checks every concrete rank before downloads or model
// registration can start. An automatic deployment without a node waits until
// its placement is known.
func (s *Service) admitImagePlatforms(engine string, selection templateSelection, requested string, nodes []*store.Node) error {
	for _, node := range nodes {
		if node == nil {
			continue
		}
		resolution := s.rankImage(engine, selection, requested, node)
		if resolution.Blocking {
			code := messages.ErrorAcquisitionImageRequired
			params := map[string]any{"image": resolution.Image}
			if len(resolution.Warnings) > 0 {
				code = resolution.Warnings[0].Code
				for key, value := range resolution.Warnings[0].Params {
					params[key] = value
				}
			}
			params["node"] = node.UUID
			return messages.NewProductError(code, "the runtime image is incompatible with the target node", params)
		}
	}
	return nil
}

// AdmitEditedImage judges an edit that changes the image a deployment runs or
// the nodes it is pinned to as a create judges them (admitImagePlatforms): on
// every node the edited request names - its node, its ranks' nodes, its PD
// units' nodes. A deployment placed automatically names none; where it lands
// is judged by the placement (planning.DriverFloorRefusal).
func (s *Service) AdmitEditedImage(engine, image string, req *dto.DeployRequest) error {
	uuids := append([]string(nil), pinnedNodeUUIDs(req)...)
	if pd := placementPD(req); pd != nil {
		if mode, ok := pdmode.Lookup(pd.Mode); ok {
			uuids = append(uuids, pd.NodeUUIDs(mode)...)
		}
	}
	if len(uuids) == 0 {
		return nil
	}
	rows, err := s.d.Store.NodesByUUID(uuids)
	if err != nil {
		return err
	}
	nodes := make([]*store.Node, 0, len(rows))
	for i := range rows {
		nodes = append(nodes, &rows[i])
	}
	if err := s.admitImagePlatforms(engine, templateSelection{}, image, nodes); err != nil {
		return invalid(err)
	}
	return nil
}
