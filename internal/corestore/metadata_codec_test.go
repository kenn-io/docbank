package corestore_test

import (
	"encoding/json/jsontext"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/storetest"
	docsqlite "go.kenn.io/docbank/sqlite"
)

type metadataCodecScratchKind string

type metadataCodecScratch struct {
	Type      string                   `json:"type"`
	Name      string                   `json:"name" db:"name"`
	Note      *string                  `json:"note" db:"note"`
	Count     *int64                   `json:"count" db:"count"`
	Kind      metadataCodecScratchKind `json:"kind" db:"kind"`
	Enabled   bool                     `json:"enabled" db:"enabled"`
	Tags      []string                 `json:"tags" db:"tags_json,json"`
	Raw       jsontext.Value           `json:"raw" db:"raw_json,json"`
	Blob      jsontext.Value           `json:"blob" db:"blob"`
	State     string                   `json:"state"`
	Singleton int                      `json:"-" db:"singleton"`
	Optional  *string                  `json:"optional,omitempty" db:"optional"`
}

func TestMetadataTableCodec(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := corestore.DefaultSQLiteDriver().Open(filepath.Join(t.TempDir(), "codec.db"),
		docsqlite.OpenOptions{Access: docsqlite.Create, TransactionMode: docsqlite.Immediate})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	storetest.MustExec(t, db, `CREATE TABLE scratch(name TEXT NOT NULL, note TEXT, count INTEGER,
		kind TEXT NOT NULL, enabled INTEGER NOT NULL, tags_json TEXT NOT NULL, raw_json TEXT NOT NULL,
		blob BLOB NOT NULL, singleton INTEGER NOT NULL, optional TEXT)`)
	table := corestore.NewMetadataTable(corestore.MetadataTable[metadataCodecScratch]{
		Record: metadataCodecScratch{Type: "scratch_record", State: "template", Singleton: 1},
		Table:  "scratch", Suffix: "ORDER BY name", CheckExport: true,
		Validate: func(v metadataCodecScratch) error {
			if v.Name == "rejected" {
				return errors.New("rejected scratch")
			}
			return nil
		}})

	required, nullable := table.Fields()
	assert.Equal(t, strings.Fields("type name note count kind enabled tags raw blob state"), required)
	assert.Equal(t, map[string]bool{"note": true, "count": true, "optional": true}, nullable)
	assert.Equal(t, "scratch_record", table.Kind())
	assert.Equal(t, "name,note,count,kind,enabled,tags_json,raw_json,blob,singleton,optional", table.Plan.List)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	for _, line := range []string{
		`{"type":"scratch_record","name":"b","note":null,"count":null,"kind":"k","enabled":false,"tags":[ "z", "a" ],"raw":{"b":1, "a":2},"blob":"x","state":"template"}`,
		`{"type":"scratch_record","name":"a","note":"n","count":7,"kind":"k","enabled":true,"tags":[],"raw":[1],"blob":{"k":1},"state":"template"}`,
	} {
		require.NoError(t, table.ImportRecord(ctx, tx, jsontext.Value(line), false))
	}
	require.EqualError(t, table.ImportRecord(ctx, tx, jsontext.Value(
		`{"type":"scratch_record","name":"rejected","note":null,"count":null,"kind":"k","enabled":false,"tags":[],"raw":1,"blob":1,"state":"template"}`), false),
		"rejected scratch")
	require.NoError(t, tx.Commit())

	var stored []string
	rows, err := db.QueryContext(ctx, `SELECT name||'|'||tags_json||'|'||raw_json||'|'||typeof(blob)||'|'||singleton||'|'||typeof(note) FROM scratch ORDER BY name`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	for rows.Next() {
		var row string
		require.NoError(t, rows.Scan(&row))
		stored = append(stored, row)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{`a|[]|[1]|blob|1|text`, `b|["z","a"]|{"b":1, "a":2}|blob|1|null`}, stored)

	var exported []metadataCodecScratch
	write := func(value any) error {
		record, ok := value.(metadataCodecScratch)
		require.True(t, ok)
		exported = append(exported, record)
		return nil
	}
	require.NoError(t, table.Export(ctx, db, write))
	require.Len(t, exported, 2)
	assert.Equal(t, metadataCodecScratch{Type: "scratch_record", Name: "a", Note: new("n"), Count: new(int64(7)),
		Kind: "k", Enabled: true, Tags: []string{}, Raw: jsontext.Value(`[1]`), Blob: jsontext.Value(`{"k":1}`),
		State: "template", Singleton: 1}, exported[0])
	assert.Nil(t, exported[1].Note)
	assert.Nil(t, exported[1].Count)
	assert.Equal(t, jsontext.Value(`{"b":1, "a":2}`), exported[1].Raw)
	require.NoError(t, table.ValidateRows(ctx, db))

	storetest.MustExec(t, db, `INSERT INTO scratch VALUES('rejected',NULL,NULL,'k',0,'[]','1',X'31',1,NULL)`)
	exported = nil
	require.EqualError(t, table.Export(ctx, db, write),
		"validating scratch record metadata for export: rejected scratch")
	assert.Len(t, exported, 2)
	require.EqualError(t, table.ValidateRows(ctx, db),
		"validating scratch record metadata for export: rejected scratch")

	type duplicate struct {
		Type string `json:"type"`
		A    string `json:"a" db:"x"`
		B    string `json:"b" db:"x"`
	}
	type badOption struct {
		Type string `json:"type"`
		A    string `json:"a" db:"x,text"`
	}
	assert.Panics(t, func() { corestore.NewMetadataTable(corestore.MetadataTable[metadataCodecScratch]{Table: "scratch"}) })
	assert.Panics(t, func() {
		corestore.NewMetadataTable(corestore.MetadataTable[duplicate]{Record: duplicate{Type: "d"}, Table: "d"})
	})
	assert.Panics(t, func() {
		corestore.NewMetadataTable(corestore.MetadataTable[badOption]{Record: badOption{Type: "b"}, Table: "b"})
	})
	assert.Panics(t, func() {
		corestore.NewMetadataTable(corestore.MetadataTable[metadataCodecScratch]{Record: metadataCodecScratch{Type: "scratch_record"}})
	})
}

func TestMetadataCodecEmbeddingSchemaParity(t *testing.T) {
	t.Parallel()
	for _, codec := range processingstore.EmbeddingMetadataTables {
		list := reflect.ValueOf(codec).Elem().FieldByName("Plan").Elem().FieldByName("List").String()
		if list == "" {
			continue
		}
		index := slices.IndexFunc(processingstore.EmbeddingCatalogSchema, func(schema processingstore.EmbeddingCatalogTableSchema) bool {
			return schema.Name == codec.SQLTable()
		})
		require.GreaterOrEqual(t, index, 0, codec.Kind())
		assert.ElementsMatch(t, processingstore.EmbeddingCatalogSchema[index].Columns, strings.Split(list, ","), codec.Kind())
	}
}
