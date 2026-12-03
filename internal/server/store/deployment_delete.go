package store

import (
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// deleteDeploymentsTx removes the deployments ids and the rows that hang off
// them in tx, one statement per table however many deployments there are
// (docs/dev/batch-operations.md, Scale), and returns what each leaves to
// announce. Instance events are deployment-owned history and go with them;
// their names stay behind in DeletedDeployment for the usage and statistics
// they leave. It fails with ErrNotFound when any of them is not there; the
// caller's transaction then rolls back whatever was written.
func deleteDeploymentsTx(tx *gorm.DB, ids []uint) (map[uint]deletedDeployment, error) {
	ids = sortedUnique(ids)
	out := make(map[uint]deletedDeployment, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var deps []Deployment
	if err := tx.Select("ID", "Name", "ServedName").Where("id IN ?", ids).Order("id").Find(&deps).Error; err != nil {
		return nil, err
	}
	if len(deps) != len(ids) {
		return nil, ErrNotFound
	}
	now := time.Now().UTC()
	names := make([]DeletedDeployment, len(deps))
	for i, dep := range deps {
		names[i] = DeletedDeployment{ID: dep.ID, Name: dep.Name, ServedName: dep.ServedName, DeletedAt: now}
		out[dep.ID] = deletedDeployment{}
	}
	if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&names).Error; err != nil {
		return nil, err
	}
	var insts []Instance
	if err := tx.Where("deployment_id IN ?", ids).Order("id").Find(&insts).Error; err != nil {
		return nil, err
	}
	for i := range insts {
		inst := &insts[i]
		removed, err := deleteInstanceRecords(tx, inst)
		if err != nil {
			return nil, err
		}
		gone := out[inst.DeploymentID]
		gone.instances = append(gone.instances, inst.UUID)
		gone.removals = append(gone.removals, removed...)
		out[inst.DeploymentID] = gone
	}
	if err := tx.Where("deployment_id IN ?", ids).Delete(&DeploymentNodeRequirement{}).Error; err != nil {
		return nil, err
	}
	if err := tx.Where("deployment_id IN ?", ids).Delete(&LifecycleSchedule{}).Error; err != nil {
		return nil, err
	}
	keys, err := dropDeploymentGrants(tx, ids)
	if err != nil {
		return nil, err
	}
	for id, prefixes := range keys {
		gone := out[id]
		gone.scopedKeys = prefixes
		out[id] = gone
	}
	result := tx.Where("id IN ?", ids).Delete(&Deployment{})
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected != int64(len(ids)) {
		return nil, ErrNotFound
	}
	return out, nil
}
