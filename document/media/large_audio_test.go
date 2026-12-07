package media_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/media/mediatest"
)

func TestInspectGeneratedAudioStreamingAndBounds(t *testing.T) {
	t.Parallel()
	const size int64 = 64 << 10
	const ceiling int64 = 4 << 30
	for _, test := range []struct {
		filename, mediaType string
		generate            func(int64) io.Reader
	}{
		{"synthetic.wav", "audio/wav", mediatest.SizedWAV},
		{"synthetic.m4a", "audio/mp4", mediatest.SizedM4A},
	} {
		t.Run(test.filename, func(t *testing.T) {
			t.Parallel()
			hash := sha256.New()
			_, err := io.Copy(hash, test.generate(size))
			require.NoError(t, err)
			policy := inspectionPolicy(mediatest.WAV(), test.filename, test.mediaType)
			policy.ExpectedBytes, policy.MaxSourceBytes = size, size
			policy.ExpectedSHA256 = hex.EncodeToString(hash.Sum(nil))
			policy.MaxDurationMS = 24 * 60 * 60 * 1000

			record, err := media.InspectCapability(t.Context(), test.generate(size), policy)
			require.NoError(t, err)
			require.True(t, record.Eligible, record.Reason)
			require.NoError(t, media.ValidateCapabilityRecord(record))
			require.Equal(t, size, record.SourceBytes)
			require.Equal(t, policy.ExpectedSHA256, record.SourceSHA256)

			for _, bounds := range [][2]int64{
				{size + 1, size},
				{size, size - 1},
				{ceiling + 1, ceiling + 1},
				{size, ceiling + 1},
			} {
				policy.ExpectedBytes, policy.MaxSourceBytes = bounds[0], bounds[1]
				_, err = media.InspectCapability(t.Context(), bytes.NewReader(nil), policy)
				require.ErrorContains(t, err, "source byte bounds")
			}
		})
	}
}

func BenchmarkInspectFourGiBGeneratedAudio(b *testing.B) {
	const size int64 = 4 << 30
	for _, test := range []struct {
		filename, mediaType string
		generate            func(int64) io.Reader
	}{
		{"synthetic.wav", "audio/wav", mediatest.SizedWAV},
		{"synthetic.m4a", "audio/mp4", mediatest.SizedM4A},
	} {
		b.Run(test.filename, func(b *testing.B) {
			hash := sha256.New()
			_, err := io.Copy(hash, test.generate(size))
			require.NoError(b, err)
			policy := inspectionPolicy(mediatest.WAV(), test.filename, test.mediaType)
			policy.ExpectedBytes, policy.MaxSourceBytes = size, size
			policy.ExpectedSHA256 = hex.EncodeToString(hash.Sum(nil))
			policy.MaxDurationMS = 24 * 60 * 60 * 1000
			previous := debug.SetMemoryLimit(64 << 20)
			defer debug.SetMemoryLimit(previous)
			b.SetBytes(size)
			b.ReportAllocs()
			for b.Loop() {
				record, err := media.InspectCapability(b.Context(), test.generate(size), policy)
				require.NoError(b, err)
				require.True(b, record.Eligible, record.Reason)
				require.Equal(b, size, record.SourceBytes)
				require.Equal(b, policy.ExpectedSHA256, record.SourceSHA256)
			}
		})
	}
}

func TestAudioCeilingCoversOnlyStreamingInspectors(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		filename, mediaType string
		want                int64
	}{
		{"call.wav", "application/octet-stream", 4 << 30},
		{"CALL.MP3", "application/octet-stream", 4 << 30},
		{"recording", "audio/mpeg", 4 << 30},
		{"recording", "audio/x-wav; rate=8000", 4 << 30},
		{"call.m4a", "audio/mp4", 4 << 30},
		{"recording", "audio/x-m4a", 4 << 30},
		{"image.png", "image/png", 1 << 30},
		{"video.mp4", "video/mp4", 1 << 30},
	} {
		require.Equal(t, test.want, media.InspectionSourceByteCeiling(test.filename, test.mediaType),
			"%s %s", test.filename, test.mediaType)
	}
}

func TestAudioFourGiBPolicyKeepsDocumentBounds(t *testing.T) {
	t.Parallel()
	raw := mediatest.WAV()
	policy := inspectionPolicy(raw, "source.wav", "audio/wav")
	policy.MaxSourceBytes = 4 << 30
	policy.MaxDurationMS = 24 * 60 * 60 * 1000
	record, err := media.InspectCapability(t.Context(), bytes.NewReader(raw), policy)
	require.NoError(t, err)
	require.True(t, record.Eligible)
	policy.Filename, policy.DeclaredMediaType = "source.txt", "text/plain"
	_, err = media.InspectCapability(t.Context(), bytes.NewReader(raw), policy)
	require.ErrorContains(t, err, "source byte bounds")
}

func TestInspectMP4AudioTrackStreaming(t *testing.T) {
	t.Parallel()
	const size int64 = 64 << 10
	hash := sha256.New()
	_, err := io.Copy(hash, mediatest.SizedMP4Video(size))
	require.NoError(t, err)
	policy := inspectionPolicy(mediatest.WAV(), "phone.mp4", "video/mp4")
	policy.ExpectedBytes, policy.MaxSourceBytes = size, size
	policy.ExpectedSHA256 = hex.EncodeToString(hash.Sum(nil))
	policy.MaxDurationMS, policy.VideoAudioTrack = 300000, true
	record, err := media.InspectCapability(t.Context(), mediatest.SizedMP4Video(size), policy)
	require.NoError(t, err)
	require.True(t, record.Eligible, record.Reason)
	require.Equal(t, "video", record.MediaFamily)
	require.Equal(t, size, record.SourceBytes)
	policy.VideoAudioTrack = false
	record, err = media.InspectCapability(t.Context(), mediatest.SizedMP4Video(size), policy)
	require.NoError(t, err)
	require.False(t, record.Eligible, "visual inspection retains its own bounds")
}

func BenchmarkInspectMP4AudioTrack(b *testing.B) {
	const size int64 = 64 << 20
	hash := sha256.New()
	_, err := io.Copy(hash, mediatest.SizedMP4Video(size))
	require.NoError(b, err)
	policy := inspectionPolicy(mediatest.WAV(), "phone.mp4", "video/mp4")
	policy.ExpectedBytes, policy.MaxSourceBytes = size, size
	policy.ExpectedSHA256 = hex.EncodeToString(hash.Sum(nil))
	policy.MaxDurationMS, policy.VideoAudioTrack = 300000, true
	previous := debug.SetMemoryLimit(64 << 20)
	defer debug.SetMemoryLimit(previous)
	b.SetBytes(size)
	b.ReportAllocs()
	for b.Loop() {
		record, err := media.InspectCapability(b.Context(), mediatest.SizedMP4Video(size), policy)
		require.NoError(b, err)
		require.True(b, record.Eligible, record.Reason)
		require.Equal(b, size, record.SourceBytes)
	}
}

func TestInspectQuickTimeAudioTrackStreaming(t *testing.T) {
	t.Parallel()
	const size int64 = 64 << 10
	hash := sha256.New()
	_, err := io.Copy(hash, mediatest.SizedMOV(size))
	require.NoError(t, err)
	policy := inspectionPolicy(mediatest.H264AACMOV(), "phone.mov", "video/quicktime")
	policy.ExpectedBytes, policy.MaxSourceBytes = size, size
	policy.ExpectedSHA256 = hex.EncodeToString(hash.Sum(nil))
	policy.MaxDurationMS, policy.QuickTimeAudioTrack = 24*60*60*1000, true
	record, err := media.InspectCapability(t.Context(), mediatest.SizedMOV(size), policy)
	require.NoError(t, err)
	require.True(t, record.Eligible, record.Reason)
	require.Equal(t, "video/quicktime", record.MediaType)
	require.Equal(t, size, record.SourceBytes)
}

func BenchmarkInspectQuickTimeAudioTrack(b *testing.B) {
	const size int64 = 48 << 20
	hash := sha256.New()
	_, err := io.Copy(hash, mediatest.SizedMOV(size))
	require.NoError(b, err)
	policy := inspectionPolicy(mediatest.H264AACMOV(), "phone.mov", "video/quicktime")
	policy.ExpectedBytes, policy.MaxSourceBytes = size, size
	policy.ExpectedSHA256 = hex.EncodeToString(hash.Sum(nil))
	policy.MaxDurationMS, policy.QuickTimeAudioTrack = 24*60*60*1000, true
	previous := debug.SetMemoryLimit(64 << 20)
	defer debug.SetMemoryLimit(previous)
	b.SetBytes(size)
	b.ReportAllocs()
	for b.Loop() {
		record, err := media.InspectCapability(b.Context(), mediatest.SizedMOV(size), policy)
		require.NoError(b, err)
		require.True(b, record.Eligible, record.Reason)
		require.Equal(b, size, record.SourceBytes)
	}
}
