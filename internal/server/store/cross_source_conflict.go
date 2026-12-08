package store

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
)

// CrossSourceGPUConflict records that a node from one onboarding source (for
// example, a Kubernetes cluster DaemonSet using a custom StateDir) reported
// GPU hardware serials already claimed by an earlier node from a different
// source (such as a standalone host agent or another cluster). Deleting the
// older node clears the DB claim so the newcomer can adopt the GPUs on its
// next status report.
type CrossSourceGPUConflict struct {
	NodeID              uint
	NodeUUID            string
	KubeClusterID       uint
	KubeNodeName        string
	ConflictingNodeUUID string
	ConflictingNodeName string
	GPUUUIDs            []string
	ReportedAt          time.Time
}

type crossSourceConflictTracker struct {
	mu     sync.Mutex
	byNode map[uint]CrossSourceGPUConflict
}

func (t *crossSourceConflictTracker) set(c CrossSourceGPUConflict) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.byNode == nil {
		t.byNode = make(map[uint]CrossSourceGPUConflict)
	}
	t.byNode[c.NodeID] = c
}

func (t *crossSourceConflictTracker) clearNode(nodeID uint) {
	if nodeID == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.byNode, nodeID)
}

func (t *crossSourceConflictTracker) clearCluster(clusterID uint) {
	if clusterID == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, c := range t.byNode {
		if c.KubeClusterID == clusterID {
			delete(t.byNode, id)
		}
	}
}

func (t *crossSourceConflictTracker) kubeByCluster(clusterID uint) []CrossSourceGPUConflict {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []CrossSourceGPUConflict
	for _, c := range t.byNode {
		if c.KubeClusterID == clusterID && c.KubeNodeName != "" {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].KubeNodeName < out[j].KubeNodeName })
	return out
}

func (t *crossSourceConflictTracker) kubeCounts() map[uint]map[string]bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.byNode) == 0 {
		return nil
	}
	out := make(map[uint]map[string]bool)
	for _, c := range t.byNode {
		if c.KubeClusterID == 0 || c.KubeNodeName == "" {
			continue
		}
		set := out[c.KubeClusterID]
		if set == nil {
			set = make(map[string]bool)
			out[c.KubeClusterID] = set
		}
		set[c.KubeNodeName] = true
	}
	return out
}

// KubeGPUConflicts returns active cross-source GPU serial conflicts detected
// during inventory reporting for the given Kubernetes cluster entry.
func (s *Store) KubeGPUConflicts(clusterID uint) []CrossSourceGPUConflict {
	if s == nil || clusterID == 0 {
		return nil
	}
	return s.crossSourceConflicts.kubeByCluster(clusterID)
}

// KubeGPUConflictNodes returns the conflicting node names per Kubernetes
// cluster ID so the API can merge them cleanly without double-counting.
func (s *Store) KubeGPUConflictNodes() map[uint]map[string]bool {
	if s == nil {
		return nil
	}
	return s.crossSourceConflicts.kubeCounts()
}

func nodeSourceKey(kubeClusterID, slurmClusterID uint) string {
	switch {
	case kubeClusterID > 0:
		return fmt.Sprintf("kube:%d", kubeClusterID)
	case slurmClusterID > 0:
		return fmt.Sprintf("slurm:%d", slurmClusterID)
	default:
		return "host"
	}
}

// crossSourceGPUConflictTx checks whether self is attempting to claim physical
// GPUs already owned by an earlier-registered node from a different onboarding
// source. Hardware GPU serials (accelerator.CardSerial) are the primary key;
// HostSystemUUID acts as an auxiliary check only when a node reports cards
// without hardware serials (e.g. slot-based IDs) and shares a non-empty DMI
// UUID with an earlier different-source node that already holds GPUs.
func crossSourceGPUConflictTx(tx *gorm.DB, self Node, cards []proto.GPUInfo, now time.Time) (*CrossSourceGPUConflict, error) {
	selfSource := nodeSourceKey(self.KubeClusterID, self.SlurmClusterID)
	var serials []string
	seenSerial := make(map[string]bool)
	usableCount := 0
	for _, card := range cards {
		if !accelerator.CardUsable(card.Ownership) {
			continue
		}
		usableCount++
		if serial, ok := accelerator.CardSerial(card.UUID); ok && serial != "" && !seenSerial[serial] {
			seenSerial[serial] = true
			serials = append(serials, serial)
		}
	}
	if len(serials) > 0 {
		type holderRow struct {
			NodeID         uint
			NodeUUID       string
			NodeName       string
			KubeClusterID  uint
			SlurmClusterID uint
			GPUUUID        string
		}
		var rows []holderRow
		if err := tx.Table("gpus").
			Select("nodes.id AS node_id, nodes.uuid AS node_uuid, nodes.name AS node_name, nodes.kube_cluster_id, nodes.slurm_cluster_id, gpus.uuid AS gpu_uuid").
			Joins("JOIN nodes ON nodes.id = gpus.node_id").
			Where("gpus.ownership = '' AND gpus.uuid IN ? AND nodes.id <> ? AND nodes.id < ?", serials, self.ID, self.ID).
			Order("nodes.id ASC, gpus.uuid ASC").
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		var conflicting *CrossSourceGPUConflict
		for _, r := range rows {
			if nodeSourceKey(r.KubeClusterID, r.SlurmClusterID) == selfSource {
				continue
			}
			if conflicting == nil {
				conflicting = &CrossSourceGPUConflict{
					NodeID:              self.ID,
					NodeUUID:            self.UUID,
					KubeClusterID:       self.KubeClusterID,
					KubeNodeName:        self.KubeNodeName,
					ConflictingNodeUUID: r.NodeUUID,
					ConflictingNodeName: r.NodeName,
					ReportedAt:          now,
				}
			}
			conflicting.GPUUUIDs = append(conflicting.GPUUUIDs, r.GPUUUID)
		}
		if conflicting != nil {
			return conflicting, nil
		}
	}

	// Auxiliary HostSystemUUID check for cards without hardware serials (e.g.
	// slot-based IDs): only triggers across different onboarding sources so
	// multiple logical nodes from the same source on one host remain allowed.
	hostUUID := strings.TrimSpace(self.HostSystemUUID)
	if usableCount > 0 && len(serials) == 0 && hostUUID != "" {
		type hostRow struct {
			NodeID         uint
			NodeUUID       string
			NodeName       string
			KubeClusterID  uint
			SlurmClusterID uint
		}
		var rows []hostRow
		if err := tx.Table("nodes").
			Select("id AS node_id, uuid AS node_uuid, name AS node_name, kube_cluster_id, slurm_cluster_id").
			Where("host_system_uuid = ? AND gpu_count > 0 AND id <> ? AND id < ?", hostUUID, self.ID, self.ID).
			Order("id ASC").
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			if nodeSourceKey(r.KubeClusterID, r.SlurmClusterID) == selfSource {
				continue
			}
			return &CrossSourceGPUConflict{
				NodeID:              self.ID,
				NodeUUID:            self.UUID,
				KubeClusterID:       self.KubeClusterID,
				KubeNodeName:        self.KubeNodeName,
				ConflictingNodeUUID: r.NodeUUID,
				ConflictingNodeName: r.NodeName,
				ReportedAt:          now,
			}, nil
		}
	}
	return nil, nil
}
