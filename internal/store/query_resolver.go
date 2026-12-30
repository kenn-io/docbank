package store

import (
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
)

var _ query.Resolver = querystore.QueryResolver{}
