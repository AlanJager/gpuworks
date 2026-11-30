package store

import "gorm.io/gorm"

// DeploymentChangePriorityScheduling is the change reason published when the
// stored priority scheduling switch of a deployment is turned off.
const DeploymentChangePriorityScheduling = "priority_scheduling"

// DeploymentsWithPrioritySchedulingOn are the deployments stored with the
// priority scheduling switch on, in id order.
func (s *Store) DeploymentsWithPrioritySchedulingOn() ([]Deployment, error) {
	var out []Deployment
	err := s.reader().Where("priority_scheduling = ?", true).Order("id").Find(&out).Error
	return out, err
}

// TurnOffDeploymentPriorityScheduling stores the priority scheduling switch
// off on the given deployments, in one transaction. A deployment already off
// or gone is left as it is; the result is how many rows changed.
func (s *Store) TurnOffDeploymentPriorityScheduling(ids []uint) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	var changed []uint
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&Deployment{}).Where("id IN ? AND priority_scheduling = ?", ids, true).
			Order("id").Pluck("id", &changed).Error; err != nil {
			return err
		}
		if len(changed) == 0 {
			return nil
		}
		return tx.Model(&Deployment{}).Where("id IN ?", changed).Update("priority_scheduling", false).Error
	})
	if err != nil {
		return 0, err
	}
	for _, id := range changed {
		s.Bus.PublishChange("deployment", uintKey(id), DeploymentChangePriorityScheduling)
	}
	return int64(len(changed)), nil
}
