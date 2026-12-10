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

const crossSourceConflictTTL = 10 * time.Minute

// CrossSourceGPUConflict records that a node from one onboarding source (for
// example, a Kubernetes cluster DaemonSet using a custom StateDir) reported
// GPU hardware serials already claimed by a node from a different source (such
// as a standalone host agent or another cluster). Deleting the incumbent node
// clears its DB claim so the newcomer can adopt the GPUs on its next report.
type CrossSourceGPUConflict struct {
	NodeID              uint
	NodeUUID            string
	KubeClusterID       uint
	KubeNodeName        string
	ConflictingNodeUUID string
	ConflictingNodeName string
	// ConflictingIsHost is true when the incumbent holder is a standalone host
	// node (neither Kubernetes nor Slurm), so the server can suggest host
	// agent uninstallation.
	ConflictingIsHost bool
	GPUUUIDs          []string
	ReportedAt        time.Time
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

func (t *crossSourceConflictTracker) pruneLocked(now time.Time) {
	for id, c := range t.byNode {
		if now.Sub(c.ReportedAt) > crossSourceConflictTTL {
			delete(t.byNode, id)
		}
	}
}

func (t *crossSourceConflictTracker) kubeByCluster(clusterID uint) []CrossSourceGPUConflict {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(time.Now().UTC())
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
	t.pruneLocked(time.Now().UTC())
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
	if s == nil || s.storeState == nil || clusterID == 0 {
		return nil
	}
	return s.crossSourceConflicts.kubeByCluster(clusterID)
}

// KubeGPUConflictNodes returns the conflicting node names per Kubernetes
// cluster ID so the API can merge them cleanly without double-counting.
func (s *Store) KubeGPUConflictNodes() map[uint]map[string]bool {
	if s == nil || s.storeState == nil {
		return nil
	}
	return s.crossSourceConflicts.kubeCounts()
}

func (s *Store) setCrossSourceConflict(c CrossSourceGPUConflict) {
	if s == nil || s.storeState == nil {
		return
	}
	s.crossSourceConflicts.set(c)
}

func (s *Store) clearCrossSourceConflictNode(nodeID uint) {
	if s == nil || s.storeState == nil {
		return
	}
	s.crossSourceConflicts.clearNode(nodeID)
}

func (s *Store) clearCrossSourceConflictCluster(clusterID uint) {
	if s == nil || s.storeState == nil {
		return
	}
	s.crossSourceConflicts.clearCluster(clusterID)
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
// GPUs already owned by a node from a different onboarding source.
//
// Incumbency is decided by who already holds the card in the gpus table, not
// by row creation order alone: a pending manual node created earlier (with no
// GPUs yet) cannot evict an active Kubernetes node that already claimed the
// card. Only when both nodes already hold the same card (for example, legacy
// overlap) does the lower node ID win deterministically.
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
		// Check which of these serials self already holds in the gpus table.
		var selfHeldUUIDs []string
		if err := tx.Table("gpus").
			Select("uuid").
			Where("node_id = ? AND ownership = '' AND uuid IN ?", self.ID, serials).
			Pluck("uuid", &selfHeldUUIDs).Error; err != nil {
			return nil, err
		}
		selfHeld := make(map[string]bool, len(selfHeldUUIDs))
		for _, u := range selfHeldUUIDs {
			selfHeld[u] = true
		}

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
			Where("gpus.ownership = '' AND gpus.uuid IN ? AND nodes.id <> ?", serials, self.ID).
			Order("nodes.id ASC, gpus.uuid ASC").
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		var conflicting *CrossSourceGPUConflict
		for _, r := range rows {
			if nodeSourceKey(r.KubeClusterID, r.SlurmClusterID) == selfSource {
				continue
			}
			// If self already holds this card too (legacy dual-claim), keep the
			// earlier node ID as incumbent so both nodes do not flap.
			if selfHeld[r.GPUUUID] && r.NodeID > self.ID {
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
					ConflictingIsHost:   r.KubeClusterID == 0 && r.SlurmClusterID == 0,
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
			Where("host_system_uuid = ? AND gpu_count > 0 AND id <> ?", hostUUID, self.ID).
			Order("id ASC").
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			if nodeSourceKey(r.KubeClusterID, r.SlurmClusterID) == selfSource {
				continue
			}
			if self.GPUCount > 0 && r.NodeID > self.ID {
				continue
			}
			return &CrossSourceGPUConflict{
				NodeID:              self.ID,
				NodeUUID:            self.UUID,
				KubeClusterID:       self.KubeClusterID,
				KubeNodeName:        self.KubeNodeName,
				ConflictingNodeUUID: r.NodeUUID,
				ConflictingNodeName: r.NodeName,
				ConflictingIsHost:   r.KubeClusterID == 0 && r.SlurmClusterID == 0,
				ReportedAt:          now,
			}, nil
		}
	}
	return nil, nil
}
