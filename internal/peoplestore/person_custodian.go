package peoplestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
)

var ErrCustodianConflict = errors.New("custodian conflict")

type CustodianAssignment struct {
	AssignmentID, ScopeKind              string
	IngestID, PackageID, PackageRecordID *string
	NodeID                               *int64
	ContentVersionID, PersonID           *string
	RawLabel, Rank, Basis, SourceRef     string
	Revision                             int64
	RecordedAt                           string
	RetiredAt                            *string
}

type CustodianScope struct {
	Kind               string
	IngestID           string
	PackageID          string
	PackageRecordID    string
	HasPackageRecordID bool
	ContentVersionID   string
	NodeID             int64
}

type CustodianRequest struct {
	Scope                                      CustodianScope
	PersonID, RawLabel, Rank, Basis, SourceRef string
	IfMatchRevision                            int64
}

func ValidateCustodianScope(scope CustodianScope) error {
	switch scope.Kind {
	case "collection":
		if scope.IngestID != "" && scope.PackageID == "" && scope.PackageRecordID == "" && !scope.HasPackageRecordID && scope.ContentVersionID == "" && scope.NodeID == 0 {
			return nil
		}
	case "package":
		if scope.PackageID != "" && scope.IngestID == "" && scope.ContentVersionID == "" && scope.NodeID == 0 &&
			(scope.PackageRecordID == "" || scope.HasPackageRecordID) {
			return nil
		}
	case "document":
		if scope.ContentVersionID != "" && scope.NodeID > 0 && scope.IngestID == "" && scope.PackageID == "" && scope.PackageRecordID == "" && !scope.HasPackageRecordID {
			return nil
		}
	}
	return errors.New("invalid custodian scope coordinates")
}

func validCustodianClassification(rank, basis string) bool {
	return slices.Contains([]string{"primary", "additional"}, rank) &&
		slices.Contains([]string{"operator_assigned", "package_column", "transfer_record"}, basis)
}

func validCustodianSourceRef(sourceRef string) bool {
	return len(sourceRef) <= document.MaxCustodianSourceRefBytes && utf8.ValidString(sourceRef)
}

func (s *People) SetCustodian(ctx context.Context, request CustodianRequest) (CustodianAssignment, error) {
	if err := ValidateCustodianScope(request.Scope); err != nil || request.IfMatchRevision < 1 ||
		!utf8.ValidString(request.RawLabel) || strings.TrimSpace(request.RawLabel) == "" || len(request.RawLabel) > document.MaxPersonDisplayNameBytes ||
		!validCustodianClassification(request.Rank, request.Basis) ||
		!validCustodianSourceRef(request.SourceRef) {
		return CustodianAssignment{}, photostore.ErrInvalidPerson
	}
	var assignmentID string
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		if err := s.validateCustodianReferencesTx(ctx, tx, request); err != nil {
			return err
		}
		predicate, args := exactCustodianScopePredicate(request.Scope)
		if request.Rank == "primary" {
			var revision int64
			err := tx.QueryRowContext(ctx, `SELECT assignment_id,revision FROM custodian_assignments WHERE retired_at IS NULL AND rank='primary' AND `+predicate, args...).Scan(&assignmentID, &revision)
			if err == nil {
				if revision != request.IfMatchRevision {
					return corestore.ErrStaleRevision
				}
				personID := nullableCustodianString(request.PersonID)
				result, err := tx.ExecContext(ctx, `UPDATE custodian_assignments SET person_id=$1,raw_label=$2,raw_label_folded=$3,basis=$4,source_ref=$5,revision=revision+1,recorded_at=$6 WHERE assignment_id=$7 AND revision=$8`, personID, corestore.StoredString(s.PostgresSchema != "", request.RawLabel), corestore.StoredString(s.PostgresSchema != "", document.FoldPersonName(request.RawLabel)), request.Basis, corestore.StoredString(s.PostgresSchema != "", request.SourceRef), corestore.NowRFC3339(), assignmentID, revision)
				if err != nil {
					return err
				}
				changed, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if changed != 1 {
					return corestore.ErrStaleRevision
				}
				return photostore.AdvancePersonBindingEpochTx(ctx, tx)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		} else {
			var exists bool
			match := fmt.Sprintf(" AND person_id IS NOT DISTINCT FROM $%d AND raw_label_folded=$%d AND basis=$%d AND source_ref=$%d)", len(args)+1, len(args)+2, len(args)+3, len(args)+4)
			args = append(args, nullableCustodianString(request.PersonID), corestore.StoredString(s.PostgresSchema != "", document.FoldPersonName(request.RawLabel)), request.Basis, corestore.StoredString(s.PostgresSchema != "", request.SourceRef))
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM custodian_assignments WHERE retired_at IS NULL AND rank='additional' AND `+predicate+match, args...).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return ErrCustodianConflict
			}
		}
		if request.IfMatchRevision != 1 {
			return corestore.ErrStaleRevision
		}
		var err error
		assignmentID, err = corestore.NewUUIDv4()
		if err != nil {
			return err
		}
		ingestID, packageID, packageRecordID, nodeID, versionID := custodianScopeValues(request.Scope)
		_, err = tx.ExecContext(ctx, `INSERT INTO custodian_assignments(assignment_id,scope_kind,ingest_id,package_id,package_record_id,node_id,content_version_id,person_id,raw_label,raw_label_folded,rank,basis,source_ref,recorded_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`, assignmentID, request.Scope.Kind, ingestID, packageID, packageRecordID, nodeID, versionID, nullableCustodianString(request.PersonID), corestore.StoredString(s.PostgresSchema != "", request.RawLabel), corestore.StoredString(s.PostgresSchema != "", document.FoldPersonName(request.RawLabel)), request.Rank, request.Basis, corestore.StoredString(s.PostgresSchema != "", request.SourceRef), corestore.NowRFC3339())
		if s.IsUniqueViolation(err) {
			return ErrCustodianConflict
		}
		if err != nil {
			return err
		}
		return photostore.AdvancePersonBindingEpochTx(ctx, tx)
	})
	if err != nil {
		return CustodianAssignment{}, err
	}
	return s.CustodianByID(ctx, assignmentID)
}

func nullableCustodianString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func custodianScopeValues(scope CustodianScope) (ingestID, packageID, packageRecordID, nodeID, versionID any) {
	switch scope.Kind {
	case "collection":
		return scope.IngestID, nil, nil, nil, nil
	case "package":
		return nil, scope.PackageID, scope.PackageRecordID, nil, nil
	default:
		return nil, nil, nil, scope.NodeID, scope.ContentVersionID
	}
}

func (s *People) validateCustodianReferencesTx(ctx context.Context, tx *sql.Tx, request CustodianRequest) error {
	if request.PersonID != "" {
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM persons WHERE person_id=$1`, request.PersonID).Scan(&state); errors.Is(err, sql.ErrNoRows) {
			return corestore.ErrNotFound
		} else if err != nil {
			return err
		} else if state == "retired" {
			return photostore.ErrPersonRetired
		}
	}
	switch request.Scope.Kind {
	case "collection":
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ingests WHERE id=$1 AND NOT (`+(corestore.ProvenanceSQLDialect{Postgres: s.PostgresSchema != ""}).Embedded("source_kind")+`))`, request.Scope.IngestID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return corestore.ErrNotFound
		}
	case "document":
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM content_versions WHERE version_id=$1 AND node_id=$2)`, request.Scope.ContentVersionID, request.Scope.NodeID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return corestore.ErrNotFound
		}
	case "package":
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM packages WHERE package_id=$1)`, request.Scope.PackageID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return corestore.ErrNotFound
		}
		if request.Scope.PackageRecordID != "" {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM package_records WHERE package_id=$1 AND row_id=$2)`,
				request.Scope.PackageID, request.Scope.PackageRecordID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return corestore.ErrNotFound
			}
		}
	}
	return nil
}

func exactCustodianScopePredicate(scope CustodianScope) (string, []any) {
	switch scope.Kind {
	case "collection":
		return `scope_kind='collection' AND ingest_id=$1`, []any{scope.IngestID}
	case "package":
		return `scope_kind='package' AND package_id=$1 AND package_record_id=$2`, []any{scope.PackageID, scope.PackageRecordID}
	default:
		return `scope_kind='document' AND content_version_id=$1`, []any{scope.ContentVersionID}
	}
}

func (s *People) RetireCustodian(ctx context.Context, assignmentID string, revision int64) error {
	return s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		assignment, err := custodianByIDTx(ctx, tx, assignmentID)
		if err != nil {
			return err
		}
		if assignment.RetiredAt != nil {
			return ErrCustodianConflict
		}
		if assignment.Revision != revision {
			return corestore.ErrStaleRevision
		}
		now := corestore.NowRFC3339()
		result, err := tx.ExecContext(ctx, `UPDATE custodian_assignments SET retired_at=$1,revision=revision+1 WHERE assignment_id=$2 AND revision=$3`, now, assignmentID, revision)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return corestore.ErrStaleRevision
		}
		return photostore.AdvancePersonBindingEpochTx(ctx, tx)
	})
}

// ResolveCustodian binds an existing package claim to an active canonical
// person while preserving the sender or operator's claim itself.
func (s *People) ResolveCustodian(ctx context.Context, assignmentID, personID string, revision int64) (CustodianAssignment, error) {
	if assignmentID == "" || personID == "" || revision < 1 {
		return CustodianAssignment{}, photostore.ErrInvalidPerson
	}
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		assignment, err := custodianByIDTx(ctx, tx, assignmentID)
		if err != nil {
			return err
		}
		if assignment.ScopeKind != "package" {
			return corestore.ErrNotFound
		}
		if assignment.RetiredAt != nil {
			return ErrCustodianConflict
		}
		if assignment.Revision != revision {
			return corestore.ErrStaleRevision
		}
		canonicalID, err := photostore.ResolvePersonIDTx(ctx, tx, personID)
		if err != nil {
			return err
		}
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM persons WHERE person_id=$1`, canonicalID).Scan(&state); err != nil {
			return err
		}
		if state == "retired" {
			return photostore.ErrPersonRetired
		}
		result, err := tx.ExecContext(ctx, `UPDATE custodian_assignments SET person_id=$1,revision=revision+1,recorded_at=$2
			WHERE assignment_id=$3 AND revision=$4 AND retired_at IS NULL`, canonicalID, corestore.NowRFC3339(), assignmentID, revision)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return corestore.ErrStaleRevision
		}
		return photostore.AdvancePersonBindingEpochTx(ctx, tx)
	})
	if err != nil {
		return CustodianAssignment{}, err
	}
	return s.CustodianByID(ctx, assignmentID)
}

// SetOperatorPackageCustodian creates or replaces only an operator-owned
// package primary. Sender-owned primary claims must be resolved by ID instead.
func (s *People) SetOperatorPackageCustodian(ctx context.Context, request CustodianRequest) (CustodianAssignment, error) {
	if request.Scope.Kind != "package" || request.Rank != "primary" || request.Basis != "operator_assigned" ||
		request.IfMatchRevision < 1 || !utf8.ValidString(request.RawLabel) || strings.TrimSpace(request.RawLabel) == "" ||
		len(request.RawLabel) > document.MaxPersonDisplayNameBytes || len(request.SourceRef) > document.MaxCustodianSourceRefBytes ||
		ValidateCustodianScope(request.Scope) != nil {
		return CustodianAssignment{}, photostore.ErrInvalidPerson
	}
	var assignmentID string
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		if request.PersonID != "" {
			canonicalID, err := photostore.ResolvePersonIDTx(ctx, tx, request.PersonID)
			if err != nil {
				return err
			}
			request.PersonID = canonicalID
		}
		if err := s.validateCustodianReferencesTx(ctx, tx, request); err != nil {
			return err
		}
		predicate, args := exactCustodianScopePredicate(request.Scope)
		var basis string
		var current int64
		err := tx.QueryRowContext(ctx, `SELECT assignment_id,basis,revision FROM custodian_assignments
			WHERE retired_at IS NULL AND rank='primary' AND `+predicate, args...).Scan(&assignmentID, &basis, &current)
		switch {
		case err == nil && basis != "operator_assigned":
			return ErrCustodianConflict
		case err == nil && current != request.IfMatchRevision:
			return corestore.ErrStaleRevision
		case err == nil:
			result, err := tx.ExecContext(ctx, `UPDATE custodian_assignments SET person_id=$1,raw_label=$2,raw_label_folded=$3,source_ref=$4,revision=revision+1,recorded_at=$5
				WHERE assignment_id=$6 AND revision=$7`, nullableCustodianString(request.PersonID), corestore.StoredString(s.PostgresSchema != "", request.RawLabel),
				corestore.StoredString(s.PostgresSchema != "", document.FoldPersonName(request.RawLabel)), corestore.StoredString(s.PostgresSchema != "", request.SourceRef), corestore.NowRFC3339(), assignmentID, current)
			if err != nil {
				return err
			}
			changed, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if changed != 1 {
				return corestore.ErrStaleRevision
			}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		case request.IfMatchRevision != 1:
			return corestore.ErrStaleRevision
		default:
			assignmentID, err = corestore.NewUUIDv4()
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO custodian_assignments(
				assignment_id,scope_kind,package_id,package_record_id,person_id,raw_label,raw_label_folded,rank,basis,source_ref,recorded_at)
				VALUES($1,'package',$2,$3,$4,$5,$6,'primary','operator_assigned',$7,$8)`, assignmentID, request.Scope.PackageID,
				request.Scope.PackageRecordID, nullableCustodianString(request.PersonID), corestore.StoredString(s.PostgresSchema != "", request.RawLabel),
				corestore.StoredString(s.PostgresSchema != "", document.FoldPersonName(request.RawLabel)), corestore.StoredString(s.PostgresSchema != "", request.SourceRef), corestore.NowRFC3339())
			if s.IsUniqueViolation(err) {
				return ErrCustodianConflict
			}
			if err != nil {
				return err
			}
		}
		return photostore.AdvancePersonBindingEpochTx(ctx, tx)
	})
	if err != nil {
		return CustodianAssignment{}, err
	}
	return s.CustodianByID(ctx, assignmentID)
}

const custodianColumns = `assignment_id,scope_kind,ingest_id,package_id,package_record_id,node_id,content_version_id,person_id,raw_label,rank,basis,source_ref,revision,recorded_at,retired_at`

func scanCustodian(row interface{ Scan(dest ...any) error }) (CustodianAssignment, error) {
	var assignment CustodianAssignment
	var ingestID, packageID, packageRecordID, contentVersionID, personID, retiredAt sql.NullString
	var nodeID sql.NullInt64
	err := row.Scan(&assignment.AssignmentID, &assignment.ScopeKind, &ingestID, &packageID, &packageRecordID, &nodeID, &contentVersionID, &personID, &assignment.RawLabel, &assignment.Rank, &assignment.Basis, &assignment.SourceRef, &assignment.Revision, &assignment.RecordedAt, &retiredAt)
	if errors.Is(err, sql.ErrNoRows) {
		return CustodianAssignment{}, corestore.ErrNotFound
	}
	if err != nil {
		return CustodianAssignment{}, err
	}
	assignment.IngestID = corestore.StringPtr(ingestID)
	assignment.PackageID, assignment.PackageRecordID = corestore.StringPtr(packageID), corestore.StringPtr(packageRecordID)
	assignment.ContentVersionID, assignment.PersonID, assignment.RetiredAt = corestore.StringPtr(contentVersionID), corestore.StringPtr(personID), corestore.StringPtr(retiredAt)
	if nodeID.Valid {
		assignment.NodeID = &nodeID.Int64
	}
	return assignment, nil
}

func custodianByIDTx(ctx context.Context, tx *sql.Tx, assignmentID string) (CustodianAssignment, error) {
	return scanCustodian(tx.QueryRowContext(ctx, `SELECT `+custodianColumns+` FROM custodian_assignments WHERE assignment_id=$1`, assignmentID))
}

func (s *People) CustodianByID(ctx context.Context, assignmentID string) (CustodianAssignment, error) {
	return scanCustodian(s.DB.QueryRowContext(ctx, `SELECT `+custodianColumns+` FROM custodian_assignments WHERE assignment_id=$1`, assignmentID))
}

func (s *People) CustodiansForVersion(ctx context.Context, contentVersionID string) ([]CustodianAssignment, error) {
	rows, err := s.DB.QueryContext(ctx, `WITH `+querystore.CollectionMembershipSQL(s.PostgresSchema != "")+`
		SELECT `+custodianColumns+` FROM custodian_assignments ca
		WHERE ca.retired_at IS NULL AND (
			(ca.scope_kind='document' AND ca.content_version_id=$1) OR
			(ca.scope_kind='collection' AND EXISTS(SELECT 1 FROM collection_members cm JOIN nodes n ON n.id=cm.node_id WHERE cm.ingest_id=ca.ingest_id AND n.current_version_id=$2)))
		ORDER BY CASE WHEN ca.scope_kind='document' AND ca.basis='operator_assigned' THEN 0 WHEN ca.scope_kind='document' AND ca.basis='transfer_record' THEN 1 ELSE 4 END,ca.recorded_at,ca.assignment_id`, contentVersionID, contentVersionID)
	if err != nil {
		return nil, err
	}
	return scanCustodianRows(rows)
}

func scanCustodianRows(rows *sql.Rows) (_ []CustodianAssignment, retErr error) {
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	assignments := []CustodianAssignment{}
	for rows.Next() {
		assignment, err := scanCustodian(rows)
		if err != nil {
			return nil, err
		}
		assignments = append(assignments, assignment)
	}
	return assignments, rows.Err()
}

func (s *People) Custodians(ctx context.Context, scope CustodianScope, unresolvedOnly bool, limit, offset int) ([]CustodianAssignment, int64, error) {
	if scope.Kind != "" {
		if err := ValidateCustodianScope(scope); err != nil {
			return nil, 0, err
		}
	}
	if limit == 0 {
		limit = 100
	}
	if limit < 1 || limit > 250 || offset < 0 {
		return nil, 0, photostore.ErrInvalidPerson
	}
	where := []string{"retired_at IS NULL"}
	args := []any{}
	if unresolvedOnly {
		where = append(where, "person_id IS NULL")
	}
	if scope.Kind != "" {
		where = append(where, "scope_kind=$1")
		args = append(args, scope.Kind)
		switch scope.Kind {
		case "collection":
			where = append(where, "ingest_id=$2")
			args = append(args, scope.IngestID)
		case "document":
			where = append(where, "content_version_id=$2 AND node_id=$3")
			args = append(args, scope.ContentVersionID, scope.NodeID)
		case "package":
			where = append(where, "package_id=$2")
			args = append(args, scope.PackageID)
			if scope.HasPackageRecordID {
				where = append(where, "package_record_id=$3")
				args = append(args, scope.PackageRecordID)
			}
		}
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	clause := strings.Join(where, " AND ")
	var total int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM custodian_assignments WHERE `+clause, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	pageArgs := append(slices.Clone(args), limit, offset)
	rows, err := tx.QueryContext(ctx, `SELECT `+custodianColumns+` FROM custodian_assignments WHERE `+clause+` ORDER BY recorded_at,assignment_id LIMIT $`+strconv.Itoa(len(args)+1)+` OFFSET $`+strconv.Itoa(len(args)+2), pageArgs...)
	if err != nil {
		return nil, 0, err
	}
	items, err := scanCustodianRows(rows)
	if err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}
