package ingest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestTakeoutDateFiles(t *testing.T) {
	t.Parallel()
	long := "a-very-long-picture-name-from-a-chat-application.jpg"
	full := strings.Repeat("b", 42) + ".jpg" // as long as Takeout keeps
	composed, decomposed := strings.Repeat("\u00e9", 10), strings.Repeat("e\u0301", 10)
	for _, tc := range []struct {
		name          string
		photos, jsons []string
		want          map[string][]string
	}{
		{"shortened suffix", []string{"d/a.jpg"}, []string{"d/a.jpg.supplemental-me.json"},
			map[string][]string{"d/a.jpg": {"d/a.jpg.supplemental-me.json"}}},
		{"long name cut at 46 characters", []string{"d/" + long}, []string{"d/" + long[:46] + ".json"},
			map[string][]string{"d/" + long: {"d/" + long[:46] + ".json"}}},
		{"accented names", []string{"d/caf\u00e9.jpg"}, []string{"d/cafe\u0301.jpg.json"},
			map[string][]string{"d/caf\u00e9.jpg": {"d/cafe\u0301.jpg.json"}}},
		{"number after the extension", []string{"d/a(1).jpg"}, []string{"d/a.jpg(1).json"},
			map[string][]string{"d/a(1).jpg": {"d/a.jpg(1).json"}}},
		{"number after the suffix", []string{"d/a(1).jpg", "d/a.jpg"},
			[]string{"d/a.jpg.supplemental-metadata(1).json", "d/a.jpg.supplemental-metadata.json"},
			map[string][]string{
				"d/a(1).jpg": {"d/a.jpg.supplemental-metadata(1).json"},
				"d/a.jpg":    {"d/a.jpg.supplemental-metadata.json"},
			}},
		{"a picture really named with a number", []string{"d/photo (1).jpg"}, []string{"d/photo (1).jpg.json"},
			map[string][]string{"d/photo (1).jpg": {"d/photo (1).jpg.json"}}},
		{"another folder", []string{"d/a.jpg"}, []string{"e/a.jpg.json", "d/metadata.json"}, map[string][]string{}},
		{"two pictures sharing a shortened name", []string{"d/" + long, "d/" + long[:46] + "-second.jpg"},
			[]string{"d/" + long[:46] + ".json"}, map[string][]string{}},
		{"whole name wins", []string{"d/" + long},
			[]string{"d/" + long[:46] + ".json", "d/" + long + ".json"},
			map[string][]string{"d/" + long: {"d/" + long + ".json", "d/" + long[:46] + ".json"}}},
		{"a whole name that another picture's shortened name fits", []string{"d/" + full, "d/" + full + "-copy.jpg"},
			[]string{"d/" + full + ".json"}, map[string][]string{}},
		{"folders differing only in Unicode form", []string{"caf\u00e9/a.jpg", "cafe\u0301/a.jpg"},
			[]string{"cafe\u0301/a.jpg.json"}, map[string][]string{"cafe\u0301/a.jpg": {"cafe\u0301/a.jpg.json"}}},
		{"an edited copy's own file comes first", []string{"d/a-edited.jpg", "d/a.jpg"},
			[]string{"d/a-edited.jpg.json", "d/a.jpg.json"}, map[string][]string{
				"d/a.jpg":        {"d/a.jpg.json"},
				"d/a-edited.jpg": {"d/a-edited.jpg.json", "d/a.jpg.json"},
			}},
		{"numbered edited copy", []string{"d/a(1).jpg", "d/a-edited(1).jpg"}, []string{"d/a.jpg(1).json"},
			map[string][]string{"d/a(1).jpg": {"d/a.jpg(1).json"}, "d/a-edited(1).jpg": {"d/a.jpg(1).json"}}},
		{"a shortened name shared with an edited copy",
			[]string{"d/" + long, "d/" + strings.TrimSuffix(long, ".jpg") + "-edited.jpg"},
			[]string{"d/" + long[:46] + ".json"}, map[string][]string{
				"d/" + long: {"d/" + long[:46] + ".json"},
				"d/" + strings.TrimSuffix(long, ".jpg") + "-edited.jpg": {"d/" + long[:46] + ".json"},
			}},
		{"an edit of an edited copy, listed before it", []string{"d/a-edited-edited.jpg", "d/a-edited.jpg", "d/a.jpg"},
			[]string{"d/a.jpg.json"}, map[string][]string{
				"d/a.jpg":               {"d/a.jpg.json"},
				"d/a-edited.jpg":        {"d/a.jpg.json"},
				"d/a-edited-edited.jpg": {"d/a.jpg.json"},
			}},
		{"an edit of an edit whose parent's name has more bytes",
			[]string{"d/" + composed + "-edited-edited.jpg", "d/" + decomposed + "-edited.jpg", "d/" + composed + ".jpg"},
			[]string{"d/" + composed + ".jpg.json"}, map[string][]string{
				"d/" + composed + ".jpg":               {"d/" + composed + ".jpg.json"},
				"d/" + decomposed + "-edited.jpg":      {"d/" + composed + ".jpg.json"},
				"d/" + composed + "-edited-edited.jpg": {"d/" + composed + ".jpg.json"},
			}},
		{"an edited copy without its original", []string{"d/a-edited.jpg"}, []string{"d/a.jpg.json"}, map[string][]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, TakeoutDateFiles(tc.photos, tc.jsons))
		})
	}
}

func TestTakeoutCaptureTime(t *testing.T) {
	t.Parallel()
	for data, want := range map[string]string{
		`{"photoTakenTime":{"timestamp":"1436025600"}}`:   "2015-07-04T16:00:00Z",
		`{"photoTakenTime":{"timestamp":"-86400"}}`:       "1969-12-31T00:00:00Z",
		`{"photoTakenTime":{"timestamp":1436025600}}`:     "",
		`{"photoTakenTime":{"timestamp":"999999999999"}}`: "",
		`{"title":"a.jpg"}`:                               "",
	} {
		assert.Equal(t, want, parseTakeout([]byte(data)).CaptureTime, data)
	}
}

func TestTakeoutDescription(t *testing.T) {
	t.Parallel()
	const date = `"photoTakenTime":{"timestamp":"1436025600"}`
	for description, want := range map[string]string{
		`" Grandma's 80th\nbirthday "`: "Grandma's 80th\nbirthday",
		`""`:                           "",
		`"a\u0001"`:                    "",
		`42`:                           "",
		`"` + strings.Repeat("a", vaultrecord.MaxPhotoAuthoredTextBytes+1) + `"`: "",
	} {
		info := parseTakeout([]byte(`{"description":` + description + `,` + date + `}`))
		assert.Equal(t, want, info.Description)
		assert.Equal(t, "2015-07-04T16:00:00Z", info.CaptureTime, "an unusable description keeps the date")
	}
}
