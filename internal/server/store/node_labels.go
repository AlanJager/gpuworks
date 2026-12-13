package store

import (
	"encoding/json"
	"errors"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/nodelabel"
)

// SetNodeLabels replaces the user-managed map. Node telemetry never writes
// these labels.
func (s *Store) SetNodeLabels(a Audit, uuid string, labels map[string]string) (*Node, error) {
	if err := nodelabel.ValidateWritten(labels); err != nil {
		return nil, err
	}
	return s.updateNodeLabels(&a, uuid, "labels", func(map[string]string) map[string]string { return labels })
}

// updateNodeLabels applies update to the node's labels, with a's event on
// the node when a is not nil.
func (s *Store) updateNodeLabels(a *Audit, uuid, reason string, update func(map[string]string) map[string]string) (*Node, error) {
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var n Node
		if err := tx.Where("uuid = ?", uuid).First(&n).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		labels, err := NodeLabels(n.Labels)
		if err != nil {
			return err
		}
		labels = update(labels)
		if err := nodelabel.ValidateWritten(labels); err != nil {
			return err
		}
		if labels == nil {
			labels = map[string]string{}
		}
		if err := checkCacheDeletionLabels(tx, n.ID, labels); err != nil {
			return err
		}
		raw, err := json.Marshal(labels)
		if err != nil {
			return err
		}
		if err := tx.Model(&Node{}).Where("id = ?", n.ID).Update("labels", string(raw)).Error; err != nil || a == nil {
			return err
		}
		return s.recordAudit(tx, *a, nodeAuditObject(&n))
	})
	if a != nil {
		err = s.settleAudit(*a, err)
	}
	if err != nil {
		return nil, err
	}
	s.publishNode(uuid, reason)
	return s.NodeWithGPUs(uuid)
}
