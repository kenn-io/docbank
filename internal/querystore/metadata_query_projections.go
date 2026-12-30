package querystore

import (
	"go.kenn.io/docbank/internal/query"
)

func SavedQueryPhotoScope(kind string, payload []byte) (int, error) {
	if kind != SavedQueryKindQuery {
		return 0, nil
	}
	value, err := query.Parse(payload)
	if err != nil {
		return 0, err
	}
	if len(value.Filters.Kinds) == 0 {
		return 0, nil
	}
	for _, kind := range value.Filters.Kinds {
		if kind != "photo" && kind != "video" {
			return 0, nil
		}
	}
	return 1, nil
}
