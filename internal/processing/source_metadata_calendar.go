package processing

import (
	"fmt"
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/teambition/rrule-go"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/query"
)

const (
	calendarDateLayout  = "20060102"
	calendarLocalLayout = "20060102T150405"
	calendarUTCLayout   = "20060102T150405Z"

	maxCalendarRuleBytes = 1 << 10
	maxCalendarInterval  = 1000
	// A rule that can never match walks to year 9999, so after a few rules with
	// no match within ten years of their start, no more are expanded.
	maxCalendarCostlyRules = 4
	costlyCalendarRuleGap  = 10 * 366 * 24 * time.Hour
	// A rule whose repeats are all excluded stores nothing, so the field limit
	// does not bound how many such rules a file makes Docbank expand.
	maxCalendarRules = 1000
)

// calendarProperty is one content line: its name with parameters, and value.
type calendarProperty struct{ name, value string }

// calendarEvent is what a VEVENT says about repeating.
type calendarEvent struct {
	uid           string
	start, end    calendarProperty
	rules         []string
	excluded      []calendarProperty
	recurrenceID  calendarProperty
	extraDates    bool
	exceptionRule bool

	// startExcluded means the event's own start was removed or moved.
	startExcluded bool
	// repeats is the rule to expand, nil when there is none or it is left out.
	repeats        *rrule.ROption
	from           calendarTime
	excludedStarts map[int64]bool
	// sureUntil is the last clock time known to be inside the rule's UNTIL.
	sureUntil time.Time
}

func (e *calendarEvent) read(base, name, value string) {
	switch base {
	case "UID":
		e.uid = strings.TrimSpace(value)
	case "DTSTART":
		e.start = calendarProperty{name, strings.TrimSpace(value)}
	case "DTEND":
		e.end = calendarProperty{name, strings.TrimSpace(value)}
	case "RRULE":
		e.rules = append(e.rules, strings.ToUpper(strings.TrimSpace(value)))
	case "EXDATE":
		for item := range strings.SplitSeq(value, ",") {
			e.excluded = append(e.excluded, calendarProperty{name, strings.TrimSpace(item)})
		}
	case "RECURRENCE-ID":
		e.recurrenceID = calendarProperty{name, strings.TrimSpace(value)}
	case "RDATE":
		e.extraDates = true
	case "EXRULE":
		e.exceptionRule = true
	}
}

// calendarTime is a date or time as the clock of its own zone shows it. The wall
// clock is held in UTC, so that repeats step over it without daylight saving.
type calendarTime struct {
	wall         time.Time
	layout, zone string
}

func parseCalendarTime(property calendarProperty) (calendarTime, bool) {
	for _, layout := range []string{calendarDateLayout, calendarLocalLayout, calendarUTCLayout} {
		wall, err := time.Parse(layout, property.value)
		if err != nil {
			continue
		}
		value := calendarTime{wall: wall, layout: layout}
		if layout == calendarLocalLayout {
			value.zone = calendarParameter(property.name, "TZID")
		}
		return value, true
	}
	return calendarTime{}, false
}

func (t calendarTime) location() (*time.Location, bool) {
	if t.layout == calendarUTCLayout {
		return time.UTC, true
	}
	location, err := query.LoadZone(t.zone)
	return location, err == nil
}

// instant returns the moment this time names. It reports false for a date, and
// for a time whose zone is not known.
func (t calendarTime) instant() (time.Time, bool) {
	location, known := t.location()
	if t.layout == calendarDateLayout || !known {
		return time.Time{}, false
	}
	return wallClock(t.wall, location), true
}

// wallClock returns the time in location at which clocks show what t shows.
func wallClock(t time.Time, location *time.Location) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, location)
}

// in returns this instant on the wall clock of other. It reports false when the
// two cannot be compared without guessing at a zone.
func (t calendarTime) in(other calendarTime) (time.Time, bool) {
	if t.layout == other.layout && t.zone == other.zone {
		return t.wall, true
	}
	from, fromKnown := t.instant()
	to, toKnown := other.instant()
	if !fromKnown || !toKnown {
		return time.Time{}, false
	}
	return wallClock(from.In(to.Location()), time.UTC), true
}

// repeatEnd returns the wall clock of end for the repeat of start at wall. A
// repeat lasts exactly as long as its event (RFC 5545, section 3.8.5.3). It
// reports false when that needs a guess at a zone.
func repeatEnd(start, end calendarTime, wall time.Time) (time.Time, bool) {
	first, startKnown := start.instant()
	last, endKnown := end.instant()
	if !startKnown || !endKnown {
		return end.wall.Add(wall.Sub(start.wall)), start.layout == end.layout && start.zone == end.zone
	}
	repeat := wallClock(wall, first.Location())
	return wallClock(repeat.Add(last.Sub(first)).In(last.Location()), time.UTC), true
}

// planCalendarRepeats decides which events have repeats that can be worked out
// without guessing. It reports whether any repeats are left out.
func planCalendarRepeats(events []*calendarEvent, validComponents bool) (omitted bool) {
	overrides := map[string][]calendarProperty{}
	ranged := map[string]bool{}
	for _, event := range events {
		if event.uid == "" || event.recurrenceID.value == "" {
			continue
		}
		overrides[event.uid] = append(overrides[event.uid], event.recurrenceID)
		if calendarParameter(event.recurrenceID.name, "RANGE") != "" {
			ranged[event.uid] = true
		}
	}
	for _, event := range events {
		if len(event.rules) == 0 {
			omitted = omitted || event.extraDates
			continue
		}
		start, ok := parseCalendarTime(event.start)
		if !validComponents || !ok {
			omitted = true
			continue
		}
		excluded := map[int64]bool{}
		known := true
		for _, property := range slices.Concat(event.excluded, overrides[event.uid]) {
			value, parsed := parseCalendarTime(property)
			wall, sameClock := value.in(start)
			if !parsed || !sameClock {
				known = false
				continue
			}
			excluded[wall.Unix()] = true
		}
		event.startExcluded = excluded[start.wall.Unix()]
		omitted = omitted || event.extraDates
		if !known || ranged[event.uid] || event.exceptionRule || len(event.rules) > 1 ||
			!event.planRule(start) {
			omitted = true
			continue
		}
		event.excludedStarts = excluded
	}
	return omitted
}

// planRule reads a rule that ends and repeats at most daily.
func (e *calendarEvent) planRule(start calendarTime) bool {
	if len(e.rules[0]) > maxCalendarRuleBytes {
		return false
	}
	var until calendarProperty
	parts := []string{}
	for part := range strings.SplitSeq(e.rules[0], ";") {
		if value, found := strings.CutPrefix(part, "UNTIL="); found {
			until.value = value
		} else if part != "" {
			parts = append(parts, part)
		}
	}
	rule, err := rrule.StrToROption(strings.Join(parts, ";"))
	if err != nil || rule.Freq > rrule.DAILY || rule.Interval > maxCalendarInterval ||
		len(rule.Byhour)+len(rule.Byminute)+len(rule.Bysecond)+len(rule.Byweekno)+len(rule.Byeaster) > 0 ||
		rule.Count <= 0 && until.value == "" {
		return false
	}
	rule.Dtstart = start.wall
	e.from = start
	if until.value != "" {
		end, ok := parseCalendarTime(until)
		if !ok {
			return false
		}
		switch wall, sameClock := end.in(start); {
		case sameClock:
			e.sureUntil, rule.Until = wall, wall
		case end.layout == calendarDateLayout:
			// A date closes a timed series at the end of that day.
			wall = end.wall.Add(24*time.Hour - time.Second)
			e.sureUntil, rule.Until = wall, wall
		case start.layout == calendarDateLayout:
			wall = end.wall.Truncate(24 * time.Hour)
			e.sureUntil, rule.Until = wall, wall
		case end.layout == calendarUTCLayout:
			// The zone is unknown. Zones are 12 hours behind to 14 ahead of UTC.
			e.sureUntil, rule.Until = end.wall.Add(-12*time.Hour), end.wall.Add(14*time.Hour)
		default:
			return false
		}
	}
	e.repeats = rule
	return true
}

// calendarRepeats stores the later dates of repeating events, each as one more
// event numbered after those the file holds. It reports whether any were left
// out.
func (c *metadataCollector) calendarRepeats(events []*calendarEvent) (omitted bool) {
	ordinal := len(events)
	costly, expanded := 0, 0
	for _, event := range events {
		if event.repeats == nil {
			continue
		}
		if costly >= maxCalendarCostlyRules || expanded >= maxCalendarRules {
			return true
		}
		expanded++
		rule, err := rrule.NewRRule(*event.repeats)
		if err != nil {
			omitted = true
			continue
		}
		next := rule.Iterator()
		start, ok := next()
		if !ok || !start.Equal(event.from.wall) {
			// The rule and the start disagree, so its repeats are undefined.
			if !ok || start.Sub(event.from.wall) > costlyCalendarRuleGap {
				costly++
			}
			omitted = true
			continue
		}
		end, hasEnd := parseCalendarTime(event.end)
		for wall, more := next(); more; wall, more = next() {
			if !event.sureUntil.IsZero() && wall.After(event.sureUntil) {
				omitted = true
				break
			}
			if event.excludedStarts[wall.Unix()] {
				continue
			}
			needed := 1
			var endWall time.Time
			endKnown := false
			if hasEnd {
				endWall, endKnown = repeatEnd(event.from, end, wall)
				omitted = omitted || !endKnown
			}
			if endKnown {
				needed = 2
			}
			if len(c.record.Fields)+needed > document.MaxSourceMetadataFields || ordinal >= 999999 {
				return true
			}
			ordinal++
			key := fmt.Sprintf("calendar.event.e%06d.", ordinal)
			c.calendarRepeat(key+"start", event.start.name, event.from, wall)
			if endKnown {
				c.calendarRepeat(key+"end", event.end.name, end, endWall)
			}
		}
	}
	return omitted
}

// calendarRepeat stores one computed date in the form the event wrote.
func (c *metadataCollector) calendarRepeat(key, name string, form calendarTime, wall time.Time) {
	value := wall.Format(form.layout)
	if form.zone != "" {
		c.string(key+".raw", "calendar", name, value, false)
		return
	}
	c.timestamp(key, "calendar", name, value)
}

// calendarParameterText undoes the escapes of parameter values (RFC 6868).
var calendarParameterText = strings.NewReplacer(`^^`, `^`, `^'`, `"`, `^n`, " ", `^N`, " ")

// calendarParameter returns one parameter of a content line's name, unquoted.
func calendarParameter(name, parameter string) string {
	quoted, start := false, 0
	var parts []string
	for index, char := range name {
		switch {
		case char == '"':
			quoted = !quoted
		case char == ';' && !quoted:
			parts = append(parts, name[start:index])
			start = index + 1
		}
	}
	parts = append(parts, name[start:])
	for _, part := range parts[1:] {
		key, value, found := strings.Cut(part, "=")
		if found && strings.EqualFold(key, parameter) {
			return strings.Trim(value, `"`)
		}
	}
	return ""
}

// calendarPeople collects the distinct people of one role.
type calendarPeople struct {
	values  []string
	seen    map[string]bool
	omitted bool
}

// add keeps an ORGANIZER or ATTENDEE line as a mail header writes a person, so
// that it finds the same person as their mail does.
func (p *calendarPeople) add(name, value string) {
	display := strings.TrimSpace(calendarText.Replace(calendarParameterText.Replace(calendarParameter(name, "CN"))))
	value = strings.TrimSpace(value)
	scheme, rest, isURI := strings.Cut(value, ":")
	address := calendarParameter(name, "EMAIL")
	if isURI && strings.EqualFold(scheme, "mailto") {
		address = rest
		if decoded, err := url.PathUnescape(rest); err == nil {
			address = decoded
		}
	} else if !isURI && display == "" {
		display = value
	}
	if parsed, err := mail.ParseAddress(address); err == nil && parsed.Name == "" {
		address = parsed.Address
	} else {
		address = ""
	}
	claim, key := display, "name:"+document.FoldPersonName(display)
	if address != "" {
		claim, key = address, "email:"+strings.ToLower(address)
		if display != "" && !strings.EqualFold(display, address) {
			claim = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(display) + `" <` + address + `>`
		}
	}
	if claim == "" || p.seen[key] {
		return
	}
	if len(p.values) >= document.MaxSourceMetadataListValues || len(claim) > document.MaxDocumentEventActorClaimBytes {
		p.omitted = true
		return
	}
	if p.seen == nil {
		p.seen = map[string]bool{}
	}
	p.seen[key] = true
	p.values = append(p.values, claim)
}

func (c *metadataCollector) people(key, source string, people calendarPeople) {
	c.strings(key, "calendar", source, people.values)
	if people.omitted {
		c.warn("value_too_large", "calendar", source, "some calendar people were omitted")
	}
}
