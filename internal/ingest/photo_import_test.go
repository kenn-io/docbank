package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/store"
)

func TestBrowserPhotoResumeKeepsOriginal(t *testing.T) {
	ing := newTestIngester(t)
	ctx := t.Context()
	destination, err := ing.Store.PrepareIngestDirectory(ctx, "/photos")
	require.NoError(t, err)
	commit := func(run photostore.IngestRun, importID uuid.UUID, folder, name, content string) photostore.PhotoImportResult {
		digest := sha256.Sum256([]byte(content))
		var result photostore.PhotoImportResult
		err := ing.Blobs.WithMutation(ctx, func() error {
			prepared, err := ing.PrepareUpload(ctx, ing.Store.RootID(), name, "image/jpeg", strings.NewReader(content), hex.EncodeToString(digest[:]), int64(len(content)))
			if err != nil {
				return err
			}
			result, err = ing.CommitPhotoGroup(ctx, PhotoGroupCommit{
				Run: run, Destination: &destination,
				Paths: []string{"browser:" + importID.String() + "/" + folder + "/" + name}, Mtimes: []string{"2024-06-10T12:00:00Z"},
			}, []*PreparedUpload{prepared})
			return err
		})
		require.NoError(t, err)
		return result
	}
	sourceID := uuid.MustParse("20000000-0000-4000-8000-000000000001")
	run, err := ing.Store.BeginIngest(ctx, "photo-import", "synthetic first selection")
	require.NoError(t, err)
	first := commit(run, sourceID, "camera", "frame-0.jpg", "synthetic browser photo frame-0.jpg")
	require.True(t, first.Added)
	resumedRun, err := ing.Store.BeginIngest(ctx, "photo-import", "synthetic changed selection")
	require.NoError(t, err)
	changed := commit(resumedRun, sourceID, "camera", "frame-0.jpg", "changed synthetic browser photo")
	require.True(t, changed.Added)
	require.Len(t, changed.Nodes, 1)
	assert.NotEqual(t, first.Asset.Files[0].NodeID, changed.Nodes[0].ID)
}

func TestBrowserPhotoSplitAmbiguity(t *testing.T) {
	t.Parallel()
	ing := newTestIngester(t)
	ctx := t.Context()
	destination, err := ing.Store.PrepareIngestDirectory(ctx, "/photos")
	require.NoError(t, err)
	run, err := ing.Store.BeginIngest(ctx, "photo-import", "synthetic split selection")
	require.NoError(t, err)
	names := []string{"a.ARW", "a.CR2", "a.DNG", "a.JPG", "a.NEF"}
	const march, june, november = "2023-03-02T10:00:00Z", "2023-06-02T10:00:00Z", "2023-11-20T18:30:00Z"
	var result photostore.PhotoImportResult
	require.NoError(t, ing.Blobs.WithMutation(ctx, func() error {
		commit := PhotoGroupCommit{Run: run, Destination: &destination,
			Takeout: []TakeoutInfo{{CaptureTime: march}, {CaptureTime: november}, {CaptureTime: march}, {CaptureTime: june}, {CaptureTime: november}}}
		var prepared []*PreparedUpload
		for _, name := range names {
			digest := sha256.Sum256([]byte(name))
			upload, err := ing.PrepareUpload(ctx, ing.Store.RootID(), name, photostore.ClassifyPhotoSource(name).MediaType,
				strings.NewReader(name), hex.EncodeToString(digest[:]), int64(len(name)))
			if err != nil {
				return err
			}
			prepared = append(prepared, upload)
			commit.Paths = append(commit.Paths, "browser:synthetic/"+name)
			commit.Mtimes = append(commit.Mtimes, "")
		}
		result, err = ing.CommitPhotoGroup(ctx, commit, prepared)
		return err
	}))
	assert.True(t, result.Added)
	assert.Empty(t, result.Asset.ID)
	require.NotNil(t, result.Ambiguity)
	assert.Len(t, result.Ambiguity.Files, 4)
}

func TestPhotoImportGrouping(t *testing.T) {
	t.Parallel()
	t.Run("a basename groups its RAW, JPEG, sidecar, and video", func(t *testing.T) {
		root := t.TempDir()
		grouped := GroupPhotoCandidates([]PhotoImportCandidate{
			{Path: filepath.Join(root, "IMG_0001.ARW"), Kind: photostore.PhotoSourceRAW},
			{Path: filepath.Join(root, "IMG_0001.JPG"), Kind: photostore.PhotoSourceImage},
			{Path: filepath.Join(root, "IMG_0001.XMP"), Kind: photostore.PhotoSourceSidecar},
			{Path: filepath.Join(root, "IMG_0001.MP4"), Kind: photostore.PhotoSourceVideo},
		})
		require.Len(t, grouped, 2)
		assert.Len(t, grouped[0].Members, 3)
		assert.Len(t, grouped[1].Members, 1)
	})
	t.Run("composed and decomposed names group together", func(t *testing.T) {
		root := t.TempDir()
		groups := GroupPhotoCandidates([]PhotoImportCandidate{
			{Path: filepath.Join(root, "café", "café.ARW"), Kind: photostore.PhotoSourceRAW},
			{Path: filepath.Join(root, "cafe\u0301", "cafe\u0301.xmp"), Kind: photostore.PhotoSourceSidecar},
		})
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Members, 2)
	})
	const march, november = "2023-03-02T10:00:00Z", "2023-11-20T18:30:00Z"
	for _, tc := range []struct {
		name  string
		files map[string]string // name to Takeout date
		want  [][]string
	}{
		{"one date or none stays together",
			map[string]string{"a.ARW": march, "a.JPG": march, "a.PNG": ""},
			[][]string{{"a.ARW", "a.JPG", "a.PNG"}}},
		{"an unqualified XMP stays with the RAW",
			map[string]string{"a.GIF": march, "a.JPG": november, "a.NEF": november, "a.xmp": ""},
			[][]string{{"a.GIF"}, {"a.JPG", "a.NEF", "a.xmp"}}},
		{"a qualified XMP goes with its picture",
			map[string]string{"a.JPG": march, "a.PNG": november, "a.PNG.xmp": ""},
			[][]string{{"a.JPG"}, {"a.PNG", "a.PNG.xmp"}}},
		{"a qualified XMP prefers the exact case of its picture",
			map[string]string{"a.JPG": march, "a.jpg": november, "a.JPG.xmp": ""},
			[][]string{{"a.JPG", "a.JPG.xmp"}, {"a.jpg"}}},
		{"an XMP naming two dates by case stays by itself",
			map[string]string{"a.JPG": march, "a.jpg": november, "a.JpG.xmp": ""},
			[][]string{{"a.JPG"}, {"a.jpg"}, {"a.JpG.xmp"}}},
		{"an XMP naming two dates by Unicode form stays by itself",
			map[string]string{"\u00e9.JPG": march, "e\u0301.JPG": november, "\u00e9.JPG.xmp": ""},
			[][]string{{"e\u0301.JPG"}, {"\u00e9.JPG"}, {"\u00e9.JPG.xmp"}}},
		{"RAWs with different dates split",
			map[string]string{"a.ARW": march, "a.DNG": november},
			[][]string{{"a.ARW"}, {"a.DNG"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var candidates []PhotoImportCandidate
			for name, date := range tc.files {
				candidates = append(candidates, PhotoImportCandidate{
					Path: name, Kind: photostore.ClassifyPhotoSource(name).Kind, CaptureTime: date,
				})
			}
			var got [][]string
			for _, group := range GroupPhotoCandidates(candidates) {
				var names []string
				for _, member := range group.Members {
					names = append(names, member.Path)
				}
				got = append(got, names)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestPhotoImportTakeoutDatesSplitSameName(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for name, content := range map[string]string{
		"IMG_1234.JPG": "march", "IMG_1234.PNG": "november",
		"IMG_1234.JPG.json": `{"photoTakenTime":{"timestamp":"1677751200"}}`,
		"IMG_1234.PNG.json": `{"photoTakenTime":{"timestamp":"1700505000"}}`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(content), 0o600))
	}
	ing := newTestIngester(t)
	first, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(2), first.Receipt.Added)
	assert.Zero(t, first.Receipt.Ambiguous)
	march, err := ing.Store.PhotoAssetForNode(t.Context(), nodeByName(t, ing, "/photos/IMG_1234.JPG").ID)
	require.NoError(t, err)
	november, err := ing.Store.PhotoAssetForNode(t.Context(), nodeByName(t, ing, "/photos/IMG_1234.PNG").ID)
	require.NoError(t, err)
	assert.NotEqual(t, march.ID, november.ID)
}

func TestPhotoImportAmbiguity(t *testing.T) {
	checkPhotoImportAmbiguity(t, newTestIngesterWithOptions)
}

func checkPhotoImportAmbiguity(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "IMG_0001.ARW"), []byte("raw-one"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "IMG_0001.DNG"), []byte("raw-two"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "IMG_0001.JPG"), []byte("jpeg"), 0o600))
	ing := open(t, blob.ManagedOptions())
	first, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(1), first.Receipt.Ambiguous)
	require.Len(t, first.Receipt.Ambiguities, 1)
	ambiguity := first.Receipt.Ambiguities[0]
	assert.Equal(t, photostore.PhotoImportMultipleRAW, ambiguity.Reason)
	require.Len(t, ambiguity.Files, 3)
	for _, name := range []string{"IMG_0001.ARW", "IMG_0001.DNG", "IMG_0001.JPG"} {
		asset, err := ing.Store.PhotoAssetForNode(t.Context(), nodeByName(t, ing, "/photos/"+name).ID)
		require.NoError(t, err, name)
		assert.Len(t, asset.Files, 1, name)
	}

	repeated, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(1), repeated.Receipt.Ambiguous)
	assert.Zero(t, repeated.Receipt.Added)
}

func TestPhotoImportLateJPEGJoinsEarlierRAW(t *testing.T) {
	checkPhotoImportLateJPEGJoinsEarlierRAW(t, newTestIngesterWithOptions)
}

func checkPhotoImportLateJPEGJoinsEarlierRAW(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "IMG_0001.ARW"), []byte("raw"), 0o600))
	ing := open(t, blob.ManagedOptions())
	first, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	require.Equal(t, int64(1), first.Receipt.Added)
	require.NoError(t, os.WriteFile(filepath.Join(root, "IMG_0001.JPG"), []byte("jpeg"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "IMG_0001.XMP"), []byte("xmp"), 0o600))
	second, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(1), second.Receipt.Added)
	asset, err := ing.Store.PhotoAssetForNode(t.Context(), nodeByName(t, ing, "/photos/IMG_0001.JPG").ID)
	require.NoError(t, err)
	assert.Len(t, asset.Files, 3)
	raw, err := ing.Store.PhotoAssetForNode(t.Context(), nodeByName(t, ing, "/photos/IMG_0001.ARW").ID)
	require.NoError(t, err)
	assert.Equal(t, raw.ID, asset.ID)
	for name, want := range map[string]string{"IMG_0001.ARW": "raw", "IMG_0001.JPG": "jpeg", "IMG_0001.XMP": "xmp"} {
		node := nodeByName(t, ing, "/photos/"+name)
		reader, err := ing.Blobs.OpenContext(t.Context(), node.BlobHash)
		require.NoError(t, err)
		data, readErr := io.ReadAll(reader)
		require.NoError(t, errors.Join(readErr, reader.Close()))
		assert.Equal(t, want, string(data), name)
	}

	third, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(1), third.Receipt.Skipped)
	assert.Zero(t, third.Receipt.Added)
}

func TestPhotoImportTakeoutDate(t *testing.T) {
	root := t.TempDir()
	photo := filepath.Join(root, "IMG-20150704-WA0001.jpg")
	require.NoError(t, os.WriteFile(photo, []byte("chat picture without EXIF"), 0o600))
	unpacked := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(photo, unpacked, unpacked))
	edited := filepath.Join(root, "IMG-20150704-WA0001-edited.jpg")
	require.NoError(t, os.WriteFile(edited, []byte("edited chat picture"), 0o600))
	ing := newTestIngesterWithOptions(t, blob.ManagedOptions())
	browse := func() []photostore.PhotoBrowseRow {
		t.Helper()
		expression, err := query.Parse([]byte(`{"filters":{}}`))
		require.NoError(t, err)
		page, err := ing.Store.ListPhotoAssets(t.Context(), photostore.PhotoBrowseRequest{Query: expression}, nil)
		require.NoError(t, err)
		require.Len(t, page.Items, 2)
		return page.Items
	}
	first, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	require.Equal(t, int64(2), first.Receipt.Added)
	for _, row := range browse() {
		require.NotNil(t, row.FileModifiedTime)
	}

	// More .json files than pictures, so the receipt can't be counting pictures.
	for _, suffix := range []string{".json", ".supplemental-me.json", ".supplemental-metadata.json"} {
		require.NoError(t, os.WriteFile(photo+suffix, []byte(`{"photoTakenTime":{"timestamp":"1436011200"}}`), 0o600))
	}
	second, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(2), second.Receipt.Skipped)
	assert.Zero(t, second.Receipt.Added)
	assert.Zero(t, second.Receipt.Unsupported)
	assert.Equal(t, int64(3), second.Receipt.DateFiles)
	day := time.Unix(1436011200, 0).Local().Format(time.DateOnly)
	for _, row := range browse() {
		assert.Nil(t, row.FileModifiedTime)
		require.NotNil(t, row.Fields.CaptureTime, row.Name)
		assert.True(t, strings.HasPrefix(*row.Fields.CaptureTime, day), *row.Fields.CaptureTime)
	}
}

// An edited copy takes its original's description, unless it has its own.
func TestPhotoImportTakeoutDescription(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"beach.jpg": "beach", "beach.jpg.supplemental-metadata.json": `{"description":"Low tide"}`,
		"beach-edited.jpg": "edited beach",
		"pier.jpg":         "pier", "pier.jpg.json": `{"description":"Old pier"}`,
		"pier-edited.jpg": "edited pier", "pier-edited.jpg.json": `{"description":"Pier, cropped"}`,
	})
	ing := newTestIngester(t)
	report, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(4), report.Receipt.Added)
	assert.Equal(t, int64(3), report.Receipt.DateFiles)
	assert.Zero(t, report.Receipt.Unsupported)
	for name, want := range map[string]string{
		"beach.jpg": "Low tide", "beach-edited.jpg": "Low tide",
		"pier.jpg": "Old pier", "pier-edited.jpg": "Pier, cropped",
	} {
		asset, err := ing.Store.PhotoAssetForNode(t.Context(), nodeByName(t, ing, "/photos/"+name).ID)
		require.NoError(t, err)
		require.Len(t, asset.Files, 1)
		assert.Equal(t, want, asset.Files[0].Caption, name)
	}
}

// A picture replaced after the scan waits for the next run, whether that comes
// before the import starts on its groups or between them.
func TestPhotoImportRewrittenTakeoutFile(t *testing.T) {
	t.Parallel()
	older := `{"photoTakenTime":{"timestamp":"1436011200"}}`
	newer := []byte(`{"photoTakenTime":{"timestamp":"1577880000"}}`)
	root := writeTree(t, map[string]string{
		"a.jpg": "old", "a.jpg.supplemental-metadata.json": older,
		"b.jpg": "second", "b.jpg.json": older,
		"c.jpg": "third", "c.jpg.json": older,
	})
	replace := func(picture, dateFile string) error {
		return errors.Join(os.WriteFile(filepath.Join(root, picture), []byte("replaced "+picture), 0o600),
			os.WriteFile(filepath.Join(root, dateFile), newer, 0o600))
	}
	ing := newTestIngester(t)
	report, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{
		Progress: func(_ context.Context, done, _ int, _ photostore.PhotoImportReceipt) error {
			switch done {
			case 0:
				// a.jpg.json outranks the file a.jpg was dated by.
				return errors.Join(replace("a.jpg", "a.jpg.json"), replace("c.jpg", "c.jpg.json"))
			case 1:
				return replace("b.jpg", "b.jpg.json")
			}
			return nil
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(3), report.Receipt.Changed)

	report, err = ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(3), report.Receipt.Added)
	expression, err := query.Parse([]byte(`{"filters":{}}`))
	require.NoError(t, err)
	page, err := ing.Store.ListPhotoAssets(t.Context(), photostore.PhotoBrowseRequest{Query: expression}, nil)
	require.NoError(t, err)
	dated := slices.IndexFunc(page.Items, func(row photostore.PhotoBrowseRow) bool { return row.Name == "a.jpg" })
	require.GreaterOrEqual(t, dated, 0)
	captured := page.Items[dated].Fields.CaptureTime
	require.NotNil(t, captured)
	day := time.Unix(1577880000, 0).Local().Format(time.DateOnly)
	assert.True(t, strings.HasPrefix(*captured, day), *captured)
}

// A picture rewritten in place keeps its size and mtime when its editor restores
// them, and still waits for the next run.
func TestPhotoImportPictureRewrittenInPlace(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"a.jpg": "old picture", "a.jpg.json": `{"photoTakenTime":{"timestamp":"1436011200"}}`,
	})
	ing := newTestIngester(t)
	report, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{
		Progress: func(_ context.Context, done, _ int, _ photostore.PhotoImportReceipt) error {
			if done != 0 {
				return nil
			}
			rewriteSourceWithRestoredMtime(t, filepath.Join(root, "a.jpg"), []byte("new picture"))
			return nil
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), report.Receipt.Changed)
	assert.Zero(t, report.Receipt.Added)
}

// hookedContext runs hook on the given call to Err, which the import makes once
// before its folder scan and then once per entry it walks.
type hookedContext struct {
	context.Context

	calls atomic.Int64
	at    int64
	hook  func()
}

func (c *hookedContext) Err() error {
	if c.calls.Add(1) == c.at {
		c.hook()
	}
	return c.Context.Err()
}

// A shortened .json name sorts ahead of its picture. A pair replaced while the
// scan is between the two must not get the old date.
func TestPhotoImportPairReplacedDuringScan(t *testing.T) {
	t.Parallel()
	picture := "a-very-long-picture-name-from-a-chat-application.jpg"
	dateFile := picture[:46] + ".json"
	root := writeTree(t, map[string]string{
		picture: "old", dateFile: `{"photoTakenTime":{"timestamp":"1436011200"}}`,
	})
	// The fourth call comes on reaching the picture, after the root and the .json.
	ctx := &hookedContext{Context: t.Context(), at: 4, hook: func() {
		require.NoError(t, os.WriteFile(filepath.Join(root, picture), []byte("replaced picture"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(root, dateFile),
			[]byte(`{"photoTakenTime":{"timestamp":"1577880000"}}`), 0o600))
	}}
	ing := newTestIngester(t)
	report, err := ing.ImportPhotoDirectory(ctx, root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	require.Equal(t, int64(1), report.Receipt.Added)
	expression, err := query.Parse([]byte(`{"filters":{}}`))
	require.NoError(t, err)
	page, err := ing.Store.ListPhotoAssets(t.Context(), photostore.PhotoBrowseRequest{Query: expression}, nil)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	captured := page.Items[0].Fields.CaptureTime
	require.NotNil(t, captured)
	day := time.Unix(1577880000, 0).Local().Format(time.DateOnly)
	assert.True(t, strings.HasPrefix(*captured, day), *captured)
}

// The picture can be replaced before the scan records it and its .json only
// after the scan has read the old date.
func TestPhotoImportPairReplacedAroundScan(t *testing.T) {
	t.Parallel()
	picture := "a-very-long-picture-name-from-a-chat-application.jpg"
	dateFile := picture[:46] + ".json"
	root := writeTree(t, map[string]string{
		picture: "old", dateFile: `{"photoTakenTime":{"timestamp":"1436011200"}}`,
	})
	ctx := &hookedContext{Context: t.Context(), at: 4, hook: func() {
		require.NoError(t, os.WriteFile(filepath.Join(root, picture), []byte("replaced picture"), 0o600))
	}}
	ing := newTestIngester(t)
	report, err := ing.ImportPhotoDirectory(ctx, root, "/photos", PhotoImportOptions{
		Progress: func(_ context.Context, done, _ int, _ photostore.PhotoImportReceipt) error {
			if done != 0 {
				return nil
			}
			return os.WriteFile(filepath.Join(root, dateFile),
				[]byte(`{"photoTakenTime":{"timestamp":"1577880000"}}`), 0o600)
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), report.Receipt.Changed)
	assert.Zero(t, report.Receipt.Added)
}

// A higher-priority .json file that finishes after discovery holds back its
// picture so it isn't committed with a stale fallback date.
func TestPhotoImportHigherPriorityTakeoutDateAppears(t *testing.T) {
	t.Parallel()
	older := `{"photoTakenTime":{"timestamp":"1436011200"}}`
	newer := `{"photoTakenTime":{"timestamp":"1577880000"}}`
	for _, tc := range []struct {
		name       string
		files      map[string]string
		writeAt    int
		writeFile  string
		wantAdded  int64
		targetName string
	}{
		{
			name: "edited copy own json initially incomplete",
			files: map[string]string{
				"a.jpg": "orig", "a.jpg.json": older,
				"a-edited.jpg": "edited", "a-edited.jpg.json": `{}`,
			},
			writeAt: 0, writeFile: "a-edited.jpg.json",
			wantAdded: 1, targetName: "a-edited.jpg",
		},
		{
			name: "higher priority json initially incomplete",
			files: map[string]string{
				"a.jpg": "pic", "a.jpg.json": `{}`,
				"a.jpg.supplemental-metadata.json": older,
			},
			writeAt: 0, writeFile: "a.jpg.json",
			wantAdded: 0, targetName: "a.jpg",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := writeTree(t, tc.files)
			ing := newTestIngester(t)
			report, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{
				Progress: func(_ context.Context, done, _ int, _ photostore.PhotoImportReceipt) error {
					if done != tc.writeAt {
						return nil
					}
					return os.WriteFile(filepath.Join(root, tc.writeFile), []byte(newer), 0o600)
				},
			})
			require.NoError(t, err)
			assert.Equal(t, int64(1), report.Receipt.Changed)
			assert.Equal(t, tc.wantAdded, report.Receipt.Added)

			rerun, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
			require.NoError(t, err)
			assert.Equal(t, int64(1), rerun.Receipt.Added)
			assert.Zero(t, rerun.Receipt.Changed)
			expression, err := query.Parse([]byte(`{"filters":{}}`))
			require.NoError(t, err)
			page, err := ing.Store.ListPhotoAssets(t.Context(), photostore.PhotoBrowseRequest{Query: expression}, nil)
			require.NoError(t, err)
			idx := slices.IndexFunc(page.Items, func(row photostore.PhotoBrowseRow) bool { return row.Name == tc.targetName })
			require.GreaterOrEqual(t, idx, 0)
			captured := page.Items[idx].Fields.CaptureTime
			require.NotNil(t, captured)
			day := time.Unix(1577880000, 0).Local().Format(time.DateOnly)
			assert.True(t, strings.HasPrefix(*captured, day), *captured)
		})
	}
}

// Edited copies of same-name pictures with different dates split the same way.
func TestPhotoImportTakeoutEditedCopiesSplitByDate(t *testing.T) {
	t.Parallel()
	older, newer := `{"photoTakenTime":{"timestamp":"1436011200"}}`, `{"photoTakenTime":{"timestamp":"1700505000"}}`
	root := writeTree(t, map[string]string{
		"a.jpg": "jpeg", "a.png": "png", "a-edited.jpg": "edited jpeg", "a-edited.png": "edited png",
		"a.jpg.json": older, "a.png.json": newer,
	})
	ing := newTestIngester(t)
	report, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(4), report.Receipt.Added)
	assert.Equal(t, int64(2), report.Receipt.DateFiles)
	assert.Zero(t, report.Receipt.Unsupported)
	expression, err := query.Parse([]byte(`{"filters":{}}`))
	require.NoError(t, err)
	page, err := ing.Store.ListPhotoAssets(t.Context(), photostore.PhotoBrowseRequest{Query: expression}, nil)
	require.NoError(t, err)
	require.Len(t, page.Items, 4)
	for _, row := range page.Items {
		seconds := int64(1436011200)
		if strings.HasSuffix(row.Name, ".png") {
			seconds = 1700505000
		}
		require.NotNil(t, row.Fields.CaptureTime, row.Name)
		day := time.Unix(seconds, 0).Local().Format(time.DateOnly)
		assert.True(t, strings.HasPrefix(*row.Fields.CaptureTime, day), "%s: %s", row.Name, *row.Fields.CaptureTime)
	}
}

// Uppercase .JSON sidecars are recognized and imported without false
// revalidation mismatches.
func TestPhotoImportUppercaseTakeoutJSON(t *testing.T) {
	t.Parallel()
	older := `{"photoTakenTime":{"timestamp":"1436011200"}}`
	root := writeTree(t, map[string]string{
		"a.jpg": "first", "a.jpg.JSON": older,
		"b.jpg": "second", "b.jpg.supplemental-metadata.JSON": older,
	})
	ing := newTestIngester(t)
	report, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(2), report.Receipt.Added)
	assert.Zero(t, report.Receipt.Changed)
	assert.Equal(t, int64(2), report.Receipt.DateFiles)
}

// An existing ambiguous .json file ignored during discovery must not cause
// revalidation to hold back an unchanged picture dated by an unambiguous file.
func TestPhotoImportAmbiguousTakeoutJSON(t *testing.T) {
	t.Parallel()
	photo := strings.Repeat("b", 42) + ".jpg"
	other := photo + "-copy.jpg"
	root := writeTree(t, map[string]string{
		photo:                                 "first",
		other:                                 "second",
		photo + ".json":                       `{"photoTakenTime":{"timestamp":"1577880000"}}`,
		photo + ".supplemental-metadata.json": `{"photoTakenTime":{"timestamp":"1436011200"}}`,
	})
	ing := newTestIngester(t)
	report, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(2), report.Receipt.Added)
	assert.Zero(t, report.Receipt.Changed)
	assert.Equal(t, int64(1), report.Receipt.DateFiles)

	expression, err := query.Parse([]byte(`{"filters":{}}`))
	require.NoError(t, err)
	page, err := ing.Store.ListPhotoAssets(t.Context(), photostore.PhotoBrowseRequest{Query: expression}, nil)
	require.NoError(t, err)
	idx := slices.IndexFunc(page.Items, func(row photostore.PhotoBrowseRow) bool { return row.Name == photo })
	require.GreaterOrEqual(t, idx, 0)
	captured := page.Items[idx].Fields.CaptureTime
	require.NotNil(t, captured)
	day := time.Unix(1436011200, 0).Local().Format(time.DateOnly)
	assert.True(t, strings.HasPrefix(*captured, day), *captured)
}

// Permissions changed after the scan don't hold back a picture with no date to
// get wrong.
func TestPhotoImportUndatedPicturePermissionsChanged(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{"a.jpg": "picture"})
	ing := newTestIngester(t)
	report, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{
		Progress: func(_ context.Context, done, _ int, _ photostore.PhotoImportReceipt) error {
			if done != 0 {
				return nil
			}
			return os.Chmod(filepath.Join(root, "a.jpg"), 0o600)
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), report.Receipt.Added)
	assert.Zero(t, report.Receipt.Changed)
}

func TestPhotoImportUndatedTakeoutFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	photo := filepath.Join(root, "a.jpg")
	require.NoError(t, os.WriteFile(photo, []byte("picture"), 0o600))
	require.NoError(t, os.WriteFile(photo+".json", []byte(`{}`), 0o600))
	require.NoError(t, os.WriteFile(photo+".supplemental-metadata.json",
		[]byte(`{"photoTakenTime":{"timestamp":"1436011200"}}`), 0o600))
	pictures := 1
	// A file its owner can't read needs Unix permissions and a non-root user.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		other := filepath.Join(root, "b.jpg")
		require.NoError(t, os.WriteFile(other, []byte("other picture"), 0o600))
		require.NoError(t, os.WriteFile(other+".json", []byte(`{}`), 0o000))
		pictures = 2
	}
	ing := newTestIngesterWithOptions(t, blob.ManagedOptions())
	report, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(pictures), report.Receipt.Added)
	// Each picture has one .json file that gives no date.
	assert.Equal(t, int64(pictures), report.Receipt.Unsupported)
	assert.Zero(t, report.Receipt.Failed)
	expression, err := query.Parse([]byte(`{"filters":{}}`))
	require.NoError(t, err)
	page, err := ing.Store.ListPhotoAssets(t.Context(), photostore.PhotoBrowseRequest{Query: expression}, nil)
	require.NoError(t, err)
	require.Len(t, page.Items, pictures)
	dated := slices.IndexFunc(page.Items, func(row photostore.PhotoBrowseRow) bool { return row.Name == "a.jpg" })
	require.GreaterOrEqual(t, dated, 0)
	captured := page.Items[dated].Fields.CaptureTime
	require.NotNil(t, captured)
	day := time.Unix(1436011200, 0).Local().Format(time.DateOnly)
	assert.True(t, strings.HasPrefix(*captured, day), *captured)
}

func nodeByName(t *testing.T, ing *Ingester, path string) corestore.Node {
	t.Helper()
	node, err := ing.Store.NodeByPath(t.Context(), path)
	require.NoError(t, err)
	return node
}

func unreadablePhotoDirectory(t *testing.T, root string) string {
	t.Helper()
	blocked := filepath.Join(root, "lost+found")
	require.NoError(t, os.Mkdir(blocked, 0o000))
	t.Cleanup(func() { require.NoError(t, os.Chmod(blocked, 0o700)) })
	if _, err := os.ReadDir(blocked); err == nil {
		t.Skip("can read directories without permission")
	}
	return blocked
}

func TestPhotoImportUnreadableDirectory(t *testing.T) {
	root := writeTree(t, map[string]string{"DCIM/a.jpg": "first", "other/b.jpg": "second"})
	blocked := unreadablePhotoDirectory(t, root)

	ing := newTestIngester(t)
	report, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(2), report.Receipt.Added)
	assert.Equal(t, int64(1), report.Receipt.Failed)
	require.Len(t, report.Errors, 1)
	assert.Equal(t, blocked, report.Errors[0].Path)
	require.ErrorIs(t, report.Errors[0].Err, os.ErrPermission)

	_, err = ing.ImportPhotoDirectory(t.Context(), blocked, "/photos", PhotoImportOptions{})
	require.ErrorIs(t, err, os.ErrPermission)
}

func TestPhotoImportRunnerReportsBothFailures(t *testing.T) {
	root := t.TempDir()
	blocked := unreadablePhotoDirectory(t, root)
	photo := filepath.Join(root, "broken.jpg")
	require.NoError(t, os.WriteFile(photo, []byte("jpeg"), 0o000))

	ing := newTestIngester(t)
	operation, err := ing.Store.CreateLocalOperation(t.Context(), processingstore.StorageOperationKindPhotoImport,
		fmt.Sprintf(`{"source_root":%q,"destination":"/photos"}`, root))
	require.NoError(t, err)
	runner := PhotoImportRunner{Ingester: ing}
	require.NoError(t, runner.Run(t.Context(), operation.ID))
	finished, err := ing.Store.StorageOperation(t.Context(), operation.ID)
	require.NoError(t, err)
	assert.Equal(t, store.StorageOperationFailed, finished.State)
	assert.Contains(t, finished.Error, blocked+": ")
	assert.Equal(t, 1, strings.Count(finished.Error, blocked), finished.Error)
	assert.Contains(t, finished.Error, photo+": ")
}

func TestPhotoImportSkipsNamesThatAreNotUTF8(t *testing.T) {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		t.Skip("the file system does not allow names that are not UTF-8")
	}
	root := writeTree(t, map[string]string{
		"DCIM/a.jpg": "first", "DCIM/caf\xe9.jpg": "second", "old\xff/b.jpg": "third",
	})
	ing := newTestIngester(t)
	operation, err := ing.Store.CreateLocalOperation(t.Context(), processingstore.StorageOperationKindPhotoImport,
		fmt.Sprintf(`{"source_root":%q,"destination":"/photos"}`, root))
	require.NoError(t, err)
	runner := PhotoImportRunner{Ingester: ing}
	require.NoError(t, runner.Run(t.Context(), operation.ID))

	nodeByName(t, ing, "/photos/a.jpg")
	finished, err := ing.Store.StorageOperation(t.Context(), operation.ID)
	require.NoError(t, err)
	assert.Equal(t, store.StorageOperationFailed, finished.State)
	var receipt photostore.PhotoImportReceipt
	require.NoError(t, json.Unmarshal([]byte(finished.ReceiptJSON), &receipt))
	assert.Equal(t, int64(1), receipt.Added)
	assert.Equal(t, int64(2), receipt.Failed)
	assert.Contains(t, finished.Error, `caf\xe9.jpg": name is not valid UTF-8`)
	assert.Contains(t, finished.Error, `old\xff": name is not valid UTF-8`)
}

func TestPhotoImportDiscovery(t *testing.T) {
	root := t.TempDir()
	keep := filepath.Join(root, "capture.JPG")
	require.NoError(t, os.WriteFile(keep, []byte("jpeg"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".DS_Store"), []byte("junk"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "notes.txt"), []byte("skip"), 0o600))
	folder := filepath.Join(root, ".Spotlight-V100")
	require.NoError(t, os.Mkdir(folder, 0o700))
	hidden := filepath.Join(folder, "hidden.JPG")
	require.NoError(t, os.WriteFile(hidden, []byte("photo"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "._capture.JPG"), []byte("macOS metadata"), 0o600))
	linkTarget := filepath.Join(root, "linked.JPG")
	require.NoError(t, os.WriteFile(linkTarget, []byte("linked"), 0o600))
	link := filepath.Join(root, "descendant.JPG")
	if err := os.Symlink(linkTarget, link); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}
	var report PhotoImportReport
	candidates, unsupported, err := report.discoverPhotoCandidatesChecked(root, t.Context().Err)
	require.NoError(t, err)
	require.Len(t, candidates, 2)
	assert.Equal(t, int64(4), unsupported, "hidden files, the hidden folder and notes.txt are counted, not imported")
	assert.ElementsMatch(t, []string{keep, linkTarget}, []string{candidates[0].Path, candidates[1].Path})

	rootLink := filepath.Join(t.TempDir(), "camera-link")
	if err := os.Symlink(root, rootLink); err != nil {
		t.Skipf("root symbolic links unavailable: %v", err)
	}
	candidates, _, err = report.discoverPhotoCandidatesChecked(rootLink, t.Context().Err)
	require.NoError(t, err)
	assert.NotEmpty(t, candidates)
}

func TestPhotoImportSourceStability(t *testing.T) {
	ing := newTestIngester(t)
	ctx := t.Context()
	for _, test := range []struct {
		name string
		edit func(t *testing.T, path string, before localFileFingerprint)
	}{
		{name: "size changed", edit: func(t *testing.T, path string, _ localFileFingerprint) {
			t.Helper()
			require.NoError(t, os.WriteFile(path, []byte("changed-size"), 0o600))
		}},
		{name: "same-size replacement", edit: func(t *testing.T, path string, before localFileFingerprint) {
			t.Helper()
			require.NoError(t, os.Rename(path, path+".old"))
			require.NoError(t, os.WriteFile(path, []byte("same"), 0o600))
			require.NoError(t, os.Chtimes(path, before.info.ModTime(), before.info.ModTime()))
		}},
		{name: "disappeared", edit: func(t *testing.T, path string, _ localFileFingerprint) {
			t.Helper()
			require.NoError(t, os.Remove(path))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "capture.JPG")
			require.NoError(t, os.WriteFile(path, []byte("same"), 0o600))
			before, err := observeLocalFileFingerprint(path)
			require.NoError(t, err)
			test.edit(t, path, before)
			_, err = ing.readLocalFile(ctx, path, path, nil, &before)
			require.Error(t, err)
			if test.name != "disappeared" {
				assert.ErrorIs(t, err, ErrSourceChanged)
			}
		})
	}

	path := filepath.Join(t.TempDir(), "capture.JPG")
	other := filepath.Join(t.TempDir(), "other.JPG")
	require.NoError(t, os.WriteFile(path, []byte("same"), 0o600))
	require.NoError(t, os.WriteFile(other, []byte("other"), 0o600))
	before, err := observeLocalFileFingerprint(path)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink(other, path))
	_, err = ing.readLocalFile(ctx, path, path, nil, &before)
	require.Error(t, err)
	assert.Error(t, err)
}

func TestPhotoImportSkipsGroupChangedAfterScan(t *testing.T) {
	checkPhotoImportSkipsGroupChangedAfterScan(t, newTestIngesterWithOptions)
}

func checkPhotoImportSkipsGroupChangedAfterScan(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	root := t.TempDir()
	changed := filepath.Join(root, "IMG_0.JPG")
	require.NoError(t, os.WriteFile(changed, []byte("jpeg-0"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "IMG_1.JPG"), []byte("jpeg-1"), 0o600))
	ing := open(t, blob.ManagedOptions())
	calls := 0
	report, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{
		Mutate: func(_ context.Context, fn func() error) error {
			// Call 1 sets up the destination; call 2 is the first group, after the scan.
			if calls++; calls == 2 {
				require.NoError(t, os.WriteFile(changed, []byte("jpeg-0-edited"), 0o600))
			}
			return fn()
		},
	})
	require.NoError(t, err)
	assert.Empty(t, report.Errors)
	assert.Equal(t, int64(1), report.Receipt.Added)
	assert.Equal(t, int64(1), report.Receipt.Changed)
	assert.Zero(t, report.Receipt.Skipped)

	rerun, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(1), rerun.Receipt.Added)
	nodeByName(t, ing, "/photos/IMG_0.JPG")
}

func TestPhotoImportAuditedVaultDoesNotCreateDestination(t *testing.T) {
	checkPhotoImportAuditedVaultDoesNotCreateDestination(t, newTestIngesterWithOptions)
}

func checkPhotoImportAuditedVaultDoesNotCreateDestination(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.ManagedOptions())
	ctx := t.Context()
	audited, err := ing.Store.Mkdir(ctx, ing.Store.RootID(), "audited")
	require.NoError(t, err)
	plan, err := ing.Store.PreviewInitialAudit(ctx, audited.ID, "api", nil)
	require.NoError(t, err)
	_, err = ing.Store.EnableInitialAudit(ctx, plan)
	require.NoError(t, err)
	source := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "IMG.JPG"), []byte("synthetic-jpeg"), 0o600))
	_, err = ing.ImportPhotoDirectory(ctx, source, "/audited/new/nested", PhotoImportOptions{})
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	_, err = ing.Store.NodeByPath(ctx, "/audited/new")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPhotoImportPublishedBytes(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "capture.JPG")
	content := []byte("published photo bytes")
	require.NoError(t, os.WriteFile(path, content, 0o600))
	ing := newTestIngester(t)
	report, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{})
	require.NoError(t, err)
	require.Equal(t, int64(1), report.Receipt.Added)
	node, err := ing.Store.NodeByPath(t.Context(), "/photos/capture.JPG")
	require.NoError(t, err)
	reader, err := ing.Blobs.OpenContext(t.Context(), node.BlobHash)
	require.NoError(t, err)
	got, readErr := io.ReadAll(reader)
	require.NoError(t, errors.Join(readErr, reader.Close()))
	assert.Equal(t, got, content)
}

// Fake time advances only while the import waits, so the elapsed time is
// exactly the settle waits and the gate's hold time is zero.
func TestPhotoImportSettlesOnceOutsideTheGate(t *testing.T) {
	synctest.Test(t, testPhotoImportSettlesOnceOutsideTheGate)
}

func testPhotoImportSettlesOnceOutsideTheGate(t *testing.T) {
	root := t.TempDir()
	for i := range 6 {
		require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("IMG_%d.JPG", i)), []byte(fmt.Sprint("jpeg-", i)), 0o600))
	}
	ing := newTestIngester(t)
	begin, end := 0, 0
	interval := 500 * time.Millisecond
	var entered, left []time.Time
	started := time.Now()
	report, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", PhotoImportOptions{
		SettleInterval: interval,
		ActivityBegin:  func() { begin++ },
		ActivityEnd:    func() { end++ },
		Mutate: func(_ context.Context, fn func() error) error {
			entered = append(entered, time.Now())
			defer func() { left = append(left, time.Now()) }()
			return fn()
		},
	})
	elapsed := time.Since(started)
	require.NoError(t, err)
	assert.Equal(t, int64(6), report.Receipt.Added)
	assert.Equal(t, 1, begin)
	assert.Equal(t, 1, end)
	require.Len(t, entered, 7)
	// The only wait sits between destination setup and the first group, outside the gate.
	assert.Equal(t, interval, entered[1].Sub(left[0]))
	for i := range entered {
		assert.Zero(t, left[i].Sub(entered[i]), "the gate never holds a wait")
	}
	assert.Equal(t, interval, elapsed, "the import settles once, not once per group")
}
func TestPhotoImportRunnerHonorsCancelAfterLastGroup(t *testing.T) {
	checkPhotoImportRunnerHonorsCancelAfterLastGroup(t, newTestIngesterWithOptions)
}

func checkPhotoImportRunnerHonorsCancelAfterLastGroup(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.ManagedOptions())
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "IMG_0.JPG"), []byte("jpeg"), 0o600))
	operation, err := ing.Store.CreateLocalOperation(t.Context(), processingstore.StorageOperationKindPhotoImport,
		fmt.Sprintf(`{"source_root":%q,"destination":"/photos"}`, root))
	require.NoError(t, err)
	runner := PhotoImportRunner{Ingester: ing}
	calls := 0
	// The second gated call commits the only group; a cancel right after it races the finish.
	runner.Options.Mutate = func(ctx context.Context, fn func() error) error {
		if err := fn(); err != nil {
			return err
		}
		calls++
		if calls == 2 {
			return ing.Store.RequestStorageOperationCancel(ctx, operation.ID)
		}
		return nil
	}
	require.NoError(t, runner.Run(t.Context(), operation.ID))
	finished, err := ing.Store.StorageOperation(t.Context(), operation.ID)
	require.NoError(t, err)
	assert.Equal(t, store.StorageOperationCancelled, finished.State)
	assert.Equal(t, int64(1), finished.CompletedObjects)
}

func TestPhotoImportRunnerCancelsAndResumes(t *testing.T) {
	checkPhotoImportRunnerCancelsAndResumes(t, newTestIngesterWithOptions)
}

func checkPhotoImportRunnerCancelsAndResumes(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.ManagedOptions())
	root := t.TempDir()
	for i := range 3 {
		require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("IMG_%d.JPG", i)), []byte(fmt.Sprint("jpeg-", i)), 0o600))
	}
	request := fmt.Sprintf(`{"source_root":%q,"destination":"/photos"}`, root)
	runner := PhotoImportRunner{Ingester: ing}

	stopped, stop := context.WithCancel(t.Context())
	shutdown := runner
	defer stop()
	calls := 0
	shutdown.Options.Mutate = func(_ context.Context, fn func() error) error {
		if err := fn(); err != nil {
			return err
		}
		calls++
		if calls == 2 {
			// Stop after the first group commits but before progress is recorded.
			stop()
		}
		return nil
	}
	interrupted, err := ing.Store.CreateLocalOperation(t.Context(), processingstore.StorageOperationKindPhotoImport, request)
	require.NoError(t, err)
	require.ErrorIs(t, shutdown.Run(stopped, interrupted.ID), context.Canceled)
	resumable, err := ing.Store.ResumableStorageOperations(t.Context())
	require.NoError(t, err)
	require.Len(t, resumable, 1)
	assert.Equal(t, photostore.StorageOperationRunning, resumable[0].State)
	assert.Zero(t, resumable[0].CompletedObjects)
	first := nodeByName(t, ing, "/photos/IMG_0.JPG")
	_, err = ing.Store.NodeByPath(t.Context(), "/photos/IMG_1.JPG")
	require.ErrorIs(t, err, corestore.ErrNotFound)

	supervisor := jobs.New(t.Context(), nil)
	t.Cleanup(func() { require.NoError(t, supervisor.Shutdown(context.WithoutCancel(t.Context()))) })
	require.NoError(t, runner.Resume(t.Context(), supervisor))
	require.NoError(t, supervisor.Settle(t.Context()))
	completed, err := ing.Store.StorageOperation(t.Context(), interrupted.ID)
	require.NoError(t, err)
	assert.Equal(t, store.StorageOperationCompleted, completed.State)
	assert.Equal(t, int64(3), completed.TotalObjects)
	assert.Equal(t, int64(3), completed.CompletedObjects)
	assert.JSONEq(t, `{"added":2,"skipped":1,"changed":0,"failed":0,"ambiguous":0,"unsupported":0}`, completed.ReceiptJSON)
	assert.Equal(t, first.CurrentVersionID, nodeByName(t, ing, "/photos/IMG_0.JPG").CurrentVersionID)
	nodeByName(t, ing, "/photos/IMG_1.JPG")
	nodeByName(t, ing, "/photos/IMG_2.JPG")

	cancelled, err := ing.Store.CreateLocalOperation(t.Context(), processingstore.StorageOperationKindPhotoImport, request)
	require.NoError(t, err)
	require.NoError(t, ing.Store.RequestStorageOperationCancel(t.Context(), cancelled.ID))
	require.NoError(t, runner.Run(t.Context(), cancelled.ID))
	finished, err := ing.Store.StorageOperation(t.Context(), cancelled.ID)
	require.NoError(t, err)
	assert.Equal(t, store.StorageOperationCancelled, finished.State)
	assert.Zero(t, finished.CompletedObjects)
}

func TestPhotoImportCaptureIdentityExtractorPaths(t *testing.T) {
	t.Parallel()
	ing := newTestIngester(t)
	root := t.TempDir()
	path := filepath.Join(root, "IMG_0001.JPG")
	require.NoError(t, os.WriteFile(path, []byte("shot-1"), 0o600))

	readerCalls, blobCalls := 0, 0
	shot1ID := photostore.PhotoCaptureIdentity{
		CaptureSortKey: "2025-01-10T09:00:00.000000000",
		CameraMake:     "canon",
		CameraModel:    "canon eos r5",
	}
	shot2ID := photostore.PhotoCaptureIdentity{
		CaptureSortKey: "2025-02-15T14:30:00.000000000",
		CameraMake:     "canon",
		CameraModel:    "canon eos r5",
	}
	incomingID := shot1ID
	var blobErr error
	opts := PhotoImportOptions{
		CaptureIdentity: PhotoCaptureIdentityExtractor{
			Fingerprint: strings.Repeat("a", 64),
			FromReader: func(_ context.Context, _ io.ReaderAt, _ int64) (photostore.PhotoCaptureIdentity, error) {
				readerCalls++
				return incomingID, nil
			},
			FromBlob: func(_ context.Context, _ photostore.SourceMetadataTarget) (photostore.PhotoCaptureIdentity, error) {
				blobCalls++
				if blobErr != nil {
					return photostore.PhotoCaptureIdentity{}, blobErr
				}
				return shot1ID, nil
			},
		},
	}

	// Brand-new import and unchanged rerun do not invoke capture-identity extraction.
	first, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), first.Receipt.Added)
	assert.Zero(t, readerCalls)
	assert.Zero(t, blobCalls)

	rerun, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), rerun.Receipt.Skipped)
	assert.Zero(t, readerCalls)
	assert.Zero(t, blobCalls)
	firstNode := nodeByName(t, ing, "/photos/IMG_0001.JPG")

	// Changed bytes with matching capture identity become a new version of the existing photo.
	require.NoError(t, os.WriteFile(path, []byte("shot-1-edited"), 0o600))
	edited, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), edited.Receipt.Added)
	assert.Equal(t, 1, readerCalls)
	assert.Equal(t, 1, blobCalls)
	editedNode := nodeByName(t, ing, "/photos/IMG_0001.JPG")
	assert.Equal(t, firstNode.ID, editedNode.ID)
	assert.NotEqual(t, firstNode.BlobHash, editedNode.BlobHash)

	// If the current photo cannot be read, even bytes from its own history add a new photo instead of overwriting it.
	blobErr = errors.New("prior blob temporarily offline")
	require.NoError(t, os.WriteFile(path, []byte("shot-1"), 0o600))
	offline, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), offline.Receipt.Added)
	assert.Equal(t, editedNode.BlobHash, nodeByName(t, ing, "/photos/IMG_0001.JPG").BlobHash)
	offlineNode := nodeByName(t, ing, "/photos/IMG_0001 (2).JPG")
	assert.NotEqual(t, firstNode.ID, offlineNode.ID)

	// Changed bytes with a different capture time add another distinct photo.
	blobErr = nil
	incomingID = shot2ID
	require.NoError(t, os.WriteFile(path, []byte("shot-2"), 0o600))
	reused, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), reused.Receipt.Added)
	reusedNode := nodeByName(t, ing, "/photos/IMG_0001 (3).JPG")
	assert.NotEqual(t, firstNode.ID, reusedNode.ID)
	assert.NotEqual(t, offlineNode.ID, reusedNode.ID)

	// Truncating the source file while capture identity is being read reports ErrSourceChanged (not Failed).
	require.NoError(t, os.WriteFile(path, []byte("shot-3-before-truncate"), 0o600))
	truncateOpts := opts
	truncateOpts.CaptureIdentity.FromReader = func(_ context.Context, _ io.ReaderAt, _ int64) (photostore.PhotoCaptureIdentity, error) {
		require.NoError(t, os.Truncate(path, 2))
		return photostore.PhotoCaptureIdentity{}, io.ErrUnexpectedEOF
	}
	changed, err := ing.ImportPhotoDirectory(t.Context(), root, "/photos", truncateOpts)
	require.NoError(t, err)
	assert.Empty(t, changed.Errors)
	assert.Zero(t, changed.Receipt.Failed)
	assert.Equal(t, int64(1), changed.Receipt.Changed)
}
