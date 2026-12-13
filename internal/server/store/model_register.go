package store

import (
	"fmt"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpuworks.ai/gpuworks/pkg/modelrepo"
)

// A model's artifact identity is its source, source id (case insensitive),
// revision and artifact subfolder: what the unique index
// idx_model_source_id_casefold enforces.

func normalizeModelIdentity(m *Model) {
	m.Source = strings.ToLower(strings.TrimSpace(m.Source))
	m.SourceID = strings.TrimSpace(m.SourceID)
	m.Revision = strings.TrimSpace(m.Revision)
	if subfolder, err := modelrepo.NormalizeSubfolder(m.ArtifactSubfolder); err == nil {
		m.ArtifactSubfolder = subfolder
	}
}

// checkModelSubfolder reports a model whose artifact subfolder is not a
// valid path inside its repository.
func checkModelSubfolder(m *Model) error {
	_, err := modelrepo.NormalizeSubfolder(m.ArtifactSubfolder)
	return err
}

func modelIdentityQuery(db *gorm.DB, m *Model) *gorm.DB {
	return db.Where("lower(source) = ? AND lower(source_id) = ? AND revision = ? AND artifact_subfolder = ?", strings.ToLower(m.Source), strings.ToLower(m.SourceID), m.Revision, m.ArtifactSubfolder)
}

// insertModel creates m unless its identity is taken. It returns m when it
// was created, or the model that holds the identity (left as it was) with
// created false, including when another insert won a race for it.
//
// With a not nil, a created model gets a's event in the insert's own
// transaction.
func (s *Store) insertModel(a *Audit, m *Model) (model *Model, created bool, err error) {
	normalizeModelIdentity(m)
	if err := checkModelSubfolder(m); err != nil {
		return nil, false, err
	}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(m)
		if result.Error != nil || result.RowsAffected == 0 || a == nil {
			created = result.Error == nil && result.RowsAffected > 0
			return result.Error
		}
		created = true
		return s.recordAudit(tx, *a, modelAuditObject(m))
	})
	if a != nil {
		err = s.settleAudit(*a, err)
	}
	if err != nil {
		return nil, false, err
	}
	if created {
		return m, true, nil
	}
	var existing Model
	if err := modelIdentityQuery(s.db, m).First(&existing).Error; err != nil {
		return nil, false, err
	}
	return &existing, false, nil
}

// FindOrCreateModel registers an immutable artifact without changing metadata
// that an earlier registration already committed. Unlike UpsertModel, this
// remains read-only for the winning row under every concurrent lookup timing.
func (s *Store) FindOrCreateModel(m *Model) (*Model, error) {
	model, _, err := s.insertModel(nil, m)
	return model, err
}

// FindOrCreateModelAudited is FindOrCreateModel for a management write: a
// model it creates gets a's event in the same transaction; finding one
// writes nothing.
func (s *Store) FindOrCreateModelAudited(a Audit, m *Model) (*Model, error) {
	model, _, err := s.insertModel(&a, m)
	return model, err
}

// ModelRegisteredError is a registration refused because a model with the
// same artifact identity is already registered: Model is that one, left as
// it was.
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
//
// a is who registers it.
func (s *Store) RegisterModel(a Audit, m *Model) (*Model, error) {
	model, created, err := s.insertModel(&a, m)
	if err != nil {
		return nil, err
	}
	if !created {
		return nil, &ModelRegisteredError{Model: model}
	}
	return model, nil
}

// modelAuditObject is model m as an audit object: platform data, named by
// its name, or its source id until it has one.
func modelAuditObject(m *Model) AuditObject {
	name := m.Name
	if name == "" {
		name = m.SourceID
	}
	return AuditObject{Kind: AuditObjectModel, ID: AuditObjectID(m.ID), Name: name}
}
