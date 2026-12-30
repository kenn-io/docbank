package photostore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/docbank/internal/vectorindex"
)

// MaxPhotoStackFrames bounds a stack to one decision request. A longer
// connected run stays as individual photos rather than a misleading partial stack.
const MaxPhotoStackFrames = 500

// MaxPhotoStackTargets bounds every live file revision in one stack decision.
const MaxPhotoStackTargets = 2_000

// MaxPhotoStackGroupIDs bounds one explicit-ID grouping request to a Cull run.
const MaxPhotoStackGroupIDs = 250_000

const photoStackImageWindowSeconds = 60

const photoStackImageSimilarityCutoff = 0.95

const photoStackKeyLayout = "2006-01-02T15:04:05.000000000"

var ErrStalePhotoStack = errors.New("photo stack changed; refresh photos before deciding")

// PhotoStack is one burst of at least two frames in ascending capture order.
type PhotoStack struct {
	Proposals []document.PhotoBestShotProposal

	AssetIDs         []string
	RepresentativeID string
}

// PhotoStackFrame is one live asset's grouping input. Folder is empty when the
// photo cannot join a stack.
type PhotoStackFrame struct {
	ImageVectors     map[string][]float32
	AssetID          string
	Folder           string
	CameraMake       string
	CameraModel      string
	BodySerialNumber string
	SortKey          string
	Rank             int64
	Picked           bool
	Rejected         bool
	Files            int
	Stale            bool
}

// applyMetadataFingerprint groups a frame read by an outdated extractor as one
// with a missing serial: it keeps its folder, clock, make, and model, and
// matches only other missing-serial frames. Every grouping path applies it.
func (frame *PhotoStackFrame) applyMetadataFingerprint(actual, expected string) {
	frame.Stale = expected != "" && actual != expected
	if frame.Stale {
		frame.BodySerialNumber = ""
	}
}

// photoStackAnyStale reports whether any frame was read by an outdated
// extractor. Its serial is unknown, so a decision that changes flags refuses
// the stack until backfill reads it.
func photoStackAnyStale(frames map[string]PhotoStackFrame) bool {
	return slices.ContainsFunc(slices.Collect(maps.Values(frames)), func(frame PhotoStackFrame) bool { return frame.Stale })
}

// photoStackPartition separates camera streams before chaining capture times.
type photoStackPartition struct{ folder, make, model, serial string }

func (frame *PhotoStackFrame) partition() photoStackPartition {
	return photoStackPartition{frame.Folder, frame.CameraMake, frame.CameraModel, frame.BodySerialNumber}
}

func comparePhotoStackFrames(a, b PhotoStackFrame) int {
	return cmp.Or(strings.Compare(a.SortKey, b.SortKey), strings.Compare(a.AssetID, b.AssetID))
}

// PhotoStackReach is the farthest sort key within the gap of key. Every
// grouping path uses it, so browsing, Cull runs, and decisions agree.
func PhotoStackReach(key string, gap int, forward bool) (string, bool) {
	stamp, err := time.Parse(photoStackKeyLayout, key)
	if err != nil {
		return "", false
	}
	step := time.Duration(gap) * time.Second
	if !forward {
		step = -step
	}
	return stamp.Add(step).Format(photoStackKeyLayout), true
}

// photoStackChained reports whether next follows previous in one stack.
func photoStackChained(previous, next PhotoStackFrame, gap int) bool {
	reach, ok := PhotoStackReach(previous.SortKey, gap, true)
	return ok && previous.Folder != "" && previous.partition() == next.partition() && next.SortKey <= reach
}

// photoStackImageLinked compares adjacent frames in a shared image space.
func photoStackImageLinked(previous, next PhotoStackFrame) bool {
	if previous.Folder == "" || previous.partition() != next.partition() {
		return false
	}
	reach, ok := PhotoStackReach(previous.SortKey, photoStackImageWindowSeconds, true)
	if !ok || next.SortKey > reach {
		return false
	}
	for space, vector := range previous.ImageVectors {
		if other := next.ImageVectors[space]; len(other) > 0 && vectorindex.Cosine(vector, other)+1e-7 >= photoStackImageSimilarityCutoff {
			return true
		}
	}
	return false
}

// groupPhotoStackFrames returns the stacks among frames, each in ascending
// capture order. Frames outside every stack are implicit singletons.
func groupPhotoStackFrames(frames []PhotoStackFrame, gap int) [][]PhotoStackFrame {
	frames = slices.DeleteFunc(slices.Clone(frames), func(frame PhotoStackFrame) bool { return frame.Folder == "" })
	slices.SortFunc(frames, func(a, b PhotoStackFrame) int {
		return cmp.Or(strings.Compare(a.Folder, b.Folder), strings.Compare(a.CameraMake, b.CameraMake), strings.Compare(a.CameraModel, b.CameraModel), strings.Compare(a.BodySerialNumber, b.BodySerialNumber), comparePhotoStackFrames(a, b))
	})
	var groups [][]PhotoStackFrame
	for group := range photoStackSegments(frames, gap) {
		if eligiblePhotoStack(group) {
			groups = append(groups, group)
		}
	}

	return groups
}

// photoStackSegments accepts image chains spanning at most a minute and falls
// back to capture-gap chains when the whole image chain cannot form a stack.
func photoStackSegments(frames []PhotoStackFrame, gap int) iter.Seq[[]PhotoStackFrame] {
	return func(yield func([]PhotoStackFrame) bool) {
		for first := 0; first < len(frames); {
			next := first + 1
			for next < len(frames) && (photoStackChained(frames[next-1], frames[next], gap) || photoStackImageLinked(frames[next-1], frames[next])) {
				next++
			}
			chain := frames[first:next]
			first = next
			reach, ok := PhotoStackReach(chain[0].SortKey, photoStackImageWindowSeconds, true)
			if ok && chain[len(chain)-1].SortKey <= reach && eligiblePhotoStack(chain) {
				if !yield(chain) {
					return
				}
				continue
			}
			for start := 0; start < len(chain); {
				end := start + 1
				for end < len(chain) && photoStackChained(chain[end-1], chain[end], gap) {
					end++
				}
				if !yield(chain[start:end]) {
					return
				}
				start = end
			}
		}
	}
}

// eligiblePhotoStack keeps every exposed stack within one authored edit.
func eligiblePhotoStack(frames []PhotoStackFrame) bool {
	files := 0
	for _, frame := range frames {
		files += frame.Files
	}
	return len(frames) >= 2 && len(frames) <= MaxPhotoStackFrames && files <= MaxPhotoStackTargets
}

func photoRepresentativeEligible(frame PhotoStackFrame, allRejected bool) bool {
	return allRejected || !frame.Rejected || frame.Picked
}

func photoStackAllRejected(frames []PhotoStackFrame) bool {
	return !slices.ContainsFunc(frames, func(frame PhotoStackFrame) bool { return photoRepresentativeEligible(frame, false) })
}

// NewPhotoStack chooses the latest eligible explicit choice, else the first
// picked frame, else the first non-rejected frame, else the first frame.
// Every frame is eligible when all frames are rejected.
func NewPhotoStack(group []PhotoStackFrame) PhotoStack {
	stack := PhotoStack{AssetIDs: make([]string, len(group))}
	var chosen, picked, available *PhotoStackFrame
	allRejected := photoStackAllRejected(group)
	for i := range group {
		frame := &group[i]
		stack.AssetIDs[i] = frame.AssetID
		rejected := frame.Rejected && !frame.Picked
		if !rejected && available == nil {
			available = frame
		}
		if frame.Rank > 0 && photoRepresentativeEligible(*frame, allRejected) {
			if chosen == nil || frame.Rank > chosen.Rank {
				chosen = frame
			}
		}
		if frame.Picked && picked == nil {
			picked = frame
		}
	}
	switch {
	case chosen != nil:
		stack.RepresentativeID = chosen.AssetID
	case picked != nil:
		stack.RepresentativeID = picked.AssetID
	case available != nil:
		stack.RepresentativeID = available.AssetID
	default:
		stack.RepresentativeID = group[0].AssetID
	}
	return stack
}

// GroupRankedPhotoPage groups only the returned relevance matches. Each burst
// occupies its highest-ranked member's position, keeping rank order within it.
func (s *Photos) GroupRankedPhotoPage(ctx context.Context, q corestore.MetadataQuerier, page *PhotoBrowsePage, hidden bool, gap int, fingerprint string) error {
	ids := make([]string, len(page.Items))
	rows := make(map[string]PhotoBrowseRow, len(page.Items))
	for i, row := range page.Items {
		ids[i], rows[row.AssetID] = row.AssetID, row
	}
	byID, err := s.PhotoStacksByMember(ctx, q, page, ids, hidden, gap, fingerprint)
	if err != nil {
		return err
	}
	page.Items = make([]PhotoBrowseRow, 0, len(ids))
	emitted := make(map[string]bool)
	for _, id := range ids {
		stack, ok := byID[id]
		if !ok {
			page.Items = append(page.Items, rows[id])
			continue
		}
		if emitted[stack.RepresentativeID] {
			continue
		}
		emitted[stack.RepresentativeID] = true
		page.Stacks = append(page.Stacks, stack)
		for _, member := range ids {
			if byID[member].RepresentativeID == stack.RepresentativeID {
				page.Items = append(page.Items, rows[member])
			}
		}
	}
	return nil
}

// PhotoStacksByMember groups the live, visible members of ids under their
// current representative choices, keyed by member.
func (s *Photos) PhotoStacksByMember(ctx context.Context, q corestore.MetadataQuerier, page *PhotoBrowsePage, ids []string, hidden bool, gap int, fingerprint string) (map[string]PhotoStack, error) {
	frames, err := s.PhotoStackFrames(ctx, q, ids, hidden, fingerprint)
	if err != nil {
		return nil, err
	}
	err = processingstore.QueryInChunks(ctx, q, `SELECT a.asset_id,`+photoStackChoiceColumns+` FROM photo_assets a WHERE a.asset_id IN (`, ids, func(rows *sql.Rows) error {
		var id string
		var choice PhotoStackFrame
		if err := rows.Scan(&id, &choice.Rank, &choice.Picked, &choice.Rejected); err != nil {
			return err
		}
		frame := frames[id]
		frame.Rank, frame.Picked, frame.Rejected = choice.Rank, choice.Picked, choice.Rejected
		frames[id] = frame
		return nil
	})
	if err != nil {
		return nil, err
	}
	page.GroupingIncomplete = photoStackAnyStale(frames)
	byID := make(map[string]PhotoStack)
	for _, group := range groupPhotoStackFrames(slices.Collect(maps.Values(frames)), gap) {
		stack := NewPhotoStack(group)
		for _, id := range stack.AssetIDs {
			byID[id] = stack
		}
	}
	return byID, nil
}

// photoStackChoiceColumns are the representative inputs: the explicit rank and
// whether any live non-sidecar file is picked or rejected.
const photoStackChoiceColumns = `COALESCE(a.representative_rank,0),
 EXISTS(SELECT 1 FROM photo_files pick JOIN nodes pn ON pn.id=pick.node_id WHERE pick.asset_id=a.asset_id AND pick.role!='sidecar' AND pn.trashed_at IS NULL AND pick.flag='pick'),
 EXISTS(SELECT 1 FROM photo_files reject JOIN nodes rn ON rn.id=reject.node_id WHERE reject.asset_id=a.asset_id AND reject.role!='sidecar' AND rn.trashed_at IS NULL AND reject.flag='reject')`

// The display file's timeline row decides grouping. Only photos join stacks.
const photoStackFileCount = `(SELECT COUNT(*) FROM photo_files live JOIN nodes ln ON ln.id=live.node_id WHERE live.asset_id=a.asset_id AND live.role!='sidecar' AND ln.trashed_at IS NULL)`

const photoStackCameraColumns = `COALESCE(p.camera_make_folded,''),COALESCE(p.camera_model_folded,''),COALESCE(p.body_serial_number,'')`

const photoStackFrameColumns = `a.asset_id,CASE WHEN a.kind='photo' THEN COALESCE(pl.folder_key,'') ELSE '' END,COALESCE(pl.sort_key,''),` + photoStackCameraColumns + `,` + photoStackFileCount

// PhotoStackFrames reads the live, visible members of ids. Missing IDs are unavailable.
func (s *Photos) PhotoStackFrames(ctx context.Context, q corestore.MetadataQuerier, ids []string, hidden bool, fingerprint string) (map[string]PhotoStackFrame, error) {
	frames, err := s.readPhotoStackFrames(ctx, q, ids, hidden, fingerprint)
	if err == nil {
		err = s.hydratePhotoStackVectors(ctx, q, frames)
	}
	return frames, err
}

func (s *Photos) readPhotoStackFrames(ctx context.Context, q corestore.MetadataQuerier, ids []string, hidden bool, fingerprint string) (map[string]PhotoStackFrame, error) {
	frames := make(map[string]PhotoStackFrame, len(ids))
	from := PhotoJoins(PhotoBrowseDisplayFrom, s.PostgresSchema != "")
	err := processingstore.QueryInChunks(ctx, q, `SELECT `+photoStackFrameColumns+`,COALESCE(mg.extractor_fingerprint,'') FROM `+from+` WHERE `+PhotoBrowseLiveDisplay+` AND `+PhotoVisibilityPredicate(hidden)+` AND a.asset_id IN (`, ids, func(rows *sql.Rows) error {
		var frame PhotoStackFrame
		var actual string
		if err := rows.Scan(&frame.AssetID, &frame.Folder, &frame.SortKey, &frame.CameraMake, &frame.CameraModel, &frame.BodySerialNumber, &frame.Files, &actual); err != nil {
			return err
		}
		frame.applyMetadataFingerprint(actual, fingerprint)
		frames[frame.AssetID] = frame
		return nil
	})
	return frames, err
}

// PhotoStackGroups groups an explicit ID set, such as a frozen Cull run, under
// the current gap. Groups keep request order inside and are ordered by their
// first member; IDs that are no longer live and visible are unavailable.
func (s *Photos) PhotoStackGroups(ctx context.Context, ids []string, hidden bool, fingerprint string) (groups [][]string, unavailable []string, gap int, incomplete bool, err error) {
	position := make(map[string]int, len(ids))
	for i, id := range ids {
		if _, duplicate := position[id]; duplicate {
			return nil, nil, 0, false, fmt.Errorf("%w: asset_ids must contain unique IDs", vaultrecord.ErrInvalidPhotoAsset)
		}
		if corestore.ValidateUUIDv4(id) != nil {
			return nil, nil, 0, false, fmt.Errorf("%w: asset_ids must contain UUIDv4 IDs", vaultrecord.ErrInvalidPhotoAsset)
		}
		position[id] = i
	}
	err = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		if hidden {
			if _, err := s.HiddenSession(ctx, tx); err != nil {
				return err
			}
		}
		settings, err := PhotoSettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		gap = settings.BurstGapSeconds
		frames, err := s.PhotoStackFrames(ctx, tx, ids, hidden, fingerprint)
		if err != nil {
			return err
		}
		unavailable = []string{}
		for _, id := range ids {
			if _, ok := frames[id]; !ok {
				unavailable = append(unavailable, id)
			}
		}
		incomplete = photoStackAnyStale(frames)
		groups = photoStackRequestGroups(slices.Collect(maps.Values(frames)), settings.BurstGapSeconds, position)
		return nil
	})
	return groups, unavailable, gap, incomplete, err
}

// photoStackRequestGroups orders each group's members, and the groups, by request position.
func photoStackRequestGroups(frames []PhotoStackFrame, gap int, position map[string]int) [][]string {
	groups := [][]string{}
	for _, group := range groupPhotoStackFrames(frames, gap) {
		ids := make([]string, len(group))
		for i, frame := range group {
			ids[i] = frame.AssetID
		}
		slices.SortFunc(ids, func(a, b string) int { return cmp.Compare(position[a], position[b]) })
		groups = append(groups, ids)
	}
	slices.SortFunc(groups, func(a, b []string) int { return cmp.Compare(position[a[0]], position[b[0]]) })
	return groups
}

type PhotoStackDecision struct {
	Responses []PhotoBestShotResponse

	BurstGapSeconds int
	Hidden          bool
	AssetIDs        []string
	Targets         []PhotoAuthoredEditTarget
	Decision        string
	CurrentID       string
	SelectedIDs     []string
	// SourceMetadataFingerprint is the extractor identity browsing groups
	// under, so a decision revalidates the stack that was shown.
	SourceMetadataFingerprint string
}

// checkPhotoStackTargetTx tolerates only sidecar changes to asset membership.
// Original file, node, and displayed content versions stay exact.
func checkPhotoStackTargetTx(ctx context.Context, tx *sql.Tx, wanted PhotoAuthoredEditTarget, target PhotoPreparedTarget) error {
	seen := wanted.AssetRevision
	wanted.AssetRevision = target.AssetRevision
	if wanted.PhotoAuthoredTargetRevision != target.PhotoAuthoredTargetRevision || seen < 1 || seen > target.AssetRevision {
		return corestore.ErrStaleRevision
	}
	if seen != target.AssetRevision {
		if err := photoAssetSidecarOnlySinceTx(ctx, tx, target.AssetID, seen, target.AssetRevision); err != nil {
			return err
		}
	}
	if wanted.ContentVersionID != "" && (target.CurrentContentVersionID != wanted.ContentVersionID || target.DisplayFileID != target.FileID) {
		return corestore.ErrStaleRevision
	}
	return nil
}

// DecidePhotoStack applies one decision to an observed stack in one
// transaction. The submitted members must still form one stack under the
// stored folder and capture keys, and every file must keep its observed revision.
func (s *Photos) DecidePhotoStack(ctx context.Context, request PhotoStackDecision) (receipt PhotoAuthoredReceipt, err error) {
	if !slices.Contains(request.AssetIDs, request.CurrentID) {
		return PhotoAuthoredReceipt{}, fmt.Errorf("%w: current_id must belong to asset_ids", vaultrecord.ErrInvalidPhotoAsset)
	}
	if request.Decision == "selected" && len(request.SelectedIDs) == 0 {
		return PhotoAuthoredReceipt{}, fmt.Errorf("%w: selected_ids must contain at least one ID for a selected decision", vaultrecord.ErrInvalidPhotoAsset)
	}
	for _, id := range request.SelectedIDs {
		if !slices.Contains(request.AssetIDs, id) {
			return PhotoAuthoredReceipt{}, fmt.Errorf("%w: selected_ids must belong to asset_ids", vaultrecord.ErrInvalidPhotoAsset)
		}
	}
	var vectors *PhotoStackVectorReader
	err = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		vectors, err = s.NewPhotoStackVectorReader(ctx, tx)
		return err
	})
	if err != nil {
		return PhotoAuthoredReceipt{}, err
	}
	defer func() { err = errors.Join(err, vectors.Close(ctx)) }()
	return s.DecidePhotoStackWith(ctx, request, vectors)
}

func (s *Photos) DecidePhotoStackWith(ctx context.Context, request PhotoStackDecision, vectors *PhotoStackVectorReader) (PhotoAuthoredReceipt, error) {
	var result PhotoAuthoredReceipt
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) (txErr error) {
		heads, err := VectorHeads(ctx, tx, "image")
		if err != nil {
			return err
		}
		if !maps.Equal(heads, vectors.Heads) {
			reopened, err := s.NewPhotoStackVectorReader(ctx, tx)
			if err != nil {
				return err
			}
			defer func() { txErr = errors.Join(txErr, reopened.Close(ctx)) }()
			vectors = reopened
		}
		if request.Hidden {
			if _, err := s.HiddenSession(ctx, tx); err != nil {
				return err
			}
		}
		settings, err := PhotoSettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		if settings.BurstGapSeconds != request.BurstGapSeconds {
			return ErrStalePhotoStack
		}
		// Only the observed query or frozen run defines membership, so unseen
		// neighboring imports stay untouched.
		found, err := s.readPhotoStackFrames(ctx, tx, request.AssetIDs, request.Hidden, request.SourceMetadataFingerprint)
		if err == nil {
			err = vectors.Hydrate(ctx, tx, found)
		}
		if err != nil {
			return err
		}
		if len(found) != len(request.AssetIDs) || (request.Decision != "representative" && photoStackAnyStale(found)) {
			return ErrStalePhotoStack
		}
		frames := slices.SortedFunc(maps.Values(found), comparePhotoStackFrames)
		groups := groupPhotoStackFrames(frames, settings.BurstGapSeconds)
		if len(groups) != 1 || len(groups[0]) != len(frames) {
			return ErrStalePhotoStack
		}

		// Prepare every live source file inside the transaction, so a client
		// cannot omit a sibling or one half of a RAW/JPEG pair.
		preparation := PhotoAuthoredPreparation{}
		loaded := map[string]PhotoAuthoredLoaded{}
		preparer := PhotoAuthoredPreparer{Store: s, Tx: tx, Hidden: request.Hidden, Settings: settings, Result: &preparation, Limit: MaxPhotoStackTargets, Loaded: loaded}
		if err := preparer.Prepare(ctx, request.AssetIDs); err != nil {
			return err
		}
		if len(preparation.Targets) != len(request.Targets) {
			return ErrStalePhotoStack
		}
		expected := map[string]PhotoAuthoredEditTarget{}
		for _, target := range request.Targets {
			if _, duplicate := expected[target.FileID]; duplicate {
				return fmt.Errorf("%w: targets must contain unique file_id values", vaultrecord.ErrInvalidPhotoAsset)
			}
			expected[target.FileID] = target
		}
		for _, target := range preparation.Targets {
			wanted, ok := expected[target.FileID]
			if !ok {
				return ErrStalePhotoStack
			}
			if err := checkPhotoStackTargetTx(ctx, tx, wanted, target); err != nil {
				return err
			}
		}
		if len(request.Responses) > 0 {
			result, err = s.respondPhotoBestShotsTx(ctx, tx, request, preparation, loaded)
			return err
		}
		kept := map[string]bool{}
		for _, target := range preparation.Targets {
			if target.Values.Confirmed&vaultrecord.PhotoConfirmedFlag != 0 && (request.Decision != "current" || target.Values.FlagOwner == "") {
				kept[target.AssetID] = true
			}
			frame := found[target.AssetID]
			frame.Picked = frame.Picked || target.Values.Flag == "pick"
			frame.Rejected = frame.Rejected || target.Values.Flag == "reject"
			found[target.AssetID] = frame
		}
		if request.Decision == "representative" {
			for i := range frames {
				frames[i] = found[frames[i].AssetID]
			}
			if !photoRepresentativeEligible(found[request.CurrentID], photoStackAllRejected(frames)) {
				return fmt.Errorf("%w: a rejected frame cannot represent a stack with non-rejected frames", vaultrecord.ErrInvalidPhotoAsset)
			}
			result, err = s.choosePhotoRepresentativeTx(ctx, tx, found[request.CurrentID])
			return err
		}
		chosen := []string{request.CurrentID}
		switch request.Decision {
		case "all":
			chosen = request.AssetIDs
		case "selected":
			chosen = request.SelectedIDs
		}
		targets := make([]PhotoAuthoredTarget, 0, len(preparation.Targets))
		for _, target := range preparation.Targets {
			// Chosen frames become picks; rejects skip frames with an independent or unowned flag.
			flag := "pick"
			if !slices.Contains(chosen, target.AssetID) {
				if kept[target.AssetID] {
					if request.Decision == "current" || target.Values.FlagOwner == "" {
						continue
					}
					flag = target.Values.Flag
				} else {
					flag = "reject"
				}
			}
			targets = append(targets, PhotoAuthoredTarget{FileID: target.FileID, Revision: target.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Flag: new(flag)}})
		}
		result, err = s.applyPhotoStackFlagsTx(ctx, tx, targets, loaded, request.Decision == "current")
		return err
	})
	if err != nil {
		return PhotoAuthoredReceipt{}, err
	}
	return result, nil
}

// applyPhotoStackFlagsTx keeps the stack decision and its undo receipt together.
func (s *Photos) applyPhotoStackFlagsTx(ctx context.Context, tx *sql.Tx, targets []PhotoAuthoredTarget, loaded map[string]PhotoAuthoredLoaded, returnFlags bool) (PhotoAuthoredReceipt, error) {
	result, err := s.applyPhotoAuthoredValuesTx(ctx, tx, targets, photoAuthoredApply{loaded: loaded, returnFlags: returnFlags})
	if err != nil || result.ReceiptID == "" {
		return result, err
	}
	if err := s.checkPhotoAuthoredReceiptSize(result); err != nil {
		return result, err
	}
	return result, s.persistPhotoAuthoredReceiptTx(ctx, tx, result)
}

// choosePhotoRepresentativeTx stores an explicit choice with the next rank.
// Flags stay unchanged, so every frame keeps its picks and rejects.
func (s *Photos) choosePhotoRepresentativeTx(ctx context.Context, tx *sql.Tx, frame PhotoStackFrame) (PhotoAuthoredReceipt, error) {
	prior, err := audithistory.PhotoBurstSettingsTx(ctx, tx)
	if err != nil {
		return PhotoAuthoredReceipt{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO photo_library_settings(singleton,updated_at) VALUES(1,'') ON CONFLICT(singleton) DO NOTHING`); err != nil {
		return PhotoAuthoredReceipt{}, err
	}
	var rank int64
	if err := tx.QueryRowContext(ctx, `UPDATE photo_library_settings SET representative_sequence=COALESCE(representative_sequence,0)+1 WHERE singleton=1 RETURNING representative_sequence`).Scan(&rank); err != nil {
		return PhotoAuthoredReceipt{}, err
	}
	change, err := s.setPhotoRepresentativeTx(ctx, tx, frame.AssetID, -1, &rank)
	if err != nil {
		return PhotoAuthoredReceipt{}, err
	}
	if err := s.AuditPhotoBurstTx(ctx, tx, prior, []auditstore.PhotoRepresentativeChange{change}); err != nil {
		return PhotoAuthoredReceipt{}, err
	}
	return s.persistPhotoRepresentativeReceiptTx(ctx, tx, PhotoAuthoredReceipt{Representatives: []auditstore.PhotoRepresentativeChange{change}})
}

// setPhotoRepresentativeTx changes one asset's rank and revision. A
// non-negative revision is the precondition an undo checks.
func (s *Photos) setPhotoRepresentativeTx(ctx context.Context, tx *sql.Tx, assetID string, revision int64, rank *int64) (auditstore.PhotoRepresentativeChange, error) {
	change, err := photoRepresentativeStateTx(ctx, tx, assetID, rank)
	if err != nil {
		return change, err
	}
	if revision >= 0 && change.BeforeRevision != revision {
		return change, corestore.ErrStaleRevision
	}
	change.AfterRevision = change.BeforeRevision + 1
	_, err = tx.ExecContext(ctx, `UPDATE photo_assets SET representative_rank=$1,revision=$2,updated_at=$3 WHERE asset_id=$4`, rank, change.AfterRevision, corestore.NowRFC3339(), assetID)
	if err == nil {
		err = s.RefreshPhotoAssetWorkTx(ctx, tx, assetID)
	}
	return change, err
}

// photoRepresentativeStateTx loads the prior rank and asset revision.
func photoRepresentativeStateTx(ctx context.Context, tx *sql.Tx, assetID string, rank *int64) (auditstore.PhotoRepresentativeChange, error) {
	change := auditstore.PhotoRepresentativeChange{AssetID: assetID, After: rank}
	var before sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT revision,representative_rank FROM photo_assets WHERE asset_id=$1`, assetID).Scan(&change.BeforeRevision, &before); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return change, corestore.ErrNotFound
		}
		return change, err
	}
	if before.Valid {
		change.Before = new(before.Int64)
	}
	return change, nil
}

// PhotoStackPager emits whole query-scoped stacks from the live capture-time
// keyset. A chain whose gap reach stays strictly inside the rows a page has
// read is grouped from those rows; a chain that touches an edge reads its
// run from the folder index. Each component is resolved once per page.
type PhotoStackPager struct {
	q           corestore.MetadataQuerier
	scope       PhotoBrowseScope
	gap         int
	descending  bool
	probes      [2]*sql.Stmt
	args        []any
	components  map[string]*PhotoStackComponent
	frames      map[string]PhotoStackFrame
	vectors     *PhotoStackVectorReader
	reach       int
	fingerprint string
}

type PhotoStackComponent struct {
	Frames     []PhotoStackFrame
	ineligible bool
}

// A probe reads every in-scope frame within this many gaps, so one query
// usually finishes a burst in one direction.
const photoStackProbeGaps = 8

func photoStackProbeFrom(postgres bool) string {
	return PhotoJoins(`photo_timeline pl`+photoIndexHint("photo_timeline_folder", postgres)+`
 CROSS JOIN photo_files f ON f.file_id=pl.file_id
 CROSS JOIN photo_assets a ON a.asset_id=f.asset_id AND a.display_file_id=f.file_id
 CROSS JOIN nodes n ON n.id=f.node_id
 CROSS JOIN content_versions v ON v.version_id=n.current_version_id
 LEFT JOIN source_metadata_heads h ON h.source_sha256=v.blob_hash
 LEFT JOIN source_metadata_generations mg ON mg.generation_id=h.generation_id
 LEFT JOIN photo_technical_metadata p ON p.generation_id=h.generation_id`, postgres)
}

func NewPhotoStackPager(ctx context.Context, q corestore.MetadataQuerier, scope PhotoBrowseScope, gap int, descending bool, fingerprint string, vectors *PhotoStackVectorReader) (*PhotoStackPager, error) {
	preparer, ok := q.(interface {
		PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
	})
	if !ok {
		return nil, errors.New("photo stack paging requires a statement-preparing connection")
	}
	pager := &PhotoStackPager{q: q, scope: scope, gap: gap, fingerprint: fingerprint, descending: descending, components: map[string]*PhotoStackComponent{}, frames: map[string]PhotoStackFrame{}, vectors: vectors, reach: gap}
	if len(vectors.Indexes) > 0 {
		pager.reach = max(gap, photoStackImageWindowSeconds)
	}
	// Each probe reads the in-scope frames after one frame, up to a window bound.
	for i, bounds := range [2]string{
		`pl.sort_key<=? AND pl.sort_key>=? AND (pl.sort_key<? OR a.asset_id<?) ORDER BY pl.sort_key DESC,a.asset_id DESC LIMIT ?`,
		`pl.sort_key>=? AND pl.sort_key<=? AND (pl.sort_key>? OR a.asset_id>?) ORDER BY pl.sort_key ASC,a.asset_id ASC LIMIT ?`,
	} {
		statement, args, err := scope.Bind(`SELECT a.asset_id,pl.sort_key,` + photoStackFileCount + `,COALESCE(mg.extractor_fingerprint,'')` + ` FROM ` + photoStackProbeFrom(scope.postgres) + scope.Queue + ` WHERE ` + scope.Where() + ` AND a.kind='photo' AND pl.folder_key=? AND COALESCE(p.camera_make_folded,'')=? AND COALESCE(p.camera_model_folded,'')=? AND CASE WHEN CAST(? AS TEXT)='' OR COALESCE(mg.extractor_fingerprint,'')=? THEN COALESCE(p.body_serial_number,'') ELSE '' END=? AND ` + bounds)
		if err == nil {
			pager.args = args
			pager.probes[i], err = preparer.PrepareContext(ctx, statement) //nolint:sqlclosecheck // Close releases both probes when the page ends.
		}
		if err != nil {
			return nil, errors.Join(err, pager.Close())
		}
	}
	return pager, nil
}

func (p *PhotoStackPager) Close() error {
	var err error
	for _, probe := range p.probes {
		if probe != nil {
			err = errors.Join(err, probe.Close())
		}
	}
	return err
}

// linked reports whether next continues the chain from current in the walk direction.
func (p *PhotoStackPager) linked(current, next PhotoStackFrame, forward bool) bool {
	if forward {
		return photoStackChained(current, next, p.gap)
	}
	return photoStackChained(next, current, p.gap)
}

// probe reads the in-scope frames after current in one direction, up to window.
func (p *PhotoStackPager) probe(ctx context.Context, current PhotoStackFrame, window string, forward bool) (frames []PhotoStackFrame, err error) {
	direction := 0
	if forward {
		direction = 1
	}
	args := append(slices.Clone(p.args), current.Folder, corestore.StoredString(p.scope.postgres, current.CameraMake), corestore.StoredString(p.scope.postgres, current.CameraModel), p.fingerprint, p.fingerprint, corestore.StoredString(p.scope.postgres, current.BodySerialNumber), current.SortKey, window, current.SortKey, current.AssetID, MaxPhotoStackFrames+1)
	rows, err := p.probes[direction].QueryContext(ctx, args...)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		next := PhotoStackFrame{Folder: current.Folder, CameraMake: current.CameraMake, CameraModel: current.CameraModel, BodySerialNumber: current.BodySerialNumber}
		var actual string
		if err := rows.Scan(&next.AssetID, &next.SortKey, &next.Files, &actual); err != nil {
			return nil, err
		}
		next.applyMetadataFingerprint(actual, p.fingerprint)
		frames = append(frames, next)
	}
	return frames, rows.Err()
}

// hydrate reuses page inputs and hydrates each walk's unread candidates together.
func (p *PhotoStackPager) hydrate(ctx context.Context, inputs map[string]PhotoStackFrame) error {
	missing := make(map[string]PhotoStackFrame)
	for id, frame := range inputs {
		if cached, ok := p.frames[id]; ok {
			inputs[id] = cached
		} else {
			missing[id] = frame
		}
	}
	if err := p.vectors.Hydrate(ctx, p.q, missing); err != nil {
		return err
	}
	for id, frame := range missing {
		inputs[id], p.frames[id] = frame, frame
	}
	return nil
}

// hydrateFrames hydrates frames in place, reusing page inputs.
func (p *PhotoStackPager) hydrateFrames(ctx context.Context, frames []PhotoStackFrame) error {
	inputs := make(map[string]PhotoStackFrame, len(frames))
	for _, frame := range frames {
		inputs[frame.AssetID] = frame
	}
	err := p.hydrate(ctx, inputs)
	for i := range frames {
		frames[i] = inputs[frames[i].AssetID]
	}
	return err
}

// walk appends frame's chain in one direction until it breaks or exceeds the cap.
func (p *PhotoStackPager) walk(ctx context.Context, frame PhotoStackFrame, forward bool, component *PhotoStackComponent) error {
	for current := frame; len(component.Frames) <= MaxPhotoStackFrames; {
		window, ok := PhotoStackReach(current.SortKey, p.gap*photoStackProbeGaps, forward)
		if !ok {
			return nil
		}
		read, err := p.probe(ctx, current, window, forward)
		if err != nil {
			return err
		}
		for _, next := range read {
			if !p.linked(current, next, forward) {
				return nil
			}
			component.Frames = append(component.Frames, next)
			current = next
		}
		// Continue only while unread frames could still join: the window was
		// full, or the last frame's reach passes the window bound.
		reach, ok := PhotoStackReach(current.SortKey, p.gap, forward)
		if !ok || len(read) <= MaxPhotoStackFrames && (forward && reach <= window || !forward && reach >= window) {
			return nil
		}
	}
	return nil
}

// Component walks frame's stack in both directions, stopping once it exceeds the cap.
func (p *PhotoStackPager) Component(ctx context.Context, frame PhotoStackFrame) (*PhotoStackComponent, error) {
	if found := p.components[frame.AssetID]; found != nil {
		return found, nil
	}
	if len(p.vectors.Indexes) > 0 {
		chain, err := p.imageChain(ctx, frame)
		if err != nil {
			return nil, err
		}
		reach, ok := PhotoStackReach(chain[0].SortKey, photoStackImageWindowSeconds, true)
		if ok && chain[len(chain)-1].SortKey <= reach && eligiblePhotoStack(chain) {
			component := &PhotoStackComponent{Frames: chain}
			p.remember(component)
			return component, nil
		}
	}
	component := &PhotoStackComponent{Frames: []PhotoStackFrame{frame}}
	for _, forward := range []bool{false, true} {
		if err := p.walk(ctx, frame, forward, component); err != nil {
			return nil, err
		}
	}
	p.remember(component)
	return component, nil
}

// imageChain probes far enough to accept a complete minute or reject a longer chain.
func (p *PhotoStackPager) imageChain(ctx context.Context, frame PhotoStackFrame) ([]PhotoStackFrame, error) {
	chain := []PhotoStackFrame{frame}
	for _, forward := range []bool{false, true} {
		window, ok := PhotoStackReach(frame.SortKey, 2*photoStackImageWindowSeconds, forward)
		if !ok {
			continue
		}
		read, err := p.probe(ctx, frame, window, forward)
		if err != nil {
			return nil, err
		}
		candidates := append([]PhotoStackFrame{frame}, read...)
		if err := p.hydrateFrames(ctx, candidates); err != nil {
			return nil, err
		}
		current := candidates[0]
		chain[0] = current
		for _, next := range candidates[1:] {
			previous, following := current, next
			if !forward {
				previous, following = next, current
			}
			if !photoStackChained(previous, following, p.gap) && !photoStackImageLinked(previous, following) {
				break
			}
			chain = append(chain, next)
			current = next
		}
	}
	slices.SortFunc(chain, comparePhotoStackFrames)
	return chain, nil
}

func (p *PhotoStackPager) remember(component *PhotoStackComponent) {
	component.ineligible = len(component.Frames) > 1 && !eligiblePhotoStack(component.Frames)
	slices.SortFunc(component.Frames, comparePhotoStackFrames)
	for _, member := range component.Frames {
		p.components[member.AssetID] = component
	}
}

// prime groups a raw batch in Go. The batch holds every in-scope row whose key
// lies strictly between its edges: after, the position it was read after, and
// its last known key unless the keyset ended. A chain whose gap reach stays
// inside both edges is complete; one that touches an edge is left for probes.
func (p *PhotoStackPager) prime(ctx context.Context, batch []PhotoBrowseRow, after *PhotoBrowsePosition, exhausted bool) error {
	ids := make([]string, len(batch))
	for i, row := range batch {
		ids[i] = row.AssetID
	}
	inputs := make(map[string]PhotoStackFrame, len(batch))
	for _, row := range batch {
		inputs[row.AssetID] = p.frame(row)
	}
	if err := processingstore.QueryInChunks(ctx, p.q, `SELECT a.asset_id,`+photoStackFileCount+` FROM photo_assets a WHERE a.asset_id IN (`, ids, func(rows *sql.Rows) error {
		var id string
		var count int
		if err := rows.Scan(&id, &count); err != nil {
			return err
		}
		frame := inputs[id]
		frame.Files = count
		inputs[id] = frame
		return nil
	}); err != nil {
		return err
	}

	if err := p.hydrate(ctx, inputs); err != nil {
		return err
	}
	if after != nil && after.Missing {
		return nil
	}
	partitions := map[photoStackPartition][]PhotoStackFrame{}
	open, last := !exhausted, ""
	for _, row := range batch {
		if row.Position.Missing {
			open = false
			continue
		}
		last = row.Position.Key
		if row.folderKey != "" {
			frame := p.frame(row)
			partitions[frame.partition()] = append(partitions[frame.partition()], frame)
		}
	}
	start, end := "", ""
	if after != nil {
		start = after.Key
	}
	if open {
		end = last
	}
	// Scanning ascending reads toward later keys, so the end edge is forward.
	edges := map[bool]string{true: end, false: start}
	if p.descending {
		edges = map[bool]string{true: start, false: end}
	}
	inside := func(frame PhotoStackFrame, forward bool) bool {
		edge := edges[forward]
		if edge == "" {
			return true
		}
		reach, ok := PhotoStackReach(frame.SortKey, p.reach, forward)
		return ok && (forward && reach < edge || !forward && reach > edge)
	}
	for _, frames := range partitions {
		slices.SortFunc(frames, comparePhotoStackFrames)
		// Only gap walks create ineligible components. Propagate that result
		// within each gap chain, even when image links connect separate bursts.
		for first := 0; first < len(frames); {
			next := first + 1
			for next < len(frames) && photoStackChained(frames[next-1], frames[next], p.gap) {
				next++
			}
			chain := frames[first:next]
			first = next
			if known := slices.IndexFunc(chain, func(frame PhotoStackFrame) bool { return p.components[frame.AssetID] != nil }); known >= 0 {
				if component := p.components[chain[known].AssetID]; component.ineligible {
					for _, member := range chain {
						p.components[member.AssetID] = component
					}
				}
			}
		}
		for first := 0; first < len(frames); {
			next := first + 1
			for next < len(frames) && (photoStackChained(frames[next-1], frames[next], p.gap) || photoStackImageLinked(frames[next-1], frames[next])) {
				next++
			}
			chain := frames[first:next]
			first = next
			if inside(chain[0], false) && inside(chain[len(chain)-1], true) && !slices.ContainsFunc(chain, func(frame PhotoStackFrame) bool { return p.components[frame.AssetID] != nil }) {
				for group := range photoStackSegments(chain, p.gap) {
					p.remember(&PhotoStackComponent{Frames: slices.Clone(group)})
				}
			}
		}
	}
	return nil
}

func (p *PhotoStackPager) frame(row PhotoBrowseRow) PhotoStackFrame {
	if frame, ok := p.frames[row.AssetID]; ok {
		return frame
	}
	frame := PhotoStackFrame{AssetID: row.AssetID, Folder: row.folderKey, CameraMake: row.cameraMake, CameraModel: row.cameraModel, BodySerialNumber: row.bodySerialNumber, SortKey: row.Position.Key}
	frame.applyMetadataFingerprint(row.metadataFingerprint, p.fingerprint)
	return frame
}

// compare follows the browse order: capture direction, then UUID ascending.
func (p *PhotoStackPager) compare(a, b PhotoStackFrame) int {
	key := strings.Compare(a.SortKey, b.SortKey)
	if p.descending {
		key = -key
	}
	return cmp.Or(key, strings.Compare(a.AssetID, b.AssetID))
}

// classify returns the frames a raw row emits: the row alone, its whole stack
// at the first member in scan order, or nothing for any other member.
func (p *PhotoStackPager) classify(ctx context.Context, row PhotoBrowseRow) ([]PhotoStackFrame, error) {
	frame := p.frame(row)
	if frame.Folder == "" || row.Position.Missing {
		return []PhotoStackFrame{frame}, nil
	}
	component, err := p.Component(ctx, frame)
	if err != nil {
		return nil, err
	}
	if component.ineligible || len(component.Frames) == 1 {
		return []PhotoStackFrame{frame}, nil
	}
	first := slices.MinFunc(component.Frames, p.compare)
	if first.AssetID != row.AssetID {
		return nil, nil
	}
	return component.Frames, nil
}

// fill assembles a page from its emitted groups. It reads every stack's
// representative inputs at once, and the rows of members the scan did not reach.
func (p *PhotoStackPager) fill(ctx context.Context, page *PhotoBrowsePage, groups [][]PhotoStackFrame, scanned map[string]PhotoBrowseRow, identity string) error {
	var ids, unread []string
	for _, group := range groups {
		if len(group) == 1 {
			continue
		}
		for _, frame := range group {
			ids = append(ids, frame.AssetID)
			if _, ok := scanned[frame.AssetID]; !ok {
				unread = append(unread, frame.AssetID)
			}
		}
	}
	// The scan already checked membership, so only the choice inputs remain.
	inputs := make(map[string]PhotoStackFrame, len(ids))
	err := processingstore.QueryInChunks(ctx, p.q, `SELECT a.asset_id,`+photoStackChoiceColumns+` FROM photo_assets a WHERE a.asset_id IN (`, ids, func(rows *sql.Rows) error {
		var frame PhotoStackFrame
		if err := rows.Scan(&frame.AssetID, &frame.Rank, &frame.Picked, &frame.Rejected); err != nil {
			return err
		}
		inputs[frame.AssetID] = frame
		return nil
	})
	if err != nil {
		return err
	}
	for chunk := range slices.Chunk(unread, processingstore.PhotoSelectionChunkSize) {
		statement, args, err := p.scope.Bind(`SELECT `+PhotoBrowseSelect+`,pl.sort_key,0 FROM `+PhotoJoins(PhotoBrowseDisplayFrom, p.scope.postgres)+p.scope.Queue+` WHERE `+p.scope.Where()+` AND a.asset_id IN (`+Placeholders(len(chunk))+`)`, auditstore.AnyArgs(chunk)...)
		if err != nil {
			return err
		}
		rows, err := p.q.QueryContext(ctx, statement, args...)
		if err != nil {
			return err
		}
		loaded, err := ScanPhotoBrowseRows(rows, PhotoBrowsePosition{QueryIdentity: identity, Total: page.Total})
		if err != nil {
			return err
		}
		for _, row := range loaded {
			scanned[row.AssetID] = row
		}
	}
	page.Items, page.Stacks = make([]PhotoBrowseRow, 0, len(ids)+len(groups)), []PhotoStack{}
	for _, group := range groups {
		page.GroupingIncomplete = page.GroupingIncomplete || slices.ContainsFunc(group, func(frame PhotoStackFrame) bool { return frame.Stale })
		if len(group) == 1 {
			page.Items = append(page.Items, scanned[group[0].AssetID])
			continue
		}
		stack := make([]PhotoStackFrame, len(group))
		for i, frame := range group {
			input, ok := inputs[frame.AssetID]
			_, scannedOK := scanned[frame.AssetID]
			if !ok || !scannedOK {
				return errors.New("photo stack members changed inside one read snapshot")
			}
			stack[i] = PhotoStackFrame{AssetID: frame.AssetID, Folder: frame.Folder, SortKey: frame.SortKey, Rank: input.Rank, Picked: input.Picked, Rejected: input.Rejected}
		}
		ordered := slices.Clone(group)
		slices.SortFunc(ordered, p.compare)
		for _, frame := range ordered {
			page.Items = append(page.Items, scanned[frame.AssetID])
		}
		page.Stacks = append(page.Stacks, NewPhotoStack(stack))
	}
	return nil
}

// crossing finds the eligible components that can affect a paging boundary.
func (p *PhotoStackPager) crossing(ctx context.Context, boundary *PhotoBrowsePosition) (components [][]PhotoStackFrame, err error) {
	if !boundary.Missing {
		low, _ := PhotoStackReach(boundary.Key, p.reach, false)
		high, _ := PhotoStackReach(boundary.Key, p.reach, true)
		from, _, _ := PhotoBrowseOrderForBackend("capture_time", p.scope.postgres)
		statement, args, err := p.scope.Bind(`SELECT a.asset_id,pl.folder_key,pl.sort_key,`+photoStackCameraColumns+`,`+photoStackFileCount+`,COALESCE(mg.extractor_fingerprint,'') FROM `+from+p.scope.Queue+` WHERE `+p.scope.Where()+` AND a.kind='photo' AND pl.folder_key IS NOT NULL AND pl.sort_key>=? AND pl.sort_key<=?`, low, high)
		if err != nil {
			return nil, err
		}
		rows, err := p.q.QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, err
		}
		defer func() { err = errors.Join(err, rows.Close()) }()
		var seeds []PhotoStackFrame
		for rows.Next() {
			var frame PhotoStackFrame
			var actual string
			if err := rows.Scan(&frame.AssetID, &frame.Folder, &frame.SortKey, &frame.CameraMake, &frame.CameraModel, &frame.BodySerialNumber, &frame.Files, &actual); err != nil {
				return nil, errors.Join(err, rows.Close())
			}
			frame.applyMetadataFingerprint(actual, p.fingerprint)
			seeds = append(seeds, frame)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
		if err := p.hydrateFrames(ctx, seeds); err != nil {
			return nil, err
		}
		seen := map[*PhotoStackComponent]bool{}
		position := PhotoStackFrame{AssetID: boundary.AssetID, SortKey: boundary.Key}
		for _, seed := range seeds {
			component, err := p.Component(ctx, seed)
			if err != nil {
				return nil, err
			}
			if seen[component] || !eligiblePhotoStack(component.Frames) {
				continue
			}
			seen[component] = true
			first := slices.MinFunc(component.Frames, p.compare)
			// Wider image probes also find completed stacks far behind the cursor.
			// Only stacks crossing it or within the burst gap affect its frontier.
			last := slices.MaxFunc(component.Frames, p.compare)
			edge, _ := PhotoStackReach(boundary.Key, p.gap, p.descending)
			near := !p.descending && last.SortKey >= edge || p.descending && last.SortKey <= edge
			if p.compare(first, position) <= 0 && near {
				components = append(components, component.Frames)
			}
		}
	}
	return components, nil
}

// frontier fingerprints eligible stacks that could gain members across an
// issued cursor. Future-only stacks stay outside this live paging boundary.
func (p *PhotoStackPager) frontier(ctx context.Context, boundary *PhotoBrowsePosition) (string, error) {
	components, err := p.crossing(ctx, boundary)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	var members []PhotoStackFrame
	for _, component := range components {
		members = append(members, component...)
	}
	slices.SortFunc(members, comparePhotoStackFrames)
	for _, frame := range members {
		_, _ = fmt.Fprintf(hash, "%q %q %q %q %q %q %d\n", frame.Folder, frame.CameraMake, frame.CameraModel, frame.BodySerialNumber, frame.AssetID, frame.SortKey, frame.Files)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// ListPhotoStackPage fills a capture-time page with whole stacks. It keeps
// reading the live keyset until the page has its requested frames, so the last
// stack may extend it by up to 499. A stack is emitted at its first member in
// scan order, and its other members are skipped wherever the scan meets them.
// The cursor is the row before the next emitted row, so the next page neither
// repeats nor re-reads the members this page skipped, and interleaved photos
// from other folders follow in their own turn.
func (s *Photos) ListPhotoStackPage(
	ctx context.Context, q corestore.MetadataQuerier, scope PhotoBrowseScope, gap int, descending bool, size int,
	boundary *PhotoBrowsePosition, identity string,
	readRaw func(*PhotoBrowsePosition, int) ([]PhotoBrowseRow, error), page *PhotoBrowsePage, fingerprint string,
	jump bool, sessionEdge func(*PhotoBrowsePosition) (*PhotoBrowsePosition, error),
) (err error) {
	vectors, err := s.NewPhotoStackVectorReader(ctx, q)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, vectors.Close(ctx)) }()
	pager, err := NewPhotoStackPager(ctx, q, scope, gap, descending, fingerprint, vectors)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, pager.Close()) }()
	if jump && boundary != nil {
		for boundary != nil {
			previous := boundary.Key
			if sessionEdge != nil {
				boundary, err = sessionEdge(boundary)
				if err != nil || boundary == nil {
					break
				}
			}
			components, crossErr := pager.crossing(ctx, boundary)
			if crossErr != nil {
				return crossErr
			}
			for _, component := range components {
				first := slices.MinFunc(component, pager.compare)
				last := slices.MaxFunc(component, pager.compare)
				if first.SortKey > boundary.Key && last.SortKey <= boundary.Key {
					boundary.Key = first.SortKey
				}
			}
			if boundary.Key == previous {
				break
			}
		}
		if err != nil {
			return err
		}
	}
	if boundary != nil && !jump {
		frontier, err := pager.frontier(ctx, boundary)
		if err != nil {
			return err
		}
		if frontier != boundary.StackFrontier {
			return corestore.ErrInvalidPhotoCursor
		}
	}
	var groups [][]PhotoStackFrame
	scanned := map[string]PhotoBrowseRow{}
	frames, limit, lookedAhead := 0, size+1, false
	previous := boundary
	for after := boundary; ; {
		batch, err := readRaw(after, limit)
		if err != nil {
			return err
		}
		exhausted := len(batch) < limit
		if err := pager.prime(ctx, batch, after, exhausted); err != nil {
			return err
		}
		for _, row := range batch {
			scanned[row.AssetID] = row
		}
		for _, row := range batch {
			group, err := pager.classify(ctx, row)
			if err != nil {
				return err
			}
			if len(group) > 0 && frames >= size {
				page.Next = previous
				page.Next.StackFrontier, err = pager.frontier(ctx, previous)
				if err != nil {
					return err
				}
				return pager.fill(ctx, page, groups, scanned, identity)
			}
			if len(group) > 0 {
				groups = append(groups, group)
				frames += len(group)
			}
			previous = new(row.Position)
		}
		if exhausted {
			return pager.fill(ctx, page, groups, scanned, identity)
		}
		after = new(batch[len(batch)-1].Position)
		// A full page first reads only its unread members and one more row;
		// if more skipped rows follow, it returns to whole batches.
		limit = size + 1
		if frames >= size && !lookedAhead {
			lookedAhead = true
			limit = 1
			for _, group := range groups {
				for _, frame := range group {
					if _, ok := scanned[frame.AssetID]; !ok {
						limit++
					}
				}
			}
		}
	}
}
