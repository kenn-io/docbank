package ingest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTakeoutDateFiles(t *testing.T) {
	t.Parallel()
	long := "a-very-long-picture-name-from-a-chat-application.jpg"
	for _, tc := range []struct {
		name          string
		photos, jsons []string
		want          map[string]string
	}{
		{"plain", []string{"d/a.jpg"}, []string{"d/a.jpg.json"}, map[string]string{"d/a.jpg": "d/a.jpg.json"}},
		{"full suffix", []string{"d/a.jpg"}, []string{"d/a.jpg.supplemental-metadata.json"},
			map[string]string{"d/a.jpg": "d/a.jpg.supplemental-metadata.json"}},
		{"shortened suffix", []string{"d/a.jpg"}, []string{"d/a.jpg.supplemental-me.json"},
			map[string]string{"d/a.jpg": "d/a.jpg.supplemental-me.json"}},
		{"long name cut at 46 characters", []string{"d/" + long}, []string{"d/" + long[:46] + ".json"},
			map[string]string{"d/" + long: "d/" + long[:46] + ".json"}},
		{"accented names", []string{"d/caf\u00e9.jpg"}, []string{"d/cafe\u0301.jpg.json"},
			map[string]string{"d/caf\u00e9.jpg": "d/cafe\u0301.jpg.json"}},
		{"number after the extension", []string{"d/a(1).jpg"}, []string{"d/a.jpg(1).json"},
			map[string]string{"d/a(1).jpg": "d/a.jpg(1).json"}},
		{"number after the suffix", []string{"d/a(1).jpg", "d/a.jpg"},
			[]string{"d/a.jpg.supplemental-metadata(1).json", "d/a.jpg.supplemental-metadata.json"},
			map[string]string{
				"d/a(1).jpg": "d/a.jpg.supplemental-metadata(1).json",
				"d/a.jpg":    "d/a.jpg.supplemental-metadata.json",
			}},
		{"a picture really named with a number", []string{"d/photo (1).jpg"}, []string{"d/photo (1).jpg.json"},
			map[string]string{"d/photo (1).jpg": "d/photo (1).jpg.json"}},
		{"another folder", []string{"d/a.jpg"}, []string{"e/a.jpg.json", "d/metadata.json"}, map[string]string{}},
		{"two pictures sharing a shortened name", []string{"d/" + long, "d/" + long[:46] + "-second.jpg"},
			[]string{"d/" + long[:46] + ".json"}, map[string]string{}},
		{"whole name wins", []string{"d/" + long},
			[]string{"d/" + long[:46] + ".json", "d/" + long + ".json"},
			map[string]string{"d/" + long: "d/" + long + ".json"}},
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
		`{"photoTakenTime":{"timestamp":"soon"}}`:         "",
		`{"photoTakenTime":{"timestamp":1436025600}}`:     "",
		`{"photoTakenTime":{"timestamp":"999999999999"}}`: "",
		`{"title":"a.jpg"}`:                               "",
		`not json`:                                        "",
	} {
		assert.Equal(t, want, TakeoutCaptureTime([]byte(data)), data)
	}
}
