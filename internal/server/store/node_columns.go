package store

import (
	"errors"

	"gorm.io/gorm"
)

// setNodeColumn writes one column of node uuid, with a's event on the node
// in the same transaction when a is not nil, and announces the change under
// the column's name. The node is read in the write, so the event names it as
// the write found it.
func (s *Store) setNodeColumn(a *Audit, uuid, column string, value any) error {
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var n Node
		if err := tx.Select("id", "uuid", "name", "hostname").Where("uuid = ?", uuid).Take(&n).Error; err != nil {
			return sessionLookupError(err)
		}
		if err := tx.Model(&Node{}).Where("id = ?", n.ID).Update(column, value).Error; err != nil || a == nil {
			return err
		}
		return s.recordAudit(tx, *a, nodeAuditObject(&n))
	})
	if a != nil {
		err = s.settleAudit(*a, err)
	}
	if err != nil {
		return err
	}
	s.publishNode(uuid, column)
	return nil
}

// auditedNodeWrite runs write in one transaction, with a's event on node n
// appended in it when a is not nil. A write that returns errUnchanged
// commits with no event.
func (s *Store) auditedNodeWrite(a *Audit, n *Node, write func(tx *gorm.DB) error) error {
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := write(tx); errors.Is(err, errUnchanged) {
			return nil
		} else if err != nil || a == nil {
			return err
		}
		return s.recordAudit(tx, *a, nodeAuditObject(n))
	})
	if a != nil {
		err = s.settleAudit(*a, err)
	}
	return err
}
