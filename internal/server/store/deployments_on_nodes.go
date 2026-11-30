package store

// DeploymentOnNode says a deployment has an instance on a node: a
// single-node replica, a rank of a multi-node group or a PD role unit, in any
// state.
type DeploymentOnNode struct {
	DeploymentID uint
	NodeUUID     string
}

// DeploymentsOnNodes is every deployment with an instance on one of the
// nodes, once per node, in one query over the instances' node index. Nodes
// not asked about are not read.
func (s *Store) DeploymentsOnNodes(uuids []string) ([]DeploymentOnNode, error) {
	if len(uuids) == 0 {
		return nil, nil
	}
	var out []DeploymentOnNode
	err := s.reader().Table("instances").
		Select("DISTINCT instances.deployment_id AS deployment_id, nodes.uuid AS node_uuid").
		Joins("JOIN nodes ON nodes.id = instances.node_id").
		Where("nodes.uuid IN ?", uuids).
		Scan(&out).Error
	return out, err
}
