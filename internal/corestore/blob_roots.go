package corestore

import (
	"go.kenn.io/docbank/internal/vaultrecord"
	"slices"
	"strings"
)

// BlobReference names one catalog column whose rows keep a blob reachable.
type BlobReference struct {
	Table  string
	Column string
	// condition restricts references whose column serves another purpose in
	// other rows. It uses the same r alias as the shared query builders.
	condition string
}

func (reference BlobReference) ConditionSQL() string {
	if reference.condition == "" {
		return ""
	}
	return " AND " + reference.condition
}

// BlobRootReferences is the single definition of "something still needs
// these bytes" shared by garbage collection, version pruning, derivative
// purge, verification, and backup capture. A blob referenced by any of these
// rows is reachable; a blob referenced by none is a collection candidate.
// Visual preview sources are omitted because the Go writer binds them to the
// same hash as their content version, which is already listed.
var BlobRootReferences = []BlobReference{
	{Table: "bates_artifacts", Column: vaultrecord.ColumnBlobHash, condition: "r.state = 'verified'"},
	{Table: "packages", Column: "manifest_blob_sha256", condition: "r.state <> 'purged'"},
	{Table: "collection_snapshot_representations", Column: "blob_sha256", condition: "r.status = 'available'"},
	{Table: "export_members", Column: vaultrecord.ColumnBlobHash},
	{Table: "export_role_roots", Column: vaultrecord.ColumnBlobHash},
	{Table: "content_versions", Column: vaultrecord.ColumnBlobHash},
	{Table: "email_part_artifacts", Column: vaultrecord.ColumnBlobHash},
	{Table: "mailbox_chunks", Column: vaultrecord.ColumnBlobHash, condition: "EXISTS (SELECT 1 FROM mailbox_containers c WHERE c.id=r.container_id AND c.state='sealed')"},
	{Table: "rendition_builds", Column: vaultrecord.ColumnSourceSHA256},
	{Table: "rendition_jobs", Column: vaultrecord.ColumnSourceSHA256},
	{Table: "rendition_artifacts", Column: vaultrecord.ColumnBlobHash},
	{Table: "embedding_input_generations", Column: "generation_blob_hash"},
	{Table: "embedding_input_generations", Column: "evidence_fingerprint", condition: "r.generation_blob_hash IS NOT NULL"},
	{Table: "embedding_vector_sets", Column: "payload_blob_hash"},
	{Table: "visual_preview_generations", Column: "output_blob_hash"},
	{Table: "page_images", Column: vaultrecord.ColumnBlobHash},
}

// BlobGCHolds keep a blob out of ordinary garbage collection without making
// it reachable: rendition bytes staged before a manifest owns them, and
// exact-erasure targets that the derivative purge path retires itself.
var BlobGCHolds = []BlobReference{
	{Table: "mailbox_chunks", Column: vaultrecord.ColumnBlobHash},
	{Table: "rendition_blob_staging", Column: vaultrecord.ColumnBlobHash},
	{Table: "derivative_blob_purge_pending", Column: vaultrecord.ColumnBlobHash},
	{Table: "package_preflights", Column: "manifest_blob_sha256"},
	{Table: "package_preflights", Column: "diagnostics_blob_sha256"},
}

// BlobUnreferencedSQL returns an AND-joined predicate that is true when no
// listed reference names the blob identified by hashExpr.
func BlobUnreferencedSQL(hashExpr string, references ...[]BlobReference) string {
	var clauses []string
	for _, group := range references {
		for _, reference := range group {
			clauses = append(clauses, "NOT EXISTS (SELECT 1 FROM "+reference.Table+
				" r WHERE r."+reference.Column+" = "+hashExpr+reference.ConditionSQL()+")")
		}
	}
	return strings.Join(clauses, "\n\t\t  AND ")
}

// BlobReferencedSQL returns an OR-joined predicate that is true when any
// listed reference names the blob identified by hashExpr.
func BlobReferencedSQL(hashExpr string, references ...[]BlobReference) string {
	var clauses []string
	for _, group := range references {
		for _, reference := range group {
			clauses = append(clauses, "EXISTS (SELECT 1 FROM "+reference.Table+
				" r WHERE r."+reference.Column+" = "+hashExpr+reference.ConditionSQL()+")")
		}
	}
	return strings.Join(clauses, "\n\t\t   OR ")
}

// BlobReferenceRowsSQL returns a UNION ALL of every listed reference as a
// single blob_hash column, one row per referencing catalog row, for callers
// that count references rather than test reachability.
func BlobReferenceRowsSQL(references ...[]BlobReference) string {
	var selects []string
	for _, group := range references {
		for _, reference := range group {
			selects = append(selects, "SELECT r."+reference.Column+" AS blob_hash FROM "+
				reference.Table+" r WHERE r."+reference.Column+" IS NOT NULL"+reference.ConditionSQL())
		}
	}
	return strings.Join(selects, "\n\t\t\tUNION ALL\n\t\t\t")
}

// blobReferenceSetSQL returns a distinct set of non-NULL blob hashes from the
// listed references, preserving the order of the reference list.
func blobReferenceSetSQL(references []BlobReference) string {
	selects := make([]string, 0, len(references))
	for _, reference := range references {
		selects = append(selects, "SELECT r."+reference.Column+" FROM "+reference.Table+
			" r WHERE r."+reference.Column+" IS NOT NULL"+reference.ConditionSQL())
	}
	return strings.Join(selects, "\n\tUNION\n\t")
}

// BackupBlobAuthorityCTE renders the complete blob closure for portable
// backup. GC-only holds intentionally remain outside this authority.
func BackupBlobAuthorityCTE() string {
	return "WITH backup_authorized_blobs(hash) AS (\n\t" +
		blobReferenceSetSQL(BlobRootReferences) + "\n)\n"
}

// PruneBlobReferences counts an ambiguous job’s source only through the
// content versions that keep the job alive.
func PruneBlobReferences() []BlobReference {
	refs := slices.Clone(BlobRootReferences)
	for i := range refs {
		if refs[i].Table == "rendition_jobs" {
			refs[i].condition = "r.state <> 'operator_required'"
		}
	}
	return refs
}
