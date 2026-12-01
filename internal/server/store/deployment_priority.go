package store

import "gorm.io/gorm"

// DeploymentChangePriorityScheduling is the change reason published when the
// stored priority scheduling switch of a deployment is turned off.
const DeploymentChangePriorityScheduling = "priority_scheduling"

// EventDeploymentPrioritySchedulingOff: the server stored the deployment's
// priority scheduling switch off because its launch never ran with it.
// Params: reason (the messages.ErrorPriorityScheduling* code the launch is
// refused with).
const EventDeploymentPrioritySchedulingOff = "DEPLOYMENT_PRIORITY_SCHEDULING_OFF"

// DeploymentsWithPrioritySchedulingOn are the deployments stored with the
// priority scheduling switch on, in id order.
func (s *Store) DeploymentsWithPrioritySchedulingOn() ([]Deployment, error) {
	var out []Deployment
	err := s.reader().Where("priority_scheduling = ?", true).Order("id").Find(&out).Error
	return out, err
}

// TurnOffDeploymentPriorityScheduling stores the priority scheduling switch
// off on the deployments reasons names, each with a lifecycle event on its
// timeline saying why (its reason), in one transaction. A deployment already
// off or gone is left as it is and gets no event; the result is how many
// rows changed.
func (s *Store) TurnOffDeploymentPriorityScheduling(reasons map[uint]string) (int64, error) {
	if len(reasons) == 0 {
		return 0, nil
	}
	ids := make([]uint, 0, len(reasons))
	for id := range reasons {
		ids = append(ids, id)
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
		if err := tx.Model(&Deployment{}).Where("id IN ?", changed).Update("priority_scheduling", false).Error; err != nil {
			return err
		}
		for _, id := range changed {
			event := &InstanceEvent{DeploymentID: id}
			if err := addEventTo(tx, event, EventKindLifecycle, EventDeploymentPrioritySchedulingOff, map[string]any{"reason": reasons[id]}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, id := range changed {
		s.Bus.PublishChange("deployment", uintKey(id), DeploymentChangePriorityScheduling)
	}
	return int64(len(changed)), nil
}
