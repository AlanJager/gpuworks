package store

import (
	"strings"

	"gorm.io/gorm"
)

// SetNodeManagementRolesOff records the roles a node's management network may
// not carry; the caller passes them validated. Only newly started instances
// and later syncs see the change. a is who changes them; the roles the node
// has already change nothing and have no event, as in the batch.
func (s *Store) SetNodeManagementRolesOff(a Audit, uuid string, off []string) error {
	var n Node
	if err := s.db.Select("id", "uuid", "name", "hostname").Where("uuid = ?", uuid).Take(&n).Error; err != nil {
		return sessionLookupError(err)
	}
	unchanged := false
	err := s.auditedNodeWrite(&a, &n, func(tx *gorm.DB) error {
		var cur Node
		if err := tx.Select("management_roles_off").Where("id = ?", n.ID).Take(&cur).Error; err != nil {
			return sessionLookupError(err)
		}
		if sameStringSet(DecodeStringList(cur.ManagementRolesOff), off) {
			unchanged = true
			return errUnchanged
		}
		res := tx.Model(&Node{}).Where("id = ?", n.ID).Update("management_roles_off", EncodeStringList(off))
		if res.Error == nil && res.RowsAffected == 0 {
			return ErrNotFound
		}
		return res.Error
	})
	if err != nil || unchanged {
		return err
	}
	s.publishNode(uuid, "management_roles")
	return nil
}

// DisplayName is what a person calls a node: the name an operator gave it,
// then its reported hostname, and only as a last resort a short uuid prefix.
// Node identity on the wire stays the uuid; this is presentation only.
func (n Node) DisplayName() string {
	if name := strings.TrimSpace(n.Name); name != "" {
		return name
	}
	if host := strings.TrimSpace(n.Hostname); host != "" {
		return host
	}
	if uuid := strings.TrimSpace(n.UUID); len(uuid) > 8 {
		return uuid[:8]
	}
	return strings.TrimSpace(n.UUID)
}
