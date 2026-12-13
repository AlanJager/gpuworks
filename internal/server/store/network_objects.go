package store

import (
	"encoding/json"
	"errors"
	"strings"

	"gorm.io/gorm"
)

var (
	// ErrNetworkNameTaken reports a duplicate network name.
	ErrNetworkNameTaken = errors.New("network name already exists")
	// ErrNetworkAttachmentExists reports a second attachment of one network to
	// the same node or the same label.
	ErrNetworkAttachmentExists   = errors.New("network is already attached to this target")
	ErrNetworkAttachmentNotLabel = errors.New("attachment is not a label selector")
)

// DecodeStringList decodes a JSON list column such as Network.Roles.
func DecodeStringList(raw string) []string {
	var roles []string
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &roles)
	}
	return roles
}

// EncodeStringList encodes a list column; nil and empty both store "[]".
func EncodeStringList(values []string) string {
	if len(values) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(values)
	return string(b)
}

// CreateNetwork persists a network whose fields the caller has validated;
// a is who adds it.
func (s *Store) CreateNetwork(a Audit, n *Network) (*Network, error) {
	if err := s.networkNameFree(n.Name, 0); err != nil {
		return nil, err
	}
	if err := s.auditedWrite(a, func(tx *gorm.DB) (AuditObject, error) {
		if err := tx.Create(n).Error; err != nil {
			return AuditObject{}, err
		}
		return networkAuditObject(n), nil
	}); err != nil {
		return nil, err
	}
	s.Bus.PublishChange("network", uintKey(n.ID), "created")
	return n, nil
}

// UpdateNetwork replaces the editable fields of a network; a is who changes
// it.
func (s *Store) UpdateNetwork(a Audit, n *Network) (*Network, error) {
	if _, err := s.GetNetwork(n.ID); err != nil {
		return nil, err
	}
	if err := s.networkNameFree(n.Name, n.ID); err != nil {
		return nil, err
	}
	updates := map[string]any{
		"name": n.Name, "description": n.Description, "roles": n.Roles, "type": n.Type,
		"cidr": n.CIDR, "interface": n.Interface,
	}
	if err := s.auditedWrite(a, func(tx *gorm.DB) (AuditObject, error) {
		return networkAuditObject(n), tx.Model(&Network{}).Where("id = ?", n.ID).Updates(updates).Error
	}); err != nil {
		return nil, err
	}
	s.Bus.PublishChange("network", uintKey(n.ID), "updated")
	return s.GetNetwork(n.ID)
}

func (s *Store) networkNameFree(name string, self uint) error {
	var count int64
	if err := s.db.Model(&Network{}).Where("lower(name) = lower(?) AND id <> ?", name, self).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return ErrNetworkNameTaken
	}
	return nil
}

// GetNetwork loads a network by id.
func (s *Store) GetNetwork(id uint) (*Network, error) {
	var n Network
	err := s.db.First(&n, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	return &n, err
}

// ListNetworks returns all networks in creation order.
func (s *Store) ListNetworks() ([]Network, error) {
	var ns []Network
	err := s.db.Order("id").Find(&ns).Error
	return ns, err
}

// DeleteNetwork removes a network and its attachments. Running instances keep
// the network facts they were launched with. a is who removes it.
func (s *Store) DeleteNetwork(a Audit, id uint) error {
	err := s.auditedWrite(a, func(tx *gorm.DB) (AuditObject, error) {
		obj, err := networkAuditObjectTx(tx, id)
		if err != nil {
			return obj, err
		}
		if err := tx.Delete(&Network{}, id).Error; err != nil {
			return obj, err
		}
		if err := tx.Where("network_id = ?", id).Delete(&NetworkAttachment{}).Error; err != nil {
			return obj, err
		}
		return obj, tx.Where("network_id = ?", id).Delete(&NetworkTestRun{}).Error
	})
	if err != nil {
		return err
	}
	s.Bus.PublishChange("network", uintKey(id), "deleted")
	return nil
}

// ListNetworkAttachments returns every attachment in creation order, which is
// the order the resolver uses to break ties.
func (s *Store) ListNetworkAttachments() ([]NetworkAttachment, error) {
	var as []NetworkAttachment
	err := s.db.Order("id").Find(&as).Error
	return as, err
}

// CreateNetworkAttachment attaches a network to a node or a label; by is
// who attaches it, and its event names the network.
func (s *Store) CreateNetworkAttachment(by Audit, a *NetworkAttachment) (*NetworkAttachment, error) {
	err := s.auditedWrite(by, func(tx *gorm.DB) (AuditObject, error) {
		obj, err := networkAuditObjectTx(tx, a.NetworkID)
		if err != nil {
			return obj, err
		}
		q := tx.Model(&NetworkAttachment{}).Where("network_id = ?", a.NetworkID)
		if a.NodeID != 0 {
			q = q.Where("node_id = ?", a.NodeID)
		} else {
			q = q.Where("node_id = 0 AND label_key = ? AND label_value = ?", a.LabelKey, a.LabelValue)
		}
		var count int64
		if err := q.Count(&count).Error; err != nil {
			return obj, err
		}
		if count > 0 {
			return obj, ErrNetworkAttachmentExists
		}
		return obj, tx.Create(a).Error
	})
	if err != nil {
		return nil, err
	}
	s.Bus.PublishChange("network", uintKey(a.NetworkID), "attached")
	return a, nil
}

// CreateNetworkNodeAttachments attaches network networkID to the node of
// each of atts not attached to it yet, in one transaction with by's one
// event on the network when it attaches any, and returns the nodes that
// already were (left as they are).
func (s *Store) CreateNetworkNodeAttachments(by Audit, networkID uint, atts []*NetworkAttachment) (map[uint]bool, error) {
	already := map[uint]bool{}
	var created bool
	err := s.settleAudit(by, s.db.Transaction(func(tx *gorm.DB) error {
		obj, err := networkAuditObjectTx(tx, networkID)
		if err != nil {
			return err
		}
		ids := make([]uint, len(atts))
		for i, at := range atts {
			ids[i] = at.NodeID
		}
		var attached []uint
		if err := tx.Model(&NetworkAttachment{}).Where("network_id = ? AND node_id IN ?", networkID, ids).Pluck("node_id", &attached).Error; err != nil {
			return err
		}
		for _, id := range attached {
			already[id] = true
		}
		var fresh []*NetworkAttachment
		for _, at := range atts {
			if !already[at.NodeID] {
				at.NetworkID = networkID
				fresh = append(fresh, at)
			}
		}
		if len(fresh) == 0 {
			return nil
		}
		if err := tx.CreateInBatches(fresh, 500).Error; err != nil {
			return err
		}
		created = true
		return s.recordAudit(tx, by, obj)
	}))
	if err != nil {
		return nil, err
	}
	if created {
		s.Bus.PublishChange("network", uintKey(networkID), "attached")
	}
	return already, nil
}

// UpdateNetworkAttachmentLabel changes only the selector, preserving its original
// creation time and ID (the tie-breaker for overlapping attachments). a is
// who changes it; the event names the network.
func (s *Store) UpdateNetworkAttachmentLabel(a Audit, networkID, id uint, key, value string) error {
	err := s.auditedWrite(a, func(tx *gorm.DB) (AuditObject, error) {
		// Check the selector in the write itself: competing edits cannot both claim it.
		duplicates := tx.Model(&NetworkAttachment{}).Select("1").
			Where("network_id = ? AND node_id = 0 AND id <> ? AND label_key = ? AND label_value = ?", networkID, id, key, value)
		res := tx.Model(&NetworkAttachment{}).
			Where("network_id = ? AND id = ? AND node_id = 0 AND NOT EXISTS (?)", networkID, id, duplicates).
			Updates(map[string]any{"label_key": key, "label_value": value})
		if res.Error != nil {
			return AuditObject{}, res.Error
		}
		if res.RowsAffected > 0 {
			return networkAuditObjectTx(tx, networkID)
		}
		var att NetworkAttachment
		err := tx.Select("node_id").Where("network_id = ? AND id = ?", networkID, id).Take(&att).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			return AuditObject{}, ErrNotFound
		case err != nil:
			return AuditObject{}, err
		case att.NodeID != 0:
			return AuditObject{}, ErrNetworkAttachmentNotLabel
		default:
			return AuditObject{}, ErrNetworkAttachmentExists
		}
	})
	if err == nil {
		s.Bus.PublishChange("network", uintKey(networkID), "attachment_updated")
	}
	return err
}

// UpdateNetworkAttachmentOverrides replaces a node attachment's overrides;
// by is who changes them, and the event names the network.
func (s *Store) UpdateNetworkAttachmentOverrides(by Audit, networkID, id uint, iface, ip string, hcas []string) (*NetworkAttachment, error) {
	var a NetworkAttachment
	err := s.auditedWrite(by, func(tx *gorm.DB) (AuditObject, error) {
		res := tx.Model(&NetworkAttachment{}).Where("id = ? AND network_id = ?", id, networkID).
			Updates(map[string]any{"interface": iface, "ip": ip, "hcas": EncodeStringList(hcas)})
		if res.Error != nil {
			return AuditObject{}, res.Error
		}
		if res.RowsAffected == 0 {
			return AuditObject{}, ErrNotFound
		}
		if err := tx.First(&a, id).Error; err != nil {
			return AuditObject{}, err
		}
		return networkAuditObjectTx(tx, networkID)
	})
	if err != nil {
		return nil, err
	}
	s.Bus.PublishChange("network", uintKey(networkID), "attachment_updated")
	return &a, nil
}

// DeleteNetworkAttachment detaches one attachment of a network; a is who
// detaches it, and the event names the network.
func (s *Store) DeleteNetworkAttachment(a Audit, networkID, id uint) error {
	err := s.auditedWrite(a, func(tx *gorm.DB) (AuditObject, error) {
		res := tx.Where("id = ? AND network_id = ?", id, networkID).Delete(&NetworkAttachment{})
		if res.Error != nil {
			return AuditObject{}, res.Error
		}
		if res.RowsAffected == 0 {
			return AuditObject{}, ErrNotFound
		}
		return networkAuditObjectTx(tx, networkID)
	})
	if err != nil {
		return err
	}
	s.Bus.PublishChange("network", uintKey(networkID), "detached")
	return nil
}

// networkNodeColumns are the node columns network resolution reads.
var networkNodeColumns = []string{"id", "uuid", "name", "hostname", "labels", "network_inventory", "management_roles_off", "token"}

// NodesForNetworks loads the named nodes, or every node when none is named,
// with only the columns network resolution reads, in id order. It is read on
// every gateway route rebuild, so it skips GPUs and credentials. A named node
// that does not exist is ErrNotFound.
func (s *Store) NodesForNetworks(ids ...uint) ([]Node, error) {
	var nodes []Node
	q := s.reader().Select(networkNodeColumns).Order("id")
	if len(ids) > 0 {
		q = q.Where("id IN ?", ids)
	}
	if err := q.Find(&nodes).Error; err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		found := make(map[uint]bool, len(nodes))
		for _, n := range nodes {
			found[n.ID] = true
		}
		for _, id := range ids {
			if !found[id] {
				return nil, ErrNotFound
			}
		}
	}
	return nodes, nil
}

// PinNetworkRails replaces the pinned RDMA rails of several nodes on one
// network in one transaction: all change or none does. A node without a node
// attachment (reached only through a label) gets one holding just its rails,
// which then outranks the label attachment. An empty list un-pins the node.
// a is who pins them; the event names the network.
func (s *Store) PinNetworkRails(a Audit, networkID uint, rails map[uint][]string) error {
	if len(rails) == 0 {
		return nil
	}
	err := s.settleAudit(a, s.db.Transaction(func(tx *gorm.DB) error {
		obj, err := networkAuditObjectTx(tx, networkID)
		if err != nil {
			return err
		}
		for nodeID, list := range rails {
			var att NetworkAttachment
			err := tx.Where("network_id = ? AND node_id = ?", networkID, nodeID).First(&att).Error
			switch {
			case errors.Is(err, gorm.ErrRecordNotFound):
				if len(list) == 0 {
					continue
				}
				if err := tx.Create(&NetworkAttachment{NetworkID: networkID, NodeID: nodeID, HCAs: EncodeStringList(list)}).Error; err != nil {
					return err
				}
			case err != nil:
				return err
			default:
				if err := tx.Model(&att).Update("hcas", EncodeStringList(list)).Error; err != nil {
					return err
				}
			}
		}
		return s.recordAudit(tx, a, obj)
	}))
	if err != nil {
		return err
	}
	s.Bus.PublishChange("network", uintKey(networkID), "attachment_updated")
	return nil
}

// networkAuditObject is network n as an audit object: platform data, named
// by its name.
func networkAuditObject(n *Network) AuditObject {
	return AuditObject{Kind: AuditObjectNetwork, ID: AuditObjectID(n.ID), Name: n.Name}
}

// networkAuditObjectTx reads network id in tx as an audit object;
// ErrNotFound when there is none.
func networkAuditObjectTx(tx *gorm.DB, id uint) (AuditObject, error) {
	var n Network
	if err := tx.Select("id", "name").First(&n, id).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		return AuditObject{}, ErrNotFound
	} else if err != nil {
		return AuditObject{}, err
	}
	return networkAuditObject(&n), nil
}
