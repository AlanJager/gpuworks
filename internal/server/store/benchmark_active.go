package store

import (
	"cmp"
	"slices"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/benchqueue"
)

// activeBenchmarkStates are the states of a run admitted and not yet
// finished: it holds its load origin, deployment and node.
var activeBenchmarkStates = []string{"pending", "running"}

// openBenchmarkStates are the states of a run not yet finished, queued ones
// included (ADR 0124).
var openBenchmarkStates = []string{"queued", "pending", "running"}

// ActiveBenchmarkRun is what deciding whether a run contends with a run not
// yet finished needs of it.
type ActiveBenchmarkRun struct {
	ID           uint
	Name         string
	State        string
	LoadOrigin   string
	TargetKind   string
	DeploymentID uint
	InstanceUUID string
	// TargetNodeID is the node hosting the run's managed target leader: the
	// instance the run pinned at creation, or, when that instance is gone or
	// none was pinned, the deployment's newest rank 0 instance. Zero for an
	// external target, a deployment with no such instance left, or a run
	// with no deployment.
	TargetNodeID uint
	CreatedAt    time.Time
}

// QueueRun is the run as the queue rule sees it: only a managed target names
// a deployment.
func (r ActiveBenchmarkRun) QueueRun() benchqueue.Run {
	out := benchqueue.Run{ID: r.ID, Name: r.Name, Queued: r.State == "queued", LoadOrigin: r.LoadOrigin, TargetNodeID: r.TargetNodeID}
	if r.TargetKind == "instance" {
		out.DeploymentID = r.DeploymentID
	}
	return out
}

// ActiveBenchmarkRuns lists the runs not yet finished, queued ones included,
// newest first, with the node each one's target runs on. It reads them over
// the state index and their instances in at most two batched reads, so its
// cost follows the number of open runs, never the history of finished ones.
func (s *Store) ActiveBenchmarkRuns() ([]ActiveBenchmarkRun, error) {
	return openBenchmarkRuns(s.reader())
}

// BenchmarkQueue places every queued run (ADR 0124 decision 3), for the read
// model: where each stands and who holds it back.
func (s *Store) BenchmarkQueue() (*benchqueue.Queue, error) {
	runs, err := s.ActiveBenchmarkRuns()
	if err != nil {
		return nil, err
	}
	return benchqueue.Evaluate(queueRuns(runs)), nil
}

func queueRuns(runs []ActiveBenchmarkRun) []benchqueue.Run {
	out := make([]benchqueue.Run, len(runs))
	for i, run := range runs {
		out[i] = run.QueueRun()
	}
	return out
}

// openBenchmarkRuns reads the open runs through db: the reader for a read
// model, the write transaction for a decision.
func openBenchmarkRuns(db *gorm.DB) ([]ActiveBenchmarkRun, error) {
	var rows []BenchmarkRun
	if err := openBenchmarkRunsQuery(db).Find(&rows).Error; err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b BenchmarkRun) int { return cmp.Compare(b.ID, a.ID) })
	return resolveBenchmarkTargetNodes(db, rows)
}

// openBenchmarkRunsQuery reads the runs not yet finished over the state index,
// never the finished history. No ORDER BY: SQLite would rather walk the whole
// table by primary key than sort the few rows the index finds; the caller
// sorts them.
func openBenchmarkRunsQuery(db *gorm.DB) *gorm.DB {
	return db.Model(&BenchmarkRun{}).
		Select("id", "name", "state", "load_origin", "target_kind", "deployment_id", "instance_uuid", "created_at").
		Where("state IN ?", openBenchmarkStates)
}

// resolveBenchmarkTargetNodes pairs each run with the node its target runs on
// now, in at most two batched reads.
func resolveBenchmarkTargetNodes(db *gorm.DB, rows []BenchmarkRun) ([]ActiveBenchmarkRun, error) {
	out := make([]ActiveBenchmarkRun, len(rows))
	var pinned []string
	for i, run := range rows {
		out[i] = ActiveBenchmarkRun{ID: run.ID, Name: run.Name, State: run.State, LoadOrigin: run.LoadOrigin, TargetKind: run.TargetKind, DeploymentID: run.DeploymentID, InstanceUUID: run.InstanceUUID, CreatedAt: run.CreatedAt}
		if managedBenchmarkTarget(run) && run.InstanceUUID != "" {
			pinned = append(pinned, run.InstanceUUID)
		}
	}
	nodeOfInstance, err := instanceNodes(db, pinned)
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
	nodeOfLeader, err := deploymentLeaderNodes(db, leaderless)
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
func instanceNodes(db *gorm.DB, uuids []string) (map[string]uint, error) {
	out := map[string]uint{}
	if len(uuids) == 0 {
		return out, nil
	}
	var rows []Instance
	if err := db.Model(&Instance{}).Select("uuid", "node_id").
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
func deploymentLeaderNodes(db *gorm.DB, ids []uint) (map[uint]uint, error) {
	out := map[uint]uint{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []Instance
	if err := db.Model(&Instance{}).Select("id", "deployment_id", "node_id").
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
