package processing

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/emailmime"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/query"
)

var (
	calendarComponentDate = regexp.MustCompile(`^calendar\.event\.e[0-9]{6}\.(start|end)(?:\.raw)?$`)
	metadataOffset        = regexp.MustCompile(`^[+-](0[0-9]|1[0-4]):[0-5][0-9]$`)
	emailDate             = regexp.MustCompile(`^(?:[A-Za-z]{3},\s*)?([0-9]{1,2})\s+([A-Za-z]{3})\s+([0-9]{2}|[0-9]{4})\s+([0-9]{2}):([0-9]{2})(?::([0-9]{2})(\.[0-9]{1,9})?)?(?:\s+([+-][0-9]{4}|[A-Za-z]{1,10}))?(?:\s*\([^\r\n]*\))?$`)
)

func metadataDateEvent(field document.SourceMetadataFieldV1) (document.DocumentEventV1, error) {
	var stamp document.SourceMetadataTimestampV1
	switch {
	case field.Value.Kind == document.SourceMetadataTimestamp && field.Value.Timestamp != nil:
		stamp = *field.Value.Timestamp
	case field.Value.Kind == document.SourceMetadataString && field.Value.String != nil && strings.HasSuffix(field.Key, ".raw"):
		stamp.Raw = *field.Value.String
	default:
		return document.DocumentEventV1{}, errors.New("date field has no retained timestamp")
	}
	if field.Key == "email.sent" || field.Key == "email.sent.raw" {
		event, ok := rawEmailDateEvent(stamp.Raw)
		if !ok {
			return document.DocumentEventV1{}, errors.New("unsupported raw email date")
		}
		event.RawValue = stamp.Raw
		return event, nil
	}
	if strings.HasPrefix(field.Key, "calendar.") && strings.HasSuffix(field.Key, ".raw") {
		var ok bool
		stamp, ok = parseSourceTimestamp(stamp.Raw)
		if !ok {
			return document.DocumentEventV1{}, errors.New("unsupported raw calendar date")
		}
	}
	event, err := metadataTimestampEvent(stamp)
	if err != nil {
		return document.DocumentEventV1{}, err
	}
	event.RawValue = stamp.Raw
	if strings.HasPrefix(field.Key, "calendar.") {
		for _, parameter := range strings.Split(field.SourceField, ";")[1:] {
			name, value, found := strings.Cut(parameter, "=")
			if found && strings.EqualFold(name, "TZID") && value != "" {
				event.TimezoneKind = "named"
				event.ZoneText = strings.Trim(value, `"`)
				event.OffsetSeconds = nil
				event.UTCKey = ""
				event.AxisKey, err = document.EventAxisKey(event.DateValue, event.Precision, event.TimezoneKind, nil)
				loc, loadErr := query.LoadZone(event.ZoneText)
				if loadErr == nil && event.Precision != "date" && event.Precision != "month" && event.Precision != "year" {
					instant, resolveErr := document.EventLocalInstant(event.DateValue, event.Precision, loc)
					if resolveErr != nil {
						return document.DocumentEventV1{}, resolveErr
					}
					// A gap has no offset that reproduces its written wall clock.
					wall, parseErr := time.Parse("2006-01-02T15:04:05.999999999", event.DateValue)
					if parseErr != nil {
						wall, parseErr = time.Parse("2006-01-02T15:04", event.DateValue)
					}
					if parseErr != nil {
						wall, parseErr = time.Parse("2006-01-02T15", event.DateValue)
					}
					local := instant.In(loc)
					if parseErr == nil && local.Year() == wall.Year() && local.YearDay() == wall.YearDay() && local.Hour() == wall.Hour() && local.Minute() == wall.Minute() && local.Second() == wall.Second() {
						_, offset := local.Zone()
						event.TimezoneKind, event.OffsetSeconds = "offset", &offset
						event.UTCKey, _, err = document.EventUTCKey(event.DateValue, event.Precision, event.TimezoneKind, event.OffsetSeconds)
						if err == nil {
							event.AxisKey, err = document.EventAxisKey(event.DateValue, event.Precision, event.TimezoneKind, event.OffsetSeconds)
						}
					}
				}
				break
			}
		}
	}
	return event, err
}

func metadataTimestampEvent(stamp document.SourceMetadataTimestampV1) (document.DocumentEventV1, error) {
	precision := document.EventPrecision(stamp.Precision)
	dateValue := stamp.Normalized
	zone := document.EventTimezoneKind(stamp.Timezone)
	var zoneText string
	var offsetSeconds *int
	switch stamp.Timezone {
	case document.SourceMetadataTimezoneOmitted:
	case document.SourceMetadataTimezoneUTC:
		if !strings.HasSuffix(dateValue, "Z") {
			return document.DocumentEventV1{}, errors.New("UTC timestamp has no Z suffix")
		}
		dateValue = strings.TrimSuffix(dateValue, "Z")
		zoneText = "Z"
	case document.SourceMetadataTimezoneOffset:
		if !metadataOffset.MatchString(stamp.Offset) || !strings.HasSuffix(dateValue, stamp.Offset) {
			return document.DocumentEventV1{}, errors.New("timestamp has an invalid offset")
		}
		dateValue = strings.TrimSuffix(dateValue, stamp.Offset)
		zoneText = stamp.Offset
		seconds, err := offsetTokenSeconds(stamp.Offset)
		if err != nil {
			return document.DocumentEventV1{}, err
		}
		offsetSeconds = &seconds
	default:
		return document.DocumentEventV1{}, errors.New("timestamp has an invalid timezone kind")
	}
	if dateValue == "" {
		return document.DocumentEventV1{}, errors.New("timestamp normalization is empty")
	}
	event := document.DocumentEventV1{
		Actors: []document.DocumentEventActorV1{}, DateValue: dateValue,
		Precision: precision, TimezoneKind: zone, ZoneText: zoneText,
		OffsetSeconds: offsetSeconds,
	}
	axis, err := document.EventAxisKey(dateValue, precision, zone, offsetSeconds)
	if err != nil {
		return document.DocumentEventV1{}, err
	}
	utc, _, err := document.EventUTCKey(dateValue, precision, zone, offsetSeconds)
	if err != nil {
		return document.DocumentEventV1{}, err
	}
	event.AxisKey = axis
	event.UTCKey = utc
	if precision == "fraction" {
		event.FractionDigits = len(dateValue) - strings.LastIndexByte(dateValue, '.') - 1
	}
	return event, nil
}

func rawEmailDateEvent(raw string) (document.DocumentEventV1, bool) {
	match := emailDate.FindStringSubmatch(strings.TrimSpace(raw))
	if match == nil {
		return document.DocumentEventV1{}, false
	}
	decoded := emailmime.InterpretDate(raw)
	legacy := len(match[3]) == 2 || match[7] != "" || strings.HasSuffix(strings.TrimSpace(raw), ")")
	if decoded.State != document.EmailDateParsed && !legacy {
		return document.DocumentEventV1{}, false
	}
	monthTime, err := time.Parse("Jan", canonicalRFCMonth(match[2]))
	if err != nil {
		return document.DocumentEventV1{}, false
	}
	day, _ := strconv.Atoi(match[1])
	year, _ := strconv.Atoi(match[3])
	if len(match[3]) == 2 {
		// RFC 5322 section 4.3 uses 1950–2049 for two-digit years.
		if year < 50 {
			year += 2000
		} else {
			year += 1900
		}
	}
	hour, _ := strconv.Atoi(match[4])
	minute, _ := strconv.Atoi(match[5])
	second := 0
	if match[6] != "" {
		second, _ = strconv.Atoi(match[6])
	}
	calendar := time.Date(year, monthTime.Month(), day, hour, minute, second, 0, time.UTC)
	if year < 1 || year > 9999 || calendar.Year() != year || calendar.Month() != monthTime.Month() ||
		calendar.Day() != day || calendar.Hour() != hour || calendar.Minute() != minute || calendar.Second() != second {
		return document.DocumentEventV1{}, false
	}
	if decoded.State != document.EmailDateParsed {
		// Normalize only previously accepted legacy syntax before applying the
		// decoder's calendar and timezone validation.
		normalized := calendar.Format("02 Jan 2006 15:04:05")
		trimmed := strings.TrimSpace(raw)
		if len(trimmed) >= 4 && trimmed[3] == ',' {
			normalized = trimmed[:4] + " " + normalized
		}
		if match[8] != "" {
			normalized += " " + match[8]
		}
		decoded = emailmime.InterpretDate(normalized)
		if decoded.State != document.EmailDateParsed {
			return document.DocumentEventV1{}, false
		}
	}
	base := fmt.Sprintf("%04d-%02d-%02dT%02d:%02d", year, int(monthTime.Month()), day, hour, minute)
	precision := document.EventPrecision("minute")
	if match[6] != "" {
		base += fmt.Sprintf(":%02d", second)
		precision = "second"
	}
	if match[7] != "" {
		base += match[7]
		precision = "fraction"
	}
	zoneToken := match[8]
	zone := document.EventTimezoneKind("omitted")
	var zoneText string
	var offset *int
	if decoded.UTC != nil && zoneToken != "-0000" {
		instant, parseErr := time.Parse(time.RFC3339, *decoded.UTC)
		if parseErr != nil {
			return document.DocumentEventV1{}, false
		}
		seconds := int(calendar.Sub(instant) / time.Second)
		zoneText = zoneToken
		if (strings.HasPrefix(zoneToken, "+") || strings.HasPrefix(zoneToken, "-")) &&
			(seconds < -18*60*60 || seconds > 18*60*60) {
			// The timeline contract treats out-of-range numeric offsets as
			// floating while preserving the source's written zone.
			zone = "invalid"
		} else if seconds == 0 && zoneToken == "+0000" {
			zone = "utc"
		} else {
			zone = "offset"
			offset = &seconds
		}
	} else if strings.HasPrefix(zoneToken, "+") || strings.HasPrefix(zoneToken, "-") {
		if zoneToken == "-0000" {
			zoneText = zoneToken
		} else {
			colon := zoneToken[:3] + ":" + zoneToken[3:]
			seconds, offsetErr := offsetTokenSeconds(colon)
			if offsetErr != nil {
				return document.DocumentEventV1{}, false
			}
			zone = "offset"
			zoneText = zoneToken
			offset = &seconds
		}
	} else if zoneToken != "" {
		zone = "named"
		zoneText = zoneToken
	}
	axis, err := document.EventAxisKey(base, precision, zone, offset)
	if err != nil {
		return document.DocumentEventV1{}, false
	}
	utc, _, err := document.EventUTCKey(base, precision, zone, offset)
	if err != nil {
		return document.DocumentEventV1{}, false
	}
	event := document.DocumentEventV1{
		Actors: []document.DocumentEventActorV1{}, AxisKey: axis, UTCKey: utc,
		DateValue: base, Precision: precision, TimezoneKind: zone,
		ZoneText: zoneText, OffsetSeconds: offset,
	}
	if precision == "fraction" {
		event.FractionDigits = len(match[7]) - 1
	}
	return event, true
}

func canonicalRFCMonth(value string) string {
	lower := strings.ToLower(value)
	if len(lower) != 3 {
		return value
	}
	return strings.ToUpper(lower[:1]) + lower[1:]
}

func rfc3339Event(value string) (document.DocumentEventV1, error) {
	if _, err := time.Parse(time.RFC3339Nano, value); err != nil {
		return document.DocumentEventV1{}, fmt.Errorf("parsing RFC3339 event time: %w", err)
	}
	precision := document.SourceMetadataPrecisionSecond
	if strings.IndexByte(value, '.') >= 0 {
		precision = document.SourceMetadataPrecisionFraction
	}
	stamp := document.SourceMetadataTimestampV1{
		Normalized: value, Raw: value, Precision: precision,
	}
	if strings.HasSuffix(value, "Z") {
		stamp.Timezone = document.SourceMetadataTimezoneUTC
	} else {
		stamp.Timezone = document.SourceMetadataTimezoneOffset
		stamp.Offset = value[len(value)-6:]
	}
	event, err := metadataTimestampEvent(stamp)
	if err != nil {
		// Retained authority accepts RFC3339 dates outside the index's civil range.
		return document.DocumentEventV1{}, errors.Join(peoplestore.ErrDocumentEventEvidenceUnavailable, err)
	}
	return event, nil
}

func offsetTokenSeconds(token string) (int, error) {
	if !metadataOffset.MatchString(token) {
		return 0, errors.New("timestamp has an invalid offset")
	}
	hours, _ := strconv.Atoi(token[1:3])
	minutes, _ := strconv.Atoi(token[4:6])
	seconds := hours*3600 + minutes*60
	if token[0] == '-' {
		seconds = -seconds
	}
	return seconds, nil
}
