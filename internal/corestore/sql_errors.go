package corestore

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

func (s *Core) IsUniqueViolation(err error) bool {
	if s.PostgresSchema != "" {
		var pg *pgconn.PgError
		return errors.As(err, &pg) && pg.Code == "23505"
	}
	return s.Driver.IsUniqueViolation(err)
}
