package photostore

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"golang.org/x/text/unicode/norm"
)

// PhotoImportMember is one already-published source file in an import group.
// The importer supplies the source observation and physical receipt; the
// store decides membership and pairing in one transaction.
type PhotoImportMember struct {
	Name          string
	Role          string
	BlobHash      string
	Size          int64
	MediaType     string
	OriginalPath  string
	OriginalMtime string
	// CaptureTime is a UTC RFC 3339 date recorded beside the file, used when
	// the file has none of its own.
	CaptureTime string
	// Description is text recorded beside the file. It becomes the caption of a
	// photo file that has none.
	Description string
	Physical    corestore.BlobPhysical
}

// PhotoImportGroup is one same-folder, same-stem unit. DestinationID is a
// virtual folder node and zero means the vault root.
type PhotoImportGroup struct {
	DestinationID int64
	// Successful groups rebase the plan so later groups retain the directory identity.
	DestinationPlan *IngestDirectoryPlan
	Members         []PhotoImportMember
	// CaptureIdentities maps blob SHA-256 hashes to capture time and camera
	// metadata read outside the transaction. Entries here take precedence over
	// stored photo_technical_metadata so freshly imported or stale-extractor
	// blobs compare with the same parser.
	CaptureIdentities map[string]PhotoCaptureIdentity
	// CreateOnly preserves existing content when a source path has changed bytes.
	CreateOnly bool
}

// PhotoImportCaptureCandidates lists the incoming member indices and prior
// blobs that need capture identity extraction before IngestPhotoGroup decides
// whether changed bytes at an existing source path are an edit or a new photo.
type PhotoImportCaptureCandidates struct {
	Incoming []int
	Prior    []SourceMetadataTarget
}

const PhotoImportMultipleRAW = "multiple_raw"

const PhotoImportSeparatePhotos = "separate_photos"

// PhotoImportAmbiguity lists the same-name files an import would not pair
// on its own. The operator pairs them with a revision-checked attach.
type PhotoImportAmbiguity struct {
	Reason string                     `json:"reason"`
	Files  []PhotoImportAmbiguousFile `json:"files"`
}

type PhotoImportAmbiguousFile struct {
	SourcePath string `json:"source_path"`
	NodeID     int64  `json:"node_id"`
	AssetID    string `json:"asset_id,omitzero"`
	Role       string `json:"role"`
}

type PhotoImportResult struct {
	Asset     PhotoAsset
	Nodes     []corestore.Node
	Added     bool
	Skipped   bool
	Ambiguity *PhotoImportAmbiguity
}

// PhotoImportRequest is the request JSON of a photo_import operation.
type PhotoImportRequest struct {
	SourceRoot  string `json:"source_root"`
	Destination string `json:"destination"`
}

// PhotoImportReceipt is the progress and final receipt JSON of a
// photo_import operation. Final receipts include every scanned ambiguity.
// Unsupported counts scanned files whose type the import does not read, and
// DateFiles the Google Takeout .json files matched to a picture or video that
// gave it a date or a description.
type PhotoImportReceipt struct {
	Added       int64                  `json:"added"`
	Skipped     int64                  `json:"skipped"`
	Changed     int64                  `json:"changed"`
	Failed      int64                  `json:"failed"`
	Ambiguous   int64                  `json:"ambiguous"`
	Unsupported int64                  `json:"unsupported"`
	Ambiguities []PhotoImportAmbiguity `json:"ambiguities,omitzero"`
	DateFiles   int64                  `json:"date_files,omitzero"`
}

func photoImportSourceKey(path string) (folder, stem string) {
	clean := filepath.Clean(path)
	base := filepath.Base(clean)
	stem = strings.TrimSuffix(base, filepath.Ext(base))
	if ClassifyPhotoSource(base).Kind == PhotoSourceSidecar {
		source := ClassifyPhotoSource(stem)
		if source.Kind == PhotoSourceRAW || source.Kind == PhotoSourceImage {
			stem = strings.TrimSuffix(stem, filepath.Ext(stem))
		}
	}
	return norm.NFC.String(filepath.Clean(filepath.Dir(clean))), norm.NFC.String(stem)
}

func photoImportSourcePath(path string) string {
	return norm.NFC.String(filepath.Clean(path))
}

// PhotoImportGroupKey returns the grouping identity for one discovered source.
// A video keys on its full path so it never joins a same-name photo.
func PhotoImportGroupKey(path string, kind PhotoSourceKind) string {
	if kind == PhotoSourceVideo {
		return base64.RawURLEncoding.EncodeToString([]byte("video\x00" + filepath.Clean(path)))
	}
	folder, stem := photoImportSourceKey(path)
	return base64.RawURLEncoding.EncodeToString([]byte("photo\x00" + folder + "\x00" + stem))
}

func photoImportMemberRole(member PhotoImportMember) (string, string, string, error) {
	source := ClassifyPhotoSource(member.Name)
	role := member.Role
	if role == "" {
		role = source.Role
	}
	mediaType := member.MediaType
	if mediaType == "" {
		mediaType = source.MediaType
	}
	kind := source.AssetKind
	if role == PhotoRoleRAW || role == PhotoRoleImage || role == PhotoRoleSidecar {
		kind = PhotoKindPhoto
	}
	if role == PhotoRoleVideo {
		kind = PhotoKindVideo
	}
	if !PhotoRoleValid(role) || kind == "" {
		return "", "", "", fmt.Errorf("%w: unsupported photo import member %q", corestore.ErrPhotoNodeNotEligible, member.Name)
	}
	return role, mediaType, kind, nil
}

func photoImportNodeFacts(node corestore.Node, member PhotoImportMember, role string) PhotoNodeFacts {
	facts := PhotoFactsOf(node)
	source := ClassifyPhotoSource(member.Name)
	if source.Role == role && source.AssetKind != "" {
		facts.MediaFamily = "image"
		if source.Kind == PhotoSourceVideo {
			facts.MediaFamily = "audio_video"
		}
		facts.MediaType = source.MediaType
		facts.Qualifies = role != PhotoRoleSidecar
		facts.AssetKind = source.AssetKind
	}
	return facts
}

// photoImportRoleFilter matches the photo_files rows a member of role can be
// the same file as. Plain nodes count only for sidecars: a lone sidecar was
// imported as a plain file. Ordinary ingestion enrolls a RAW as an image.
func photoImportRoleFilter(role string) (string, []any) {
	switch role {
	case PhotoRoleSidecar:
		return "(pf.node_id IS NULL OR pf.role=$1)", []any{role}
	case PhotoRoleRAW:
		return "pf.role IN ($1,$2)", []any{role, PhotoRoleImage}
	default:
		return "pf.role=$1", []any{role}
	}
}

// photoImportAcceptedSQL recognizes outside bytes accepted before the latest
// completed sidecar publication. Bind hash, normalized path, then original path
// in first-use order so both drivers bind the same values.
// Restored receipts may encode the optional outside list as JSON null.
const photoImportAcceptedPostgres = `CASE WHEN EXISTS(SELECT 1 FROM photo_change_receipts xr
 WHERE (xr.query_json::jsonb ->> 'file_id')=pf.sidecar_of_file_id AND xr.operation='xmp_sync'
 AND (xr.query_json::jsonb #>> '{sync,sidecar,node_id}')::bigint=n.id
 AND xr.query_json::jsonb #>> '{sync,sidecar,file_id}'=pf.file_id
 AND xr.query_json::jsonb #>> '{sync,written_version}'=n.current_version_id
 AND EXISTS(SELECT 1 FROM jsonb_array_elements(NULLIF(xr.query_json::jsonb #> '{sync,outside}','null'::jsonb)) o WHERE o.value->>'digest'=$1
 AND (decode(o.value->>'path','base64')=$2 OR NOT EXISTS(SELECT 1 FROM jsonb_array_elements(NULLIF(xr.query_json::jsonb #> '{sync,outside}','null'::jsonb)) own WHERE decode(own.value->>'path','base64')=$2)))
) THEN $1 ELSE '' END`

const photoImportAcceptedSQLite = `CASE WHEN EXISTS(SELECT 1 FROM photo_change_receipts xr INDEXED BY photo_change_receipts_xmp_file
 WHERE CAST(json_extract(xr.after_json,'$.file_id') AS TEXT)=pf.sidecar_of_file_id AND xr.operation='xmp_sync' AND json_extract(xr.after_json,'$.sync.sidecar.node_id')=n.id
 AND json_extract(xr.after_json,'$.sync.sidecar.file_id')=pf.file_id
 AND json_extract(xr.after_json,'$.sync.written_version')=n.current_version_id
 AND EXISTS(SELECT 1 FROM json_each(xr.after_json,'$.sync.outside') o WHERE json_extract(o.value,'$.digest')=$1
 AND (json_extract(o.value,'$.path')=$2 OR NOT EXISTS(SELECT 1 FROM json_each(xr.after_json,'$.sync.outside') own WHERE json_extract(own.value,'$.path')=$2)))
) THEN $1 ELSE '' END`

func (s *Photos) photoImportAcceptedSQL() string {
	if s.PostgresSchema != "" {
		return photoImportAcceptedPostgres
	}
	return photoImportAcceptedSQLite
}

const photoImportSidecarTail = `
 JOIN nodes n ON n.id=p.node_id
 LEFT JOIN content_versions cv ON cv.node_id=n.id AND cv.version_id=n.current_version_id
 LEFT JOIN photo_files pf ON pf.node_id=n.id AND pf.asset_id IS NOT NULL
 WHERE p.original_path=$3 AND n.trashed_at IS NULL AND (pf.node_id IS NULL OR pf.role='sidecar')
 AND NOT EXISTS(SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)
 ORDER BY n.id,p.identity`

// PhotoImportSidecarCandidatesSQL: Find exact source paths first; accepted outside bytes may differ from the
// current published sidecar. SQLite keeps its indexed source-path lookup.
func (s *Photos) PhotoImportSidecarCandidatesSQL(anyNode bool) string {
	// Bytes last read from this source are accepted, so a Docbank edit stays.
	accepted := `CASE WHEN (p.original_path,n.id) IN ` + s.photoSourceLastReadSQL("$1", anyNode) +
		` THEN $1 ELSE ` + s.photoImportAcceptedSQL() + ` END`
	if s.PostgresSchema != "" {
		return `SELECT ` + corestore.NodeCols + `,p.original_path,` + accepted + `,COALESCE(pf.asset_id,'') FROM provenance p` + photoImportSidecarTail
	}
	return `SELECT ` + corestore.NodeCols + `,p.original_path,` + accepted + `,COALESCE(pf.asset_id,'') FROM provenance p INDEXED BY provenance_source_path` + photoImportSidecarTail
}

// browserPhotoPathSQL is the browser path a photo's matched bytes came from.
const browserPhotoPathSQL = `COALESCE(c.original_path, (SELECT p.original_path
 FROM provenance_version_bindings b JOIN provenance p ON p.identity=b.provenance_identity
 WHERE b.content_version_id=cv.version_id AND substr(p.original_path,1,8)='browser:' ORDER BY b.observed_at, p.identity LIMIT 1))`

// browserPhotoSourceSQL selects the eligible earlier browser photos: live,
// visible, included, non-sidecar, and claimed by a canonical browser folder.
// A photo edited in Docbank or a photo checkout has no non-checkout claim,
// so its import history names the folder.
func browserPhotoSourceSQL() string {
	return `
 FROM nodes n JOIN content_versions cv ON cv.node_id=n.id
 JOIN photo_files pf ON pf.node_id=n.id AND pf.asset_id IS NOT NULL AND pf.role<>'sidecar'
 LEFT JOIN photo_source_claims c ON c.file_id=pf.file_id AND c.folder_key IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM provenance cp JOIN ingests ci ON ci.id=cp.ingest_id
   WHERE cp.node_id=n.id AND cp.original_path=c.original_path AND ci.source_kind='photo-checkout'
   AND NOT EXISTS (SELECT 1 FROM provenance s WHERE s.supersedes=cp.identity))
 WHERE n.trashed_at IS NULL AND (c.file_id IS NULL OR cv.version_id=n.current_version_id)
 AND substr(` + browserPhotoPathSQL + `, 1, 8)='browser:' AND ` + PhotoBrowseEligibleMemberPredicate(false)
}

// BrowserPhotoSizeCandidates returns which of sizes belong to an eligible
// earlier browser photo. Only files of those sizes can continue a folder, so
// only they need a content hash before planning.
func (s *Photos) BrowserPhotoSizeCandidates(ctx context.Context, sizes []int64) (map[int64]bool, error) {
	encoded, err := json.Marshal(sizes)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, s.browserPhotoSizeCandidatesSQL(), string(encoded))
	if err != nil {
		return nil, fmt.Errorf("finding browser photo sizes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	candidates := map[int64]bool{}
	for rows.Next() {
		var size int64
		if err := rows.Scan(&size); err != nil {
			return nil, err
		}
		candidates[size] = true
	}
	return candidates, rows.Err()
}

// Preserve SQLite's size expression index; PostgreSQL indexes the integer directly.
func (s *Photos) browserPhotoSizeCandidatesSQL() string {
	if s.PostgresSchema != "" {
		return `SELECT DISTINCT cv.size` + browserPhotoSourceSQL() + `
 AND cv.size IN (SELECT value::bigint FROM json_array_elements_text($1::json))`
	}
	return `SELECT DISTINCT cv.size` + browserPhotoSourceSQL() + `
 AND printf('%020d',cv.size) IN (SELECT printf('%020d',value) FROM json_each($1))`
}

// ResolveBrowserPhotoPaths continues a selected directory only when its matching
// current photo content identifies one canonical browser folder. Members without
// a hash never match.
func (s *Photos) ResolveBrowserPhotoPaths(ctx context.Context, members []PhotoImportMember) ([]string, error) {
	hashes := make([]string, 0, len(members))
	for _, member := range members {
		if member.BlobHash != "" {
			hashes = append(hashes, member.BlobHash)
		}
	}
	encoded, err := json.Marshal(hashes)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `
 SELECT cv.blob_hash, `+browserPhotoPathSQL+browserPhotoSourceSQL()+`
 AND cv.blob_hash IN (SELECT value FROM (`+s.JSONArrayRowsSQL()+`) hashes)`, string(encoded))
	if err != nil {
		return nil, fmt.Errorf("finding browser photo provenance: %w", err)
	}
	defer func() { _ = rows.Close() }()
	folders := map[string]map[string]bool{}
	for rows.Next() {
		var hash, original string
		if err := rows.Scan(&hash, &original); err != nil {
			return nil, err
		}
		if folders[hash] == nil {
			folders[hash] = map[string]bool{}
		}
		folders[hash][path.Dir(original)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	directories := map[string]string{}
	ambiguous := map[string]bool{}
	for _, member := range members {
		directory := path.Dir(member.OriginalPath)
		for folder := range folders[member.BlobHash] {
			if previous := directories[directory]; previous != "" && previous != folder {
				ambiguous[directory] = true
			}
			directories[directory] = folder
		}
	}
	for directory := range ambiguous {
		delete(directories, directory)
	}
	resolved := make([]string, len(members))
	for i, member := range members {
		resolved[i] = member.OriginalPath
		if folder := directories[path.Dir(member.OriginalPath)]; folder != "" {
			resolved[i] = folder + "/" + path.Base(member.OriginalPath)
		}
	}
	return resolved, nil
}

func (s *Photos) photoImportCurrentDuplicateTx(
	ctx context.Context, tx *sql.Tx, run IngestRun, member PhotoImportMember, role, target string,
	fallback, createOnly, constrainSidecar bool, groupAssets map[string]bool, claimed map[int64]bool, changedSource *bool,
) (corestore.Node, bool, error) {
	var node corestore.Node
	photoFilter, roleArgs := photoImportRoleFilter(role)
	hashParam := "$" + strconv.Itoa(len(roleArgs)+1)
	// A photo matches on its current bytes, or on an earlier version that is
	// still the last one read from its source: the file is unchanged outside.
	query, args := `
		SELECT `+corestore.NodeCols+`, COALESCE(p.original_path, ''), '', COALESCE(pf.asset_id, '')
		FROM `+corestore.NodeFrom+`
		LEFT JOIN photo_files pf ON pf.node_id=n.id AND pf.asset_id IS NOT NULL
		LEFT JOIN provenance p ON p.node_id=n.id
		  AND NOT EXISTS (SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)
		WHERE n.trashed_at IS NULL AND `+photoFilter+`
		  AND n.id IN (SELECT node_id FROM content_versions WHERE blob_hash=`+hashParam+`)
		  AND (cv.blob_hash=`+hashParam+` OR (p.original_path,n.id) IN `+s.photoSourceLastReadSQL(hashParam, !createOnly)+`)
		ORDER BY cv.blob_hash<>`+hashParam+`, n.id, p.identity`, slices.Concat(roleArgs, []any{member.BlobHash})
	if role == PhotoRoleSidecar {
		query, args = s.PhotoImportSidecarCandidatesSQL(!createOnly), []any{member.BlobHash, corestore.StoredString(s.PostgresSchema != "", normalizePhotoSourcePath(member.OriginalPath)), corestore.StoredString(s.PostgresSchema != "", member.OriginalPath)}
	}
	if role == PhotoRoleSidecar && fallback && target != "" {
		original, bound, err := s.photoSidecarSourceTx(ctx, tx, target, member.OriginalPath, "", false)
		if err != nil {
			return corestore.Node{}, false, err
		}
		// Exact paths take priority over content matches and a generated attachment.
		accepted := `CASE WHEN n.id IN (SELECT node_id FROM ` + s.photoSourceLastReadSQL("$1", !createOnly) + ` read) THEN $1 ELSE ` + s.photoImportAcceptedSQL() + ` END`
		query = `SELECT * FROM (` + query + `) UNION ALL SELECT ` + corestore.NodeCols + `, '',` + accepted + `,COALESCE(pf.asset_id,'')
 FROM ` + corestore.NodeFrom + ` JOIN photo_files pf ON pf.node_id=n.id AND pf.asset_id=$4 AND pf.role='sidecar'
 WHERE n.trashed_at IS NULL AND (NOT $5 OR pf.sidecar_of_file_id=$6) AND (cv.blob_hash=$1 OR ` + accepted + `<>'' OR pf.sidecar_of_file_id=$6)`
		args = append(args, target, bound, original)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return corestore.Node{}, false, fmt.Errorf("finding duplicate photo member: %w", err)
	}
	defer func() { _ = rows.Close() }()
	source := photoImportSourcePath(member.OriginalPath)
	found, takeover, content, elsewhere := false, false, corestore.Node{}, corestore.Node{}
	var fallbackNode corestore.Node
	fallbackChanged, ambiguous, ownChanged := false, false, false
	for rows.Next() {
		var sourcePath, accepted, ownerAssetID string
		row, err := corestore.ScanNode(rows, &sourcePath, &accepted, &ownerAssetID)
		if err != nil {
			return corestore.Node{}, false, fmt.Errorf("scanning duplicate photo member: %w", err)
		}
		if role == PhotoRoleSidecar && constrainSidecar && ownerAssetID != "" && !groupAssets[ownerAssetID] {
			continue
		}
		// The query already decided images, RAW, and video.
		changed := role == PhotoRoleSidecar && row.BlobHash != member.BlobHash && accepted != member.BlobHash
		if changed && !createOnly && groupAssets[ownerAssetID] && sourcePath != "" && photoImportSourcePath(sourcePath) == source {
			// This photo's own sidecar changed, so equal bytes elsewhere don't matter.
			ownChanged = true
		}
		if changed && (sourcePath != "" || !fallback || target == "") {
			continue
		}
		// Another member of this group already holds the node, so it can't also be this file.
		if claimed[row.ID] {
			continue
		}
		if role == PhotoRoleSidecar && sourcePath == "" {
			// A unique content match preserves an established pairing before
			// the filename fallback. Qualified names constrain both candidates.
			if fallbackNode.ID == 0 || fallbackChanged && !changed {
				fallbackNode, fallbackChanged, ambiguous = row, changed, false
			} else if fallbackChanged == changed && fallbackNode.ID != row.ID {
				ambiguous = true
			}
			continue
		}
		if sourcePath != "" && photoImportSourcePath(sourcePath) == source {
			// Cards that reuse a path can hold equal sidecars. Prefer the one
			// that belongs to this group's photos.
			if role == PhotoRoleSidecar && !groupAssets[ownerAssetID] {
				if elsewhere.ID == 0 {
					elsewhere = row
				}
				continue
			}
			node, found, takeover = row, true, changed
			break
		}
		if content.ID == 0 {
			content = row
		}
	}
	if err := rows.Err(); err != nil {
		return corestore.Node{}, false, fmt.Errorf("reading duplicate photo members: %w", err)
	}
	_ = rows.Close()
	if !found && elsewhere.ID != 0 && !ownChanged {
		node, found = elsewhere, true
	}
	if !found && fallbackNode.ID != 0 && !ambiguous {
		node, found, takeover = fallbackNode, true, fallbackChanged
	}
	if !found && fallback && role != PhotoRoleSidecar && content.ID != 0 {
		node, found = content, true
	}
	if !found || takeover && createOnly {
		return corestore.Node{}, false, nil
	}
	if takeover {
		node, found, err = s.replacePhotoImportSourceTx(ctx, tx, run, node, member, "application/rdf+xml")
		*changedSource = *changedSource || found
		return node, found, err
	}
	if err := s.EnsureBlobTx(ctx, tx, member.BlobHash, member.Size, photoImportPhysical(member)...); err != nil {
		return corestore.Node{}, false, fmt.Errorf("reconciling duplicate photo content: %w", err)
	}
	// Unchanged outside bytes keep a newer Docbank version current and bind
	// provenance to the version that holds them, while it is retained.
	version := node.CurrentVersionID
	if node.BlobHash != member.BlobHash {
		err := tx.QueryRowContext(ctx, `SELECT version_id FROM content_versions WHERE node_id=$1 AND blob_hash=$2
 ORDER BY node_revision DESC LIMIT 1`, node.ID, member.BlobHash).Scan(&version)
		if errors.Is(err, sql.ErrNoRows) {
			version = ""
		} else if err != nil {
			return corestore.Node{}, false, err
		}
	}
	observed, err := s.observePhotoImportSourceTx(ctx, tx, run, node, member, version)
	if err != nil {
		return corestore.Node{}, false, err
	}
	return observed, true, nil
}

// PhotoImportChangedSourceCandidates finds non-sidecar members whose exact
// source path already belongs to a live photo with different current bytes. It
// returns the incoming member indices and any prior blobs lacking
// current-extractor source metadata so the caller can extract capture time and
// camera metadata outside the write transaction.
func (s *Photos) PhotoImportChangedSourceCandidates(
	ctx context.Context, members []PhotoImportMember, extractorFingerprint string,
) (PhotoImportCaptureCandidates, error) {
	var candidates PhotoImportCaptureCandidates
	seenPrior := make(map[string]bool)
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		embedded := (corestore.ProvenanceSQLDialect{Postgres: s.PostgresSchema != ""}).Embedded("i.source_kind")
		for i, member := range members {
			role, _, _, err := photoImportMemberRole(member)
			if err != nil || role == PhotoRoleSidecar || member.OriginalPath == "" || member.BlobHash == "" {
				continue
			}
			photoFilter, roleArgs := photoImportRoleFilter(role)
			pathParam := "$" + strconv.Itoa(len(roleArgs)+1)
			type priorRow struct {
				hash        string
				size        int64
				fingerprint string
			}
			var priors []priorRow
			exactCurrent := false
			err = corestore.QueryRows(ctx, tx, `
				SELECT DISTINCT n.id, cv.blob_hash, cv.size, COALESCE(mg.extractor_fingerprint, '')
				FROM nodes n
				JOIN content_versions cv ON cv.version_id=n.current_version_id
				JOIN provenance p ON p.node_id=n.id
				  AND NOT EXISTS (SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)
				LEFT JOIN photo_files pf ON pf.node_id=n.id AND pf.asset_id IS NOT NULL
				LEFT JOIN source_metadata_heads h ON h.source_sha256=cv.blob_hash
				LEFT JOIN source_metadata_generations mg ON mg.generation_id=h.generation_id
				WHERE n.kind='file' AND n.trashed_at IS NULL AND `+photoFilter+` AND p.original_path=`+pathParam+`
				  AND NOT EXISTS (SELECT 1 FROM provenance other JOIN ingests i ON i.id=other.ingest_id
				    WHERE other.node_id=n.id AND other.original_path IS DISTINCT FROM `+pathParam+` AND NOT (`+embedded+`)
				      AND i.source_kind<>'photo-checkout'
				      AND NOT EXISTS (SELECT 1 FROM provenance successor WHERE successor.supersedes=other.identity))
				ORDER BY n.id`, append(roleArgs, corestore.StoredString(s.PostgresSchema != "", member.OriginalPath)), func(rows *sql.Rows) error {
				var nodeID int64
				var row priorRow
				if err := rows.Scan(&nodeID, &row.hash, &row.size, &row.fingerprint); err != nil {
					return err
				}
				if row.hash == member.BlobHash {
					exactCurrent = true
				}
				priors = append(priors, row)
				return nil
			})
			if err != nil {
				return err
			}
			if exactCurrent || len(priors) == 0 {
				continue
			}
			candidates.Incoming = append(candidates.Incoming, i)
			for _, prior := range priors {
				if !seenPrior[prior.hash] && (prior.fingerprint == "" || (extractorFingerprint != "" && prior.fingerprint != extractorFingerprint)) {
					seenPrior[prior.hash] = true
					candidates.Prior = append(candidates.Prior, SourceMetadataTarget{SourceSHA256: prior.hash, Size: prior.size})
				}
			}
		}
		return nil
	})
	return candidates, err
}

func resolvePhotoCaptureIdentityTx(
	ctx context.Context, tx *sql.Tx, blobHash string, captureIdentities map[string]PhotoCaptureIdentity,
) (PhotoCaptureIdentity, error) {
	if id, ok := captureIdentities[blobHash]; ok {
		return id, nil
	}
	return photoCaptureIdentityForBlobTx(ctx, tx, blobHash)
}

// photoImportChangedSourceTx finds the live node last imported from the
// member's exact source path and records the member's bytes as its new
// version, so an edited sidecar or verified same-capture photo stays one
// photo member without letting a reused memory card replace an earlier picture.
func (s *Photos) photoImportChangedSourceTx(
	ctx context.Context, tx *sql.Tx, run IngestRun, member PhotoImportMember, role, mediaType string,
	constrainSidecar, allowUnownedSidecar bool, groupAssets map[string]bool, captureIdentities map[string]PhotoCaptureIdentity, claimed map[int64]bool,
) (corestore.Node, bool, error) {
	photoFilter, roleArgs := photoImportRoleFilter(role)
	pathParam := "$" + strconv.Itoa(len(roleArgs)+1)
	sidecarParam := "$" + strconv.Itoa(len(roleArgs)+2)
	var candidateIDs []int64
	err := corestore.QueryRows(ctx, tx, `
		SELECT DISTINCT n.id, COALESCE(pf.asset_id, '') FROM nodes n
		JOIN provenance p ON p.node_id=n.id
		  AND NOT EXISTS (SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)
		LEFT JOIN photo_files pf ON pf.node_id=n.id AND pf.asset_id IS NOT NULL
		WHERE n.kind='file' AND n.trashed_at IS NULL AND `+photoFilter+` AND p.original_path=`+pathParam+`
		  -- Accepted photo-import paths share sidecar versions. Other source owners keep their bytes.
		  -- Checkout observations record edits to this node, not independent import sources.
		  AND NOT EXISTS (SELECT 1 FROM provenance other JOIN ingests i ON i.id=other.ingest_id
		    WHERE other.node_id=n.id AND other.original_path IS DISTINCT FROM `+pathParam+` AND NOT (`+(corestore.ProvenanceSQLDialect{Postgres: s.PostgresSchema != ""}).Embedded("i.source_kind")+`)
		      AND i.source_kind<>'photo-checkout'
		      AND (NOT `+sidecarParam+` OR i.source_kind<>'photo-import')
		      AND NOT EXISTS (SELECT 1 FROM provenance successor WHERE successor.supersedes=other.identity))
		ORDER BY n.id`, append(roleArgs, corestore.StoredString(s.PostgresSchema != "", member.OriginalPath), role == PhotoRoleSidecar), func(rows *sql.Rows) error {
		var id int64
		var ownerAssetID string
		if err := rows.Scan(&id, &ownerAssetID); err != nil {
			return err
		}
		if claimed[id] {
			return nil
		}
		if role == PhotoRoleSidecar && constrainSidecar && !groupAssets[ownerAssetID] && (!allowUnownedSidecar || ownerAssetID != "") {
			return nil
		}
		candidateIDs = append(candidateIDs, id)
		return nil
	})
	if err != nil || len(candidateIDs) == 0 {
		return corestore.Node{}, false, err
	}
	// An unchanged file keeps the node that last read it, even after another
	// card used the same path, so an edit made in Docbank stays current.
	var unchangedNode corestore.Node
	var unchangedVersion string
	unchangedCount := 0
	for _, id := range candidateIDs {
		prior, err := corestore.NodeByIDTx(ctx, tx, id)
		if err != nil {
			return corestore.Node{}, false, err
		}
		unchanged, version, err := s.PhotoSourceUnchangedTx(ctx, tx, prior, member)
		if err != nil {
			return corestore.Node{}, false, err
		}
		if unchanged {
			unchangedNode, unchangedVersion = prior, version
			unchangedCount++
		}
	}
	if unchangedCount == 1 {
		observed, err := s.observePhotoImportSourceTx(ctx, tx, run, unchangedNode, member, unchangedVersion)
		return observed, err == nil, err
	}
	if role == PhotoRoleSidecar {
		if len(candidateIDs) != 1 {
			return corestore.Node{}, false, nil
		}
		prior, err := corestore.NodeByIDTx(ctx, tx, candidateIDs[0])
		if err != nil {
			return corestore.Node{}, false, err
		}
		return s.replacePhotoImportSourceTx(ctx, tx, run, prior, member, mediaType)
	}

	incomingIdentity, err := resolvePhotoCaptureIdentityTx(ctx, tx, member.BlobHash, captureIdentities)
	if err != nil {
		return corestore.Node{}, false, err
	}
	var matches []corestore.Node
	for _, id := range candidateIDs {
		prior, err := corestore.NodeByIDTx(ctx, tx, id)
		if err != nil {
			return corestore.Node{}, false, err
		}
		priorIdentity, err := resolvePhotoCaptureIdentityTx(ctx, tx, prior.BlobHash, captureIdentities)
		if err != nil {
			return corestore.Node{}, false, err
		}
		if priorIdentity.Unreadable {
			continue
		}
		// When both files carry complete capture identities, they must agree
		// even if the incoming hash already exists in version history (e.g. a
		// vault affected before capture-identity checks were enforced).
		if incomingIdentity.Complete() && priorIdentity.Complete() {
			if priorIdentity == incomingIdentity {
				matches = append(matches, prior)
			}
			continue
		}
		var hasVersion bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM content_versions WHERE node_id=$1 AND blob_hash=$2)`,
			prior.ID, member.BlobHash).Scan(&hasVersion); err != nil {
			return corestore.Node{}, false, fmt.Errorf("checking prior photo versions: %w", err)
		}
		if hasVersion {
			matches = append(matches, prior)
		}
	}
	if len(matches) != 1 {
		return corestore.Node{}, false, nil
	}
	return s.replacePhotoImportSourceTx(ctx, tx, run, matches[0], member, mediaType)
}

func (s *Photos) replacePhotoImportSourceTx(ctx context.Context, tx *sql.Tx, run IngestRun, prior corestore.Node, member PhotoImportMember, mediaType string) (corestore.Node, bool, error) {
	replaced, _, err := s.ReplaceContentTx(ctx, tx, prior, prior.Revision,
		member.BlobHash, member.Size, mediaType, photoImportPhysical(member)...)
	if err != nil {
		return corestore.Node{}, false, fmt.Errorf("recording changed photo source %q: %w", member.OriginalPath, err)
	}
	observed, err := s.observePhotoImportSourceTx(ctx, tx, run, replaced, member, replaced.CurrentVersionID)
	if err != nil {
		return corestore.Node{}, false, err
	}
	return observed, true, nil
}

func photoImportPhysical(member PhotoImportMember) []corestore.BlobPhysical {
	if member.Physical.Encoding == "" {
		return nil
	}
	return []corestore.BlobPhysical{member.Physical}
}

// observePhotoImportSourceTx records that this run read member's source file
// as node.
func (s *Photos) observePhotoImportSourceTx(
	ctx context.Context, tx *sql.Tx, run IngestRun, node corestore.Node, member PhotoImportMember, versionID string,
) (corestore.Node, error) {
	inserted, err := s.EnsureIngestRunForMutationTx(ctx, tx, run)
	if err != nil {
		return corestore.Node{}, err
	}
	var originalMtime *string
	if member.OriginalMtime != "" {
		originalMtime = &member.OriginalMtime
	}
	fact := corestore.MetadataProvenance{Type: vaultrecord.MetadataProvenanceType, NodeID: node.ID,
		IngestID: run.Record.ID, OriginalPath: member.OriginalPath, OriginalMTime: originalMtime}
	if err := validateProvenanceFields(fact); err != nil {
		return corestore.Node{}, fmt.Errorf("validating photo import observation: %w", err)
	}
	fact.Identity, err = corestore.ProvenanceIdentity(fact)
	if err != nil {
		return corestore.Node{}, fmt.Errorf("identifying photo import observation: %w", err)
	}
	return s.ObserveOperationalIngestTx(ctx, tx, run, node, fact, inserted, versionID)
}

// IngestPhotoGroup publishes one group of already-durable bytes and commits
// its nodes, provenance, and photo membership in one logical transaction.
// One RAW and at most one existing photo pair automatically; anything more is
// left unpaired and reported for the operator. A lone sidecar stays a plain
// file until a scan includes its same-name RAW or image.
func (s *Photos) IngestPhotoGroup(ctx context.Context, run IngestRun, group PhotoImportGroup) (result PhotoImportResult, retErr error) {
	if err := RequireOperationalIngestRun(run); err != nil {
		return result, err
	}
	if len(group.Members) == 0 {
		return result, errors.New("photo import group has no members")
	}
	if group.DestinationID == 0 {
		group.DestinationID = s.RootID()
	}
	var resolution IngestDirectoryResolution
	defer func() {
		if retErr == nil && group.DestinationPlan != nil {
			*group.DestinationPlan = resolution.Rebase(*group.DestinationPlan)
		}
	}()
	retErr = s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		if group.DestinationPlan != nil {
			destination, resolved, err := s.EnsureIngestDirectoryTx(ctx, tx, *group.DestinationPlan)
			if err != nil {
				if errors.Is(err, corestore.ErrNotFound) {
					return fmt.Errorf("photo import destination was trashed or removed; "+
						"choose the folder again: %w", err)
				}
				return err
			}
			group.DestinationID, resolution = destination.ID, resolved
		}
		count := len(group.Members)
		nodes := make([]corestore.Node, count)
		roles := make([]string, count)
		kinds := make([]string, count)
		owners := make([]string, count)
		mediaTypes := make([]string, count)
		added := false
		for i, member := range group.Members {
			role, mediaType, kind, err := photoImportMemberRole(member)
			if err != nil {
				return err
			}
			if role == PhotoRoleVideo {
				if count != 1 {
					return errors.New("video import must have one member")
				}
			}
			if member.BlobHash == "" || member.Size < 0 || member.OriginalPath == "" {
				return fmt.Errorf("photo import member %q lacks a verified source identity", member.Name)
			}
			roles[i], kinds[i], mediaTypes[i] = role, kind, mediaType
		}
		decided := make([]bool, count)
		claimed := make(map[int64]bool, count)
		settle := func(i int, node corestore.Node, duplicate bool) error {
			member, role := group.Members[i], roles[i]
			if !duplicate {
				physical := []corestore.BlobPhysical(nil)
				if member.Physical.Encoding != "" {
					physical = []corestore.BlobPhysical{member.Physical}
				}
				options := IngestFileOptions{ObserveMembership: true, deferPhotoEnrollment: true}
				name, err := vaultrecord.NormalizeName(member.Name)
				if err != nil {
					return err
				}
				// Generic reuse matches by basename alone, so another folder's identical sidecar gets its own name.
				options.Exact = role == PhotoRoleSidecar
				if !options.Exact {
					_, existingID, reuse, err := ResolveIngestNameTx(ctx, tx, group.DestinationID, name, member.BlobHash, run.Record.SourceKind, member.OriginalPath)
					if err != nil {
						return err
					}
					// Name reuse can hand back a node another member of this group already holds.
					options.Exact = reuse && claimed[existingID]
				}
				if options.Exact {
					if name, _, _, err = ResolveIngestNameTx(ctx, tx, group.DestinationID, name, "", run.Record.SourceKind, member.OriginalPath); err != nil {
						return err
					}
				}
				receipt, created, _, err := s.IngestFileTx(ctx, tx, run, group.DestinationID,
					name, member.BlobHash, member.Size, mediaTypes[i], member.OriginalPath,
					member.OriginalMtime, options, physical...)
				if err != nil {
					return err
				}
				node = receipt.Node
				added = added || created
			}
			nodes[i], decided[i], claimed[node.ID] = node, true, true
			var err error
			owners[i], _, err = photoAssetOwningNodeTx(ctx, tx, node.ID)
			return err
		}
		// Non-sidecar members settle first: exact-path duplicates and verified
		// same-capture edits claim their prior nodes, then remaining RAW, image,
		// and video members settle by content or create new nodes. When the group
		// introduces a new RAW, image, or video (such as a reused memory card),
		// sidecars match identical bytes only on unowned files or a photo this
		// group settled into, and replace changed bytes only on sidecars owned by
		// one of those photos. When every non-sidecar member already existed,
		// unchanged rescans and edits to an unattached sidecar stay on the
		// existing sidecar node.
		hasNonSidecar := slices.ContainsFunc(roles, func(role string) bool { return role != PhotoRoleSidecar })
		allNonSidecarsMatched := hasNonSidecar
		for i, member := range group.Members {
			if roles[i] == PhotoRoleSidecar {
				continue
			}
			node, duplicate, err := s.photoImportCurrentDuplicateTx(ctx, tx, run, member, roles[i], "", false, group.CreateOnly, false, nil, claimed, &added)
			if err != nil {
				return err
			}
			if !duplicate && !group.CreateOnly {
				node, duplicate, err = s.photoImportChangedSourceTx(ctx, tx, run, member, roles[i], mediaTypes[i], false, false, nil, group.CaptureIdentities, claimed)
				if err != nil {
					return err
				}
				added = added || duplicate && node.BlobHash == member.BlobHash // An edit that stays current adds nothing.
			}
			if duplicate {
				if err := settle(i, node, true); err != nil {
					return err
				}
			}
		}
		for i, member := range group.Members {
			if decided[i] || roles[i] == PhotoRoleSidecar {
				continue
			}
			node, duplicate, err := s.photoImportCurrentDuplicateTx(ctx, tx, run, member, roles[i], "", true, group.CreateOnly, false, nil, claimed, &added)
			if err != nil {
				return err
			}
			if !duplicate {
				allNonSidecarsMatched = false
			}
			if err := settle(i, node, duplicate); err != nil {
				return err
			}
		}
		groupAssets := make(map[string]bool)
		joined := ""
		for i := range owners {
			if !decided[i] || owners[i] == "" {
				continue
			}
			groupAssets[owners[i]] = true
		}
		if len(groupAssets) == 1 {
			for assetID := range groupAssets {
				joined = assetID
			}
		}
		constrainDuplicateSidecar := hasNonSidecar && !allNonSidecarsMatched
		for i, member := range group.Members {
			if decided[i] {
				continue
			}
			node, duplicate, err := s.photoImportCurrentDuplicateTx(ctx, tx, run, member, roles[i], joined, false, group.CreateOnly, constrainDuplicateSidecar, groupAssets, claimed, &added)
			if err != nil {
				return err
			}
			if !duplicate && !group.CreateOnly {
				node, duplicate, err = s.photoImportChangedSourceTx(ctx, tx, run, member, roles[i], mediaTypes[i], hasNonSidecar, allNonSidecarsMatched, groupAssets, group.CaptureIdentities, claimed)
				if err != nil {
					return err
				}
				added = added || duplicate && node.BlobHash == member.BlobHash // An edit that stays current adds nothing.
			}
			if duplicate {
				if err := settle(i, node, true); err != nil {
					return err
				}
			}
		}
		for i, member := range group.Members {
			if decided[i] {
				continue
			}
			node, duplicate, err := s.photoImportCurrentDuplicateTx(ctx, tx, run, member, roles[i], joined, true, group.CreateOnly, constrainDuplicateSidecar, groupAssets, claimed, &added)
			if err != nil {
				return err
			}
			if err := settle(i, node, duplicate); err != nil {
				return err
			}
		}
		result.Nodes = nodes

		assets := make(map[string]struct{})
		raws := make(map[int64]struct{})
		unownedRAW := false
		for i := range nodes {
			if owners[i] != "" {
				assets[owners[i]] = struct{}{}
			}
			if roles[i] == PhotoRoleRAW {
				raws[nodes[i].ID] = struct{}{}
				unownedRAW = unownedRAW || owners[i] == ""
			}
		}
		for assetID := range assets {
			files, err := loadPhotoFiles(ctx, tx, assetID)
			if err != nil {
				return err
			}
			for _, file := range files {
				if file.Role == PhotoRoleRAW {
					raws[file.NodeID] = struct{}{}
				}
			}
		}
		reason := ""
		switch {
		// RAWs the operator already paired into one photo are settled.
		case len(raws) > 1 && (unownedRAW || len(assets) > 1):
			reason = PhotoImportMultipleRAW
		case len(assets) > 1:
			reason = PhotoImportSeparatePhotos
		}
		if reason != "" {
			created, err := s.importUnpairedPhotosTx(ctx, tx, nodes, roles, kinds, owners)
			if err != nil {
				return err
			}
			result.Ambiguity = photoImportAmbiguity(reason, group.Members, nodes, roles, owners)
			result.Added = added || created
			result.Skipped = !result.Added
			return s.savePhotoSourceFactsTx(ctx, tx, group.Members, nodes)
		}

		targetID := ""
		for assetID := range assets {
			targetID = assetID
		}
		var target PhotoAsset
		if targetID == "" {
			primary := -1
			for i, role := range roles {
				if role == PhotoRoleRAW || primary < 0 && role != PhotoRoleSidecar {
					primary = i
				}
			}
			if primary < 0 {
				result.Added, result.Skipped = added, !added
				return nil
			}
			created, err := s.createPhotoAssetWithReceiptTx(ctx, tx, nodes[primary].ID, roles[primary], kinds[primary], "create")
			if err != nil {
				return err
			}
			owners[primary], target, added = created.ID, created, true
		} else {
			var err error
			if target, err = PhotoAssetByIDQuery(ctx, tx, targetID); err != nil {
				return err
			}
		}
		attached := false
		for _, sidecars := range []bool{false, true} {
			for i, node := range nodes {
				if (roles[i] == PhotoRoleSidecar) != sidecars {
					continue
				}
				if owners[i] != "" {
					continue
				}
				file := PhotoFile{AssetID: target.ID, NodeID: node.ID, Role: roles[i], CreatedAt: corestore.NowRFC3339()}
				if roles[i] == PhotoRoleSidecar {
					sourceID, _, err := s.photoSidecarSourceTx(ctx, tx, target.ID, group.Members[i].OriginalPath, "", false)
					if err != nil {
						return err
					}
					if sourceID == "" {
						continue
					}
					file.SidecarOfID = &sourceID
				} else if err := validatePhotoFileForAsset(target.Kind, roles[i], photoImportNodeFacts(node, group.Members[i], roles[i])); err != nil {
					return err
				}
				if err := s.InsertPhotoFileTx(ctx, tx, file); err != nil {
					return err
				}
				attached = true
			}
		}
		if attached {
			updated, err := s.commitPhotoAssetTx(ctx, tx, target, target, "import")
			if err != nil {
				return err
			}
			if err := ValidatePhotoAssetGraph(ctx, tx, updated.ID); err != nil {
				return err
			}
			if err := s.RefreshPhotoAssetWorkTx(ctx, tx, updated.ID); err != nil {
				return err
			}
			target = updated
		}
		result.Asset = target
		result.Added = added || attached
		result.Skipped = !result.Added
		return s.savePhotoSourceFactsTx(ctx, tx, group.Members, nodes)
	})
	return result, retErr
}

// savePhotoSourceFactsTx saves what was recorded beside each member.
func (s *Photos) savePhotoSourceFactsTx(ctx context.Context, tx *sql.Tx, members []PhotoImportMember, nodes []corestore.Node) error {
	if err := s.savePhotoCaptureTimesTx(ctx, tx, members); err != nil {
		return err
	}
	return s.savePhotoDescriptionsTx(ctx, tx, members, nodes)
}

// savePhotoDescriptionsTx gives each member's description to its photo file as a
// caption. A caption someone set or cleared stays, and the file's first XMP
// sidecar wins over the description.
func (s *Photos) savePhotoDescriptionsTx(ctx context.Context, tx *sql.Tx, members []PhotoImportMember, nodes []corestore.Node) error {
	for i, member := range members {
		if member.Description == "" {
			continue
		}
		file, err := scanPhotoFile(tx.QueryRowContext(ctx, `SELECT `+photoFileLookupColumns+` FROM photo_files WHERE node_id=$1`, nodes[i].ID))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reading photo file of %q: %w", member.Name, err)
		}
		if file.Role == PhotoRoleSidecar {
			continue
		}
		described := PhotoFile{Caption: member.Description, Confirmed: vaultrecord.PhotoConfirmedCaption}
		if err := s.inheritPhotoAuthoredTx(ctx, tx, described, file); err != nil {
			return fmt.Errorf("saving description of %q: %w", member.Name, err)
		}
	}
	return nil
}

// savePhotoCaptureTimesTx records each member's date against its bytes. The
// first date stays, so identical pictures keep it.
func (s *Photos) savePhotoCaptureTimesTx(ctx context.Context, tx *sql.Tx, members []PhotoImportMember) error {
	for _, member := range members {
		if member.CaptureTime == "" {
			continue
		}
		instant, err := time.Parse(time.RFC3339, member.CaptureTime)
		if err != nil {
			return fmt.Errorf("reading capture time of %q: %w", member.Name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO photo_sidecar_dates(blob_sha256,capture_time)
			VALUES($1,$2) ON CONFLICT(blob_sha256) DO NOTHING`, member.BlobHash, localCaptureTime(instant)); err != nil {
			return fmt.Errorf("saving capture time of %q: %w", member.Name, err)
		}
		if err := s.refreshPhotoTimelinesByHashTx(ctx, tx, member.BlobHash); err != nil {
			return fmt.Errorf("dating files like %q: %w", member.Name, err)
		}
	}
	return nil
}

// refreshPhotoTimelinesByHashTx refreshes every photo file that has had these
// bytes. Only PostgreSQL needs it; SQLite's triggers already do.
func (s *Photos) refreshPhotoTimelinesByHashTx(ctx context.Context, tx *sql.Tx, hash string) error {
	if s.PostgresSchema == "" {
		return nil
	}
	var nodes []int64
	if err := corestore.QueryRows(ctx, tx, `SELECT DISTINCT f.node_id FROM content_versions v
		JOIN photo_files f ON f.node_id=v.node_id WHERE v.blob_hash=$1`, []any{hash}, func(rows *sql.Rows) error {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		nodes = append(nodes, id)
		return nil
	}); err != nil {
		return err
	}
	for _, id := range nodes {
		if err := s.RefreshPhotoTimelineTx(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// importUnpairedPhotosTx gives each unowned RAW, image, or video its own
// photo. Sidecars stay plain files until the operator pairs the group.
func (s *Photos) importUnpairedPhotosTx(ctx context.Context, tx *sql.Tx, nodes []corestore.Node, roles, kinds, owners []string) (bool, error) {
	created := false
	for i, node := range nodes {
		if owners[i] != "" || roles[i] == PhotoRoleSidecar {
			continue
		}
		asset, err := s.createPhotoAssetWithReceiptTx(ctx, tx, node.ID, roles[i], kinds[i], "create")
		if err != nil {
			return false, err
		}
		owners[i], created = asset.ID, true
	}
	return created, nil
}

// photoSidecarExtensionAgrees compares a packet claim with its original filename.
func photoSidecarExtensionAgrees(name, extension string) bool {
	return extension == "" || strings.EqualFold(strings.TrimPrefix(extension, "."), strings.TrimPrefix(path.Ext(normalizePhotoSourcePath(name)), "."))
}

func (s *Photos) photoSidecarSourceTx(ctx context.Context, q corestore.MetadataQuerier, assetID, sidecarPath, extension string, vaultNames bool) (string, bool, error) {
	sidecarPath = normalizePhotoSourcePath(sidecarPath)
	name := path.Base(sidecarPath)
	original := strings.TrimSuffix(name, path.Ext(name))
	source := ClassifyPhotoSource(original)
	bound := source.Kind == PhotoSourceRAW || source.Kind == PhotoSourceImage
	if bound && extension != "" && !photoSidecarExtensionAgrees(original, extension) {
		return "", true, nil
	}
	if !bound && extension != "" {
		original += "." + strings.TrimPrefix(extension, ".")
		bound = true
	}
	rows, err := q.QueryContext(ctx, `SELECT f.file_id,f.role,n.name,COALESCE(p.original_path,'') FROM photo_files f
 JOIN nodes n ON n.id=f.node_id LEFT JOIN provenance p ON p.node_id=n.id
 AND EXISTS (SELECT 1 FROM ingests i WHERE i.id=p.ingest_id AND NOT (`+(corestore.ProvenanceSQLDialect{Postgres: s.PostgresSchema != ""}).Embedded("i.source_kind")+`) AND i.source_kind<>'url')
 AND NOT EXISTS (SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)
 WHERE f.asset_id=$1 AND f.role IN ('raw','image') AND n.trashed_at IS NULL ORDER BY f.file_id`, assetID)
	if err != nil {
		return "", bound, err
	}
	defer func() { _ = rows.Close() }()
	id, fallback := "", ""
	for rows.Next() {
		var fileID, role, nodeName, sourcePath string
		if err := rows.Scan(&fileID, &role, &nodeName, &sourcePath); err != nil {
			return "", bound, err
		}
		if role == PhotoRoleRAW || fallback == "" {
			fallback = fileID
		}
		candidate := nodeName
		if sourcePath != "" && !vaultNames {
			sourcePath = normalizePhotoSourcePath(sourcePath)
			if !strings.EqualFold(path.Dir(sourcePath), path.Dir(sidecarPath)) {
				continue
			}
			candidate = path.Base(sourcePath)
		}
		if bound && strings.EqualFold(norm.NFC.String(candidate), norm.NFC.String(original)) {
			if id != "" && id != fileID {
				return "", true, nil
			}
			id = fileID
		}
	}
	if err := rows.Err(); err != nil {
		return "", bound, err
	}
	if !bound {
		id = fallback
	}
	return id, bound, nil
}

func photoImportAmbiguity(
	reason string, members []PhotoImportMember, nodes []corestore.Node, roles, owners []string,
) *PhotoImportAmbiguity {
	ambiguity := &PhotoImportAmbiguity{Reason: reason}
	for i, node := range nodes {
		ambiguity.Files = append(ambiguity.Files, PhotoImportAmbiguousFile{
			SourcePath: members[i].OriginalPath, NodeID: node.ID, AssetID: owners[i], Role: roles[i],
		})
	}
	return ambiguity
}

// EnsurePhotoImportDestination resolves and creates the admitted path in one
// logical transaction (unlike PreparePhotoImportDestination, which only
// snapshots it) so a directory trashed between resolution and creation can't
// leave this call racing against that removal.
func (s *Photos) EnsurePhotoImportDestination(ctx context.Context, path string) (corestore.Node, error) {
	segments, err := NormalizeIngestDirectorySegments(path, corestore.SplitPath(path))
	if err != nil {
		return corestore.Node{}, err
	}
	var destination corestore.Node
	err = s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		plan := IngestDirectoryPlan{AnchorID: s.Root, Segments: segments}
		destination, _, err = s.EnsureIngestDirectoryTx(ctx, tx, plan)
		return err
	})
	return destination, err
}
