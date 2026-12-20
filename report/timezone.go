package report

import (
	"fmt"
	"time"
	_ "time/tzdata" // Reports also run in embedded hosts without a zone database.

	"cloud.google.com/go/civil"
	"go.kenn.io/kit/civiltime"
)

// resolveReportWallClock interprets an already parsed UTC wall-clock value in
// the selected source zone. Repeated clocks use the earlier instant; skipped
// clocks use the first real instant after the gap, including a skipped date.
// This interpretation belongs to report policy, not Kit's calendar-day bounds.
func resolveReportWallClock(wall time.Time, loc *time.Location) (time.Time, error) {
	// IANA offsets are less than 24 hours. Walk every constant-offset interval
	// around the wall clock rather than relying on time.Date's unspecified
	// choice of offset at a transition.
	lo, hi := wall.Add(-48*time.Hour), wall.Add(48*time.Hour)
	var first, gap time.Time
	foundFirst, foundGap := false, false
	for at := lo; at.Before(hi); {
		local := at.In(loc)
		_, offset := local.Zone()
		_, end := local.ZoneBounds()
		if end.IsZero() || end.After(hi) {
			end = hi
		} else if !end.After(at) {
			// POSIX extension rules can return a non-advancing end at year end.
			// Advance by an hour in that case so a later transition is not skipped.
			end = at.Add(time.Hour)
			if end.After(hi) {
				end = hi
			}
		}
		candidate := wall.Add(-time.Duration(offset) * time.Second)
		if !candidate.Before(at) && candidate.Before(end) && (!foundFirst || candidate.Before(first)) {
			first, foundFirst = candidate, true
		}
		_, nextOffset := end.In(loc).Zone()
		before := end.Add(time.Duration(offset) * time.Second)
		after := end.Add(time.Duration(nextOffset) * time.Second)
		if !wall.Before(before) && wall.Before(after) && (!foundGap || end.Before(gap)) {
			gap, foundGap = end, true
		}
		at = end
	}
	if foundFirst {
		return first, nil
	}
	if foundGap {
		return gap, nil
	}
	return time.Time{}, fmt.Errorf("cannot resolve wall clock %s in %s", wall.Format(time.RFC3339Nano), loc)
}

// reportDate keeps exact timestamps in the same day interval as timeline
// queries, even when a midnight rollback briefly displays the previous date.
func reportDate(at time.Time, loc *time.Location) string {
	date := civil.DateOf(at.In(loc))
	for {
		_, end, _ := civiltime.DayBounds(date, loc)
		if end.IsZero() || at.Before(end) {
			return date.String()
		}
		date = date.AddDays(1)
	}
}
