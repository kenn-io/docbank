package mediatranscript

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// SubRipContractV1 identifies the strict SubRip grammar accepted by ParseSubRip.
	SubRipContractV1 = "subrip/v1"

	// MaxSubRipBytes bounds one caption file before parsing.
	MaxSubRipBytes = 16 << 20
)

// subRipError names what is wrong with a caption file without quoting it.
func subRipError(format string, args ...any) error {
	return fmt.Errorf("invalid SubRip caption file: "+format, args...)
}

// ParseSubRip maps one exact SubRip caption file to a supplied timed
// transcript. It never infers language, speakers, or timing.
func ParseSubRip(raw []byte, provider, language string) (ArtifactV1, error) {
	return parseSubRipWithLimit(raw, provider, language, maxSegments)
}

func parseSubRipWithLimit(raw []byte, provider, language string, segmentLimit int) (ArtifactV1, error) {
	if len(raw) > MaxSubRipBytes {
		return ArtifactV1{}, subRipError("larger than 16 MiB")
	}
	// UTF-16 is full of NUL bytes and may also be invalid UTF-8.
	if !utf8.Valid(raw) || bytes.Contains(raw, []byte{0}) {
		return ArtifactV1{}, subRipError("not UTF-8 text; save it as UTF-8 and import it again")
	}
	text := string(raw)
	text = strings.TrimPrefix(text, "\ufeff")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if strings.ContainsRune(text, '\r') {
		return ArtifactV1{}, subRipError("lines must end with LF or CRLF")
	}

	lines := strings.Split(text, "\n")
	start := 0
	for start < len(lines) && isSubRipBlank(lines[start]) {
		start++
	}
	end := len(lines)
	for end > start && isSubRipBlank(lines[end-1]) {
		end--
	}
	if start == end {
		return ArtifactV1{}, subRipError("no captions")
	}

	segments := make([]Segment, 0, min(end-start, 256))
	var previousStart int64
	for position := start; position < end; {
		blockStart := position
		for position < end && !isSubRipBlank(lines[position]) {
			position++
		}
		block := lines[blockStart:position]
		segment, err := parseSubRipBlock(block, len(segments), previousStart)
		if err != nil {
			return ArtifactV1{}, subRipError("caption %d %w", len(segments)+1, err)
		}
		previousStart = segment.StartMS
		segments = append(segments, segment)
		if len(segments) > segmentLimit {
			return ArtifactV1{}, subRipError("more than %d captions", segmentLimit)
		}
		for position < end && isSubRipBlank(lines[position]) {
			position++
		}
	}

	artifact := ArtifactV1{
		ContractVersion: contractV1,
		Origin:          "supplied",
		Provider:        provider,
		Language:        language,
		Segments:        segments,
	}
	if _, _, err := Marshal(artifact); err != nil {
		return ArtifactV1{}, subRipError("%w", err)
	}
	return artifact, nil
}

// parseSubRipBlock completes the sentence "caption N ..." in its errors.
func parseSubRipBlock(lines []string, order int, previousStart int64) (Segment, error) {
	if !validSubRipIndex(lines[0]) {
		return Segment{}, errors.New("must start with a line holding its number")
	}
	var startMS, endMS int64
	ok := len(lines) > 1
	if ok {
		startMS, endMS, ok = parseSubRipTiming(lines[1])
	}
	if !ok {
		return Segment{}, errors.New("needs a timing line like 00:00:01,000 --> 00:00:02,000")
	}
	if endMS <= startMS {
		return Segment{}, errors.New("must end after it starts")
	}
	if startMS < previousStart {
		return Segment{}, errors.New("starts before the caption above it")
	}
	text := strings.Join(lines[2:], "\n")
	if strings.TrimSpace(text) == "" {
		return Segment{}, errors.New("has no text")
	}
	return Segment{EndMS: endMS, Order: order, StartMS: startMS, Text: text}, nil
}

func validSubRipIndex(value string) bool {
	if len(value) == 0 || len(value) > 9 {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	index, err := strconv.ParseUint(value, 10, 64)
	return err == nil && index > 0
}

func parseSubRipTiming(value string) (int64, int64, bool) {
	value = strings.TrimRight(value, " \t")
	if len(value) != 29 {
		return 0, 0, false
	}
	if value[12:17] != " --> " || value[2] != ':' || value[5] != ':' || value[8] != ',' ||
		value[19] != ':' || value[22] != ':' || value[25] != ',' {
		return 0, 0, false
	}
	start, ok := parseSubRipClock(value[:12])
	if !ok {
		return 0, 0, false
	}
	end, ok := parseSubRipClock(value[17:])
	return start, end, ok
}

func parseSubRipClock(value string) (int64, bool) {
	if len(value) != 12 || value[2] != ':' || value[5] != ':' || value[8] != ',' {
		return 0, false
	}
	parts := [4]string{value[:2], value[3:5], value[6:8], value[9:]}
	values := [4]int64{}
	for index, part := range parts {
		for _, char := range part {
			if char < '0' || char > '9' {
				return 0, false
			}
		}
		parsed, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return 0, false
		}
		values[index] = parsed
	}
	if values[0] > 23 || values[1] > 59 || values[2] > 59 || values[3] > 999 {
		return 0, false
	}
	return ((values[0]*60+values[1])*60+values[2])*1000 + values[3], true
}

func isSubRipBlank(value string) bool {
	return strings.Trim(value, " \t") == ""
}
