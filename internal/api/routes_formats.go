package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/docbank/document"
	documentcoverage "go.kenn.io/docbank/document/coverage"
	"go.kenn.io/docbank/internal/processing"
)

func validateFormatQuery(family, format, extension string) error {
	if format != "" && extension != "" {
		return errors.New("exactly one of format or extension may be set")
	}
	for _, field := range []struct {
		name  string
		value string
		limit int
	}{
		{name: "family", value: family, limit: 64},
		{name: "format", value: format, limit: 64},
		{name: "extension", value: extension, limit: 16},
	} {
		if len(field.value) > field.limit {
			return fmt.Errorf("%s must not exceed %d bytes", field.name, field.limit)
		}
	}
	return nil
}

func registerFormatRoutes(api huma.API, d Deps) {
	var snapshot document.FormatCoverageV1
	var snapshotErr error
	if d.Processing != nil {
		snapshot = d.Processing.FormatCoverage()
	} else {
		snapshot, snapshotErr = processing.ComputeFormatCoverage(nil, processing.SourceMetadataImplementationID)
	}

	type formatCoverageOutput struct{ Body FormatCoverageResponse }
	huma.Register(api, huma.Operation{
		OperationID: "readFormatCapabilities", Method: http.MethodGet,
		Path: "/api/v1/formats/capabilities", Summary: "Read per-format capability coverage",
	}, func(_ context.Context, in *struct {
		Family    string `query:"family" maxLength:"64"`
		Format    string `query:"format" maxLength:"64"`
		Extension string `query:"extension" maxLength:"16"`
	}) (*formatCoverageOutput, error) {
		if err := validateFormatQuery(in.Family, in.Format, in.Extension); err != nil {
			return nil, NewError(http.StatusUnprocessableEntity, "invalid_format_query", err.Error())
		}
		if snapshotErr != nil {
			return nil, FromStoreError(snapshotErr)
		}
		coverage := snapshot
		if in.Family != "" {
			var families []string
			for _, format := range coverage.Formats {
				families = append(families, format.QueryFamily)
			}
			slices.Sort(families)
			families = slices.Compact(families)
			if !slices.Contains(families, in.Family) {
				return nil, NewError(http.StatusUnprocessableEntity, "invalid_format_query",
					fmt.Sprintf("unknown family %q; use one of %s", in.Family, strings.Join(families, ", ")))
			}
		}

		var lookup *document.FormatLookupV1
		selector := in.Format
		if selector == "" {
			selector = in.Extension
		}
		if selector != "" {
			resolved := documentcoverage.Lookup(coverage, selector)
			lookup = &resolved
		}

		filtered := make([]document.FormatCapabilityV1, 0, len(coverage.Formats))
		for _, format := range coverage.Formats {
			if in.Family != "" && format.QueryFamily != in.Family {
				continue
			}
			if lookup != nil && (lookup.Format == nil || lookup.Format.ID != format.ID) {
				continue
			}
			filtered = append(filtered, format)
		}
		coverage.Formats = filtered
		return &formatCoverageOutput{Body: FormatCoverageResponse{
			FormatCoverageV1: coverage, Lookup: lookup,
		}}, nil
	})
}
