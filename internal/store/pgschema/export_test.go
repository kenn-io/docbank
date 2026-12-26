package pgschema

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// InstallVersion installs a new vault as an earlier build left it, at the
// given migration. asCurrent lets this build's Store open it and write rows;
// asInstalled records the earlier version again, so Setup upgrades it.
func InstallVersion(ctx context.Context, db *sql.DB, cfg Config, version int) (asCurrent, asInstalled func() error, err error) {
	schema := pgx.Identifier{cfg.Schema}.Sanitize()
	seeds := strings.NewReplacer("{{schema}}", schema, "{{fingerprint}}", migrations[0].fingerprint)
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA "+schema+";\n"+seeds.Replace(migrations[0].ddl+"\n"+versionOneSeeds)); err != nil {
		return nil, nil, fmt.Errorf("installing the first version: %w", err)
	}
	if _, err := setup(ctx, db, cfg, migrations[:version], true); err != nil {
		return nil, nil, fmt.Errorf("installing version %d: %w", version, err)
	}
	record := func(at int) func() error {
		return func() error {
			_, err := db.ExecContext(ctx, `UPDATE `+schema+`.vault_metadata SET schema_version=$1, schema_fingerprint=$2`,
				at, migrations[at-1].fingerprint)
			return err
		}
	}
	return record(len(migrations)), record(version), nil
}
