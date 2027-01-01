package mcp

import (
	"maps"
	"math"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/loadfile"
	"go.kenn.io/docbank/internal/pdfstamp"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const (
	allocationIDField         = "allocation_id"
	jsonSchemaDraft           = "https://json-schema.org/draft/2020-12/schema"
	packageIDField            = "package_id"
	versionField              = "content_version_id"
	personIDField             = "person_id"
	schemaStateField          = "state"
	destinationPathField      = "destination_path"
	schemaSizeField           = "size"
	schemaSHA256Field         = "sha256"
	schemaRoleField           = "role"
	schemaVaultIDField        = "vault_id"
	schemaNodeIDField         = "node_id"
	schemaPathField           = "path"
	schemaRevisionField       = "revision"
	schemaLimitField          = "limit"
	schemaOffsetField         = "offset"
	schemaCursorField         = "cursor"
	schemaJobIDField          = "job_id"
	schemaCreatedAtField      = "created_at"
	jsonSchemaConst           = "const"
	jsonSchemaNumber          = "number"
	maxToolResponseBytes      = 1 << 20
	maxToolErrorBytes         = 1024
	maxPathBytes              = 16 << 10
	maxCursorBytes            = api.MaxDocumentCursorBytes
	maxPathCharacters         = 16 << 10
	maxCursorCharacters       = maxCursorBytes
	maxRenditionChars         = 16_000
	defaultRenditionChars     = 8_000
	maxPackageDiagnostics     = 250
	maxBatesLabels            = 250
	maxPhotoFacesToolPageSize = 100
	maxBatesAffixChars        = pdfstamp.MaxLabelPartChars
	maxBatesLabelChars        = pdfstamp.MaxLabelChars
)

type schema = map[string]any

func objectSchema(properties schema, required ...string) schema {
	result := schema{
		"type":                 "object", //nolint:goconst // JSON Schema vocabulary is intentionally repeated.
		"properties":           properties,
		"additionalProperties": false,
	}
	if len(required) != 0 {
		result["required"] = required
	}
	return result
}

func rootObjectSchema(properties schema, required ...string) schema {
	result := objectSchema(properties, required...)
	result["$schema"] = jsonSchemaDraft
	return result
}

func stringSchema(maxLength int) schema {
	result := schema{"type": "string"} //nolint:goconst // JSON Schema vocabulary is intentionally repeated.
	if maxLength > 0 {
		result["maxLength"] = maxLength
	}
	return result
}

func enumSchema(values ...string) schema { return schema{"type": "string", "enum": values} }

func booleanSchema() schema { return schema{"type": "boolean"} }

const minField = "minimum"

func integerSchema(minimum, maximum int64) schema {
	result := schema{"type": "integer", minField: minimum}
	if maximum > 0 {
		result["maximum"] = maximum
	}
	return result
}

func arraySchema(items schema, maximum int) schema {
	result := schema{"type": "array", "items": items} //nolint:goconst // JSON Schema vocabulary is intentionally repeated.
	if maximum > 0 {
		result["maxItems"] = maximum
	}
	return result
}

func uuidSchema() schema {
	return schema{
		"type": "string", "format": "uuid", "minLength": 36, "maxLength": 36, //nolint:goconst // JSON Schema vocabulary is intentionally repeated.
		"pattern": "^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$", //nolint:goconst // JSON Schema vocabulary is intentionally repeated.
	}
}

// anyUUIDSchema accepts any lowercase canonical UUID version, matching
// provider-assigned hosted vault IDs (such as UUIDv7).
func anyUUIDSchema() schema {
	return schema{
		"type": "string", "format": "uuid", "minLength": 36, "maxLength": 36,
		"pattern": "^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$",
	}
}

func sha256Schema() schema {
	return schema{"type": "string", "pattern": "^[0-9a-f]{64}$", "minLength": 64, "maxLength": 64}
}

func dateTimeSchema() schema {
	return schema{
		"type": "string", "format": "date-time", "maxLength": 64,
		"pattern": "^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.,][0-9]+)?(Z|[+-][0-9]{2}:[0-9]{2})$",
	}
}

func cursorSchema() schema {
	return schema{
		"type": "string", "maxLength": maxCursorCharacters,
		"pattern": "^[A-Za-z0-9_-]+\\.[A-Za-z0-9_-]+$",
	}
}

func packageImportOutputSchema() schema {
	return rootObjectSchema(withPrivateCache(schema{
		"operation_id": uuidSchema(), schemaJobIDField: uuidSchema(), packageIDField: uuidSchema(),
		"preflight_id": uuidSchema(), schemaStateField: enumSchema("queued", "running", "complete", "partial", "failed", "cancelled"),
		"failure_code": enumSchema(productionstore.PackageImportSourceChanged, productionstore.PackageImportStorageFull, productionstore.PackageImportAttemptFailed), "failure_hint": stringSchema(128),
		"committed": integerSchema(0, 100_000), schemaTotalField: integerSchema(1, 100_000),
		"gap_count": integerSchema(0, 100_000), "gaps": arraySchema(stringSchema(4096), 100),
		schemaCreatedAtField: dateTimeSchema(), "updated_at": dateTimeSchema(),
	}), cacheRequired("operation_id", schemaJobIDField, packageIDField, "preflight_id", schemaStateField, "committed", schemaTotalField, "gap_count", schemaCreatedAtField, "updated_at")...)
}

func getPackageImportSchemas() (schema, schema) {
	return rootObjectSchema(schema{"operation_id": uuidSchema()}, "operation_id"), packageImportOutputSchema()
}

func startPackageImportSchemas() (schema, schema) {
	return rootObjectSchema(schema{
		"preflight_id": uuidSchema(),
		"into":         schema{"type": "string", "minLength": 1, "maxLength": maxPathCharacters, "pattern": "^/"},
		"name":         schema{"type": "string", "minLength": 1, "maxLength": 128, "pattern": "^[A-Za-z0-9._-]+$"},
		"party":        stringSchema(64), "operation_id": uuidSchema(),
		"accept_partial": booleanSchema(), "index_supplied_text": booleanSchema(),
	}, "preflight_id", "into", "name", "operation_id", "accept_partial", "index_supplied_text"), packageImportOutputSchema()
}

func packageDiagnosticSchema() schema {
	return objectSchema(schema{
		"code": stringSchema(128), "severity": enumSchema("warning", "error", "blocking"),
		"load_file": stringSchema(4096), "row_id": stringSchema(loadfile.MaxFieldValueBytes), "row_ordinal": integerSchema(1, 0),
		"column": stringSchema(4096), "detail": stringSchema(1 << 16),
	}, "code", "severity")
}

func packagePreflightOutputSchema() schema {
	return rootObjectSchema(withPrivateCache(schema{
		"preflight_id": uuidSchema(), "source_kind": enumSchema("root", "container"), "source_ref": stringSchema(4096),
		"profile_sha256": sha256Schema(), "mapping_sha256": sha256Schema(), "manifest_sha256": sha256Schema(),
		"volumes": arraySchema(schema{"type": "object"}, 64), "records": integerSchema(0, 100_000),
		"pages": integerSchema(0, 1_000_000), "diagnostic_count": integerSchema(0, 0),
		"diagnostics": arraySchema(packageDiagnosticSchema(), maxPackageDiagnostics), "blocking": booleanSchema(),
		schemaCreatedAtField: dateTimeSchema(), "expires_at": dateTimeSchema(),
	}), cacheRequired("preflight_id", "source_kind", "source_ref", "profile_sha256", "mapping_sha256",
		"manifest_sha256", "volumes", "records", "pages", "diagnostic_count", "diagnostics", "blocking", schemaCreatedAtField, "expires_at")...)
}

func preflightLoadFilePackageSchemas() (schema, schema) {
	return rootObjectSchema(schema{
		"source_path":      schema{"type": "string", "minLength": 1, "maxLength": maxPathCharacters},
		"profile":          schema{"type": "string", "minLength": 1, "maxLength": 128},
		"page_map_profile": stringSchema(128), "encoding": schema{"type": "string", "minLength": 1, "maxLength": 64},
		"mapping_json": stringSchema(256 << 10),
	}, "source_path", "profile", "encoding"), packagePreflightOutputSchema()
}

func getPackagePreflightSchemas() (schema, schema) {
	return rootObjectSchema(schema{"preflight_id": uuidSchema()}, "preflight_id"), packagePreflightOutputSchema()
}

func listPackagePreflightDiagnosticsSchemas() (schema, schema) {
	return rootObjectSchema(schema{
			"preflight_id": uuidSchema(), "cursor": stringSchema(maxCursorCharacters), schemaLimitField: integerSchema(1, maxPackageDiagnostics),
		}, "preflight_id"), rootObjectSchema(withPrivateCache(schema{
			"diagnostics": arraySchema(packageDiagnosticSchema(), maxPackageDiagnostics), "total": integerSchema(0, 0),
			"next_cursor": stringSchema(maxCursorCharacters),
		}), cacheRequired("diagnostics", "total")...)
}

func custodianAssignmentSchema() schema {
	return objectSchema(custodianAssignmentProperties(), "assignment_id", "scope_kind", "raw_label", "rank", "basis", "source_ref", schemaRevisionField, "recorded_at")
}

func custodianAssignmentProperties() schema {
	return schema{
		"assignment_id": uuidSchema(), "scope_kind": enumSchema("package", "collection", "document"),
		packageIDField: uuidSchema(), "package_record_id": sha256Schema(), personIDField: uuidSchema(),
		"raw_label": stringSchema(200), "rank": enumSchema("primary", "additional"),
		"basis":      enumSchema("operator_assigned", "package_column", "transfer_record"),
		"source_ref": stringSchema(512), schemaRevisionField: integerSchema(1, 0), "recorded_at": dateTimeSchema(),
	}
}

func custodianPageOutputSchema() schema {
	return rootObjectSchema(withPrivateCache(schema{
		"items": arraySchema(custodianAssignmentSchema(), 250), "total": integerSchema(0, 0),
		"next_cursor": stringSchema(maxCursorCharacters),
	}), cacheRequired("items", "total")...)
}

func listPackageCustodiansSchemas() (schema, schema) {
	return rootObjectSchema(schema{
		packageIDField: uuidSchema(), "row_id": schema{"type": "string", "minLength": 64, "maxLength": 64, "pattern": "^[0-9a-f]{64}$",
			"description": "Return claims for this record only. Omit to return package-level defaults only."},
		"unresolved_only": booleanSchema(), "cursor": stringSchema(maxCursorCharacters), schemaLimitField: integerSchema(1, 250),
	}, packageIDField), custodianPageOutputSchema()
}

func findPeopleSchemas() (schema, schema) {
	person := objectSchema(schema{
		personIDField: uuidSchema(), "display_name": stringSchema(document.MaxPersonDisplayNameBytes), schemaStateField: enumSchema("provisional", "curated"),
		schemaRevisionField: integerSchema(1, 0), "created_at": dateTimeSchema(), "display_name_folded": stringSchema(0), "identity_label": stringSchema(0),
	}, personIDField, "display_name", schemaStateField, schemaRevisionField)
	return rootObjectSchema(schema{
			"query": stringSchema(document.MaxPersonDisplayNameBytes), "cursor": stringSchema(maxCursorCharacters), schemaLimitField: integerSchema(1, 250),
		}), rootObjectSchema(withPrivateCache(schema{
			"items": arraySchema(person, 250), "next_cursor": stringSchema(maxCursorCharacters), "same_name_continues": booleanSchema(),
		}), cacheRequired("items")...)
}

func personSchemaProperties() schema {
	return schema{
		personIDField: uuidSchema(), "display_name": stringSchema(document.MaxPersonDisplayNameBytes), "origin": stringSchema(64),
		schemaStateField: stringSchema(64), schemaRevisionField: integerSchema(1, 0), "created_at": dateTimeSchema(),
		"updated_at": dateTimeSchema(), "reached_through_person_id": uuidSchema(),
	}
}

func personIdentitySchema() schema {
	return objectSchema(schema{
		"identity_id": uuidSchema(), "kind": stringSchema(64), "value_display": stringSchema(document.MaxPersonIdentityValueBytes),
		"value_normalized": stringSchema(document.MaxPersonIdentityValueBytes), "scope_kind": stringSchema(document.MaxPersonIdentityScopeKindBytes), "scope_value": stringSchema(document.MaxPersonIdentityScopeValueBytes),
		"normalization": stringSchema(64), "origin": stringSchema(64), "evidence_kind": stringSchema(128),
		"evidence_id": stringSchema(document.MaxPersonEvidenceIDBytes), "confidence": stringSchema(64), "recorded_at": dateTimeSchema(),
	}, "identity_id", "kind", "value_display", "value_normalized", "normalization", "origin", "evidence_kind", "evidence_id", "confidence", "recorded_at")
}

func personExternalIdentitySchema() schema {
	return objectSchema(schema{
		"system": stringSchema(64), "archive_id": stringSchema(document.MaxPersonArchiveIDBytes), "uid": stringSchema(document.MaxPersonExternalUIDBytes),
		"uid_kind": stringSchema(64), "uid_state": stringSchema(64), "last_seen_revision": integerSchema(0, 0),
		"display_name_snapshot": stringSchema(document.MaxPersonDisplayNameSnapshotBytes), "linked_at": dateTimeSchema(), "updated_at": dateTimeSchema(),
	}, "system", "archive_id", "uid", "uid_kind", "uid_state", "display_name_snapshot", "linked_at", "updated_at")
}

func personDetailProperties() schema {
	properties := personSchemaProperties()
	properties["assertions_truncated"] = booleanSchema()
	properties["key_face_id"] = uuidSchema()
	properties["assertions"] = arraySchema(personAssertionSchema(stringSchema(64)), 1000)
	properties["identities"] = arraySchema(personIdentitySchema(), document.MaxPersonIdentitiesPerPerson)
	properties["assertions_next_cursor"] = uuidSchema()
	properties["external_identities"] = arraySchema(personExternalIdentitySchema(), document.MaxPersonExternalIdentities)
	return properties
}

func getPersonSchemas() (schema, schema) {
	return rootObjectSchema(schema{personIDField: uuidSchema(), "assertion_cursor": uuidSchema(), "assertion_limit": integerSchema(1, 1000)}, personIDField), rootObjectSchema(withPrivateCache(personDetailProperties()), cacheRequired(
		personIDField, "display_name", "origin", "state", schemaRevisionField, "created_at", "updated_at", "identities", "external_identities")...)
}

func resolvePackageCustodianSchemas() (schema, schema) {
	return rootObjectSchema(schema{
			"assignment_id": uuidSchema(), personIDField: uuidSchema(), "if_match_revision": integerSchema(1, 0),
		}, "assignment_id", personIDField, "if_match_revision"), rootObjectSchema(withPrivateCache(custodianAssignmentProperties()),
			cacheRequired("assignment_id", "scope_kind", "raw_label", "rank", "basis", "source_ref", schemaRevisionField, "recorded_at")...)
}

func assignPackageCustodianSchemas() (schema, schema) {
	return rootObjectSchema(schema{
			packageIDField: uuidSchema(), "row_id": schema{"type": "string", "minLength": 64, "maxLength": 64, "pattern": "^[0-9a-f]{64}$"},
			"raw_label": schema{"type": "string", "minLength": 1, "maxLength": document.MaxPersonDisplayNameBytes}, personIDField: uuidSchema(),
			"if_match_revision": integerSchema(1, 0),
		}, packageIDField, "raw_label", "if_match_revision"), rootObjectSchema(withPrivateCache(custodianAssignmentProperties()),
			cacheRequired("assignment_id", "scope_kind", "raw_label", "rank", "basis", "source_ref", schemaRevisionField, "recorded_at")...)
}

func listPackagesSchemas() (schema, schema) {
	return rootObjectSchema(schema{
			"direction": enumSchema("received", "produced"),
			"page_size": integerSchema(1, 250),
			"cursor":    uuidSchema(),
		}), rootObjectSchema(withPrivateCache(schema{
			"items":     arraySchema(schema{"type": "object"}, 250),
			"direction": enumSchema("received", "produced"),
			"after":     stringSchema(36), "next_after": stringSchema(36),
			schemaLimitField: integerSchema(1, 250),
		}), cacheRequired("items", schemaLimitField)...)
}

func getPackageSchemas() (schema, schema) {
	return rootObjectSchema(schema{packageIDField: uuidSchema()}, packageIDField), rootObjectSchema(withPrivateCache(schema{
		packageIDField: uuidSchema(), "snapshot_id": uuidSchema(),
		"direction": enumSchema("received", "produced"), "package_name": stringSchema(128),
		"party_label": stringSchema(64), "profile_sha256": sha256Schema(), "mapping_sha256": sha256Schema(),
		"manifest_sha256": sha256Schema(), "manifest_blob_sha256": sha256Schema(),
		"predecessor_package_id": uuidSchema(), "relation": stringSchema(64), "ingest_id": uuidSchema(),
		"export_plan_id": uuidSchema(), "produced_on": dateTimeSchema(), schemaStateField: stringSchema(32),
		schemaCreatedAtField: dateTimeSchema(), "completed_at": dateTimeSchema(),
		"member_count": integerSchema(0, 100_000), "page_count": integerSchema(0, 1_000_000),
		"profile_json": stringSchema(1 << 20), "mapping_json": stringSchema(1 << 20),
		"volumes": arraySchema(schema{"type": "object"}, 64),
	}), cacheRequired(packageIDField, "direction", "package_name", "party_label", "profile_sha256",
		"mapping_sha256", "manifest_sha256", "manifest_blob_sha256", schemaStateField, schemaCreatedAtField,
		"member_count", "page_count", "profile_json", "mapping_json", "volumes")...)
}

func listPackageMembersSchemas() (schema, schema) {
	return rootObjectSchema(schema{
			packageIDField: uuidSchema(), "after_ordinal": integerSchema(0, 100_000),
			"page_size": integerSchema(1, 250),
		}, packageIDField), rootObjectSchema(withPrivateCache(schema{
			"items":         arraySchema(schema{"type": "object"}, 250),
			"after_ordinal": integerSchema(0, 100_000), "next_after_ordinal": integerSchema(0, 100_000),
			schemaLimitField: integerSchema(1, 250),
		}), cacheRequired("items", schemaLimitField)...)
}

func getPackageRecordSchemas() (schema, schema) {
	return rootObjectSchema(schema{
			packageIDField: uuidSchema(), "row_id": sha256Schema(),
		}, packageIDField, "row_id"), rootObjectSchema(withPrivateCache(schema{
			packageIDField: uuidSchema(), "row_id": sha256Schema(), "load_file": stringSchema(4096),
			"row_ordinal": integerSchema(1, 100_000), "occurrence_id": stringSchema(32),
			"raw_json": stringSchema(1 << 20), "raw_sha256": sha256Schema(), "sensitive": booleanSchema(),
		}), cacheRequired(packageIDField, "row_id", "load_file", "row_ordinal", "occurrence_id", "raw_sha256", "sensitive")...)
}

func lookupBatesLabelSchemas() (schema, schema) {
	return rootObjectSchema(schema{
			"label": stringSchema(maxBatesLabelChars), packageIDField: uuidSchema(), "label_set": stringSchema(256),
			"provenance": enumSchema("received", "assigned"), "cursor": stringSchema(maxCursorCharacters),
			"page_size": integerSchema(1, 250),
		}, "label"), rootObjectSchema(withPrivateCache(schema{
			"items": arraySchema(schema{"type": "object"}, 250), "next_cursor": stringSchema(maxCursorCharacters),
			schemaLimitField: integerSchema(1, 250),
		}), cacheRequired("items", schemaLimitField)...)
}

func batesNamespaceSchema() schema {
	return objectSchema(schema{
		"namespace_id": uuidSchema(), "prefix": stringSchema(maxBatesAffixChars),
		"suffix": stringSchema(maxBatesAffixChars), "padding": integerSchema(1, pdfstamp.MaxPadding),
		schemaCreatedAtField: dateTimeSchema(),
	}, "namespace_id", "prefix", "suffix", "padding", schemaCreatedAtField)
}

func batesPageLabelSchema() schema {
	return objectSchema(schema{
		"ordinal":       integerSchema(1, maxBatesLabels),
		"occurrence_id": schema{"type": "string", "pattern": "^[0-9a-f]{32}$", "minLength": 32, "maxLength": 32},
		"source_page":   integerSchema(1, 0), "output_page": integerSchema(1, 0),
		"label": stringSchema(maxBatesLabelChars),
	}, "ordinal", "occurrence_id", "source_page", "output_page", "label")
}

func batesPreviewInputSchema() schema {
	return rootObjectSchema(schema{
		"namespace_id": uuidSchema(), "snapshot_id": uuidSchema(), "start_at": integerSchema(0, 9_999_999_999),
	}, "namespace_id", "snapshot_id", "start_at")
}

func batesReserveInputSchema() schema {
	return rootObjectSchema(schema{
		"operation_id": uuidSchema(), "snapshot_id": uuidSchema(), "recipe": batesRecipeSchema(),
	}, "operation_id", "snapshot_id", "recipe")
}

func batesPlanOutputSchema() schema {
	return rootObjectSchema(withPrivateCache(schema{
		"namespace": batesNamespaceSchema(), "start_sequence": integerSchema(1, 0),
		"end_sequence": integerSchema(1, 0), "labels": arraySchema(batesPageLabelSchema(), maxBatesLabels),
		"stamped_nothing": booleanSchema(),
	}), cacheRequired("namespace", "start_sequence", "end_sequence", "labels", "stamped_nothing")...)
}

func batesAllocationProperties() schema {
	return schema{
		allocationIDField: uuidSchema(), "namespace_id": uuidSchema(), "snapshot_id": uuidSchema(),
		"recipe_sha256": sha256Schema(), "request_sha256": sha256Schema(), schemaStateField: enumSchema("reserved", "committed"),
		"start_sequence": integerSchema(1, 0), "end_sequence": integerSchema(1, 0),
		"labels": arraySchema(batesPageLabelSchema(), maxBatesLabels), schemaCreatedAtField: dateTimeSchema(),
		"committed_at": dateTimeSchema(),
	}
}

func batesAllocationRequired() []string {
	return []string{allocationIDField, "namespace_id", "snapshot_id", "recipe_sha256", schemaStateField,
		"start_sequence", "end_sequence", "labels", schemaCreatedAtField}
}

func batesAllocationOutputSchema() schema {
	return rootObjectSchema(withPrivateCache(batesAllocationProperties()), cacheRequired(batesAllocationRequired()...)...)
}

func listBatesNamespacesSchemas() (schema, schema) {
	input := rootObjectSchema(schema{"cursor": uuidSchema(), schemaLimitField: integerSchema(1, maxBatesLabels)})
	output := rootObjectSchema(withPrivateCache(schema{
		"items": arraySchema(batesNamespaceSchema(), maxBatesLabels), "total": integerSchema(0, 0),
		"next_cursor": uuidSchema(),
	}), cacheRequired("items", "total")...)
	return input, output
}

func ensureBatesNamespaceSchemas() (schema, schema) {
	return rootObjectSchema(schema{
			"prefix": stringSchema(maxBatesAffixChars), "suffix": stringSchema(maxBatesAffixChars),
			"padding": integerSchema(1, pdfstamp.MaxPadding),
		}, "prefix", "padding"), rootObjectSchema(withPrivateCache(schema{
			"namespace_id": uuidSchema(), "prefix": stringSchema(maxBatesAffixChars),
			"suffix": stringSchema(maxBatesAffixChars), "padding": integerSchema(1, pdfstamp.MaxPadding),
			schemaCreatedAtField: dateTimeSchema(),
		}), cacheRequired("namespace_id", "prefix", "suffix", "padding", schemaCreatedAtField)...)
}

func previewBatesStampSchemas() (schema, schema) {
	return batesPreviewInputSchema(), batesPlanOutputSchema()
}

func reserveBatesRangeSchemas() (schema, schema) {
	return batesReserveInputSchema(), batesAllocationOutputSchema()
}

func getBatesAllocationSchemas() (schema, schema) {
	return rootObjectSchema(schema{allocationIDField: uuidSchema()}, allocationIDField), batesAllocationOutputSchema()
}

func batesExportPageReceiptSchema() schema {
	return objectSchema(schema{
		"ordinal": integerSchema(1, maxBatesLabels), "occurrence_id": stringSchema(128),
		"source_blob_sha256": sha256Schema(), "source_page": integerSchema(1, 0),
		"output_page": integerSchema(1, maxBatesLabels), "label": stringSchema(maxBatesLabelChars),
	}, "ordinal", "occurrence_id", "source_blob_sha256", "source_page", "output_page", "label")
}

func batesExportProperties() schema {
	allocation := objectSchema(batesAllocationProperties(), batesAllocationRequired()...)
	return schema{
		"recipe": schema{"type": "object"}, "allocation": allocation, "namespace": batesNamespaceSchema(),
		"artifact_id": uuidSchema(), allocationIDField: uuidSchema(), "blob_sha256": sha256Schema(),
		schemaSizeField: integerSchema(1, 0), "media_type": schema{"type": "string", jsonSchemaConst: batesExportMediaType},
		"page_count": integerSchema(1, maxBatesLabels), "recipe_sha256": sha256Schema(),
		"manifest_sha256": sha256Schema(), schemaStateField: schema{"type": "string", jsonSchemaConst: "verified"},
		schemaCreatedAtField: dateTimeSchema(), "pages": arraySchema(batesExportPageReceiptSchema(), maxBatesLabels),
	}
}

func batesExportOutputSchema() schema {
	return rootObjectSchema(withPrivateCache(batesExportProperties()), cacheRequired(
		"artifact_id", allocationIDField, "blob_sha256", "size", "media_type", "page_count",
		"recipe_sha256", "manifest_sha256", schemaStateField, schemaCreatedAtField, "pages")...)
}

func batesRecipeSchema() schema {
	return objectSchema(schema{
		"contract":     schema{"type": "string", jsonSchemaConst: "bates-stamp/v1"},
		"namespace_id": uuidSchema(), "prefix": stringSchema(maxBatesAffixChars),
		"suffix": stringSchema(maxBatesAffixChars), "padding": integerSchema(1, pdfstamp.MaxPadding),
		"start_at":      integerSchema(1, 9_999_999_999),
		"position":      enumSchema("top-left", "top-center", "top-right", "middle-left", "middle-center", "middle-right", "bottom-left", "bottom-center", "bottom-right"),
		"margin_points": integerSchema(0, 144), "font_name": schema{"type": "string", jsonSchemaConst: "Helvetica"},
		"font_size_points": schema{"type": "integer", jsonSchemaConst: 9}, "color": schema{"type": "string", jsonSchemaConst: "#000000"},
		"opacity": schema{"type": jsonSchemaNumber, jsonSchemaConst: 1}, "units": schema{"type": "string", jsonSchemaConst: "point"},
		"rotation_policy": schema{"type": "string", jsonSchemaConst: "follow_page"}, "restamp": schema{"type": "boolean", jsonSchemaConst: false},
		"engine_identity": objectSchema(schema{
			"name": schema{"type": "string", jsonSchemaConst: "pdfcpu"}, "version": schema{"type": "string", jsonSchemaConst: "v0.16.4"},
			"api":     schema{"type": "string", jsonSchemaConst: "AddWatermarksMap"},
			"options": schema{"type": "array", jsonSchemaConst: []string{"onTop=true", "update=restamp"}},
		}, "name", "version", "api", "options"),
	}, "contract", "namespace_id", "prefix", "suffix", "padding", "start_at", "position", "margin_points",
		"font_name", "font_size_points", "color", "opacity", "units", "rotation_policy", "restamp", "engine_identity")
}

func listBatesExportsSchemas() (schema, schema) {
	input := rootObjectSchema(schema{"after": uuidSchema(), schemaLimitField: integerSchema(1, maxBatesLabels)})
	output := rootObjectSchema(withPrivateCache(schema{
		"items": arraySchema(objectSchema(batesExportProperties(), "artifact_id", allocationIDField, "blob_sha256", "size", "media_type", "page_count", "recipe_sha256", "manifest_sha256", schemaStateField, schemaCreatedAtField, "pages"), maxBatesLabels),
		"total": integerSchema(0, 0), "next_after": uuidSchema(),
	}), cacheRequired("items", "total")...)
	return input, output
}

func getBatesExportSchemas() (schema, schema) {
	return rootObjectSchema(schema{allocationIDField: uuidSchema()}, allocationIDField), batesExportOutputSchema()
}

func publishBatesExportSchemas() (schema, schema) {
	return rootObjectSchema(schema{allocationIDField: uuidSchema(), "recipe": batesRecipeSchema()}, allocationIDField, "recipe"), batesExportOutputSchema()
}

func findBatesExportsSchemas() (schema, schema) {
	input := rootObjectSchema(schema{
		"bates_label": stringSchema(maxBatesLabelChars), "custodian_label": stringSchema(200), personIDField: uuidSchema(),
		"cursor": stringSchema(maxCursorCharacters), schemaLimitField: integerSchema(1, 250),
	})
	input["dependentSchemas"] = schema{
		"bates_label":     selectorExcludes("custodian_label", personIDField),
		"custodian_label": selectorExcludes("bates_label", personIDField),
		personIDField:     selectorExcludes("bates_label", "custodian_label"),
	}
	evidence := objectSchema(schema{
		"kind": enumSchema("label", "custodian"), "occurrence_id": stringSchema(128), "label": stringSchema(maxBatesLabelChars),
		"output_page": integerSchema(1, 1_000_000), "assignment_id": uuidSchema(), "scope_kind": enumSchema("package", "collection", "document"),
		"raw_label": stringSchema(200), personIDField: uuidSchema(), "rank": enumSchema("primary", "additional"),
		"basis": enumSchema("operator_assigned", "package_column", "transfer_record"), packageIDField: uuidSchema(),
		"package_record_id": sha256Schema(),
	}, "kind", "occurrence_id")
	candidate := objectSchema(schema{
		"artifact_id": uuidSchema(), allocationIDField: uuidSchema(), "snapshot_id": uuidSchema(),
		"blob_sha256": sha256Schema(), schemaSizeField: integerSchema(1, 0), "media_type": schema{"type": "string", jsonSchemaConst: batesExportMediaType},
		"page_count": integerSchema(1, 1_000_000), "manifest_sha256": sha256Schema(), schemaStateField: enumSchema("verified"),
		schemaCreatedAtField: dateTimeSchema(), "evidence": arraySchema(evidence, maxBatesCandidateEvidence),
		"evidence_truncated": booleanSchema(), "evidence_cursor": stringSchema(maxCursorCharacters),
	}, "artifact_id", allocationIDField, "snapshot_id", "blob_sha256", schemaSizeField, "media_type", "page_count", "manifest_sha256", schemaStateField, schemaCreatedAtField, "evidence", "evidence_truncated")
	return input, rootObjectSchema(withPrivateCache(schema{
		"items": arraySchema(candidate, 250), "next_cursor": stringSchema(maxCursorCharacters),
	}), cacheRequired("items")...)
}

func selectorExcludes(fields ...string) schema {
	constraints := make([]schema, len(fields))
	for index, field := range fields {
		constraints[index] = schema{"not": schema{"required": []string{field}}}
	}
	return schema{"allOf": constraints}
}

func exportBatesFileSchemas() (schema, schema) {
	return rootObjectSchema(schema{
			allocationIDField: uuidSchema(), "destination_path": schema{"type": "string", "minLength": 1, "maxLength": maxPathCharacters},
			"overwrite":        booleanSchema(),
			"preparation_path": schema{"type": "string", "minLength": 1, "maxLength": maxPathCharacters},
			"masks_path":       schema{"type": "string", "minLength": 1, "maxLength": maxPathCharacters},
			"review_path":      schema{"type": "string", "minLength": 1, "maxLength": maxPathCharacters},
		}, allocationIDField, "destination_path", "overwrite"), rootObjectSchema(withPrivateCache(schema{
			allocationIDField: uuidSchema(), "artifact_id": uuidSchema(), "destination_path": stringSchema(maxPathCharacters),
			"blob_sha256": sha256Schema(), "manifest_sha256": sha256Schema(), schemaSizeField: integerSchema(1, 512<<20), "verification": enumSchema("recorded_bytes_and_numbers", "masks_text_and_numbers", "stamped_labels"),
			schemaStateField: enumSchema("published", "published_durability_unknown"),
		}), cacheRequired(allocationIDField, "artifact_id", "destination_path", "blob_sha256", "manifest_sha256", schemaSizeField, "verification", schemaStateField)...)
}

func exportLoadFilePackageSchemas() (schema, schema) {
	return rootObjectSchema(schema{
			"snapshot_id": uuidSchema(), "source_package_id": uuidSchema(), "bates_allocation_id": uuidSchema(),
			"profile_id":       enumSchema("export-dat-pdf-v1", "export-dat-opt-images-v1", "export-csv-natives-v1", "export-dat-lfp-images-v1"),
			"destination_path": schema{"type": "string", "minLength": 1, "maxLength": maxPathCharacters},
			"overwrite":        booleanSchema(),
		}, "snapshot_id", "profile_id", "destination_path", "overwrite"), rootObjectSchema(withPrivateCache(schema{
			"snapshot_id": uuidSchema(), "source_package_id": uuidSchema(), "bates_allocation_id": uuidSchema(),
			"profile_id": stringSchema(128), "destination_path": stringSchema(maxPathCharacters),
			"archive_sha256": sha256Schema(), "manifest_sha256": sha256Schema(), "crosswalk_sha256": sha256Schema(),
			schemaSizeField: integerSchema(1, 512<<20), "records": integerSchema(1, 100_000), "pages": integerSchema(0, 1_000_000),
			schemaStateField: enumSchema("published", "published_durability_unknown"),
		}), cacheRequired("snapshot_id", "profile_id", "destination_path", "archive_sha256", "manifest_sha256",
			"crosswalk_sha256", schemaSizeField, "records", "pages", schemaStateField)...)
}

func privateCacheProperties() schema {
	return schema{
		"ttlMs":      schema{"type": "integer", jsonSchemaConst: 0},
		"cacheScope": schema{"type": "string", jsonSchemaConst: "private"},
	}
}

func withPrivateCache(properties schema) schema {
	maps.Copy(properties, privateCacheProperties())
	return properties
}

func cacheRequired(required ...string) []string {
	return append(required, "ttlMs", "cacheScope")
}

func renditionIdentitySchema() schema {
	return objectSchema(schema{
		"profile_fingerprint": sha256Schema(),
		"attachment_id":       sha256Schema(),
		"build_id":            sha256Schema(),
	}, "profile_fingerprint", "attachment_id", "build_id")
}

func documentSummarySchema() schema {
	return objectSchema(schema{
		"node_id":                 integerSchema(1, 0), //nolint:goconst // Stable wire field is repeated across tools.
		"content_version_id":      uuidSchema(),        //nolint:goconst // Stable wire field is repeated across tools.
		"path":                    schema{"type": "string", "minLength": 1, "maxLength": maxPathCharacters, "pattern": "^/"},
		"name":                    schema{"type": "string", "minLength": 1, "maxLength": querystore.MaxDocumentCatalogNameCharacters},
		"media_type":              stringSchema(255),
		"size":                    integerSchema(0, 0),
		"modified_at":             dateTimeSchema(),
		"latest_processing_state": stringSchema(64),
		"active_renditions":       arraySchema(renditionIdentitySchema(), 64),
	}, "node_id", "content_version_id", "path", "name", "media_type", "size", "modified_at", "active_renditions")
}

func fenceInputProperties() schema {
	return schema{
		"content_version_ids": schema{
			"type": "array", "items": uuidSchema(), "minItems": 1, "maxItems": 4096, "uniqueItems": true,
		},
		"filters": objectSchema(schema{
			"source_present":  booleanSchema(),
			"tag_id":          uuidSchema(),
			"mime_type":       stringSchema(255),
			"under_node_id":   integerSchema(1, 0),
			"under_path":      schema{"type": "string", "minLength": 1, "maxLength": querystore.MaxSearchUnderPathBytes, "pattern": "^/"},
			"modified_since":  dateTimeSchema(),
			"modified_before": dateTimeSchema(),
		}),
	}
}

func fenceAuthoritySchema() schema {
	return objectSchema(schema{
		"vault_id":            uuidSchema(),
		"content_version_ids": schema{"type": "array", "items": uuidSchema(), "maxItems": 4096, "uniqueItems": true},
	}, "vault_id", "content_version_ids")
}

func getVaultInfoSchemas() (schema, schema) {
	input := rootObjectSchema(schema{})
	output := rootObjectSchema(withPrivateCache(schema{
		"vault_id":              uuidSchema(),
		"live_files":            integerSchema(0, 0),
		"live_directories":      integerSchema(0, 0),
		"trashed_nodes":         integerSchema(0, 0),
		"content_versions":      integerSchema(0, 0),
		"logical_version_bytes": integerSchema(0, 0),
		"tracked_blobs":         integerSchema(0, 0),
		"tracked_blob_bytes":    integerSchema(0, 0),
	}), cacheRequired("vault_id", "live_files", "live_directories", "trashed_nodes", "content_versions",
		"logical_version_bytes", "tracked_blobs", "tracked_blob_bytes")...)
	return input, output
}

func listChangesSchemas() (schema, schema) {
	input := rootObjectSchema(schema{schemaCursorField: stringSchema(maxChangeCursorBytes)})
	event := objectSchema(schema{
		schemaCursorField: stringSchema(maxChangeCursorBytes), "kind": stringSchema(64),
		"node_id": integerSchema(1, 0), "revision": integerSchema(1, 0),
	}, schemaCursorField, "kind", "node_id", "revision")
	output := rootObjectSchema(withPrivateCache(schema{
		"events":      arraySchema(event, maxChangesPage),
		"next_cursor": stringSchema(maxChangeCursorBytes), "has_more": booleanSchema(),
	}), cacheRequired("events", "next_cursor", "has_more")...)
	return input, output
}

func listDocumentsSchemas() (schema, schema) {
	input := rootObjectSchema(schema{
		"source_present": booleanSchema(),
		"path_prefix":    schema{"type": "string", "maxLength": maxPathCharacters, "pattern": "^/"},
		"sort":           enumSchema("path", "name", "modified_at", "size", "media_type"),
		"direction":      enumSchema("asc", "desc"),
		"page_size":      integerSchema(1, 250),
		"cursor":         cursorSchema(),
	})
	output := rootObjectSchema(withPrivateCache(schema{
		"source_present":  booleanSchema(),
		"path_prefix":     schema{"type": "string", "maxLength": maxPathCharacters, "pattern": "^/"},
		"sort":            enumSchema("path", "name", "modified_at", "size", "media_type"),
		"direction":       enumSchema("asc", "desc"),
		"page_size":       integerSchema(1, 250),
		"items":           arraySchema(documentSummarySchema(), 250),
		"next_cursor":     cursorSchema(),
		"previous_cursor": cursorSchema(),
	}), cacheRequired("path_prefix", "sort", "direction", "page_size", "items")...)
	return input, output
}

func searchCoverageSchema() schema {
	return objectSchema(schema{
		"binding_required":   booleanSchema(),
		"scoped_documents":   integerSchema(0, 4096),
		"complete_documents": integerSchema(0, 4096),
		schemaStateField:     stringSchema(64),
	}, "binding_required", "scoped_documents", "complete_documents", schemaStateField)
}

func calendarDateSchema() schema {
	return schema{"type": "string", "format": "date", "minLength": 10, "maxLength": 10, "pattern": "^[0-9]{4}-[0-9]{2}-[0-9]{2}$"}
}

func searchResultValiditySchema() schema {
	successor := objectSchema(schema{
		"node_id":        integerSchema(1, 0),
		"path":           schema{"type": "string", "minLength": 2, "maxLength": maxPathCharacters, "pattern": "^/"},
		"effective_from": calendarDateSchema(),
	}, "node_id", "path")
	return objectSchema(schema{
		schemaStateField: enumSchema("current", "superseded", "expired", "not_yet_effective"),
		"superseded_by":  arraySchema(successor, 16),
		"effective_from": calendarDateSchema(),
		"effective_to":   calendarDateSchema(),
	}, schemaStateField, "superseded_by")
}

func searchDocumentsSchemas() (schema, schema) {
	properties := fenceInputProperties()
	properties["query"] = schema{"type": "string", "minLength": 1, "maxLength": 8192}
	properties["mode"] = enumSchema("auto", "lexical", "semantic", "hybrid")
	properties[schemaLimitField] = integerSchema(1, 100)
	properties["profile"] = schema{"type": "string", "minLength": 1, "maxLength": 128, "pattern": "^[a-z][a-z0-9_-]*$"}
	properties["binding_id"] = stringSchema(128)
	properties["explain"] = booleanSchema()
	properties["as_of"] = calendarDateSchema()
	properties["rerank"] = booleanSchema()
	input := rootObjectSchema(properties, "query")
	// Keep the exactly-one-scope rule without a root oneOf, which Anthropic rejects.
	input["if"] = schema{"required": []string{"content_version_ids"}}
	input["then"] = schema{"not": schema{"required": []string{"filters"}}}
	input["else"] = schema{"required": []string{"filters"}}
	result := objectSchema(schema{
		"validity":           searchResultValiditySchema(),
		"node_id":            integerSchema(1, 0),
		"content_version_id": uuidSchema(),
		"rank":               integerSchema(1, 100),
		"score":              schema{"type": jsonSchemaNumber},
		"rerank_relevance":   schema{"type": jsonSchemaNumber},
		"path":               schema{"type": "string", "minLength": 1, "maxLength": maxPathCharacters, "pattern": "^/"},
		"excerpt":            stringSchema(512),
		"evidence_ids":       arraySchema(stringSchema(1024), 64),
	}, "node_id", "content_version_id", "rank", "score", "path", "evidence_ids")
	output := rootObjectSchema(withPrivateCache(schema{
		"profile":              stringSchema(128),
		"as_of":                calendarDateSchema(),
		schemaVaultIDField:     uuidSchema(),
		"fence":                fenceAuthoritySchema(),
		"fence_fingerprint":    fenceFingerprintSchema(),
		"observed_scope_count": integerSchema(0, 0),
		"requested_mode":       enumSchema("auto", "lexical", "semantic", "hybrid"),
		"actual_mode":          enumSchema("lexical", "semantic", "hybrid"),
		"coverage": objectSchema(schema{
			"binding_required":   booleanSchema(),
			"scoped_documents":   integerSchema(0, 0),
			"complete_documents": integerSchema(0, 0),
			schemaStateField:     stringSchema(64),
		}, "binding_required", "scoped_documents", "complete_documents", schemaStateField),
		"reranking":       searchRerankingSchema(),
		"skipped_reasons": arraySchema(stringSchema(2048), 64),
		"results":         arraySchema(result, 100),
		"truncated":       booleanSchema(),
	}), cacheRequired("profile", "requested_mode",
		"actual_mode", "skipped_reasons", "results", "truncated")...)
	// Only a keyword search across profiles can omit profile coverage.
	output["dependentSchemas"] = schema{"profile": schema{
		"if": schema{"properties": schema{"profile": enumSchema("")}},
		"then": schema{
			"properties": schema{"actual_mode": enumSchema("lexical")},
			"not":        schema{kataRequiredField: []string{"coverage"}},
		},
		"else": schema{kataRequiredField: []string{"coverage"}},
	}}
	output["if"] = schema{kataRequiredField: []string{"fence"}}
	output["then"] = schema{
		kataRequiredField: []string{schemaVaultIDField, "fence_fingerprint", "observed_scope_count"},
		"properties": schema{
			"coverage": schema{"properties": schema{
				"scoped_documents":   integerSchema(0, 4096),
				"complete_documents": integerSchema(0, 4096),
			}},
		},
	}
	return input, output
}

func searchRerankingSchema() schema {
	return objectSchema(schema{
		"outcome":         enumSchema("applied", "skipped", "degraded"),
		"cause":           stringSchema(64),
		"candidate_count": integerSchema(0, 1000),
		"profile_id":      schema{"type": "string", "minLength": 1, "maxLength": 1024},
	}, "outcome", "candidate_count")
}

func getDocumentSchemas() (schema, schema) {
	input := rootObjectSchema(schema{
		"node_id":            integerSchema(1, 0),
		"content_version_id": uuidSchema(),
	}, "node_id", "content_version_id")
	output := rootObjectSchema(withPrivateCache(schema{
		"pdf_facts": objectSchema(schema{
			"encrypted":             booleanSchema(),
			"permissions":           arraySchema(stringSchema(255), 16),
			"signature_field_count": integerSchema(0, 0), "last_signature_covers_file": booleanSchema(),
			"embedded_file_count": integerSchema(0, 0), "has_javascript": booleanSchema(), "has_launch_actions": booleanSchema(),
		}),
		"node_id":            integerSchema(1, 0),
		"content_version_id": uuidSchema(),
		"path":               schema{"type": "string", "minLength": 1, "maxLength": maxPathCharacters, "pattern": "^/"},
		"name":               schema{"type": "string", "minLength": 1, "maxLength": querystore.MaxDocumentCatalogNameCharacters},
		"media_type":         stringSchema(255),
		"size":               integerSchema(0, 0),
		"modified_at":        dateTimeSchema(),
		"active_renditions":  arraySchema(renditionIdentitySchema(), 64),
	}), cacheRequired("node_id", "content_version_id", "path", "name", "media_type", "size", "modified_at", "active_renditions")...)
	return input, output
}

func listDocumentVersionsSchemas() (schema, schema) {
	input := rootObjectSchema(schema{
		"node_id":         integerSchema(1, 0),
		schemaLimitField:  integerSchema(1, 250),
		schemaOffsetField: integerSchema(0, 1_000_000),
	}, "node_id")
	item := objectSchema(schema{
		"node_id":            integerSchema(1, 0),
		"content_version_id": uuidSchema(),
		"blob_hash":          sha256Schema(),
		"size":               integerSchema(0, 0),
		"media_type":         stringSchema(255),
		"recorded_at":        dateTimeSchema(),
		"is_current":         booleanSchema(),
	}, "node_id", "content_version_id", "blob_hash", "size", "media_type", "recorded_at", "is_current")
	output := rootObjectSchema(withPrivateCache(schema{
		"node_id": integerSchema(1, 0), "items": arraySchema(item, 250),
		"total": integerSchema(0, 0), schemaLimitField: integerSchema(1, 250), schemaOffsetField: integerSchema(0, 1_000_000),
	}), cacheRequired("node_id", "items", "total", schemaLimitField, schemaOffsetField)...)
	return input, output
}

func readRenditionTextSchemas() (schema, schema) {
	input := rootObjectSchema(schema{
		"vault_id":           uuidSchema(),
		"node_id":            integerSchema(1, 0),
		"content_version_id": uuidSchema(),
		"attachment_id":      sha256Schema(),
		schemaOffsetField:    integerSchema(0, 1<<31-1),
		"max_chars":          schema{"type": "integer", "minimum": 1, "maximum": maxRenditionChars, "default": defaultRenditionChars},
	}, "vault_id", "node_id", "content_version_id", "attachment_id")
	output := rootObjectSchema(withPrivateCache(schema{
		"vault_id": uuidSchema(), "node_id": integerSchema(1, 0), "content_version_id": uuidSchema(),
		"attachment_id": sha256Schema(), "build_id": sha256Schema(), "profile_fingerprint": sha256Schema(),
		"text": stringSchema(maxRenditionChars), "media_type": schema{"type": "string", jsonSchemaConst: "text/markdown"},
		"checksum": sha256Schema(), "requested_offset": integerSchema(0, 1<<31-1),
		"actual_start": integerSchema(0, 1<<31-1), "actual_end": integerSchema(0, 1<<31-1),
		"next_offset": integerSchema(0, 1<<31-1), "eof": booleanSchema(),
		"response_bytes": integerSchema(0, maxToolResponseBytes),
	}), cacheRequired("vault_id", "node_id", "content_version_id", "attachment_id", "build_id", "profile_fingerprint",
		"text", "media_type", "checksum", "requested_offset", "actual_start", "actual_end", "next_offset", "eof", "response_bytes")...)
	return input, output
}

func processingSelectorProperties() schema {
	return schema{
		"node_id": integerSchema(1, 0), "content_version_id": uuidSchema(),
		"profile": schema{"type": "string", "minLength": 1, "maxLength": 128, "pattern": "^[a-z][a-z0-9_-]*$"},
	}
}

func getProcessingPlanSchemas() (schema, schema) {
	input := rootObjectSchema(processingSelectorProperties(), "node_id", "content_version_id", "profile")
	runtimeDisclosure := objectSchema(schema{
		"immediate_processor":     schema{"type": "string", "minLength": 1, "maxLength": 1024},
		"ultimate_processor":      schema{"type": "string", "minLength": 1, "maxLength": 1024},
		"endpoint":                schema{"type": "string", "minLength": 1, "maxLength": 1024},
		"deployment":              schema{"type": "string", "minLength": 1, "maxLength": 1024},
		"model":                   stringSchema(1024),
		"model_revision":          stringSchema(1024),
		"vector_space":            stringSchema(1024),
		"metadata_classes":        schema{"type": "array", "items": stringSchema(128), "maxItems": 64, "uniqueItems": true},
		"retained_artifact_roles": schema{"type": "array", "items": stringSchema(128), "maxItems": 64, "uniqueItems": true},
	}, "immediate_processor", "ultimate_processor", "endpoint", "deployment", "metadata_classes", "retained_artifact_roles")
	flowHop := objectSchema(schema{
		"capability":         enumSchema("rendition", "embedding", "query_embedding"),
		"provider_id":        stringSchema(128),
		"trust_boundary":     enumSchema("local_process", "operator_network", "hosted_provider"),
		"input_classes":      schema{"type": "array", "items": enumSchema("original_file", "original_file_automatic", "derived_upload", "rendition_chunk", "query_text", "image"), "maxItems": 6, "uniqueItems": true},
		"runtime_disclosure": runtimeDisclosure,
		"disclose_filename":  booleanSchema(),
		"filename":           stringSchema(255),
	}, "capability", "provider_id", "trust_boundary", "input_classes", "runtime_disclosure", "disclose_filename")
	output := rootObjectSchema(withPrivateCache(schema{
		"fingerprint":         sha256Schema(),
		"vault_uid":           uuidSchema(),
		"selector":            objectSchema(processingSelectorProperties(), "node_id", "content_version_id", "profile"),
		"profile_fingerprint": sha256Schema(),
		// One hop per consent grant the plan can require.
		"flow": arraySchema(flowHop, processingstore.MaxProcessingConsentGrants),
		"disclosed_classes": schema{
			"type": "array", "items": stringSchema(128), "maxItems": 129, "uniqueItems": true,
		},
		"retained_classes": schema{
			"type": "array", "items": stringSchema(128), "maxItems": 129, "uniqueItems": true,
		},
		"estimate": objectSchema(schema{
			"source_bytes": integerSchema(0, 0), "provider_calls": integerSchema(0, 0), "vector_spaces": integerSchema(0, 0),
			"scope": stringSchema(256),
		}, "source_bytes", "provider_calls", "vector_spaces"),
		"consent_required":            booleanSchema(),
		"consent_state":               enumSchema("active", "required", "expired", "revoked"),
		"backup_consequence":          stringSchema(4096),
		"rendition_ineligible_reason": stringSchema(64),
		"failure_characters":          integerSchema(0, math.MaxInt32), "failure_character_limit": integerSchema(0, math.MaxInt32),
		"watch_embedding_consent": objectSchema(schema{
			"fingerprint": sha256Schema(),
			"state":       enumSchema("active", "required", "expired", "revoked"),
			"scope":       stringSchema(256),
		}, "fingerprint", "state"),
	}), cacheRequired("fingerprint", "vault_uid", "selector", "profile_fingerprint", "flow", "disclosed_classes",
		"retained_classes", "estimate", "consent_required", "consent_state", "backup_consequence")...)
	return input, output
}

func getProcessingStatusSchemas() (schema, schema) {
	input := rootObjectSchema(schema{schemaJobIDField: sha256Schema()}, schemaJobIDField)
	output := rootObjectSchema(withPrivateCache(schema{
		schemaJobIDField: sha256Schema(), "content_version_id": uuidSchema(), schemaStateField: stringSchema(64), "phase": stringSchema(64),
		"failure_code": stringSchema(64), "embedding_job_ids": arraySchema(sha256Schema(), 64),
		"failure_characters": integerSchema(0, math.MaxInt32), "failure_character_limit": integerSchema(0, math.MaxInt32),
		"completed_bindings": integerSchema(0, 64), "reused_rows": integerSchema(0, 0), "provider_calls": schema{"type": "integer", minField: 0, "description": "Provider batches, not HTTP requests."},
	}), cacheRequired(schemaJobIDField, schemaStateField, "phase", "embedding_job_ids", "completed_bindings", "reused_rows", "provider_calls")...)
	return input, output
}

func getProcessingCoverageSchemas() (schema, schema) {
	input := rootObjectSchema(schema{
		"profile":             schema{"type": "string", "minLength": 1, "maxLength": 128, "pattern": "^[a-z][a-z0-9_-]*$"},
		"vault_id":            uuidSchema(),
		"content_version_ids": schema{"type": "array", "items": uuidSchema(), "minItems": 1, "maxItems": 4096, "uniqueItems": true},
	}, "profile", "vault_id", "content_version_ids")
	class := objectSchema(schema{
		"name": stringSchema(128), "required": booleanSchema(), schemaStateField: stringSchema(64),
		"complete": integerSchema(0, 4096), "unavailable": integerSchema(0, 4096), "stale": integerSchema(0, 4096),
		"ineligible": integerSchema(0, 4096), "rebuilding": integerSchema(0, 4096), "total": integerSchema(0, 4096),
		"previous_generation_serving": integerSchema(0, 4096),
	}, "name", "required", schemaStateField, "complete", "unavailable", "stale", "ineligible", "rebuilding",
		"previous_generation_serving", "total")
	output := rootObjectSchema(withPrivateCache(schema{
		"vault_id": uuidSchema(), "content_version_ids": arraySchema(uuidSchema(), 4096),
		"profile_fingerprint": sha256Schema(), schemaStateField: stringSchema(64), "coverage": arraySchema(class, 65),
		"pages_without_text":        arraySchema(objectSchema(schema{versionField: uuidSchema(), "pages": arraySchema(integerSchema(1, 0), 5000)}, versionField, "pages"), 4096),
		"page_coverage":             enumSchema("partial"),
		"page_coverage_unavailable": booleanSchema(),
	}), cacheRequired("vault_id", "content_version_ids", "profile_fingerprint", schemaStateField, "coverage")...)
	return input, output
}

func startProcessingSchemas() (schema, schema) {
	input := rootObjectSchema(schema{
		"content_version_id": uuidSchema(), "plan_fingerprint": sha256Schema(),
	}, "content_version_id", "plan_fingerprint")
	output := rootObjectSchema(withPrivateCache(schema{
		schemaJobIDField: sha256Schema(), "rendition_job_id": sha256Schema(), "attachment_id": sha256Schema(),
		"embedding_job_ids": arraySchema(sha256Schema(), 64), "profile_fingerprint": sha256Schema(),
		"content_version_id": uuidSchema(), schemaStateField: schema{"type": "string", jsonSchemaConst: "queued"},
	}), cacheRequired(schemaJobIDField, "embedding_job_ids", "profile_fingerprint", "content_version_id", schemaStateField)...)
	return input, output
}

func photoFileSchema() schema {
	return objectSchema(schema{
		"confirmed_fields":  integerSchema(0, int64(vaultrecord.PhotoConfirmedAll)),
		schemaRevisionField: integerSchema(1, 0),
		"rating":            integerSchema(0, 5),
		"flag":              enumSchema(query.PhotoFlags()...),
		"label":             enumSchema(query.PhotoColorLabels()...),
		"caption":           stringSchema(vaultrecord.MaxPhotoAuthoredTextBytes), "creator": stringSchema(vaultrecord.MaxPhotoAuthoredTextBytes), "copyright": stringSchema(vaultrecord.MaxPhotoAuthoredTextBytes),
		"rotation":           schema{"type": "integer", "enum": []int{0, 90, 180, 270}},
		"id":                 uuidSchema(),
		"asset_id":           uuidSchema(),
		"node_id":            integerSchema(1, 0),
		"role":               enumSchema("raw", "image", "video", "sidecar"),
		"sidecar_of_file_id": uuidSchema(),
		schemaCreatedAtField: dateTimeSchema(),
	}, "id", "asset_id", "node_id", "role", schemaCreatedAtField)
}

func photoAssetOutputSchema() schema {
	return rootObjectSchema(withPrivateCache(schema{
		"id":                       uuidSchema(),
		"kind":                     enumSchema("photo", "video"),
		schemaRevisionField:        integerSchema(1, 0),
		"excluded_at":              dateTimeSchema(),
		"display_file_id":          uuidSchema(),
		"display_override_file_id": uuidSchema(),
		"display_source":           enumSchema("asset", "vault", "default", "none"),
		schemaCreatedAtField:       dateTimeSchema(),
		"updated_at":               dateTimeSchema(),
		"files":                    arraySchema(photoFileSchema(), 256),
		"total_files":              integerSchema(0, 256),
		"file_offset":              integerSchema(0, 256),
		"next_file_offset":         integerSchema(1, 256),
		"agreement":                objectSchema(schema{"rating": booleanSchema(), "flag": booleanSchema(), "label": booleanSchema(), "caption": booleanSchema(), "creator": booleanSchema(), "copyright": booleanSchema(), "rotation": booleanSchema()}),
	}), "id", "kind", schemaRevisionField, "display_source", schemaCreatedAtField, "updated_at", "files", "total_files", "file_offset", "ttlMs", "cacheScope")
}

func photoAssetMutationSchemas(properties schema, required ...string) (schema, schema) {
	input := rootObjectSchema(properties, required...)
	return input, photoAssetOutputSchema()
}

func getPhotoAssetSchemas() (schema, schema) {
	return photoAssetMutationSchemas(schema{
		"asset_id":    uuidSchema(),
		"node_id":     integerSchema(1, 0),
		"file_offset": integerSchema(0, 256),
	})
}

func photoFaceSchema() schema {
	return objectSchema(schema{
		"roll":      schema{"type": jsonSchemaNumber, "minimum": -math.Pi, "maximum": math.Pi},
		"facing":    schema{"type": jsonSchemaNumber, "minimum": 0, "maximum": 1},
		"eyes_open": booleanSchema(), "smile": booleanSchema(),
		"detector_fingerprint": sha256Schema(),
		"face_id":              uuidSchema(),
		"content_version_id":   uuidSchema(),
		"box": objectSchema(schema{
			"x": schema{"type": jsonSchemaNumber, "minimum": 0, "maximum": 1}, "y": schema{"type": jsonSchemaNumber, "minimum": 0, "maximum": 1},
			"width": schema{"type": jsonSchemaNumber, "minimum": 0, "maximum": 1}, "height": schema{"type": jsonSchemaNumber, "minimum": 0, "maximum": 1},
		}, "x", "y", "width", "height"),
		schemaRevisionField: integerSchema(1, 0),
		"assertion_id":      uuidSchema(),
		personIDField:       uuidSchema(),
		"action":            enumSchema("assert", "suppress", "withdrawn"),
		"dismissed":         booleanSchema(), "rejected_person_ids": arraySchema(uuidSchema(), 1000),
		schemaCreatedAtField: dateTimeSchema(),
	}, "face_id", "content_version_id", "box", schemaRevisionField, schemaCreatedAtField)
}

func personAssertionSchema(role schema) schema {
	return objectSchema(schema{
		"photo_mark":         booleanSchema(),
		"assertion_id":       uuidSchema(),
		"content_version_id": uuidSchema(),
		"person_id":          uuidSchema(),
		"role":               role,
		"action":             enumSchema("assert", "suppress", "withdrawn"),
		"note":               stringSchema(maxToolResponseBytes),
		"recorded_at":        dateTimeSchema(),
		schemaRevisionField:  integerSchema(1, 0),
	}, "assertion_id", "content_version_id", "person_id", "role", "action", "note", "recorded_at", schemaRevisionField)
}

func getPhotoFacesSchemas() (schema, schema) {
	input := rootObjectSchema(schema{
		"content_version_id": uuidSchema(),
		schemaOffsetField:    integerSchema(0, document.MaxPhotoRecordsPerVersion),
		"limit":              integerSchema(1, maxPhotoFacesToolPageSize),
	}, "content_version_id")
	output := rootObjectSchema(withPrivateCache(schema{
		"faces":      arraySchema(photoFaceSchema(), maxPhotoFacesToolPageSize),
		"assertions": arraySchema(personAssertionSchema(enumSchema("depicted")), maxPhotoFacesToolPageSize),
		"people": arraySchema(objectSchema(schema{
			personIDField: uuidSchema(), "display_name": stringSchema(document.MaxPersonDisplayNameBytes),
			schemaStateField: enumSchema("provisional", "curated", "retired"),
		}, personIDField, "display_name", schemaStateField), 2*maxPhotoFacesToolPageSize),
		"total_faces":      integerSchema(0, document.MaxPhotoRecordsPerVersion),
		"total_assertions": integerSchema(0, document.MaxPhotoRecordsPerVersion),
		schemaOffsetField:  integerSchema(0, document.MaxPhotoRecordsPerVersion),
		"next_offset":      integerSchema(1, document.MaxPhotoRecordsPerVersion),
	}), "faces", "assertions", "people", "total_faces", "total_assertions", schemaOffsetField, "ttlMs", "cacheScope")
	return input, output
}

func createPhotoAssetSchemas() (schema, schema) {
	return photoAssetMutationSchemas(schema{
		"node_id": integerSchema(1, 0),
		"kind":    enumSchema("photo", "video"),
		"role":    enumSchema("raw", "image", "video", "sidecar"),
	}, "node_id")
}

func attachPhotoFileSchemas() (schema, schema) {
	return photoAssetMutationSchemas(schema{
		"asset_id":           uuidSchema(),
		schemaRevisionField:  integerSchema(1, 0),
		"node_id":            integerSchema(1, 0),
		"role":               enumSchema("raw", "image", "video", "sidecar"),
		"sidecar_of_file_id": uuidSchema(),
	}, "asset_id", schemaRevisionField, "node_id")
}

func detachPhotoFileSchemas() (schema, schema) {
	return photoAssetMutationSchemas(schema{
		"asset_id":                 uuidSchema(),
		schemaRevisionField:        integerSchema(1, 0),
		"file_id":                  uuidSchema(),
		"clear_dependent_sidecars": booleanSchema(),
	}, "asset_id", schemaRevisionField, "file_id")
}

func excludePhotoAssetSchemas() (schema, schema) {
	return photoAssetMutationSchemas(schema{
		"asset_id":          uuidSchema(),
		schemaRevisionField: integerSchema(1, 0),
		"excluded":          booleanSchema(),
	}, "asset_id", schemaRevisionField, "excluded")
}

func promotePhotoNodeSchemas() (schema, schema) {
	return photoAssetMutationSchemas(schema{
		"node_id":           integerSchema(1, 0),
		schemaRevisionField: integerSchema(1, 0),
		"kind":              enumSchema("photo", "video"),
		"role":              enumSchema("raw", "image", "video", "sidecar"),
	}, "node_id")
}

func fenceFingerprintSchema() schema {
	return schema{"type": "string", "pattern": "^sha256:[0-9a-f]{64}$", "maxLength": 71}
}

func findDocumentsByHashSchemas() (schema, schema) {
	input := rootObjectSchema(schema{
		schemaSHA256Field: sha256Schema(), schemaSizeField: integerSchema(0, 0),
		schemaLimitField:  schema{"type": "integer", "minimum": 1, "maximum": 100, "default": 50},
		schemaOffsetField: integerSchema(0, 1<<31-1),
	}, schemaSHA256Field)
	item := objectSchema(schema{
		"node_id": integerSchema(1, 0), "content_version_id": uuidSchema(),
		"path": stringSchema(0), schemaSizeField: integerSchema(0, 0),
		"media_type": stringSchema(0), "blob_hash": sha256Schema(), "metadata_truncated": booleanSchema(),
	}, "node_id", "content_version_id", "path", schemaSizeField, "media_type", "blob_hash")
	output := rootObjectSchema(withPrivateCache(schema{
		"items": arraySchema(item, 100), schemaTotalField: integerSchema(0, 0),
		"next_offset":    integerSchema(1, 0),
		schemaLimitField: integerSchema(1, 100), schemaOffsetField: integerSchema(0, 0),
	}), cacheRequired("items", schemaTotalField, schemaLimitField, schemaOffsetField)...)
	return input, output
}

func publishNumberedPDFSchemas() (schema, schema) {
	return rootObjectSchema(schema{
		allocationIDField: uuidSchema(), "review_sha256": sha256Schema(),
		"preparation_path": schema{"type": "string", "minLength": 1, "maxLength": maxPathCharacters},
		"masks_path":       schema{"type": "string", "minLength": 1, "maxLength": maxPathCharacters},
		"review_path":      schema{"type": "string", "minLength": 1, "maxLength": maxPathCharacters},
	}, allocationIDField, "review_sha256", "preparation_path", "masks_path", "review_path"), batesExportOutputSchema()
}

func documentFactsInputSchema(maxOffset int64) schema {
	return rootObjectSchema(schema{"node_id": integerSchema(1, 0), "content_version_id": uuidSchema(), "offset": integerSchema(0, maxOffset), "snapshot": fenceFingerprintSchema()})
}

// Facts fields share definitions to keep the MCP tool catalog bounded.
func factsOutputSchema(properties schema, required ...string) schema {
	out := rootObjectSchema(properties, required...)
	id := uuidSchema()
	// The UUID pattern already fixes its length.
	delete(id, "minLength")
	delete(id, "maxLength")
	out["$defs"] = schema{"s": stringSchema(maxToolResponseBytes), "u": id}
	return out
}
func factStringSchema() schema { return schema{"$ref": "#/$defs/s"} }
func factWhenSchema() schema {
	return objectSchema(schema{schemaStateField: factStringSchema(), "precision": factStringSchema(), "at": factStringSchema(), "local": factStringSchema(), "zone_state": factStringSchema(), "source_zone": factStringSchema(), "source_offset_seconds": schema{"type": "integer"}, "date": factStringSchema(), "period": factStringSchema(), "placed_by": objectSchema(schema{"source": factStringSchema(), "rule": factStringSchema(), "fallback": booleanSchema(), "event_id": factStringSchema(), "claim_basis": factStringSchema()}, "source", "rule", "fallback", "event_id", "claim_basis")}, schemaStateField, "precision")
}
func getDocumentDatesSchemas() (schema, schema) {
	claim := objectSchema(schema{"event_id": factStringSchema(), "date_kind": factStringSchema(), "primary": booleanSchema(), "date_value": factStringSchema(), "raw_value": stringSchema(document.MaxDocumentEventRawValueBytes), "precision": factStringSchema(), "timezone_kind": factStringSchema(), "zone_text": factStringSchema(), "offset_seconds": schema{"type": "integer"}, "axis_key": factStringSchema(), "utc_key": factStringSchema(), "claim_basis": factStringSchema(), "parse_confidence": factStringSchema(), "evidence_kind": factStringSchema(), "evidence_id": factStringSchema(), "source_kind_raw": factStringSchema(), "when": factWhenSchema()}, "event_id", "date_kind", "primary", "date_value", "raw_value", "precision", "timezone_kind", "zone_text", "axis_key", "claim_basis", "parse_confidence", "evidence_kind", "evidence_id", "when")
	primary := objectSchema(schema{"event_id": factStringSchema(), "reason": factStringSchema(), "rule_id": factStringSchema(), "disclosure": factStringSchema()}, "event_id", "reason", "rule_id", "disclosure")
	diagnostic := objectSchema(schema{"code": factStringSchema(), "detail": factStringSchema()}, "code", "detail")
	input := documentFactsInputSchema(document.MaxDocumentEvents + document.MaxDocumentEventsEncodedBytes/32)
	return input, factsOutputSchema(withPrivateCache(schema{"content_version_id": schema{"$ref": "#/$defs/u"}, "node_id": integerSchema(1, 0), schemaStateField: factStringSchema(), "document_kind": factStringSchema(), "primary": primary, "claims": arraySchema(claim, 100), "diagnostics": arraySchema(diagnostic, 100), "offset": integerSchema(0, 0), "next_offset": integerSchema(1, 0), "snapshot": fenceFingerprintSchema()}), cacheRequired("content_version_id", "node_id", schemaStateField, "claims", "diagnostics", "offset", "snapshot")...)
}
func getDocumentPeopleSchemas() (schema, schema) {
	external := objectSchema(schema{"system": factStringSchema(), "archive_id": stringSchema(document.MaxPersonArchiveIDBytes), "uid": stringSchema(document.MaxPersonExternalUIDBytes)}, "system", "archive_id", "uid")
	edge := objectSchema(schema{"person_id": schema{"$ref": "#/$defs/u"}, "display_name": stringSchema(document.MaxPersonDisplayNameBytes), schemaRoleField: factStringSchema(), "basis": factStringSchema(), "confidence": factStringSchema(), "evidence_kind": factStringSchema(), "evidence_id": factStringSchema(), "raw_label": stringSchema(document.MaxPersonDisplayNameBytes), "claim_count": integerSchema(0, 0), "linked_contact": booleanSchema(), "external": arraySchema(external, document.MaxPersonExternalIdentities)}, "person_id", "display_name", schemaRoleField, "basis", "confidence", "evidence_kind", "evidence_id", "raw_label", "claim_count", "linked_contact", "external")
	assertion := objectSchema(schema{"assertion_id": schema{"$ref": "#/$defs/u"}, "person_id": schema{"$ref": "#/$defs/u"}, "display_name": stringSchema(document.MaxPersonDisplayNameBytes), schemaRoleField: factStringSchema(), "action": factStringSchema(), "note": factStringSchema(), "recorded_at": factStringSchema(), "revision": integerSchema(1, 0)}, "assertion_id", "person_id", "display_name", schemaRoleField, "action", "note", "recorded_at", "revision")
	unresolved := objectSchema(schema{"raw_label": stringSchema(document.MaxPersonDisplayNameBytes), schemaRoleField: factStringSchema(), "candidate_ids": arraySchema(schema{"$ref": "#/$defs/u"}, 10000), "evidence_kind": factStringSchema(), "evidence_id": factStringSchema()}, "raw_label", schemaRoleField, "evidence_kind", "evidence_id")
	return documentFactsInputSchema(1<<31 - 1), factsOutputSchema(withPrivateCache(schema{"content_version_id": schema{"$ref": "#/$defs/u"}, schemaStateField: factStringSchema(), "edges": arraySchema(edge, 100), "assertions": arraySchema(assertion, 100), "unresolved": arraySchema(unresolved, 100), "offset": integerSchema(0, 0), "next_offset": integerSchema(1, 0), "snapshot": fenceFingerprintSchema()}), cacheRequired("content_version_id", schemaStateField, "edges", "assertions", "unresolved", "offset", "snapshot")...)
}

func evidenceProperties() schema {
	return schema{"vault_uid": uuidSchema(), "node_id": integerSchema(1, 0), "content_version_id": uuidSchema(), "content_sha256": sha256Schema(), "rendition_attachment_id": sha256Schema(), "build_id": sha256Schema(), "rendition_sha256": sha256Schema()}
}

var evidenceFields = []string{"vault_uid", "node_id", "content_version_id", "content_sha256", "rendition_attachment_id", "build_id", "rendition_sha256"}

func resolveRenditionSchemas() (schema, schema) {
	props := processingSelectorProperties()
	props["sha256"] = sha256Schema()
	props["size"] = integerSchema(0, 0)
	props["limit"] = integerSchema(1, 100)
	props["after_node_id"] = integerSchema(0, 0)
	input := rootObjectSchema(props, "profile")
	input["if"] = schema{jsonSchemaRequired: []string{"sha256"}}
	hashSelector := selectorExcludes(schemaNodeIDField, "content_version_id")
	hashSelector[jsonSchemaRequired] = []string{schemaSizeField}
	input["then"] = hashSelector
	nodeSelector := selectorExcludes(schemaSizeField, "after_node_id", schemaLimitField)
	nodeSelector[jsonSchemaRequired] = []string{schemaNodeIDField, "content_version_id"}
	input["else"] = nodeSelector
	item := objectSchema(schema{schemaNodeIDField: integerSchema(1, 0), "content_version_id": uuidSchema(), "content_sha256": sha256Schema(), schemaSizeField: integerSchema(0, 0),
		schemaStateField: enumSchema("ready", "processing", "missing", "stale"), "reference": objectSchema(evidenceProperties(), evidenceFields...), "warnings": arraySchema(stringSchema(0), 0), "completeness": enumSchema("complete", "partial", "degraded_provenance")}, "node_id", "content_version_id", "content_sha256", "size", "state")
	return input, rootObjectSchema(withPrivateCache(schema{"items": arraySchema(item, 100), "next_after_node_id": integerSchema(1, 0)}), cacheRequired("items")...)
}

const importNameField = "name"
const importBlobHashField = "blob_hash"

func importNodeSchema(member bool) schema {
	properties := schema{
		"id": integerSchema(1, 0), "parent_id": integerSchema(1, 0), importNameField: stringSchema(0), conflictKindField: stringSchema(0),
		"current_version_id": uuidSchema(), importBlobHashField: sha256Schema(), "md5": stringSchema(0), "size": integerSchema(0, 0),
		"mime_type": stringSchema(0), "revision": integerSchema(0, 0), "created_at": stringSchema(0), "modified_at": stringSchema(0),
		"trashed_at": stringSchema(0), "path": stringSchema(0), "photo_asset_id": stringSchema(0), "photo_file_count": integerSchema(0, 0),
		"source_metadata": schema{"type": "object"},
	}
	required := []string{"id", importNameField, conflictKindField, "size", "revision", "created_at", "modified_at"}
	if member {
		properties["node_id"] = integerSchema(1, 0)
		required = append(required, "node_id")
	}
	return objectSchema(properties, required...)
}

func importURLFetchSchema() schema {
	return objectSchema(schema{"version": integerSchema(0, 0), "requested_url": stringSchema(0), "final_url": stringSchema(0),
		"fetched_at": stringSchema(0), "etag": stringSchema(0), "last_modified": stringSchema(0)}, "version", "requested_url", "final_url", "fetched_at")
}

func importCollectionSchema() schema {
	return objectSchema(schema{"id": uuidSchema(), "source_kind": stringSchema(0), "source_description": stringSchema(0),
		"started_at": stringSchema(0), "file_count": integerSchema(0, 0), "total_bytes": integerSchema(0, 0),
		"label": schema{"type": []string{"string", "null"}}, "label_revision": integerSchema(1, 0),
		"label_updated_at": stringSchema(0), "url_fetch": importURLFetchSchema()},
		"id", "source_kind", "source_description", "started_at", "file_count", "total_bytes", "label", "label_revision", "label_updated_at")
}

func importFactSchema() schema {
	return objectSchema(schema{"identity": sha256Schema(), "node_id": integerSchema(1, 0), "ingest_id": uuidSchema(),
		"ingest_started_at": stringSchema(0), "source_kind": stringSchema(0), "source_description": stringSchema(0),
		"original_path": stringSchema(0), "original_mtime": stringSchema(0), "supersedes": sha256Schema(),
		"active": booleanSchema(), "url_fetch": importURLFetchSchema()}, "identity", "node_id", "ingest_id", "ingest_started_at", "source_kind", "source_description", "original_path", "active")
}

func importPageSchemas(id string) (schema, schema) {
	properties := schema{schemaLimitField: integerSchema(1, 250), schemaOffsetField: integerSchema(0, 1_000_000)}
	var required []string
	item := importCollectionSchema()
	if id == "node_id" {
		properties[id] = integerSchema(1, 0)
		required = append(required, id)
		item = importFactSchema()
	}
	if id == "collection_id" {
		properties[id] = uuidSchema()
		required = append(required, id)
		item = importNodeSchema(true)
	}
	input := rootObjectSchema(properties, required...)
	outputProperties := schema{"items": arraySchema(item, 250), schemaTotalField: integerSchema(0, 0), schemaLimitField: integerSchema(1, 250), schemaOffsetField: integerSchema(0, 1_000_000)}
	outputRequired := []string{"items", schemaTotalField, schemaLimitField, schemaOffsetField}
	if id == "node_id" {
		outputProperties["node"] = importNodeSchema(false)
		outputRequired = append(outputRequired, "node")
	}
	if id == "collection_id" {
		outputProperties["collection"] = importCollectionSchema()
		outputRequired = append(outputRequired, "collection")
	}
	outputProperties["content_trust"] = enumSchema("untrusted")
	outputRequired = append(outputRequired, "content_trust")
	return input, rootObjectSchema(withPrivateCache(outputProperties), cacheRequired(outputRequired...)...)
}
func listCollectionsSchemas() (schema, schema)        { return importPageSchemas("") }
func listCollectionMembersSchemas() (schema, schema)  { return importPageSchemas("collection_id") }
func listDocumentProvenanceSchemas() (schema, schema) { return importPageSchemas("node_id") }
