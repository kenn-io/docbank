package corestore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"

	"go.kenn.io/docbank/internal/vaultrecord"
)

// MetadataRecordCodec is one registered backup record kind.
type MetadataRecordCodec interface {
	Kind() string
	Fields() (required []string, nullable map[string]bool)
	// sqlTable names the kind's own table for the pristine-target check; it is
	// empty for a registration whose hooks own every table they write.
	SQLTable() string
	Export(ctx context.Context, q MetadataQuerier, write MetadataWrite) error
	ValidateRows(ctx context.Context, q MetadataQuerier) error
	ImportRecord(ctx context.Context, tx *sql.Tx, raw jsontext.Value, postgres bool) error
}

// MetadataTable describes one backup record kind by its struct tags. A regular
// kind is declared by `db` tags plus a registration: `json` order is wire order,
// a `db:"column"` tag names the column (`db:"column,json"` stores the field as
// JSON text), and pointer fields are nullable. An `omitempty` pointer field is
// nullable but not required, so an import line may carry it or leave it out. A
// `json:"-"` field with a `db` tag is a constant column set by the template.
// `db:"column,bytes"` keeps a string or nullable string lossless in PostgreSQL
// BYTEA while SQLite uses TEXT. It never changes the JSON representation.
// Irregular kinds set hooks and keep their own code.
type MetadataTable[T any] struct {
	Record      T      // template: Type plus constant fields; import decodes into a copy
	Table       string // empty only when insert is set
	Suffix      string // SQL after the table name: alias, WHERE, ORDER BY
	Validate    func(T) error
	CheckExport bool // the kind's exporter validated each row before writing it
	Decode      func(jsontext.Value, *T) error
	ExportAll   func(context.Context, MetadataQuerier, MetadataWrite) error
	Insert      func(context.Context, *sql.Tx, T, bool) error
	name        string
	Plan        *metadataColumnPlan
}

type metadataColumn struct {
	index int
	name  string
	json  bool
	bytes bool
}

type metadataColumnPlan struct {
	columns  []metadataColumn
	List     string
	required []string
	nullable map[string]bool
}

var metadataColumnPlans sync.Map

var jsontextValueType = reflect.TypeFor[jsontext.Value]()

func NewMetadataTable[T any](spec MetadataTable[T]) *MetadataTable[T] {
	template := reflect.ValueOf(spec.Record)
	typeField := template.FieldByName("Type")
	if !typeField.IsValid() || typeField.String() == "" {
		panic(fmt.Sprintf("metadata record %s lacks a template type", template.Type()))
	}
	if spec.Table == "" && spec.Insert == nil {
		panic("metadata record " + typeField.String() + " has neither a table nor an insert hook")
	}
	spec.name = typeField.String()
	spec.Plan = metadataColumnPlanFor(template.Type())
	return &spec
}

func metadataColumnPlanFor(recordType reflect.Type) *metadataColumnPlan {
	if cached, ok := metadataColumnPlans.Load(recordType); ok {
		if plan, ok := cached.(*metadataColumnPlan); ok {
			return plan
		}
	}
	plan := &metadataColumnPlan{nullable: map[string]bool{}}
	names := make([]string, 0, recordType.NumField())
	for index := range recordType.NumField() {
		field := recordType.Field(index)
		if column, ok := field.Tag.Lookup("db"); ok {
			name, option, _ := strings.Cut(column, ",")
			if slices.Contains(names, name) || (option != "" && option != "json" && option != "bytes") {
				panic(fmt.Sprintf("metadata record %s has an invalid db tag %q", recordType, column))
			}
			if option == "bytes" {
				typ := field.Type
				if typ.Kind() == reflect.Pointer {
					typ = typ.Elem()
				}
				if typ.Kind() != reflect.String {
					panic(fmt.Sprintf("metadata byte string %s.%s is not a string", recordType, field.Name))
				}
			}
			names = append(names, name)
			plan.columns = append(plan.columns, metadataColumn{index: index, name: name, json: option == "json", bytes: option == "bytes"})
		}
		wire, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		if wire == "" || wire == "-" {
			continue
		}
		// Pointer omitzero fields may be absent in metadata produced before the
		// field was introduced. When present, the encoder still emits an
		// explicit zero value so current JSONL remains canonical. Value fields
		// retain their required-field contract even when their zero is omitted.
		if !strings.Contains(options, "omitempty") &&
			(!strings.Contains(options, "omitzero") || field.Type.Kind() != reflect.Pointer) {
			plan.required = append(plan.required, wire)
		}
		if field.Type.Kind() == reflect.Pointer {
			plan.nullable[wire] = true
		}
	}
	plan.List = strings.Join(names, ",")
	metadataColumnPlans.Store(recordType, plan)
	return plan
}

func (t *MetadataTable[T]) Kind() string { return t.name }

func (t *MetadataTable[T]) SQLTable() string { return t.Table }

func (t *MetadataTable[T]) Fields() (required []string, nullable map[string]bool) {
	return t.Plan.required, t.Plan.nullable
}

func (t *MetadataTable[T]) Export(ctx context.Context, q MetadataQuerier, write MetadataWrite) error {
	if t.ExportAll != nil {
		return t.ExportAll(ctx, q, write)
	}
	return t.scan(ctx, q, t.CheckExport, write)
}

// ValidateRows runs the kind's validator over every stored row and writes nothing.
func (t *MetadataTable[T]) ValidateRows(ctx context.Context, q MetadataQuerier) error {
	return t.scan(ctx, q, true, nil)
}

func (t *MetadataTable[T]) scan(ctx context.Context, q MetadataQuerier, check bool, write MetadataWrite) error {
	words := strings.ReplaceAll(t.name, "_", " ")
	if t.Table == "" {
		return fmt.Errorf("exporting %s metadata: the record is import-only", words)
	}
	rows, err := q.QueryContext(ctx, `SELECT `+t.Plan.List+` FROM `+t.Table+` `+t.Suffix)
	if err != nil {
		return fmt.Errorf("exporting %s metadata: %w", words, err)
	}
	defer func() { _ = rows.Close() }()
	targets := make([]any, len(t.Plan.columns))
	holders := make([]string, len(t.Plan.columns))
	for rows.Next() {
		record := t.Record
		value := reflect.ValueOf(&record).Elem()
		for position, column := range t.Plan.columns {
			if column.json {
				targets[position] = &holders[position]
			} else {
				targets[position] = value.Field(column.index).Addr().Interface()
			}
		}
		if err := rows.Scan(targets...); err != nil {
			return fmt.Errorf("scanning %s metadata: %w", words, err)
		}
		for position, column := range t.Plan.columns {
			field := value.Field(column.index)
			switch {
			case !column.json:
			case field.Type() == jsontextValueType:
				field.SetBytes([]byte(holders[position]))
			default:
				if err := json.Unmarshal([]byte(holders[position]), field.Addr().Interface()); err != nil {
					return fmt.Errorf("decoding %s %s: %w", words, column.name, err)
				}
			}
		}
		if check && t.Validate != nil {
			if err := t.Validate(record); err != nil {
				return fmt.Errorf("validating %s metadata for export: %w", words, err)
			}
		}
		if write != nil {
			if err := write(record); err != nil {
				return err
			}
		}
	}
	return vaultrecord.RowsError(words, rows.Err())
}

func (t *MetadataTable[T]) ImportRecord(ctx context.Context, tx *sql.Tx, raw jsontext.Value, postgres bool) error {
	value := t.Record
	decode := t.Decode
	if decode == nil {
		decode = func(raw jsontext.Value, value *T) error { return DecodeMetadataRecord(raw, value) }
	}
	if err := decode(raw, &value); err != nil {
		return err
	}
	if t.Validate != nil {
		if err := t.Validate(value); err != nil {
			return err
		}
	}
	if t.Insert != nil {
		return t.Insert(ctx, tx, value, postgres)
	}
	return InsertMetadataRecord(ctx, tx, t.Table, value, postgres)
}

// InsertMetadataRecord writes every `db`-tagged field of record into table.
func InsertMetadataRecord(ctx context.Context, tx *sql.Tx, table string, record any, postgres bool) error {
	value := reflect.ValueOf(record)
	plan := metadataColumnPlanFor(value.Type())
	args := make([]any, len(plan.columns))
	for position, column := range plan.columns {
		field := value.Field(column.index)
		switch {
		case field.Kind() == reflect.Bool:
			args[position] = BoolInt(field.Bool())
		case field.Kind() == reflect.Pointer && field.Type().Elem().Kind() == reflect.Bool:
			if !field.IsNil() {
				args[position] = BoolInt(field.Elem().Bool())
			}
		case column.bytes && postgres:
			if field.Kind() == reflect.Pointer {
				if field.IsNil() {
					continue
				}
				field = field.Elem()
			}
			args[position] = []byte(field.String())
		case !column.json:
			args[position] = field.Interface()
		case field.Type() == jsontextValueType:
			args[position] = string(field.Bytes())
		default:
			args[position] = MustCatalogJSON(field.Interface())
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO `+table+`(`+plan.List+`) VALUES(`+NumberedPlaceholders(len(args), 0)+`)`, args...)
	return err
}

// ExportMetadataTables exports each kind in slice order.
func ExportMetadataTables(ctx context.Context, q MetadataQuerier, write MetadataWrite, tables []MetadataRecordCodec) error {
	for _, table := range tables {
		if err := table.Export(ctx, q, write); err != nil {
			return err
		}
	}
	return nil
}

func IndexMetadataCodecs(groups ...[]MetadataRecordCodec) map[string]MetadataRecordCodec {
	codecs := map[string]MetadataRecordCodec{}
	for _, group := range groups {
		for _, codec := range group {
			if _, ok := codecs[codec.Kind()]; ok {
				panic("metadata record " + codec.Kind() + " is registered twice")
			}
			codecs[codec.Kind()] = codec
		}
	}
	return codecs
}

func MetadataFieldMaps(codecs map[string]MetadataRecordCodec) (map[string][]string, map[string]map[string]bool) {
	required := make(map[string][]string, len(codecs))
	nullable := map[string]map[string]bool{}
	for kind, codec := range codecs {
		fields, nullableFields := codec.Fields()
		required[kind] = fields
		if len(nullableFields) > 0 {
			nullable[kind] = nullableFields
		}
	}
	return required, nullable
}

// PristineMetadataTableSum adds up every table a backup record restores into,
// plus the state tables no record restores. nodes and processing_incarnations
// start with bootstrap rows, so requirePristineMetadataTarget compares them to
// those rows instead.
func PristineMetadataTableSum(codecs map[string]MetadataRecordCodec, postgres bool) string {
	tables := slices.Clone(metadataPristineStateTables)
	for _, codec := range codecs {
		if table := codec.SQLTable(); table != "" && table != "nodes" && table != "processing_incarnations" {
			tables = append(tables, table)
		}
	}
	slices.Sort(tables)
	tables = slices.Compact(tables)
	if postgres {
		tables = slices.DeleteFunc(tables, func(table string) bool {
			// pgvector's tables exist only where the extension is installed.
			return slices.Contains([]string{"content_index", "vector_index_build_jobs", "vector_index_reader_leases",
				"vector_index_unavailable_coverage", "vector_index_unsupported_spaces",
				"vector_store_generations", "vector_store_chunks", "vector_store_stamps"}, table)
		})
	}
	terms := make([]string, len(tables))
	for index, table := range tables {
		terms[index] = `(SELECT COUNT(*) FROM ` + table + `)`
	}
	return strings.Join(terms, " + ")
}
