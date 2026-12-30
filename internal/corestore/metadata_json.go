package corestore

import "strings"

// MetadataJSONDialect renders the JSON expressions in retained-receipt checks.
// Expressions and paths are fixed SQL from those checks, never caller input.
type MetadataJSONDialect struct{ Postgres bool }

// ReceiptColumn: Receipt lookups explicitly select their backend's derived query document.
func (d MetadataJSONDialect) ReceiptColumn(alias string) string {
	column := "after_json"
	if d.Postgres {
		column = "query_json"
	}
	if alias != "" {
		return alias + "." + column
	}
	return column
}

func (d MetadataJSONDialect) Text(expression, path string) string {
	if d.Postgres {
		return "(" + expression + "::jsonb #>> '{" + strings.ReplaceAll(path, ".", ",") + "}')"
	}
	return "json_extract(" + expression + ",'$." + path + "')"
}

// IndexedText matches the receipt indexes' casts, JSON operators and collation.
func (d MetadataJSONDialect) IndexedText(expression, path string) string {
	if !d.Postgres {
		return "CAST(" + d.Text(expression, path) + " AS TEXT)"
	}
	if !strings.Contains(path, ".") {
		return "(" + expression + "::jsonb ->> '" + path + "') COLLATE \"C\""
	}
	return d.Text(expression, path) + ` COLLATE "C"`
}

func (d MetadataJSONDialect) Number(expression, path string) string {
	return "CAST(" + d.Text(expression, path) + " AS BIGINT)"
}

func (d MetadataJSONDialect) ReceiptArray(path string) string {
	expression := d.ReceiptColumn("r")
	if d.Postgres {
		return "jsonb_array_elements(" + expression + "::jsonb #> '{" + strings.ReplaceAll(path, ".", ",") + "}')"
	}
	return "json_each(" + expression + ",'$." + path + "')"
}

func (d MetadataJSONDialect) Kind(expression, path string) string {
	if d.Postgres {
		return "jsonb_typeof(" + expression + "::jsonb #> '{" + strings.ReplaceAll(path, ".", ",") + "}')"
	}
	return "json_type(" + expression + ",'$." + path + "')"
}

func (d MetadataJSONDialect) Maximum() string {
	if d.Postgres {
		return "GREATEST"
	}
	return "MAX"
}

// ArrayValues expands a JSON array parameter. Callers use [] for an empty set.
func (d MetadataJSONDialect) ArrayValues(parameter string) string {
	if d.Postgres {
		return "jsonb_array_elements_text(CAST(" + parameter + " AS jsonb)) AS items(value)"
	}
	return "json_each(" + parameter + ")"
}

// RecordRows expands a JSON array of objects into rows named alias. Each
// column is a fixed "name type" pair whose name is also the object's key.
func (d MetadataJSONDialect) RecordRows(parameter, alias string, columns ...string) string {
	if d.Postgres {
		return "jsonb_to_recordset(CAST(" + parameter + " AS jsonb)) AS " + alias + "(" + strings.Join(columns, ",") + ")"
	}
	fields := make([]string, len(columns))
	for i, column := range columns {
		name, _, _ := strings.Cut(column, " ")
		fields[i] = d.Text("value", name) + " AS " + name
	}
	return "(SELECT " + strings.Join(fields, ",") + " FROM json_each(" + parameter + ")) AS " + alias
}

// OriginalFileWaiter excludes jobs that disclose a derived photo artifact.
func (d MetadataJSONDialect) OriginalFileWaiter() string {
	if d.Postgres {
		return `NOT EXISTS(SELECT 1 FROM json_array_elements(w.input_classes_json::json) AS items(value) WHERE value::text='"derived_upload"')`
	}
	return "NOT EXISTS(SELECT 1 FROM " + d.ArrayValues("w.input_classes_json") + " WHERE value='derived_upload')"
}

// ByteText reads hex-encoded request identifiers; persisted JSON stays unchanged.
func (d MetadataJSONDialect) ByteText(path string) string {
	text := d.Text("value", path)
	if d.Postgres {
		return "decode(" + text + ",'hex')"
	}
	return text
}
