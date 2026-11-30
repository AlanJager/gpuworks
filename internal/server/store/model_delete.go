package store

import (
	"errors"
	"fmt"

	"gorm.io/gorm"
)

// ModelReferenceError is a refused model deletion: the deployments that name
// the model. errors.Is(err, ErrReferenced) holds.
type ModelReferenceError struct {
	Deployments []DeploymentReference
}

func (e *ModelReferenceError) Error() string {
	return fmt.Sprintf("%v: model is used by %d deployment(s)", ErrReferenced, len(e.Deployments))
}

func (e *ModelReferenceError) Unwrap() error { return ErrReferenced }

// AllIdle reports whether every deployment that names the model is stopped
// with no instance row left (DeploymentReference.Idle).
func (e *ModelReferenceError) AllIdle() bool { return allIdle(e.Deployments) }

// modelReferences lists the deployments that name model id in tx, with each
// one's instance rows counted.
func modelReferences(tx *gorm.DB, id uint) ([]DeploymentReference, error) {
	return deploymentReferences(tx, func(q *gorm.DB) *gorm.DB { return q.Where("model_id = ?", id) }, nil)
}

// DeleteModel removes an unused model and its derived node/profile rows. A
// deployment keeps the model definition authoritative, even after it stops:
// a model any deployment names is refused with a *ModelReferenceError
// listing them. With withIdleDeployments the deployments go too, in the same
// transaction, when every one of them is stopped and has no instance row left;
// any other still refuses the whole deletion (GWKS-530). It returns the deployments
// it deleted.
func (s *Store) DeleteModel(id uint, withIdleDeployments bool) ([]DeploymentReference, error) {
	var gone map[uint]deletedDeployment
	var deleted []DeploymentReference
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var model Model
		if err := tx.First(&model, id).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		refs, err := modelReferences(tx, id)
		if err != nil {
			return err
		}
		if len(refs) > 0 {
			refused := &ModelReferenceError{Deployments: refs}
			if !withIdleDeployments || !refused.AllIdle() {
				return refused
			}
			gone, deleted = make(map[uint]deletedDeployment, len(refs)), refs
			for _, ref := range refs {
				if gone[ref.ID], err = deleteDeploymentTx(tx, ref.ID); err != nil {
					if errors.Is(err, ErrNotFound) {
						// Somebody deleted it since it was listed: the model
						// is still there, so this is a changed state, not a
						// missing model.
						return ErrStateChanged
					}
					return err
				}
			}
		}
		if err := checkNoCacheDeletion(tx.Where("model_id = ?", id)); err != nil {
			return err
		}
		if err := tx.Where("model_id = ?", id).Delete(&ModelFile{}).Error; err != nil {
			return err
		}
		if err := tx.Where("model_id = ?", id).Delete(&Profile{}).Error; err != nil {
			return err
		}
		result := tx.Delete(&Model{}, id)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for depID, rows := range gone {
		s.publishDeletedDeployment(depID, rows)
	}
	s.Bus.PublishChange("model", uintKey(id), "deleted")
	return deleted, nil
}
