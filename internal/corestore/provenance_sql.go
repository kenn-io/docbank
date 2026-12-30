package corestore

// LatestProvenanceOrderSQL orders observations by their recorded time, falling
// back to the ingest time for facts without a version binding.
const LatestProvenanceOrderSQL = `COALESCE((SELECT MAX(b.observed_at) FROM provenance_version_bindings b WHERE b.provenance_identity=p.identity),i.started_at) DESC,p.identity DESC`

// ProvenanceSQLDialect keeps accepted provenance strings lossless. SQLite
// stores TEXT; PostgreSQL uses BYTEA because TEXT cannot contain NUL.
type ProvenanceSQLDialect struct{ Postgres bool }

// StoredString binds an accepted UTF-8 string to a PostgreSQL BYTEA column.
// SQLite keeps its released TEXT storage; readers scan both back into strings.
func StoredString(postgres bool, value string) any {
	if postgres {
		return []byte(value)
	}
	return value
}

// Embedded: Only the ASCII prefix determines whether a kind is caller-supplied. Encoding
// those nine bytes avoids decoding arbitrary NUL-containing evidence as TEXT.
// Expressions are fixed SQL from the caller, never user input.
func (d ProvenanceSQLDialect) Embedded(expression string) string {
	if d.Postgres {
		return "LOWER(encode(substring(" + expression + ",1,9),'escape'))='embedded:'"
	}
	return "LOWER(" + expression + ") LIKE 'embedded:%'"
}

func StoredOptionalString(postgres bool, value *string) any {
	if value == nil {
		return nil
	}
	return StoredString(postgres, *value)
}

// StoredNullableString: Nullable evidence stays absent, while present strings retain every byte.
func StoredNullableString(postgres bool, value string) any {
	if value == "" {
		return nil
	}
	return StoredString(postgres, value)
}

// StoredStringSQL joins a format-constrained text key to an opaque byte key.
// Expressions are fixed SQL; caller values use StoredString instead.
func StoredStringSQL(postgres bool, expression string) string {
	if postgres {
		return "convert_to(" + expression + ",'UTF8')"
	}
	return expression
}
