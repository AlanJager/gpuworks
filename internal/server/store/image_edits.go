package store

import (
	"errors"
	"fmt"

	"gorm.io/gorm"
)

// DeleteImage deletes one custom/community version, its node distribution
// rows, and the series shell when this was its last version. A version that
// anything references (ImageReferenceCounts) is refused, by the same rule that
// keeps a referenced system image deprecated rather than deleted. a is who
// deletes it: the version, and the series when it goes too, get their
// events in the same transaction.
func (s *Store) DeleteImage(a Audit, id uint) error {
	image, err := s.GetImage(id)
	if err != nil {
		return err
	}
	if !deletableImageSource(image.Source) {
		return fmt.Errorf("%w: official image versions cannot be deleted", ErrCatalogManaged)
	}
	kinds, err := imageReferenceKinds(s.db, []string{image.ImageRef})
	if err != nil {
		return err
	}
	if refused := imageInUse(kinds); refused != nil {
		return refused
	}
	if err := s.settleAudit(a, s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("image_version_id = ?", id).Delete(&ImageNode{}).Error; err != nil {
			return err
		}
		if err := tx.Delete(&Image{}, id).Error; err != nil {
			return err
		}
		objs := []AuditObject{imageAuditObject(image)}
		var remaining int64
		if err := tx.Model(&Image{}).Where("series_id = ?", image.SeriesID).Count(&remaining).Error; err != nil {
			return err
		}
		if remaining == 0 {
			// The series goes with its last version, and gets its own
			// event (ADR 0104 decision 2).
			var series ImageSeries
			if err := tx.Select("id", "name").First(&series, image.SeriesID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			} else if err == nil {
				if err := tx.Delete(&ImageSeries{}, image.SeriesID).Error; err != nil {
					return err
				}
				objs = append(objs, imageSeriesAuditObject(&series))
			}
		}
		return s.recordAudits(tx, a, objs)
	})); err != nil {
		return err
	}
	s.Bus.PublishChange("image", image.ImageRef, "deleted")
	return nil
}

// DeleteImageSeries deletes a custom/community series and all of its versions
// after proving that no version is referenced. a is who deletes it: the
// series and each version get their events in the same transaction.
func (s *Store) DeleteImageSeries(a Audit, id uint) error {
	series, err := s.GetImageSeries(id)
	if err != nil {
		return err
	}
	if !deletableImageSource(series.Source) {
		return fmt.Errorf("%w: official image series cannot be deleted", ErrCatalogManaged)
	}
	versions, err := s.VersionsForSeries(id)
	if err != nil {
		return err
	}
	refs := make([]string, 0, len(versions))
	ids := make([]uint, 0, len(versions))
	for _, image := range versions {
		refs = append(refs, image.ImageRef)
		ids = append(ids, image.ID)
	}
	kinds, err := imageReferenceKinds(s.db, refs)
	if err != nil {
		return err
	}
	if refused := imageInUse(kinds); refused != nil {
		return refused
	}
	if err := s.settleAudit(a, s.db.Transaction(func(tx *gorm.DB) error {
		// The versions as the transaction deletes them, each with its own
		// event after the series' (ADR 0104 decision 2).
		var gone []Image
		if len(ids) > 0 {
			if err := tx.Select("id", "image_ref").Where("series_id = ?", id).Order("id").Find(&gone).Error; err != nil {
				return err
			}
			if err := tx.Where("image_version_id IN ?", ids).Delete(&ImageNode{}).Error; err != nil {
				return err
			}
			if err := tx.Where("series_id = ?", id).Delete(&Image{}).Error; err != nil {
				return err
			}
		}
		result := tx.Delete(&ImageSeries{}, id)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		objs := []AuditObject{imageSeriesAuditObject(series)}
		for i := range gone {
			objs = append(objs, imageAuditObject(&gone[i]))
		}
		return s.recordAudits(tx, a, objs)
	})); err != nil {
		return err
	}
	s.Bus.PublishChange("image", series.Name, "series_deleted")
	return nil
}

// SetImageSeriesEnabled offers a series or stops offering it; a is who
// changes it.
func (s *Store) SetImageSeriesEnabled(a Audit, id uint, enabled bool) (*ImageSeries, error) {
	row, err := s.updateImageSeries(a, id, map[string]any{"enabled": enabled})
	if err == nil {
		s.Bus.PublishChange("image", row.Name, "series_enabled")
	}
	return row, err
}

// UpdateImageSeriesCommon updates the operator-owned candidate chips without
// changing series identity, source, or enabled state; a is who changes them.
func (s *Store) UpdateImageSeriesCommon(a Audit, id uint, commonArgs, commonEnv string) (*ImageSeries, error) {
	row, err := s.updateImageSeries(a, id, map[string]any{"common_args": commonArgs, "common_env": commonEnv})
	if err == nil {
		s.Bus.PublishChange("image", row.Name, "series_common_updated")
	}
	return row, err
}

// updateImageSeries writes columns of series id and returns it as stored,
// with a's event in the same transaction.
func (s *Store) updateImageSeries(a Audit, id uint, columns map[string]any) (*ImageSeries, error) {
	var row ImageSeries
	err := s.auditedWrite(a, func(tx *gorm.DB) (AuditObject, error) {
		result := tx.Model(&ImageSeries{}).Where("id = ?", id).Updates(columns)
		if result.Error != nil {
			return AuditObject{}, result.Error
		}
		if result.RowsAffected == 0 {
			return AuditObject{}, ErrNotFound
		}
		if err := tx.First(&row, id).Error; err != nil {
			return AuditObject{}, err
		}
		return imageSeriesAuditObject(&row), nil
	})
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// SetImageEnabled offers a version or stops offering it; a is who changes
// it.
func (s *Store) SetImageEnabled(a Audit, id uint, enabled bool) (*Image, error) {
	return s.UpdateImageVersion(a, id, nil, &enabled)
}

// UpdateImageRegistrySources replaces one version's acquisition addresses and
// nothing else. Every other field stays catalog-owned for an official image,
// but which addresses this cluster can fetch an image from is
// deployment data the catalog cannot know: an official version whose registry
// is unreachable here still has to be fetchable from an HTTP archive. a is
// who changes them.
func (s *Store) UpdateImageRegistrySources(a Audit, id uint, sources string) (*Image, error) {
	return s.UpdateImageVersion(a, id, &sources, nil)
}

// UpdateImageVersion writes a version's acquisition addresses (sources, when
// not nil) and whether it is offered (enabled, when not nil) in one
// transaction with a's event, and returns the version as stored.
func (s *Store) UpdateImageVersion(a Audit, id uint, sources *string, enabled *bool) (*Image, error) {
	columns := map[string]any{}
	if sources != nil {
		columns["registry_sources"] = *sources
	}
	if enabled != nil {
		columns["enabled"] = *enabled
	}
	var image Image
	err := s.auditedWrite(a, func(tx *gorm.DB) (AuditObject, error) {
		if err := tx.First(&image, id).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			return AuditObject{}, ErrNotFound
		} else if err != nil {
			return AuditObject{}, err
		}
		if len(columns) > 0 {
			if err := tx.Model(&Image{}).Where("id = ?", id).Updates(columns).Error; err != nil {
				return AuditObject{}, err
			}
		}
		if err := tx.First(&image, id).Error; err != nil {
			return AuditObject{}, err
		}
		return imageAuditObject(&image), nil
	})
	if err != nil {
		return nil, err
	}
	if sources != nil {
		s.Bus.PublishChange("image", image.ImageRef, "runspec_updated")
	}
	if enabled != nil {
		s.Bus.PublishChange("image", image.ImageRef, "enabled")
	}
	return &image, nil
}

// imageAuditObject is image version i as an audit object: platform data,
// named by its reference.
func imageAuditObject(i *Image) AuditObject {
	return AuditObject{Kind: AuditObjectImage, ID: AuditObjectID(i.ID), Name: i.ImageRef}
}

// imageSeriesAuditObject is image series se as an audit object: platform
// data, named by its name.
func imageSeriesAuditObject(se *ImageSeries) AuditObject {
	return AuditObject{Kind: AuditObjectImageSeries, ID: AuditObjectID(se.ID), Name: se.Name}
}
