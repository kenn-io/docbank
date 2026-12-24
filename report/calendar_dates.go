package report

import (
	"strings"
	"time"
)

func isCalendarStart(field RawDateField) bool {
	key := strings.TrimSuffix(field.Key, ".raw")
	return field.Namespace == "calendar" &&
		(key == "calendar.start" || strings.HasPrefix(key, "calendar.event.") && strings.HasSuffix(key, ".start"))
}

// calendarLocalTime reads a start or end that the calendar reader kept as raw
// text because it names a time zone. A zone this system does not know is
// reported as omitted, so the usual rules for a missing zone apply.
func calendarLocalTime(field RawDateField) (value, zone string, ok bool) {
	if field.Namespace != "calendar" || !strings.HasSuffix(field.Key, ".raw") {
		return "", "", false
	}
	zone = "omitted"
	for _, parameter := range strings.Split(field.SourceField, ";")[1:] {
		name, id, found := strings.Cut(parameter, "=")
		if id = strings.Trim(id, `"`); found && strings.EqualFold(name, "TZID") && validateTimezone(id) == nil {
			zone = id
		}
	}
	raw := strings.TrimSpace(field.Raw)
	if wall, err := time.Parse("20060102T150405", raw); err == nil {
		return wall.Format("2006-01-02T15:04:05"), zone, true
	}
	if date, err := time.Parse("20060102", raw); err == nil {
		return date.Format(time.DateOnly), zone, true
	}
	return "", "", false
}

// primaryCalendarStarts picks the one event start that dates each calendar file,
// so that a file holding many events does not ask for review. As for the
// document's primary date, a start with a known time zone comes first and then
// file order. A date without a time comes before a time without a zone.
func primaryCalendarStarts(fields []RawDateField) map[Identity]string {
	type start struct {
		key  string
		rank int
	}
	best := make(map[Identity]start)
	for _, field := range fields {
		if !isCalendarStart(field) {
			continue
		}
		value, zone := field.Normalized, field.Timezone
		if local, named, ok := calendarLocalTime(field); ok {
			value, zone = local, named
		}
		rank := 2
		switch {
		case value == "":
			continue
		case !strings.Contains(value, "T"):
			rank = 1
		case zone != "omitted":
			rank = 0
		}
		held, found := best[field.Document]
		if !found || rank < held.rank || rank == held.rank && field.Key < held.key {
			best[field.Document] = start{field.Key, rank}
		}
	}
	keys := make(map[Identity]string, len(best))
	for document, chosen := range best {
		keys[document] = chosen.key
	}
	return keys
}
