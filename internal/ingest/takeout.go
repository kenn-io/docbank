package ingest

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"

	"go.kenn.io/docbank/internal/blob"
)

// TakeoutDateLimit bounds a Takeout date file, which is read whole into memory.
const TakeoutDateLimit = 1 << 20

const (
	takeoutSuffix = "supplemental-metadata"
	// Takeout cuts a longer picture name to this many characters before ".json".
	takeoutNameRunes = 46
)

var (
	takeoutNumberedName = regexp.MustCompile(`^(.*)(\(\d+\))(\.[^.]*)$`)
	takeoutNumber       = regexp.MustCompile(`\(\d+\)$`)
	// The two groups joined name the picture an edited copy came from.
	takeoutEditedName = regexp.MustCompile(`^(.*)-edited((?:\(\d+\))?\.[^./]*)$`)
)

type takeoutKey struct{ folder, name, number string }

// takeoutSplit splits a path into its folder, kept as is so that no two
// folders merge, and its name in NFC.
func takeoutSplit(file string) (string, string) {
	folder, name := path.Split(filepath.ToSlash(file))
	return folder, norm.NFC.String(name)
}

// TakeoutDateFiles maps each picture to the Google Takeout .json files in its
// folder that name it, the best first. A whole name wins over a shortened one,
// and a .json that fits two pictures is used for neither. An edited copy also
// gets its original's files, after its own.
func TakeoutDateFiles(photos, jsons []string) map[string][]string {
	whole, cut := map[takeoutKey][]string{}, map[takeoutKey][]string{}
	add := func(folder, name, number, photo string) {
		key := takeoutKey{folder, name, number}
		whole[key] = append(whole[key], photo)
		if runes := []rune(name); len(runes) > takeoutNameRunes {
			key.name = string(runes[:takeoutNameRunes])
			cut[key] = append(cut[key], photo)
		}
	}
	named := map[takeoutKey]string{}
	for _, photo := range photos {
		folder, name := takeoutSplit(photo)
		named[takeoutKey{folder: folder, name: name}] = photo
		add(folder, name, "", photo)
		// Takeout names the file for "name(n).ext" as "name.ext(n).json".
		if parts := takeoutNumberedName.FindStringSubmatch(name); parts != nil {
			add(folder, parts[1]+parts[3], parts[2], photo)
		}
	}
	originals := map[string]string{}
	for _, photo := range photos {
		folder, name := takeoutSplit(photo)
		if parts := takeoutEditedName.FindStringSubmatch(name); parts != nil {
			if original := named[takeoutKey{folder: folder, name: parts[1] + parts[2]}]; original != "" {
				originals[photo] = original
			}
		}
	}
	dates, wholeNames := map[string][]string{}, map[string]int{}
	for _, file := range slices.Sorted(slices.Values(jsons)) {
		folder, name := takeoutSplit(file)
		stem := name[:len(name)-len(path.Ext(name))]
		number := takeoutNumber.FindString(stem)
		stem = strings.TrimSuffix(stem, number)
		fits := slices.Clone(whole[takeoutKey{folder, stem, number}])
		if dot := strings.LastIndexByte(stem, '.'); dot >= 0 && strings.HasPrefix(takeoutSuffix, stem[dot+1:]) {
			fits = append(fits, whole[takeoutKey{folder, stem[:dot], number}]...)
		}
		exact := len(fits) > 0
		// Another picture's shortened name can be this whole name too.
		fits = append(fits, cut[takeoutKey{folder, stem, number}]...)
		// An edited copy takes its original's files below, so it doesn't compete.
		all := slices.Clone(fits)
		fits = slices.DeleteFunc(fits, func(photo string) bool { return slices.Contains(all, originals[photo]) })
		if len(fits) != 1 {
			continue
		}
		addTakeoutDateFile(dates, wholeNames, fits[0], file, exact)
	}
	// Shortest first, so an original is dated before an edited copy reads it.
	// Lengths are compared in NFC, as originals are matched.
	for _, photo := range slices.SortedFunc(slices.Values(photos), func(a, b string) int {
		return cmp.Compare(len(norm.NFC.String(a)), len(norm.NFC.String(b)))
	}) {
		if files := slices.Concat(dates[photo], dates[originals[photo]]); len(files) > 0 {
			dates[photo] = files
		}
	}
	return dates
}

// addTakeoutDateFile adds file to a picture's date files, keeping those with its
// whole name, counted in wholeNames, ahead of the rest.
func addTakeoutDateFile(dates map[string][]string, wholeNames map[string]int, photo, file string, exact bool) {
	at := len(dates[photo])
	if exact {
		at = wholeNames[photo]
		wholeNames[photo]++
	}
	dates[photo] = slices.Insert(dates[photo], at, file)
}

// takeoutCaptureTime returns photoTakenTime from a Takeout .json file as a UTC
// RFC 3339 time, or "" when it holds no usable one.
func takeoutCaptureTime(data []byte) string {
	var file struct {
		PhotoTakenTime struct {
			Timestamp string `json:"timestamp"`
		} `json:"photoTakenTime"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return ""
	}
	seconds, err := strconv.ParseInt(file.PhotoTakenTime.Timestamp, 10, 64)
	if err != nil {
		return ""
	}
	taken := time.Unix(seconds, 0).UTC()
	// The edge years have no four-digit form in every time zone.
	if taken.Year() <= 1 || taken.Year() >= 9999 {
		return ""
	}
	return taken.Format(time.RFC3339)
}

// ReadTakeoutUpload reads the date of an uploaded .json file, checking the
// bytes as PrepareUpload checks a stored member.
func ReadTakeoutUpload(r io.Reader, size int64, expectedHash string) (string, error) {
	data, err := io.ReadAll(&io.LimitedReader{R: r, N: size + 1})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	if err := checkUploadContent(int64(len(data)), size, hex.EncodeToString(digest[:]), expectedHash); err != nil {
		return "", err
	}
	return takeoutCaptureTime(data), nil
}

// keepTakeoutDate records the date of a .json file by its path. One with no
// date to give is left out, so it stays counted as skipped.
func keepTakeoutDate(dates map[string]string, file string) {
	if !strings.EqualFold(filepath.Ext(file), ".json") {
		return
	}
	if date := readTakeoutDate(file); date != "" {
		dates[file] = date
	}
}

// readTakeoutDate reads the date of a .json file. One that can't be read, or is
// past the limit, gives none.
func readTakeoutDate(file string) string {
	f, err := blob.OpenNoFollow(file)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, TakeoutDateLimit+1))
	if err != nil || len(data) > TakeoutDateLimit {
		return ""
	}
	return takeoutCaptureTime(data)
}
