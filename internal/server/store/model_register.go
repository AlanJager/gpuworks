package store

import (
	"fmt"

	"gorm.io/gorm/clause"
)

// ModelRegisteredError is a registration refused because a model with the
// same artifact identity (source, source id, revision, subfolder) is already
// registered: Model is that one, left as it was.
type ModelRegisteredError struct{ Model *Model }

func (e *ModelRegisteredError) Error() string {
	return fmt.Sprintf("model %d is already registered as %s", e.Model.ID, e.Model.SourceID)
}

// RegisterModel creates a model for an artifact identity nobody has
// registered yet. Unlike UpsertModel, which refreshes the metadata of the row
// it finds (what a template import or a metadata refresh asks for), it never
// writes over an existing model: a second registration of the same identity,
// including one that loses a race to another, returns *ModelRegisteredError
// naming the model that holds it (GWKS-559).
func (s *Store) RegisterModel(m *Model) (*Model, error) {
	normalizeModelIdentity(m)
	if err := checkModelSubfolder(m); err != nil {
		return nil, err
	}
	result := s.db.Clauses(clause.OnConflict{DoNothing: true}).Create(m)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		var existing Model
		if err := modelIdentityQuery(s.db, m).First(&existing).Error; err != nil {
			return nil, err
		}
		return nil, &ModelRegisteredError{Model: &existing}
	}
	return m, nil
}
