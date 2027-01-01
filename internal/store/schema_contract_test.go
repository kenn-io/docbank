package store_test

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sqlc-dev/meyer/lexer"
	"github.com/sqlc-dev/meyer/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
	docsqlite "go.kenn.io/docbank/sqlite"
)

type schemaContract struct {
	Version int
	Digest  string
	Indexes map[string]string
}

type schemaDigestRow struct {
	Type   string
	Name   string
	Table  string
	Tokens []string
}

func schemaRowsDigest(rows [][4]string) (string, error) {
	var catalog []schemaDigestRow
	for _, row := range rows {
		entry := schemaDigestRow{Type: row[0], Name: row[1], Table: row[2]}
		for _, tok := range lexer.Lex(row[3]) {
			switch tok.Kind {
			case token.ILLEGAL:
				return "", fmt.Errorf("invalid SQL token %q in %s", tok.Text(row[3]), row[1])
			case token.EOF:
				if tok.Pos != len(row[3]) {
					return "", fmt.Errorf("incomplete SQL for %s", row[1])
				}
			default:
				entry.Tokens = append(entry.Tokens, tok.Text(row[3]))
			}
		}
		catalog = append(catalog, entry)
	}
	data, err := canonical.Marshal(catalog)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func schemaCatalogDigest(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows := releasedSchemaCatalogRows(t, db, true)
	rows = slices.DeleteFunc(rows, func(row [4]string) bool {
		if row[0] != "index" {
			return false
		}
		var unique bool
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT "unique" FROM pragma_index_list(?) WHERE name=?`, row[2], row[1]).Scan(&unique))
		return !unique
	})
	digest, err := schemaRowsDigest(rows)
	require.NoError(t, err)
	return digest
}

func schemaContractFile(record schemaContract, summarySlug string) string {
	return fmt.Sprintf("%06d-%s-%s.schema", record.Version, record.Digest, summarySlug)
}

func schemaIndexDigests(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	indexes := make(map[string]string)
	for _, row := range releasedSchemaCatalogRows(t, db, true) {
		if row[0] != "index" {
			continue
		}
		var unique bool
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT "unique" FROM pragma_index_list(?) WHERE name=?`, row[2], row[1]).Scan(&unique))
		if !unique {
			digest, err := schemaRowsDigest([][4]string{row})
			require.NoError(t, err)
			indexes[row[1]] = digest
		}
	}
	return indexes
}

func parseSchemaIndexes(data []byte) (map[string]string, error) {
	var indexes map[string]string
	if len(data) == 0 {
		return indexes, nil
	}
	indexes = make(map[string]string)
	if data[len(data)-1] != '\n' {
		return nil, errors.New("index records must end with a newline")
	}
	last := ""
	for line := range strings.SplitSeq(strings.TrimSuffix(string(data), "\n"), "\n") {
		line = strings.TrimSuffix(line, "\r")
		pos := strings.LastIndexByte(line, ' ')
		if pos < 1 {
			return nil, fmt.Errorf("invalid index record %q", line)
		}
		name, digest := line[:pos], line[pos+1:]
		if name <= last || !canonical.IsSHA256Hex(digest) {
			return nil, fmt.Errorf("invalid index record %q", line)
		}
		indexes[name] = digest
		last = name
	}
	return indexes, nil
}

func checkSchemaIndexes(records []schemaContract, version int, digest string, current map[string]string) error {
	baseline := make(map[string]string)
	for _, record := range records {
		if record.Version != version || record.Digest != digest {
			continue
		}
		for name, hash := range record.Indexes {
			if current[name] != hash {
				return fmt.Errorf("non-unique index %q was changed or removed; if the record is yours and unmerged, remove it, rerun this test, and add its replacement; if main already records it, preserve main's record and set vaultrecord.CurrentStorageSchemaVersion to %d", name, version+1)
			}
			baseline[name] = hash
		}
	}
	var missing []string
	for name, hash := range current {
		if baseline[name] != hash {
			missing = append(missing, name+" "+hash)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("add schema contract %s with these index records:\n%s", schemaContractFile(schemaContract{Version: version, Digest: digest}, "<summary-slug>"), strings.Join(missing, "\n"))
	}
	return nil
}

var schemaContractName = regexp.MustCompile(`^([0-9]{6})-([^-]+)-([a-z0-9]+(?:-[a-z0-9]+)*)\.schema$`)

func loadSchemaContracts(dir string) ([]schemaContract, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var records []schemaContract
	for _, entry := range entries {
		match := schemaContractName.FindStringSubmatch(entry.Name())
		if match == nil || !canonical.IsSHA256Hex(match[2]) || len(match[3]) > 48 {
			return nil, fmt.Errorf("invalid schema contract filename %s", entry.Name())
		}
		version, _ := strconv.Atoi(match[1])
		info, err := entry.Info()
		if err != nil {
			return nil, fmt.Errorf("inspect schema contract %s: %w", entry.Name(), err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("schema contract %s must be a regular file", entry.Name())
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		indexes, err := parseSchemaIndexes(data)
		if err != nil {
			return nil, fmt.Errorf("schema contract %s: %w", entry.Name(), err)
		}
		records = append(records, schemaContract{Version: version, Digest: match[2], Indexes: indexes})
	}
	return records, nil
}

func checkSchemaContract(records []schemaContract, version int, digest string) error {
	matches, mismatches := 0, 0
	for _, record := range records {
		if record.Version == version {
			if record.Digest == digest {
				matches++
			} else {
				mismatches++
			}
		}
	}
	name := schemaContractFile(schemaContract{Version: version, Digest: digest}, "<summary-slug>")
	guidance := "add a file with a short lowercase hyphenated summary in " + name
	if mismatches > 0 {
		return fmt.Errorf("schema version %d differs from recorded layouts; if the records are yours and unmerged, remove the old records and %s; if main already records this version, preserve main's record, set vaultrecord.CurrentStorageSchemaVersion to %d, rerun this test against the combined layout, and add the record it prints", version, guidance, version+1)
	}
	if matches == 0 {
		return fmt.Errorf("add a schema contract under testdata/schema-contracts: %s", guidance)
	}
	return nil
}

func checkSchemaLayout(records []schemaContract, version int, digest string, indexes map[string]string) error {
	err := checkSchemaContract(records, version, digest)
	for _, record := range records {
		if record.Version == version && record.Digest != digest {
			return err
		}
	}
	return errors.Join(err, checkSchemaIndexes(records, version, digest, indexes))
}

func schemaContractDB(t *testing.T, driver docsqlite.Driver, schema string) *sql.DB {
	t.Helper()
	db, err := driver.Open(filepath.Join(t.TempDir(), "current.db"), docsqlite.OpenOptions{Access: docsqlite.Create, TransactionMode: docsqlite.Immediate})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), schema)
	require.NoError(t, err)
	return db
}

func TestStorageSchemaVersionContract(t *testing.T) {
	t.Parallel()
	records, err := loadSchemaContracts("testdata/schema-contracts")
	require.NoError(t, err)
	require.NoError(t, checkNightlySchemaCoverage(records, vaultrecord.CurrentStorageSchemaVersion, store.ReleasedStorageSchemaVersions))
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			db := schemaContractDB(t, driver.Driver, store.SchemaSQL)
			digest := schemaCatalogDigest(t, db)
			require.NoError(t, checkSchemaLayout(records, vaultrecord.CurrentStorageSchemaVersion, digest, schemaIndexDigests(t, db)))
		})
	}
}

// Schema records from 51 onward may have reached users through nightly builds.
func checkNightlySchemaCoverage(records []schemaContract, current int, supported []int) error {
	for _, record := range records {
		if record.Version >= 51 && record.Version < current && !slices.Contains(supported, record.Version) {
			return fmt.Errorf("nightly storage schema %d needs a fixture and cutover adapter before bumping to %d", record.Version, current)
		}
	}
	return nil
}

// checkSavedSchemaIndexes requires a saved schema to have exactly the non-unique
// indexes recorded for its version. Two kinds are exempt. A release copy must
// match its tag, which can predate indexes recorded later for that version;
// scripts/check-released-schemas.sh checks those. The current version can still
// gain indexes, so its saved schema is checked once the version is bumped.
func checkSavedSchemaIndexes(records []schemaContract, version, current int, releaseCopy bool, indexes map[string]string) error {
	if releaseCopy || version == current {
		return nil
	}
	recorded := make(map[string]string)
	for _, record := range records {
		if record.Version == version {
			maps.Copy(recorded, record.Indexes)
		}
	}
	var problems []string
	for name, hash := range recorded {
		if saved, ok := indexes[name]; !ok {
			problems = append(problems, "missing "+name)
		} else if saved != hash {
			problems = append(problems, "changed "+name)
		}
	}
	for name := range indexes {
		if _, ok := recorded[name]; !ok {
			problems = append(problems, "unrecorded "+name)
		}
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		return fmt.Errorf("the saved schema for version %d differs from its recorded non-unique indexes; copy the last schema.sql main had at that version:\n%s", version, strings.Join(problems, "\n"))
	}
	return nil
}

// A fixture stands in for the vaults users already have, so its layout must be
// the one main recorded for that version. This catches a fixture saved after
// the change that bumps the version, one saved before main added an index, and
// a second record that would approve a changed layout for a registered version.
func TestReleasedSchemaFixturesMatchContracts(t *testing.T) {
	t.Parallel()
	records, err := loadSchemaContracts("testdata/schema-contracts")
	require.NoError(t, err)
	// The same files that scripts/check-released-schemas.sh compares with tags.
	releaseFiles, err := filepath.Glob("testdata/schema-v[0-9]*.sql")
	require.NoError(t, err)
	releaseCopies := make(map[string]bool)
	for _, path := range releaseFiles {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		releaseCopies[string(data)] = true
	}
	for version, fixture := range releasedSchemaFixtures {
		for _, driver := range storetest.V090UpgradeDrivers() {
			db := schemaContractDB(t, driver.Driver, fixture)
			digest := schemaCatalogDigest(t, db)
			for _, record := range records {
				if record.Version == version {
					assert.Equal(t, record.Digest, digest, "%s: the fixture for schema %d must have the layout main recorded; copy schema.sql from main before the bump", driver.Name, version)
				}
			}
			assert.NoError(t, checkSavedSchemaIndexes(records, version, vaultrecord.CurrentStorageSchemaVersion, releaseCopies[fixture], schemaIndexDigests(t, db)), driver.Name)
		}
	}
}

func TestSavedSchemaIndexes(t *testing.T) {
	t.Parallel()
	records := []schemaContract{
		{Version: 51, Indexes: map[string]string{"first": "a"}},
		{Version: 51, Indexes: map[string]string{"added_later": "b"}},
		{Version: 52, Indexes: map[string]string{"next_version": "c"}},
	}
	complete := map[string]string{"first": "a", "added_later": "b"}
	early := map[string]string{"first": "a"}
	require.NoError(t, checkSavedSchemaIndexes(records, 51, 52, false, complete))
	require.ErrorContains(t, checkSavedSchemaIndexes(records, 51, 52, false, early), "missing added_later")
	require.ErrorContains(t, checkSavedSchemaIndexes(records, 51, 52, false, map[string]string{"first": "a", "added_later": "x"}), "changed added_later")
	require.ErrorContains(t, checkSavedSchemaIndexes(records, 51, 52, false, map[string]string{"first": "a", "added_later": "b", "next_version": "c"}), "unrecorded next_version")
	require.NoError(t, checkSavedSchemaIndexes(records, 51, 52, true, early), "a release tag can predate an index")
	require.NoError(t, checkSavedSchemaIndexes(records, 51, 51, false, early), "the current version can still gain indexes")
}

func TestNightlySchemaCoverage(t *testing.T) {
	t.Parallel()
	records := []schemaContract{{Version: 50}, {Version: 51}, {Version: 52}, {Version: 52}, {Version: 53}}
	require.NoError(t, checkNightlySchemaCoverage(records, 52, []int{51}))
	require.ErrorContains(t, checkNightlySchemaCoverage(records, 53, []int{51}), "nightly storage schema 52")
	require.NoError(t, checkNightlySchemaCoverage(records, 53, []int{51, 52}))
}

func TestStorageSchemaContractRecords(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	digest := strings.Repeat("a", 64)
	for _, name := range []string{schemaContractFile(schemaContract{Version: 49, Digest: digest}, "add-documents"), "000049-" + digest + "-add-records.schema"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0600))
	}
	records, err := loadSchemaContracts(dir)
	require.NoError(t, err)
	require.Equal(t, []schemaContract{{Version: 49, Digest: digest}, {Version: 49, Digest: digest}}, records)
	name := schemaContractFile(schemaContract{Version: 49, Digest: digest}, "add-documents")
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("index_a "+digest+"\n"), 0600))
	records, err = loadSchemaContracts(dir)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"index_a": digest}, records[0].Indexes)
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("index_a "+digest+"\r\nindex_b "+digest+"\r\n"), 0600))
	records, err = loadSchemaContracts(dir)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"index_a": digest, "index_b": digest}, records[0].Indexes)

	for _, name := range []string{
		"49-" + digest + "-valid.schema",
		"000049-abc-valid.schema",
		"000049-" + digest + "-.schema",
		"000049-" + digest + "-Upper.schema",
		"000049-" + digest + "-two--words.schema",
		"000049-" + digest + "-" + strings.Repeat("a", 49) + ".schema",
	} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, nil, 0600))
		_, err := loadSchemaContracts(dir)
		require.ErrorContains(t, err, "invalid schema contract filename")
		require.NoError(t, os.Remove(path))
	}
	path := filepath.Join(dir, "000049-"+digest+"-invalid.schema")
	for _, body := range []string{
		"index_a invalid\n",
		"index_a " + digest,
		"index_b " + digest + "\nindex_a " + digest + "\n",
		"index_a " + digest + "\nindex_a " + digest + "\n",
	} {
		require.NoError(t, os.WriteFile(path, []byte(body), 0600))
		_, err = loadSchemaContracts(dir)
		require.Error(t, err)
	}
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Mkdir(path, 0700))
	_, err = loadSchemaContracts(dir)
	require.ErrorContains(t, err, "must be a regular file")
}

func TestStorageSchemaTokenDigest(t *testing.T) {
	t.Parallel()
	row := [][4]string{{"table", "quoted table", "quoted table", `CREATE TABLE "quoted table" ("label" TEXT NOT NULL DEFAULT 'it''s ready', "count" INTEGER CHECK ("count" >= 0))`}}
	digest, err := schemaRowsDigest(row)
	require.NoError(t, err)
	require.Equal(t, "547f847035713649e20ea8d69859c6116c057fb9ae08f9e93aa5c20fb291a284", digest)
	row[0][3] = "CREATE TABLE \"quoted table\" (\n/* comment */ \"label\" TEXT NOT NULL DEFAULT 'it''s ready',\n\"count\" INTEGER CHECK (\"count\" >= 0))"
	formatted, err := schemaRowsDigest(row)
	require.NoError(t, err)
	require.Equal(t, digest, formatted)
}

func TestStorageSchemaCatalogChanges(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			db := schemaContractDB(t, driver.Driver, store.SchemaSQL)
			probe := func(sql string) string {
				_, err := db.ExecContext(t.Context(), "SAVEPOINT probe")
				require.NoError(t, err)
				_, err = db.ExecContext(t.Context(), sql)
				require.NoError(t, err)
				digest := schemaCatalogDigest(t, db)
				_, err = db.ExecContext(t.Context(), "ROLLBACK TO probe; RELEASE probe")
				require.NoError(t, err)
				return digest
			}
			trigger := `CREATE TRIGGER contract_probe AFTER INSERT ON nodes BEGIN SELECT 1; END`
			baseDigest := schemaCatalogDigest(t, db)
			require.Equal(t, baseDigest, probe(`CREATE INDEX contract_probe ON nodes(id)`))
			for _, statement := range []string{
				`CREATE UNIQUE INDEX contract_probe ON nodes(id)`,
				`ALTER TABLE nodes ADD COLUMN contract_probe TEXT`,
				`CREATE VIEW contract_v AS SELECT id FROM nodes`,
				trigger,
			} {
				require.NotEqual(t, baseDigest, probe(statement), statement)
			}
			sameName := probe(`CREATE TABLE contract_a (id INTEGER); CREATE TRIGGER contract_a AFTER INSERT ON contract_a BEGIN SELECT 1; END`)
			changedTable := probe(`CREATE TABLE contract_a (id INTEGER, label TEXT); CREATE TRIGGER contract_a AFTER INSERT ON contract_a BEGIN SELECT 1; END`)
			require.NotEqual(t, sameName, changedTable)
		})
	}
}

func TestStorageSchemaContractChanges(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			db := schemaContractDB(t, driver.Driver, store.SchemaSQL)
			dir := t.TempDir()
			writeRecord := func(version int, digest string, indexes map[string]string) {
				var lines []string
				for name, hash := range indexes {
					lines = append(lines, name+" "+hash+"\n")
				}
				slices.Sort(lines)
				name := schemaContractFile(schemaContract{Version: version, Digest: digest}, "layout")
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "")), 0600))
			}
			digest := schemaCatalogDigest(t, db)
			indexes := schemaIndexDigests(t, db)
			err := checkSchemaLayout(nil, 49, digest, indexes)
			require.ErrorContains(t, err, "000049-"+digest+"-<summary-slug>.schema with these index records:")
			for name, hash := range indexes {
				require.ErrorContains(t, err, name+" "+hash)
			}
			writeRecord(49, digest, indexes)
			records, err := loadSchemaContracts(dir)
			require.NoError(t, err)
			require.NoError(t, checkSchemaLayout(records, 49, digest, indexes))

			_, err = db.ExecContext(t.Context(), `CREATE TABLE contract_new (id INTEGER)`)
			require.NoError(t, err)
			changed := schemaCatalogDigest(t, db)
			indexes = schemaIndexDigests(t, db)
			collision := checkSchemaLayout(records, 49, changed, indexes)
			require.ErrorContains(t, collision, "set vaultrecord.CurrentStorageSchemaVersion to 50")
			require.NotContains(t, collision.Error(), "with these index records")
			both := append(slices.Clone(records), schemaContract{Version: 49, Digest: changed, Indexes: indexes})
			require.ErrorContains(t, checkSchemaLayout(both, 49, digest, indexes), "set vaultrecord.CurrentStorageSchemaVersion to 50")
			writeRecord(50, changed, indexes)
			records, err = loadSchemaContracts(dir)
			require.NoError(t, err)
			require.NoError(t, checkSchemaLayout(records, 50, changed, indexes))
		})
	}
}

func TestStorageSchemaNonUniqueIndexChanges(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			db := schemaContractDB(t, driver.Driver, store.SchemaSQL)
			_, err := db.ExecContext(t.Context(), `CREATE INDEX contract_index ON nodes(name)`)
			require.NoError(t, err)
			digest := schemaCatalogDigest(t, db)
			records := []schemaContract{{Version: 49, Digest: digest, Indexes: schemaIndexDigests(t, db)}}
			require.NoError(t, checkSchemaIndexes(records, 49, digest, schemaIndexDigests(t, db)))
			_, err = db.ExecContext(t.Context(), `CREATE INDEX contract_added ON nodes(kind)`)
			require.NoError(t, err)
			added := schemaIndexDigests(t, db)
			require.ErrorContains(t, checkSchemaIndexes(records, 49, digest, added), "contract_added "+added["contract_added"])
			records = append(records, schemaContract{Version: 49, Digest: digest, Indexes: map[string]string{"contract_added": added["contract_added"]}})
			require.NoError(t, checkSchemaIndexes(records, 49, digest, added))
			_, err = db.ExecContext(t.Context(), `DROP INDEX contract_index; CREATE INDEX contract_index ON nodes(kind)`)
			require.NoError(t, err)
			t.Run("replacement", func(t *testing.T) {
				err := checkSchemaIndexes(records, 49, digest, schemaIndexDigests(t, db))
				require.ErrorContains(t, err, "if the record is yours and unmerged, remove it, rerun this test, and add its replacement")
				require.ErrorContains(t, err, "if main already records it, preserve main's record and set vaultrecord.CurrentStorageSchemaVersion to 50")
			})
			_, err = db.ExecContext(t.Context(), `DROP INDEX contract_index`)
			require.NoError(t, err)
			t.Run("removal", func(t *testing.T) {
				require.ErrorContains(t, checkSchemaIndexes(records, 49, digest, schemaIndexDigests(t, db)), "set vaultrecord.CurrentStorageSchemaVersion to 50")
			})
		})
	}
}
