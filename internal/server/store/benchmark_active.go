package store

import (
	"cmp"
	"slices"
)

// activeBenchmarkStates are the states of a run not yet finished.
var activeBenchmarkStates = []string{"pending", "running"}

// ActiveBenchmarkRun is what deciding whether a new run contends with a run
// not yet finished needs of it.
type ActiveBenchmarkRun struct {
	ID           uint
	Name         string
	LoadOrigin   string
	TargetKind   string
	DeploymentID uint
	// TargetNodeID is the node hosting the run's managed target leader: the
	// instance the run pinned at creation, or, when that instance is gone or
	// none was pinned, the deployment's newest rank 0 instance. Zero for an
	// external target, a deployment with no such instance left, or a run
	// with no deployment.
	TargetNodeID uint
}

// ActiveBenchmarkRuns lists the runs not yet finished, newest first, with the
// node each one's target runs on. It reads the active runs over the state
// index and their instances in at most two batched reads, so its cost follows
// the number of active runs, never the history of finished ones.
func (s *Store) ActiveBenchmarkRuns() ([]ActiveBenchmarkRun, error) {
	var rows []BenchmarkRun
	// No ORDER BY: SQLite would rather walk the whole table by primary key
	// than sort the few rows the state index finds. They are sorted below.
	if err := s.reader().Model(&BenchmarkRun{}).
		Select("id", "name", "load_origin", "target_kind", "deployment_id", "instance_uuid").
		Where("state IN ?", activeBenchmarkStates).Find(&rows).Error; err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b BenchmarkRun) int { return cmp.Compare(b.ID, a.ID) })
	out := make([]ActiveBenchmarkRun, len(rows))
	var pinned []string
	for i, run := range rows {
		out[i] = ActiveBenchmarkRun{ID: run.ID, Name: run.Name, LoadOrigin: run.LoadOrigin, TargetKind: run.TargetKind, DeploymentID: run.DeploymentID}
		if managedBenchmarkTarget(run) && run.InstanceUUID != "" {
			pinned = append(pinned, run.InstanceUUID)
		}
	}
	nodeOfInstance, err := s.instanceNodes(pinned)
	if err != nil {
		return nil, err
	}
	var leaderless []uint
	for i, run := range rows {
		if !managedBenchmarkTarget(run) {
			continue
		}
		if node, ok := nodeOfInstance[run.InstanceUUID]; ok {
			out[i].TargetNodeID = node
			continue
		}
		leaderless = append(leaderless, run.DeploymentID)
	}
	nodeOfLeader, err := s.deploymentLeaderNodes(leaderless)
	if err != nil {
		return nil, err
	}
	for i, run := range rows {
		if out[i].TargetNodeID == 0 && managedBenchmarkTarget(run) {
			out[i].TargetNodeID = nodeOfLeader[run.DeploymentID]
		}
	}
	return out, nil
}

// managedBenchmarkTarget reports whether run measures a deployment of this
// platform, whose instances run on a node.
func managedBenchmarkTarget(run BenchmarkRun) bool {
	return run.TargetKind == "instance" && run.DeploymentID != 0
}

// instanceNodes maps each named instance that still exists to its node.
func (s *Store) instanceNodes(uuids []string) (map[string]uint, error) {
	out := map[string]uint{}
	if len(uuids) == 0 {
		return out, nil
	}
	var rows []Instance
	if err := s.reader().Model(&Instance{}).Select("uuid", "node_id").
		Where("uuid IN ?", slices.Compact(slices.Sorted(slices.Values(uuids)))).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.UUID] = row.NodeID
	}
	return out, nil
}

// deploymentLeaderNodes maps each deployment to the node of its newest rank 0
// instance; a deployment without one is absent.
func (s *Store) deploymentLeaderNodes(ids []uint) (map[uint]uint, error) {
	out := map[uint]uint{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []Instance
	if err := s.reader().Model(&Instance{}).Select("id", "deployment_id", "node_id").
		Where("deployment_id IN ? AND node_rank = 0", slices.Compact(slices.Sorted(slices.Values(ids)))).Find(&rows).Error; err != nil {
		return nil, err
	}
	newest := map[uint]uint{}
	for _, row := range rows {
		if row.ID > newest[row.DeploymentID] {
			newest[row.DeploymentID] = row.ID
			out[row.DeploymentID] = row.NodeID
		}
	}
	return out, nil
}
