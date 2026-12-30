package photostore

import (
	"context"
)

// RepairPostgresPhotos repairs displays, then re-projects photo metadata, which
// records the recipe. PostgreSQL has no background job to do the latter.
func (s *Photos) RepairPostgresPhotos(ctx context.Context) error {
	if err := s.RepairPhotoDisplays(ctx); err != nil {
		return err
	}
	return s.RefreshTechnicalMetadata(ctx)
}
