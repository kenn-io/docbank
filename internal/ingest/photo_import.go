package ingest

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"golang.org/x/text/unicode/norm"
)

type PhotoImportCandidate struct {
	// TakeoutInfo comes from this picture's Google Takeout .json files.
	TakeoutInfo

	Path string
	Kind photostore.PhotoSourceKind

	dateFiles []string
	scanned   localFileFingerprint
}

type PhotoImportGroup struct {
	Members []PhotoImportCandidate
}

// PhotoCaptureIdentityExtractor reads capture time and camera metadata when a
// changed file appears at an existing source path.
type PhotoCaptureIdentityExtractor struct {
	Fingerprint string
	FromReader  func(ctx context.Context, reader io.ReaderAt, size int64) (photostore.PhotoCaptureIdentity, error)
	FromBlob    func(ctx context.Context, target photostore.SourceMetadataTarget) (photostore.PhotoCaptureIdentity, error)
}

type PhotoImportOptions struct {
	SettleInterval  time.Duration
	Mutate          func(context.Context, func() error) error
	ActivityBegin   func()
	ActivityEnd     func()
	CaptureIdentity PhotoCaptureIdentityExtractor
	// Cancelled reports operator cancellation during preparation and group admission.
	Cancelled func(context.Context) (bool, error)
	// Admit waits at preparation and group boundaries outside mutation gates.
	Admit func(context.Context) (bool, error)
	// Progress runs once with done=0 after discovery and after every group.
	Progress func(ctx context.Context, done, total int, receipt photostore.PhotoImportReceipt) error
}

// DefaultPhotoImportSettleInterval is how long every discovered file must stay
// unchanged before the import reads it.
const DefaultPhotoImportSettleInterval = time.Second

const photoImportRetention = 30 * 24 * time.Hour

type PhotoImportReport struct {
	Receipt   photostore.PhotoImportReceipt
	Total     int
	Cancelled bool
	Errors    []FileError
}

// GroupPhotoCandidates returns deterministic same-folder, same-stem groups,
// split where pictures have different Takeout dates. A video always keeps its
// own group.
func GroupPhotoCandidates(candidates []PhotoImportCandidate) []PhotoImportGroup {
	grouped := make(map[string]*PhotoImportGroup)
	for _, candidate := range candidates {
		key := photostore.PhotoImportGroupKey(candidate.Path, candidate.Kind)
		group := grouped[key]
		if group == nil {
			group = &PhotoImportGroup{}
			grouped[key] = group
		}
		group.Members = append(group.Members, candidate)
	}
	keys := make([]string, 0, len(grouped))
	for key := range grouped {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	groups := make([]PhotoImportGroup, 0, len(keys))
	for _, key := range keys {
		group := *grouped[key]
		sort.Slice(group.Members, func(i, j int) bool { return group.Members[i].Path < group.Members[j].Path })
		groups = append(groups, splitByCaptureTime(group.Members)...)
	}
	return groups
}

// splitByCaptureTime gives same-name pictures with different Takeout dates
// their own groups. An XMP named for a dated picture goes with it, and one whose
// name fits pictures of two dates stays by itself. Every other undated file goes
// with the first dated RAW, else JPEG, else picture.
func splitByCaptureTime(members []PhotoImportCandidate) []PhotoImportGroup {
	byDate := make(map[string]int)
	byName, byFolded := make(map[string]int), make(map[string]int)
	claim := func(names map[string]int, name string, index int) {
		if other, ok := names[name]; ok && other != index {
			index = -1
		}
		names[name] = index
	}
	fallback, best := 0, 0
	for _, member := range members {
		if member.CaptureTime == "" {
			continue
		}
		index, ok := byDate[member.CaptureTime]
		if !ok {
			index = len(byDate)
			byDate[member.CaptureTime] = index
		}
		name := norm.NFC.String(filepath.Base(member.Path))
		claim(byName, name, index)
		claim(byFolded, strings.ToLower(name), index)
		source := photostore.ClassifyPhotoSource(member.Path)
		rank := 1
		if source.Kind == photostore.PhotoSourceRAW {
			rank = 3
		} else if source.MediaType == "image/jpeg" {
			rank = 2
		}
		if rank > best {
			fallback, best = index, rank
		}
	}
	if len(byDate) < 2 {
		return []PhotoImportGroup{{Members: members}}
	}
	groups := make([]PhotoImportGroup, len(byDate))
	var alone []PhotoImportGroup
	for _, member := range members {
		index, ok := byDate[member.CaptureTime]
		if !ok {
			name := norm.NFC.String(filepath.Base(member.Path))
			name = strings.TrimSuffix(name, filepath.Ext(name))
			if index, ok = byName[name]; !ok {
				if index, ok = byFolded[strings.ToLower(name)]; !ok {
					index = fallback
				}
			}
		}
		if index < 0 {
			alone = append(alone, PhotoImportGroup{Members: []PhotoImportCandidate{member}})
			continue
		}
		groups[index].Members = append(groups[index].Members, member)
	}
	return slices.Concat(groups, alone)
}

func (report *PhotoImportReport) addFailure(path string, err error) {
	report.Receipt.Failed++
	report.Errors = append(report.Errors, FileError{Path: reportPath(path), Err: err})
}

var errUnimportableName = errors.New("name is not valid UTF-8; rename it and import again")

// discoverPhotoCandidatesChecked returns the supported camera files under
// root, with their Takeout date files, and how many other regular files it
// skipped. A hidden folder, such as the .Trashes that macOS leaves on a memory
// card, counts once and isn't read.
func (report *PhotoImportReport) discoverPhotoCandidatesChecked(root string, check func() error) ([]PhotoImportCandidate, int64, error) {
	if root == "" {
		return nil, 0, errors.New("photo import root is empty")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, 0, err
	}
	info, err := os.Lstat(absRoot)
	if err != nil {
		return nil, 0, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		absRoot, err = filepath.EvalSymlinks(absRoot)
		if err != nil {
			return nil, 0, err
		}
	}
	var candidates []PhotoImportCandidate
	var unsupported int64
	var photos, others []string
	err = filepath.WalkDir(absRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if err := check(); err != nil {
			return err
		}
		if walkErr != nil {
			if path == absRoot {
				return walkErr
			}
			report.addFailure(path, errors.Unwrap(walkErr))
			return fs.SkipDir
		}
		hidden := path != absRoot && strings.HasPrefix(entry.Name(), ".")
		if entry.IsDir() {
			if hidden {
				unsupported++
				return filepath.SkipDir
			}
			if path != absRoot && !utf8.ValidString(path) {
				report.addFailure(path, errUnimportableName)
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 || !entry.Type().IsRegular() {
			return nil
		}
		source := photostore.ClassifyPhotoSource(entry.Name())
		if hidden || source.Kind == photostore.PhotoSourceUnsupported {
			unsupported++
			others = append(others, path)
			return nil
		}
		if !utf8.ValidString(path) {
			report.addFailure(path, errUnimportableName)
			return nil
		}
		if source.Kind != photostore.PhotoSourceSidecar {
			photos = append(photos, path)
		}
		scanned, _ := observeScannedPhoto(path)
		candidates = append(candidates, PhotoImportCandidate{Path: path, Kind: source.Kind, scanned: scanned})
		return nil
	})
	if err != nil {
		return nil, 0, fmt.Errorf("discover photo import sources: %w", err)
	}
	jsons, matched := map[string]TakeoutInfo{}, map[string]bool{}
	for _, file := range others {
		if err := check(); err != nil {
			return nil, 0, err
		}
		if strings.EqualFold(filepath.Ext(file), ".json") {
			jsons[file] = readTakeoutFile(file)
		}
	}
	dates := TakeoutDateFiles(photos, slices.Collect(maps.Keys(jsons)))
	for i := range candidates {
		candidates[i].dateFiles = dates[candidates[i].Path]
		for _, file := range candidates[i].dateFiles {
			if info := jsons[file]; info != (TakeoutInfo{}) {
				candidates[i].TakeoutInfo = candidates[i].Or(info)
				matched[file] = true
			}
		}
	}
	report.Receipt.DateFiles = int64(len(matched))
	unsupported -= report.Receipt.DateFiles
	return candidates, unsupported, nil
}

func observeScannedPhoto(path string) (localFileFingerprint, error) {
	return observeLocalFileFingerprintWith(func() (*os.File, error) { return blob.OpenNoFollow(path) }, true)
}

type photoImportObservation struct {
	fingerprint localFileFingerprint
	hash        string
}

func observePhotoImportSource(ctx context.Context, path string) (observation photoImportObservation, retErr error) {
	return observePhotoImportSourceChecked(path, ctx.Err)
}

func observePhotoImportSourceChecked(path string, check func() error) (observation photoImportObservation, retErr error) {
	f, err := blob.OpenNoFollow(path)
	if err != nil {
		return observation, photoSourceGone(path, err)
	}
	defer func() { retErr = errors.Join(retErr, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return observation, err
	}
	if !info.Mode().IsRegular() {
		return observation, errors.New("not a regular file")
	}
	observation.fingerprint = fingerprintFileInfo(info)
	digest := blob.NewSHA256Digest()
	buffer := make([]byte, 64*1024)
	var size int64
	for {
		if err := check(); err != nil {
			return observation, err
		}
		n, readErr := f.Read(buffer)
		_, _ = digest.Write(buffer[:n])
		size += int64(n)
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return observation, readErr
		}
	}
	after, err := f.Stat()
	if err != nil {
		return observation, err
	}
	current, err := blob.OpenNoFollow(path)
	if err != nil {
		return observation, photoSourceGone(path, err)
	}
	currentInfo, statErr := current.Stat()
	if err := errors.Join(statErr, current.Close()); err != nil {
		return observation, err
	}
	if size != observation.fingerprint.size || !observation.fingerprint.matches(fingerprintFileInfo(after)) || !currentInfo.Mode().IsRegular() || !observation.fingerprint.matches(fingerprintFileInfo(currentInfo)) {
		return observation, ErrSourceChanged
	}
	observation.hash = digest.SHA256()
	return observation, nil
}

func (ing *Ingester) readPhotoImportMember(ctx context.Context, candidate PhotoImportCandidate, observation photoImportObservation) (photostore.PhotoImportMember, error) {
	content, err := ing.readLocalFile(ctx, candidate.Path, candidate.Path, nil, &observation.fingerprint)
	if err != nil {
		return photostore.PhotoImportMember{}, photoSourceGone(candidate.Path, err)
	}
	if content.hash != observation.hash || content.size != observation.fingerprint.size {
		return photostore.PhotoImportMember{}, errors.Join(ErrSourceChanged, ing.cleanupLoose(ctx, content.hash))
	}
	source := photostore.ClassifyPhotoSource(candidate.Path)
	return photostore.PhotoImportMember{
		Name: filepath.Base(candidate.Path), Role: source.Role,
		BlobHash: content.hash, Size: content.size, MediaType: source.MediaType,
		OriginalPath: candidate.Path, OriginalMtime: content.mtime, Physical: content.physical,
		CaptureTime: candidate.CaptureTime, Description: candidate.Description,
	}, nil
}

// photoSourceGone counts a file deleted since the scan as changed, like any
// other change since the scan; other read failures stay failures.
func photoSourceGone(path string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		if _, statErr := os.Lstat(path); errors.Is(statErr, fs.ErrNotExist) {
			return errors.Join(ErrSourceChanged, err)
		}
	}
	return err
}

// ImportPhotoDirectory imports every supported camera file under root into
// destination, one group transaction at a time. Files settle once for the
// whole scan outside the mutation gate; each group holds the gate only while
// it rechecks, publishes bytes, and commits. A group whose files changed
// since the scan counts as changed.
func (ing *Ingester) ImportPhotoDirectory(ctx context.Context, root, destination string, opts PhotoImportOptions) (report PhotoImportReport, retErr error) {
	operatorCancelled := errors.New("photo import cancelled by operator")
	var nextCancelCheck time.Time
	var cancelCheckErr error
	check := func(force, admission bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if report.Cancelled {
			return operatorCancelled
		}
		if !force && time.Now().Before(nextCancelCheck) {
			return nil
		}
		var cancelled bool
		var err error
		if admission && opts.Admit != nil {
			cancelled, err = admitOutsideActivity(ctx, opts)
		} else if opts.Cancelled != nil {
			cancelled, err = opts.Cancelled(ctx)
		} else {
			return nil
		}
		nextCancelCheck = time.Now().Add(100 * time.Millisecond)
		if err != nil {
			cancelCheckErr = err
			return err
		}
		if cancelled {
			report.Cancelled = true
			return operatorCancelled
		}
		return nil
	}
	defer func() {
		if errors.Is(retErr, operatorCancelled) {
			retErr = ctx.Err()
		}
	}()
	admit := func() error { return check(true, true) }
	checkPreparation := func() error { return check(false, true) }
	mutate := func(fn func() error) error {
		if opts.Mutate != nil {
			return opts.Mutate(ctx, fn)
		}
		return fn()
	}
	progress := func(done int) error {
		if opts.Progress == nil {
			return nil
		}
		return opts.Progress(ctx, done, report.Total, report.Receipt)
	}
	if opts.ActivityBegin != nil {
		opts.ActivityBegin()
		if opts.ActivityEnd != nil {
			defer opts.ActivityEnd()
		}
	}
	if err := admit(); err != nil {
		return report, err
	}
	candidates, unsupported, err := report.discoverPhotoCandidatesChecked(root, checkPreparation)
	if err != nil {
		return report, err
	}
	report.Receipt.Unsupported = unsupported
	groups := GroupPhotoCandidates(candidates)
	report.Total = len(groups)
	if destination == "" {
		destination = "/"
	}
	var dest corestore.Node
	var run photostore.IngestRun
	err = mutate(func() error {
		if err := check(true, false); err != nil {
			return err
		}
		var err error
		if dest, err = ing.Store.EnsurePhotoImportDestination(ctx, destination); err != nil {
			return fmt.Errorf("resolving photo import destination: %w", err)
		}
		run, err = ing.Store.BeginIngest(ctx, "photo-import", root)
		return err
	})
	if err != nil {
		return report, err
	}
	if err := progress(0); err != nil {
		return report, err
	}
	observations := make(map[string]photoImportObservation, len(candidates))
	observeErrors := make(map[string]error)
	for _, candidate := range candidates {
		if err := checkPreparation(); err != nil {
			return report, err
		}
		observation, err := observePhotoImportSourceChecked(candidate.Path, checkPreparation)
		if err != nil {
			if cancelCheckErr != nil || report.Cancelled || ctx.Err() != nil {
				return report, err
			}
			observeErrors[candidate.Path] = fmt.Errorf("observing %s: %w", candidate.Path, err)
			continue
		}
		observations[candidate.Path] = observation
	}
	if opts.SettleInterval > 0 && len(candidates) > 0 {
		if err := checkPreparation(); err != nil {
			return report, err
		}
		if err := func() error {
			timer := time.NewTimer(opts.SettleInterval)
			defer timer.Stop()
			var ticks <-chan time.Time
			if opts.Cancelled != nil {
				ticker := time.NewTicker(100 * time.Millisecond)
				defer ticker.Stop()
				ticks = ticker.C
			}
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-timer.C:
					return nil
				case <-ticks:
					if err := checkPreparation(); err != nil {
						return err
					}
				}
			}
		}(); err != nil {
			return report, err
		}
	}
	for index, group := range groups {
		if err := admit(); err != nil {
			return report, err
		}
		result, groupErr := ing.importPhotoGroup(ctx, run, dest.ID, group, observations, observeErrors, mutate, opts.CaptureIdentity, func() error {
			return check(true, false)
		})
		switch {
		case groupErr != nil && ctx.Err() != nil:
			return report, ctx.Err()
		case errors.Is(groupErr, operatorCancelled):
			return report, nil
		case groupErr != nil && cancelCheckErr != nil:
			return report, groupErr
		case errors.Is(groupErr, ErrSourceChanged):
			// A file that changed since the scan waits for the next run.
			report.Receipt.Changed++
		case groupErr != nil:
			report.addFailure(group.Members[0].Path, groupErr)
		case result.Ambiguity != nil:
			report.Receipt.Ambiguous++
			report.Receipt.Ambiguities = append(report.Receipt.Ambiguities, *result.Ambiguity)
		case result.Added:
			report.Receipt.Added++
		default:
			report.Receipt.Skipped++
		}
		if err := progress(index + 1); err != nil {
			return report, err
		}
	}
	return report, nil
}

func (ing *Ingester) importPhotoGroup(
	ctx context.Context, run photostore.IngestRun, destinationID int64, group PhotoImportGroup,
	observations map[string]photoImportObservation, observeErrors map[string]error, mutate func(func() error) error,
	capture PhotoCaptureIdentityExtractor, checkAdmission func() error,
) (photostore.PhotoImportResult, error) {
	for _, candidate := range group.Members {
		if err := observeErrors[candidate.Path]; err != nil {
			return photostore.PhotoImportResult{}, photoSourceGone(candidate.Path, err)
		}
	}
	var result photostore.PhotoImportResult
	err := mutate(func() error {
		return ing.Blobs.WithMutation(ctx, func() (retErr error) {
			if err := checkAdmission(); err != nil {
				return err
			}
			members := make([]photostore.PhotoImportMember, 0, len(group.Members))
			defer func() {
				for _, member := range members {
					retErr = mutationCleanupResult(retErr, ing.cleanupLoose(ctx, member.BlobHash))
				}
			}()
			for _, candidate := range group.Members {
				member, err := ing.readPhotoImportMember(ctx, candidate, observations[candidate.Path])
				if err != nil {
					return err
				}
				members = append(members, member)
			}
			var captureIdentities map[string]photostore.PhotoCaptureIdentity
			if capture.FromReader != nil {
				var err error
				captureIdentities, err = ing.resolvePhotoCaptureIdentities(ctx, group, members, observations, capture)
				if err != nil {
					return err
				}
			}
			for i, candidate := range group.Members {
				fresh, err := observePhotoImportSource(ctx, candidate.Path)
				if err != nil {
					return err
				}
				initial := observations[candidate.Path]
				if !fresh.fingerprint.matches(initial.fingerprint) || fresh.hash != initial.hash || fresh.hash != members[i].BlobHash || fresh.fingerprint.size != members[i].Size {
					return ErrSourceChanged
				}
				if candidate.TakeoutInfo != (TakeoutInfo{}) {
					if current, err := observeScannedPhoto(candidate.Path); err != nil || !current.matches(candidate.scanned) || currentTakeoutInfo(candidate.dateFiles) != candidate.TakeoutInfo {
						return ErrSourceChanged
					}
				}
			}
			var err error
			result, err = ing.Store.IngestPhotoGroup(ctx, run, photostore.PhotoImportGroup{
				DestinationID:     destinationID,
				Members:           members,
				CaptureIdentities: captureIdentities,
			})
			return err
		})
	})
	return result, err
}

func (ing *Ingester) resolvePhotoCaptureIdentities(
	ctx context.Context, group PhotoImportGroup, members []photostore.PhotoImportMember,
	observations map[string]photoImportObservation, capture PhotoCaptureIdentityExtractor,
) (identities map[string]photostore.PhotoCaptureIdentity, err error) {
	candidates, err := ing.Store.PhotoImportChangedSourceCandidates(ctx, members, capture.Fingerprint)
	if err != nil {
		return nil, err
	}
	if len(candidates.Incoming) == 0 && len(candidates.Prior) == 0 {
		return identities, nil
	}
	identities = make(map[string]photostore.PhotoCaptureIdentity, len(candidates.Incoming)+len(candidates.Prior))
	for _, index := range candidates.Incoming {
		hash := members[index].BlobHash
		if _, exists := identities[hash]; exists {
			continue
		}
		path := group.Members[index].Path
		id, err := readLocalPhotoCaptureIdentity(ctx, path, observations[path], capture.FromReader)
		if err != nil {
			return nil, err
		}
		identities[hash] = id
	}
	if capture.FromBlob != nil {
		for _, prior := range candidates.Prior {
			if _, exists := identities[prior.SourceSHA256]; exists {
				continue
			}
			id, err := capture.FromBlob(ctx, prior)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				// Never replace a photo that can't be read now; the import adds a new one.
				identities[prior.SourceSHA256] = photostore.PhotoCaptureIdentity{Unreadable: true}
				continue
			}
			identities[prior.SourceSHA256] = id
		}
	}
	return identities, nil
}

func readLocalPhotoCaptureIdentity(
	ctx context.Context, path string, observation photoImportObservation,
	fromReader func(context.Context, io.ReaderAt, int64) (photostore.PhotoCaptureIdentity, error),
) (id photostore.PhotoCaptureIdentity, retErr error) {
	f, err := blob.OpenNoFollow(path)
	if err != nil {
		return id, photoSourceGone(path, err)
	}
	defer func() { retErr = errors.Join(retErr, f.Close()) }()
	before, err := f.Stat()
	if err != nil {
		return id, err
	}
	if !before.Mode().IsRegular() || !observation.fingerprint.matches(fingerprintFileInfo(before)) {
		return id, ErrSourceChanged
	}
	id, readErr := fromReader(ctx, f, observation.fingerprint.size)
	after, statErr := f.Stat()
	if statErr == nil && !observation.fingerprint.matches(fingerprintFileInfo(after)) {
		return photostore.PhotoCaptureIdentity{}, ErrSourceChanged
	}
	if readErr != nil {
		return photostore.PhotoCaptureIdentity{}, readErr
	}
	if statErr != nil {
		return photostore.PhotoCaptureIdentity{}, statErr
	}
	return id, nil
}

// admitOutsideActivity releases idle-tracking activity while Admit may wait
// on a paused lane, so a paused import does not keep the daemon awake.
func admitOutsideActivity(ctx context.Context, opts PhotoImportOptions) (bool, error) {
	if opts.ActivityBegin != nil && opts.ActivityEnd != nil {
		opts.ActivityEnd()
		defer opts.ActivityBegin()
	}
	return opts.Admit(ctx)
}

// The screenshot build can hold a real import between groups while the
// operator inspects progress. No transaction or activity lock is held.
var importCheckpoint func(context.Context, *store.Store, string, int) error

// PhotoImportRunner runs photo_import operations as supervised jobs, sharing
// the storage operation lifecycle: claim, progress, cancel, finish, resume.
type PhotoImportRunner struct {
	Ingester *Ingester
	Options  PhotoImportOptions
	// admit replaces jobs.AdmitStorageOperation in tests that inject read failures.
	admit func(ctx context.Context, metadata *store.Store, id string) (bool, error)
}

func (r PhotoImportRunner) admitOperation(ctx context.Context, id string) (bool, error) {
	if r.admit != nil {
		return r.admit(ctx, r.Ingester.Store, id)
	}
	return jobs.AdmitStorageOperation(ctx, r.Ingester.Store, id)
}

func (r PhotoImportRunner) Start(supervisor *jobs.Supervisor, operationID string) error {
	if supervisor == nil {
		return errors.New("photo import runner requires a job supervisor")
	}
	// A worker job lets Supervisor.Settle wait until the import finishes.
	return supervisor.StartWorker("storage:"+operationID, func(ctx context.Context) error {
		return jobs.RetryStorageOperation(ctx, time.Second, func() error { return r.Run(ctx, operationID) })
	})
}

// Resume restarts photo imports a stopped daemon left queued or running.
// A rerun skips content already imported.
func (r PhotoImportRunner) Resume(ctx context.Context, supervisor *jobs.Supervisor) error {
	operations, err := r.Ingester.Store.ResumableStorageOperations(ctx)
	if err != nil {
		return err
	}
	for _, operation := range operations {
		if operation.Kind != processingstore.StorageOperationKindPhotoImport {
			continue
		}
		if err := r.Start(supervisor, operation.ID); err != nil && !errors.Is(err, jobs.ErrDuplicate) {
			return fmt.Errorf("resuming photo import %s: %w", operation.ID, err)
		}
	}
	return nil
}

func (r PhotoImportRunner) Run(ctx context.Context, operationID string) error {
	metadata := r.Ingester.Store
	cancelled, admitErr := r.admitOperation(ctx, operationID)
	if admitErr != nil {
		return jobs.DeferStorageAdmission(ctx, metadata, operationID, admitErr)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	operation, err := metadata.ClaimStorageOperation(ctx, operationID)
	if err != nil {
		return err
	}
	if cancelled || operation.CancelRequested {
		finishErr := metadata.FinishStorageOperation(context.WithoutCancel(ctx), operationID,
			store.StorageOperationCancelled, operation.ReceiptJSON, "", corestore.Now().Add(photoImportRetention))
		return finishErr
	}
	opts := r.Options
	opts.Admit = func(ctx context.Context) (bool, error) {
		cancelled, err := r.admitOperation(ctx, operationID)
		if err != nil {
			admitErr = err
		}
		return cancelled, err
	}
	opts.Cancelled = func(ctx context.Context) (bool, error) {
		current, err := metadata.StorageOperation(ctx, operationID)
		return current.CancelRequested, err
	}
	opts.Progress = func(ctx context.Context, done, total int, receipt photostore.PhotoImportReceipt) error {
		if done == 0 {
			return metadata.SetStorageOperationTotal(ctx, operationID, int64(total))
		}
		receipt.Ambiguities = nil
		encoded, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		err = metadata.AdvanceStorageOperation(ctx, operationID, "", int64(done), 0, 0, string(encoded))
		if err == nil && importCheckpoint != nil && done < total {
			return importCheckpoint(ctx, metadata, operationID, done)
		}
		return err
	}
	var request photostore.PhotoImportRequest
	var report PhotoImportReport
	// A resumed pass recounts every group, so clear the interrupted pass's count and receipt together.
	importErr := metadata.AdvanceStorageOperation(ctx, operationID, "", 0, 0, 0, "{}")
	if importErr == nil {
		importErr = json.Unmarshal([]byte(operation.RequestJSON), &request)
	}
	if importErr == nil {
		report, importErr = r.Ingester.ImportPhotoDirectory(ctx, request.SourceRoot, request.Destination, opts)
	}
	if ctx.Err() != nil {
		// Daemon shutdown is not an operator cancellation; the next start resumes.
		return ctx.Err()
	}
	if admitErr != nil {
		return jobs.DeferStorageAdmission(ctx, metadata, operationID, admitErr)
	}
	if !report.Cancelled {
		// A cancel accepted after the last group must still win; later ones are refused.
		cancelled, err := metadata.FinalizeLocalOperation(context.WithoutCancel(ctx), operationID)
		if err != nil {
			return errors.Join(importErr, err)
		}
		report.Cancelled = cancelled
	}
	state, failure := store.StorageOperationCompleted, ""
	switch {
	case report.Cancelled:
		state = store.StorageOperationCancelled
	case importErr != nil:
		state, failure = store.StorageOperationFailed, importErr.Error()
	case len(report.Errors) > 0:
		state = store.StorageOperationFailed
		var message strings.Builder
		fmt.Fprintf(&message, "photo import failures: %d", len(report.Errors))
		for _, fileErr := range report.Errors {
			fmt.Fprintf(&message, "; %s: %v", fileErr.Path, fileErr.Err)
		}
		failure = message.String()
	}
	encoded, err := json.Marshal(report.Receipt)
	if err != nil {
		return errors.Join(importErr, err)
	}
	finishErr := metadata.FinishStorageOperation(context.WithoutCancel(ctx), operationID, state,
		string(encoded), failure, corestore.Now().Add(photoImportRetention))
	return errors.Join(importErr, finishErr)
}

// PhotoGroupCommit describes where a browser photo group lands and where its
// members came from. Paths are resolved browser provenance paths. Paths and Mtimes are aligned by index with the prepared
// uploads; each Mtimes entry is a canonical UTC RFC3339Nano original modified
// time, empty when the browser didn't report one. Takeout aligns too and
// holds what each member's Takeout .json files say.
type PhotoGroupCommit struct {
	Run         photostore.IngestRun
	Destination *photostore.IngestDirectoryPlan
	Paths       []string
	Mtimes      []string
	Takeout     []TakeoutInfo
}

// CommitPhotoGroup grants authority to verified browser members and discards
// whatever the commit leaves unused. Each Takeout date gets its own group
// transaction, and the result covers them all.
func (ing *Ingester) CommitPhotoGroup(
	ctx context.Context, commit PhotoGroupCommit, prepared []*PreparedUpload,
) (result photostore.PhotoImportResult, retErr error) {
	defer func() {
		for _, member := range prepared {
			retErr = mutationCleanupResult(retErr, member.Discard(ctx))
		}
	}()
	candidates := make([]PhotoImportCandidate, len(prepared))
	byPath := make(map[string]photostore.PhotoImportMember, len(prepared))
	for i, upload := range prepared {
		physical, err := upload.publish(ctx)
		if err != nil {
			return result, err
		}
		member := photostore.PhotoImportMember{
			Name:          upload.name,
			BlobHash:      upload.result.ComputedHash,
			Size:          upload.result.ComputedSize,
			Physical:      physical,
			OriginalPath:  commit.Paths[i],
			OriginalMtime: commit.Mtimes[i],
		}
		candidates[i] = PhotoImportCandidate{Path: member.OriginalPath}
		if i < len(commit.Takeout) {
			candidates[i].TakeoutInfo = commit.Takeout[i]
			member.CaptureTime, member.Description = commit.Takeout[i].CaptureTime, commit.Takeout[i].Description
		}
		byPath[member.OriginalPath] = member
	}
	// The browser planned this group before it had the dates.
	for _, group := range splitByCaptureTime(candidates) {
		split := make([]photostore.PhotoImportMember, len(group.Members))
		for i, candidate := range group.Members {
			split[i] = byPath[candidate.Path]
		}
		saved, err := ing.Store.IngestPhotoGroup(ctx, commit.Run, photostore.PhotoImportGroup{
			DestinationPlan: commit.Destination, Members: split, CreateOnly: true,
		})
		if err != nil {
			return result, err
		}
		if result.Asset.ID == "" {
			result.Asset = saved.Asset
		}
		result.Nodes = append(result.Nodes, saved.Nodes...)
		result.Added = result.Added || saved.Added
		if result.Ambiguity == nil {
			result.Ambiguity = saved.Ambiguity
		} else if saved.Ambiguity != nil {
			result.Ambiguity.Files = append(result.Ambiguity.Files, saved.Ambiguity.Files...)
		}
	}
	// An ambiguous group names no photo, split or not.
	if result.Ambiguity != nil {
		result.Asset = photostore.PhotoAsset{}
	}
	result.Skipped = !result.Added
	return result, nil
}
