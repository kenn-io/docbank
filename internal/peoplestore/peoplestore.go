// Package peoplestore owns people, document participants, events, and email metadata.
package peoplestore

import (
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
)

// People is the part of the store that this package owns, on top of the areas it uses.
type People struct {
	*querystore.Query
	*photostore.Photos
	*processingstore.Processing
	*corestore.Core

	maxPeopleInputRows int // Test override; zero uses document.MaxPersonEdgesPerVersion+1.
}
