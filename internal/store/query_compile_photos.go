package store

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/docbank/document"
	"golang.org/x/text/cases"

	"go.kenn.io/docbank/internal/query"
)

func compilePhotoAssetPredicate(predicate string, args ...any) compiledQueryFragment {
	return compiledQueryFragment{sql: `EXISTS (SELECT 1 FROM photo_files pf JOIN photo_assets pa ON pa.asset_id=pf.asset_id WHERE pf.node_id=n.id AND ` + predicate + `)`, args: args}
}

func (c queryCompiler) compilePhotoVersionPredicate(predicate func(alias string) string, args ...any) compiledQueryFragment {
	if c.photoDisplayNode {
		return compiledQueryFragment{sql: `EXISTS (SELECT 1 FROM content_versions v WHERE v.version_id=n.current_version_id AND ` + predicate("v") + `)`, args: args}
	}
	if c.photoDisplayMetadata {
		return compiledQueryFragment{sql: `EXISTS (SELECT 1 FROM photo_files member
 JOIN photo_assets asset ON asset.asset_id=member.asset_id
 JOIN photo_files display ON display.file_id=asset.display_file_id
 JOIN nodes display_node ON display_node.id=display.node_id
 JOIN content_versions v ON v.version_id=display_node.current_version_id
 WHERE member.node_id=n.id AND ` + predicate("v") + `)`, args: args}
	}
	return compiledQueryFragment{sql: predicate("cv"), args: args}
}

func (c queryCompiler) compilePhotoDecisionPredicate(predicate string, args ...any) compiledQueryFragment {
	if c.photoDisplayMetadata {
		return compiledQueryFragment{sql: `EXISTS (SELECT 1 FROM photo_files member
 JOIN photo_assets asset ON asset.asset_id=member.asset_id
 JOIN photo_files pf ON pf.file_id=asset.display_file_id
 WHERE member.node_id=n.id AND ` + predicate + `)`, args: args}
	}
	return compiledQueryFragment{sql: `EXISTS (SELECT 1 FROM photo_files pf WHERE pf.node_id=n.id AND pf.role<>'sidecar' AND ` + predicate + `)`, args: args}
}

func isPhotoScalarField(field string) bool {
	return query.IsQualityField(field) || slices.Contains([]string{"xmp", "rating", "rating_min", "rating_max", "flag", "label", "kind", "camera", "lens", "location", "iso", "iso_min", "iso_max", "capture_after", "capture_before", "gps", "asset", "set"}, field)
}

// photoXMPQueueRestricted identifies queries whose every match must belong to
// the unsettled queue. Negated or alternative non-XMP matches need the full library.
func photoXMPQueueRestricted(value query.Query) bool {
	expression, err := query.ParseExpression(value.Text, value.Syntax)
	return err == nil && photoXMPRequired(expression)
}

func photoXMPRequired(expression *query.Expression) bool {
	switch expression.Kind {
	case query.ExpressionField:
		return expression.Field == "xmp" && len(expression.Children) == 1 && expression.Children[0].Kind == query.ExpressionTerm
	case query.ExpressionAnd:
		return slices.ContainsFunc(expression.Children, photoXMPRequired)
	case query.ExpressionOr:
		return len(expression.Children) > 0 && !slices.ContainsFunc(expression.Children, func(child *query.Expression) bool { return !photoXMPRequired(child) })
	default:
		return false
	}
}

func (c queryCompiler) compilePhotoMetadataPredicate(headsFirst bool, predicate string, args ...any) compiledQueryFragment {
	if c.photoDisplayMetadata && c.photoMetadataSet {
		metadata := `photo_technical_metadata p
 CROSS JOIN source_metadata_heads h ON h.generation_id=p.generation_id`
		if headsFirst {
			metadata = `source_metadata_heads h
 CROSS JOIN photo_technical_metadata p ON p.generation_id=h.generation_id`
		}
		// Like xmp, match assets once, then expand them to their members.
		return compiledQueryFragment{sql: `n.id IN (WITH m AS MATERIALIZED (
 SELECT asset.asset_id FROM ` + photoJoins(metadata+`
 CROSS JOIN content_versions v ON v.blob_hash=h.source_sha256
 CROSS JOIN nodes dn ON dn.id=v.node_id AND dn.current_version_id=v.version_id
 CROSS JOIN photo_files display ON display.node_id=dn.id
 CROSS JOIN photo_assets asset ON asset.asset_id=display.asset_id AND asset.display_file_id=display.file_id
 WHERE `+predicate+`)
 SELECT member.node_id FROM m CROSS JOIN photo_files member ON member.asset_id=m.asset_id)`, c.postgres), args: args}
	}
	return c.compilePhotoVersionPredicate(func(alias string) string {
		return `EXISTS (SELECT 1 FROM source_metadata_heads h JOIN photo_technical_metadata p ON p.generation_id=h.generation_id WHERE h.source_sha256=` + alias + `.blob_hash AND ` + predicate + `)`
	}, args...)
}

type photoMetadataDensityError struct{ error }

func (err photoMetadataDensityError) Unwrap() error { return err.error }

func (c queryCompiler) compilePhotoTextMetadataPredicate(value, predicate string, args ...any) (compiledQueryFragment, error) {
	headsFirst := false
	if c.photoMetadataDensity != nil {
		var err error
		headsFirst, err = c.photoMetadataDensity(value)
		if err != nil {
			return compiledQueryFragment{}, photoMetadataDensityError{err}
		}
	}
	return c.compilePhotoMetadataPredicate(headsFirst, predicate, args...), nil
}

func (c queryCompiler) compilePhotoScalarPredicate(field, value string) (compiledQueryFragment, error) {
	if query.IsQualityField(field) {
		if field == "unevaluated" {
			if value != "true" {
				return compiledQueryFragment{}, errors.New("unevaluated must be true")
			}
		} else {
			normalized, err := query.NormalizeQualityOperand(value)
			if err != nil {
				return compiledQueryFragment{}, err
			}
			value = normalized
		}
		return c.compilePhotoQualityPredicate(field, value)
	}
	switch field {
	case "xmp":
		if err := query.ValidateTextOperand(field, value); err != nil {
			return compiledQueryFragment{}, err
		}
		originals := `SELECT f.node_id,f.asset_id FROM ` + photoJoins(photoXMPCandidatesSQL, c.postgres) + ` WHERE f.eligible AND f.pending`
		if strings.EqualFold(value, PhotoXMPStateConflict) {
			originals = `SELECT f.node_id,f.asset_id FROM ` + photoJoins(photoXMPCandidatesSQL, c.postgres) + ` WHERE f.eligible AND f.conflicts<>0`
		}

		if c.photoDisplayMetadata {
			// Check each original once, then expand matching assets to their members.
			return compiledQueryFragment{sql: `n.id IN (WITH xf AS MATERIALIZED (` + originals + `) SELECT pf.node_id FROM xf ` + photoJoins(`CROSS JOIN photo_files pf ON pf.asset_id=xf.asset_id)`, c.postgres)}, nil
		}
		return compiledQueryFragment{sql: `n.id IN (SELECT node_id FROM (` + originals + `))`}, nil
	case "rating", "rating_min", "rating_max":
		n, err := query.ParseSizeOperand(value)
		if err != nil || n > 5 {
			return compiledQueryFragment{}, errors.New("rating must be 0 through 5")
		}
		operator := "="
		if field == "rating_min" {
			operator = ">="
		}
		if field == "rating_max" {
			operator = "<="
		}
		return c.compilePhotoDecisionPredicate("pf.rating"+operator+"?", n), nil
	case "flag", "label":
		if err := query.ValidateTextOperand(field, value); err != nil {
			return compiledQueryFragment{}, err
		}
		return c.compilePhotoDecisionPredicate("pf."+field+"=?", value), nil
	case "set":
		if err := query.ValidateTextOperand(field, value); err != nil {
			return compiledQueryFragment{}, err
		}
		return compilePhotoAssetPredicate(`EXISTS (SELECT 1 FROM photo_set_members sm JOIN photo_sets ps ON ps.set_id=sm.set_id WHERE sm.asset_id=pa.asset_id AND sm.set_id=? AND ps.deleted_at IS NULL)`, value), nil
	case "kind", "asset":
		if err := query.ValidateTextOperand(field, value); err != nil {
			return compiledQueryFragment{}, err
		}
		column := "pa.kind"
		if field == "asset" {
			column = "pa.asset_id"
		}
		return compilePhotoAssetPredicate(column+`=?`, value), nil
	case compiledLocationField:
		if err := query.ValidateTextOperand(field, value); err != nil {
			return compiledQueryFragment{}, err
		}
		return c.compilePhotoTextMetadataPredicate(value, `p.location_label=?`, storedString(c.postgres, value))
	case compiledCameraField, compiledLensField:
		if err := query.ValidateTextOperand(field, value); err != nil {
			return compiledQueryFragment{}, err
		}
		folded := cases.Fold().String(value)
		return c.compilePhotoTextMetadataPredicate(value, `(p.`+field+`_make_folded=? OR p.`+field+`_model_folded=?)`, storedString(c.postgres, folded), storedString(c.postgres, folded))
	case "iso", "iso_min", "iso_max":
		n, err := query.ParseSizeOperand(value)
		if err != nil {
			return compiledQueryFragment{}, fmt.Errorf("ISO %s: %w", field, err)
		}
		operator := "="
		if field == "iso_min" {
			operator = ">="
		}
		if field == "iso_max" {
			operator = "<="
		}
		return c.compilePhotoMetadataPredicate(false, `p.iso `+operator+` ?`, n), nil
	case "capture_after", "capture_before":
		_, err := query.CaptureDateKey(value)
		if err != nil {
			return compiledQueryFragment{}, err
		}
		operator := ">="
		if field == "capture_before" {
			operator = "<"
		}
		// The timeline day places photo files; other versions, such as an EXIF JPEG with no photo row, match their own
		// capture date. The second branch's guard against a timeline row would be redundant even when one exists:
		// photo_timeline_refresh derives pl.day's EXIF component from this same source_metadata_heads/
		// photo_technical_metadata join on the version's blob_hash, and photo_technical_metadata only ever sets
		// capture_date alongside a non-empty capture_sort_key, so a placed file's EXIF day already equals pl.day.
		return c.compilePhotoVersionPredicate(func(alias string) string {
			return photoCaptureDatePredicate(alias, operator, "?")
		}, value, value), nil
	case "gps":
		bounds, err := query.ParseGPSOperand(value)
		if err != nil {
			return compiledQueryFragment{}, err
		}
		return c.compilePhotoGPSPredicate(bounds), nil
	default:
		return compiledQueryFragment{}, compileExpressionError(0, len(value), "unsupported photo operand")
	}
}

func (c queryCompiler) compilePhotoGPSPredicate(bounds query.GPSBounds) compiledQueryFragment {
	south, _ := strconv.ParseFloat(bounds.South, 64)
	west, _ := strconv.ParseFloat(bounds.West, 64)
	north, _ := strconv.ParseFloat(bounds.North, 64)
	east, _ := strconv.ParseFloat(bounds.East, 64)
	operator := ` AND `
	if west > east {
		operator = ` OR `
	}
	return c.compilePhotoMetadataPredicate(false, `p.latitude>=? AND p.latitude<=? AND (p.longitude>=?`+operator+`p.longitude<=?)`, south, north, west, east)
}

func (c queryCompiler) compilePhotoFilters(filters query.Filters, start, end int) (compiledQueryFragment, error) {
	parts := []compiledQueryFragment{}
	for _, bound := range query.QualityBounds(filters) {
		if bound.Value != nil {
			part, err := c.compilePhotoQualityPredicate(bound.Field, *bound.Value)
			if err != nil {
				return compiledQueryFragment{}, err
			}
			parts = append(parts, part)
		}
	}
	if filters.Unevaluated {
		part, err := c.compilePhotoQualityPredicate("unevaluated", "true")
		if err != nil {
			return compiledQueryFragment{}, err
		}
		parts = append(parts, part)
	}
	for _, bound := range []struct {
		field string
		value *int64
	}{{"rating_min", filters.RatingMin}, {"rating_max", filters.RatingMax}} {
		if bound.value != nil {
			part, err := c.compileScalarPredicate(bound.field, strconv.FormatInt(*bound.value, 10), start, end)
			if err != nil {
				return compiledQueryFragment{}, err
			}
			parts = append(parts, part)
		}
	}
	for _, set := range []struct {
		field  string
		values []string
	}{{"flag", filters.Flags}, {"label", filters.Labels}, {"kind", filters.Kinds}, {"camera", filters.Cameras}, {"lens", filters.Lenses}, {compiledLocationField, filters.Locations}, {"asset", filters.AssetIDs}, {"set", filters.SetIDs}, {"person", filters.PersonIDs}} {
		matches := []compiledQueryFragment{}
		for _, v := range set.values {
			part, err := c.compileScalarPredicate(set.field, v, start, end)
			if err != nil {
				return compiledQueryFragment{}, err
			}
			matches = append(matches, part)
		}
		parts = append(parts, joinCompiledFragments(matches, ` OR `))
	}
	for _, bound := range []struct {
		field string
		value *int64
	}{{"iso_min", filters.ISOMin}, {"iso_max", filters.ISOMax}} {
		if bound.value != nil {
			part, err := c.compileScalarPredicate(bound.field, strconv.FormatInt(*bound.value, 10), start, end)
			if err != nil {
				return compiledQueryFragment{}, err
			}
			parts = append(parts, part)
		}
	}
	for _, bound := range []struct{ field, value string }{{"capture_after", filters.CaptureAfter}, {"capture_before", filters.CaptureBefore}} {
		if bound.value != "" {
			part, err := c.compileScalarPredicate(bound.field, bound.value, start, end)
			if err != nil {
				return compiledQueryFragment{}, err
			}
			parts = append(parts, part)
		}
	}
	if filters.GPSBounds != nil {
		b := filters.GPSBounds
		part, err := c.compileScalarPredicate("gps", strings.Join([]string{b.South, b.West, b.North, b.East}, ","), start, end)
		if err != nil {
			return compiledQueryFragment{}, err
		}
		parts = append(parts, part)
	}
	return joinCompiledFragments(parts, ` AND `), nil
}

func (c queryCompiler) compilePhotoQualityPredicate(field, value string) (compiledQueryFragment, error) {
	fingerprints, err := document.CurrentPhotoQualityFingerprints()
	if err != nil {
		return compiledQueryFragment{}, err
	}
	quality := func(alias string) string {
		return `EXISTS (SELECT 1 FROM photo_quality_signals q WHERE q.content_version_id=` + alias + `.version_id
 AND q.evaluator_fingerprint=? AND q.state='ready'`
	}
	args := []any{fingerprints.Evaluator}
	if field == "unevaluated" {
		return c.compilePhotoVersionPredicate(func(alias string) string {
			return liveIncludedPhotoDisplayPredicate(alias) + ` AND NOT ` + quality(alias) + `)`
		}, args...), nil
	}
	number, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return compiledQueryFragment{}, fmt.Errorf("parsing quality bound %s: %w", field, err)
	}
	column, operator := strings.TrimSuffix(field, "_min"), ">="
	if maxColumn, ok := strings.CutSuffix(field, "_max"); ok {
		column = maxColumn
		operator = "<="
	}
	args = append(args, number)
	return c.compilePhotoVersionPredicate(func(alias string) string {
		return quality(alias) + ` AND q.` + column + operator + ` ?)`
	}, args...), nil
}

// photoCaptureDatePredicate keeps checkout year selection and photo queries on
// the same timeline/source-metadata date rule. The parameter may occur twice.
func photoCaptureDatePredicate(alias, operator, parameter string) string {
	timeline := `SELECT 1 FROM photo_files tf JOIN photo_timeline pl ON pl.file_id=tf.file_id WHERE tf.node_id=` + alias + `.node_id`
	return `(EXISTS (` + timeline + ` AND pl.day` + operator + ` ` + parameter + `) OR EXISTS (` +
		`SELECT 1 FROM source_metadata_heads h JOIN photo_technical_metadata p ON p.generation_id=h.generation_id WHERE h.source_sha256=` + alias + `.blob_hash AND p.capture_date<>'' AND p.capture_date` + operator + ` ` + parameter + `))`
}
