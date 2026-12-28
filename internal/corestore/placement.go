package corestore

import (
	"fmt"

	"go.kenn.io/kit/packstore"
)

func LooseEncodingName(value packstore.LooseEncoding) (string, error) {
	switch value {
	case packstore.LooseEncodingRaw:
		return LooseEncodingRaw, nil
	case packstore.LooseEncodingZstd:
		return LooseEncodingZstd, nil
	default:
		return "", fmt.Errorf("invalid placement loose encoding %d", value)
	}
}
