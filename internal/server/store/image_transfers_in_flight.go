package store

// SyncingImageNodes lists the node transfers that are in flight. A server that
// has just started uses it to watch again the ones the previous run left
// behind: a transfer's watcher lives in memory and does not survive a restart.
func (s *Store) SyncingImageNodes() ([]ImageNode, error) {
	var rows []ImageNode
	err := s.db.Where("state = ?", ImageStateSyncing).Find(&rows).Error
	for i := range rows {
		rows[i].ImageID = rows[i].ImageVersionID
	}
	return rows, err
}
