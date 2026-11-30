package store

// DeploymentOnNode says a deployment serves on a node: it has an instance
// there in any state (a single-node replica, a rank of a multi-node group, a
// PD role unit), or names the node as its own (Deployment.NodeID) or as one
// its replica units or ranks are placed on (Deployment.NodeIDs), with or
// without an instance yet.
type DeploymentOnNode struct {
	DeploymentID uint
	NodeUUID     string
}

// DeploymentsOnNodes is every deployment that serves on one of the nodes,
// once per node. It reads in bulk, never per node: the nodes asked about over
// their uuid index, their instances and the deployments whose own node they
// are over the node indexes, and the deployments' stored node lists, which
// are JSON and so read for every deployment that has one and decoded here
// (Deployment.StoredNodeIDs; a list that does not decode names no node).
// Nodes not asked about are not returned.
func (s *Store) DeploymentsOnNodes(uuids []string) ([]DeploymentOnNode, error) {
	if len(uuids) == 0 {
		return nil, nil
	}
	db := s.reader()
	var nodes []Node
	if err := db.Select("id", "uuid").Where("uuid IN ?", uuids).Find(&nodes).Error; err != nil {
		return nil, err
	}
	if len(nodes) == 0 {
		return nil, nil
	}
	byID := make(map[uint]string, len(nodes))
	ids := make([]uint, 0, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n.UUID
		ids = append(ids, n.ID)
	}
	seen := map[DeploymentOnNode]bool{}
	var out []DeploymentOnNode
	add := func(deployment, node uint) {
		uuid, ok := byID[node]
		if !ok {
			return
		}
		pair := DeploymentOnNode{DeploymentID: deployment, NodeUUID: uuid}
		if !seen[pair] {
			seen[pair] = true
			out = append(out, pair)
		}
	}
	var placed []struct{ DeploymentID, NodeID uint }
	if err := db.Raw(`SELECT deployment_id, node_id FROM instances WHERE node_id IN @ids
UNION SELECT id, node_id FROM deployments WHERE node_id IN @ids`, map[string]any{"ids": ids}).Scan(&placed).Error; err != nil {
		return nil, err
	}
	for _, p := range placed {
		add(p.DeploymentID, p.NodeID)
	}
	var listed []Deployment
	if err := db.Select("id", "node_ids").Where("node_ids IS NOT NULL AND node_ids <> '' AND node_ids <> '[]'").Find(&listed).Error; err != nil {
		return nil, err
	}
	for _, d := range listed {
		stored, err := d.StoredNodeIDs()
		if err != nil {
			continue
		}
		for _, node := range stored {
			add(d.ID, node)
		}
	}
	return out, nil
}
