package store

import "gorm.io/gorm"

// DeploymentChangePriorityScheduling is the change reason published when the
// stored priority scheduling switch of a deployment is turned off.
const DeploymentChangePriorityScheduling = "priority_scheduling"

// EventDeploymentPrioritySchedulingOff: the server stored the deployment's
// priority scheduling switch off because its launch never ran with it.
// Params: reason (the messages.ErrorPriorityScheduling* code the launch is
// refused with) and, when that refusal has any, reason_params.
const EventDeploymentPrioritySchedulingOff = "DEPLOYMENT_PRIORITY_SCHEDULING_OFF"

// DeploymentsWithPrioritySchedulingOn are the deployments stored with the
// priority scheduling switch on, in id order.
func (s *Store) DeploymentsWithPrioritySchedulingOn() ([]Deployment, error) {
	var out []Deployment
	err := s.reader().Where("priority_scheduling = ?", true).Order("id").Find(&out).Error
	return out, err
}

// PriorityOffReason is why a deployment's launch leaves priority scheduling
// out: the refusal's code and its params, which the timeline event carries.
type PriorityOffReason struct {
	Code   string
	Params map[string]any
}

// TurnOffDeploymentPriorityScheduling stores the priority scheduling switch
// off on the deployments reasons names, each with a lifecycle event on its
// timeline saying why (its reason), in one transaction. A deployment already
// off or gone is left as it is and gets no event; the result is how many
// rows changed.
func (s *Store) TurnOffDeploymentPriorityScheduling(reasons map[uint]PriorityOffReason) (int64, error) {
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
			params := map[string]any{"reason": reasons[id].Code}
			if len(reasons[id].Params) > 0 {
				params["reason_params"] = reasons[id].Params
			}
			if err := addEventTo(tx, event, EventKindLifecycle, EventDeploymentPrioritySchedulingOff, params); err != nil {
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
