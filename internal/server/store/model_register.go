package store

import (
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpuworks.ai/gpuworks/internal/proto"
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

// RegisterModelFile records files that are already on disk; a is who
// registers them, and the event names the model.
func (s *Store) RegisterModelFile(a Audit, ref FileRef, path string, sizeBytes int64) (*ModelFile, error) {
	return s.RegisterModelFileCompleting(a, ref, path, sizeBytes, ModelFileCompletion{})
}

// ModelFileCompletion is what a copy registered on a node fills in on its
// model, in the registration's transaction.
type ModelFileCompletion struct {
	// Revision, when set, pins the model to the commit the copy was
	// downloaded at, as PinModelRevision does.
	Revision string
	// Fill sets on the model what it lacks from the copy (Meta, Arch,
	// Dtype, Precision, README, ContextLength, WeightBytes) and reports
	// whether it set anything; nil fills nothing.
	Fill func(*Model) bool
}

// RegisterModelFileCompleting is RegisterModelFile that also fills in c on
// the model: the file row, the pin, the filled fields and the event on the
// model are one transaction (ADR 0104 decision 2).
func (s *Store) RegisterModelFileCompleting(a Audit, ref FileRef, path string, sizeBytes int64, c ModelFileCompletion) (*ModelFile, error) {
	return s.prepareModelFileAudited(&a, ref, path, transferReset(path, proto.MFRegistered, proto.ModelAcquireRegistered, map[string]any{
		"size_bytes": sizeBytes, "downloaded": sizeBytes,
	}), c)
}

// modelFillColumns are the columns ModelFileCompletion.Fill may set.
var modelFillColumns = []string{"meta", "arch", "dtype", "precision", "readme", "context_length", "weight_bytes"}

// completeModelFile fills c in on the model a file row names and records
// a's event on it, in tx. A file row may name a model that is not there (an
// orphan the caller registers): nothing is filled, and the event names it
// by id alone.
func (s *Store) completeModelFile(tx *gorm.DB, a Audit, modelID uint, c ModelFileCompletion) error {
	if commit := strings.TrimSpace(c.Revision); commit != "" {
		if _, err := pinModelRevision(tx, modelID, commit); err != nil {
			return err
		}
	}
	m := Model{ID: modelID}
	found := tx.Where("id = ?", modelID).Limit(1).Find(&m)
	if found.Error != nil {
		return found.Error
	}
	if found.RowsAffected > 0 && c.Fill != nil && c.Fill(&m) {
		if err := tx.Model(&Model{ID: modelID}).Select(modelFillColumns).Updates(&m).Error; err != nil {
			return err
		}
	}
	return s.recordAudit(tx, a, modelAuditObject(&m))
}

// UpsertModel finds-or-creates a model by immutable artifact identity.
func (s *Store) UpsertModel(m *Model) (*Model, error) {
	return s.upsertModel(nil, m, false)
}

// UpsertModelAudited is UpsertModel for a management write: the model it
// creates or refreshes gets a's event in the same transaction.
func (s *Store) UpsertModelAudited(a Audit, m *Model) (*Model, error) {
	return s.upsertModel(&a, m, false)
}

// UpsertMovedURLModelAudited is UpsertModelAudited for a model registered
// from an HTTP directory whose files the caller found to be the same
// model's: an existing model of the same identity also takes m's address,
// in the same transaction as its metadata and a's event, so later downloads
// read the directory where it now is.
func (s *Store) UpsertMovedURLModelAudited(a Audit, m *Model) (*Model, error) {
	return s.upsertModel(&a, m, true)
}

func (s *Store) upsertModel(a *Audit, m *Model, moveAddress bool) (*Model, error) {
	normalizeModelIdentity(m)
	if err := checkModelSubfolder(m); err != nil {
		return nil, err
	}
	var existing Model
	err := modelIdentityQuery(s.db, m).First(&existing).Error
	if err == nil {
		// Update mutable metadata.
		moved := moveAddress && strings.TrimSpace(m.SourceURL) != "" && existing.SourceURL != strings.TrimSpace(m.SourceURL)
		if err := s.updateModelMetadata(a, &existing, m, moved); err != nil {
			return nil, err
		}
		if moved {
			s.Bus.PublishChange("model", uintKey(existing.ID), "source_url")
		}
		if err := s.db.First(&existing, existing.ID).Error; err != nil {
			return nil, err
		}
		return &existing, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	// Another registration can insert the same identity after the lookup.
	// Keep its metadata and reuse the committed artifact instead of surfacing
	// a unique-index error or overwriting the winner's fields.
	model, _, err := s.insertModel(a, m)
	return model, err
}

// updateModelMetadata writes m's mutable metadata onto existing, and m's
// address when moveAddress, with a's event when a is not nil.
func (s *Store) updateModelMetadata(a *Audit, existing, m *Model, moveAddress bool) error {
	fields := map[string]any{
		"name": m.Name, "arch": m.Arch, "quant_label": m.QuantLabel,
		"weight_bytes": m.WeightBytes, "dtype": m.Dtype, "meta": m.Meta,
		"image_id": m.ImageID, "readme": m.README, "logo_path": m.LogoPath,
		"origin_created_at": m.OriginCreatedAt, "origin_updated_at": m.OriginUpdatedAt,
		"context_length": m.ContextLength, "precision": m.Precision,
	}
	if moveAddress {
		fields["source_url"] = strings.TrimSpace(m.SourceURL)
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(existing).Updates(fields).Error; err != nil || a == nil {
			return err
		}
		obj := modelAuditObject(existing)
		if m.Name != "" {
			obj.Name = m.Name
		}
		return s.recordAudit(tx, *a, obj)
	})
	if a != nil {
		err = s.settleAudit(*a, err)
	}
	return err
}
