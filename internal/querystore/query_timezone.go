package querystore

import (
	"context"

	"go.kenn.io/docbank/internal/query"
)

type queryDefaultZoneKey struct{}

// WithQueryDefaultTimezone supplies the validated vault default to every query consumer.
func WithQueryDefaultTimezone(ctx context.Context, zone string) context.Context {
	return context.WithValue(ctx, queryDefaultZoneKey{}, zone)
}

// QueryDefaultZone returns the configured zone or the embedded default.
func QueryDefaultZone(ctx context.Context) string {
	zone, _ := ctx.Value(queryDefaultZoneKey{}).(string)
	if zone == "" {
		return "UTC" // Embedded callers without configured web settings use the documented default.
	}
	return zone
}

// Each saved scope keeps its own zone. The first dated scope supplies the
// receipt echo; its nested predicates still execute with their own zones.
func resolveDocumentDateZones(resolved *query.ResolvedQuery, defaultZone string) (string, bool) {
	var zone string
	var defaulted bool
	if query.UsesDocumentDate(resolved.Query) {
		defaulted = resolved.Query.Timezone == nil
		if defaulted {
			zone := defaultZone
			resolved.Query.Timezone = &zone
		}
		zone = *resolved.Query.Timezone
	}
	var visit func(*query.ResolvedExpression)
	visit = func(e *query.ResolvedExpression) {
		if e == nil {
			return
		}
		if e.Saved != nil {
			z, d := resolveDocumentDateZones(e.Saved, defaultZone)
			if zone == "" && z != "" {
				zone, defaulted = z, d
			}
		}
		for _, child := range e.Children {
			visit(child)
		}
	}
	visit(resolved.Expression)
	return zone, defaulted
}
