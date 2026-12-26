// Package watchlist prints the `docbank watch list` table.
package watchlist

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/kit/tui/termtext"
)

// Write writes the watched inboxes to w.
func Write(w io.Writer, items []api.WatchedInbox) error {
	if len(items) == 0 {
		if _, err := fmt.Fprintln(w, "no watched inboxes configured"); err != nil {
			return fmt.Errorf("writing empty watched-inbox list: %w", err)
		}
		return nil
	}
	rows := [][]string{{"NAME", "STATUS", "CAPTURE", "SOURCE", "DESTINATION", "TAGS",
		"SETTLE", "MINIMUM AGE", "SCAN", "EXCLUDES", "ERROR", "PROCESSING"}}
	for _, item := range items {
		status, problem := "unavailable", "-"
		if item.Job != nil {
			status = item.Job.DisplayStatus()
			if item.Job.Error != "" {
				problem = strconv.QuoteToASCII(item.Job.Error)
			}
		}
		capture := "settled"
		if item.CaptureOnChange {
			capture = "prompt"
		}
		tags := fmt.Sprintf("%q", item.Tags)
		if item.TagError != "" && (item.Job == nil || !strings.Contains(item.Job.Error, item.TagError)) {
			tags += " (" + item.TagError + ")"
		}
		processing := "-"
		routes := item.ProcessingRoutes
		if item.Processing != nil {
			routes = append([]api.WatchProcessingStatus{*item.Processing}, routes...)
		}
		parts := make([]string, 0, len(routes))
		for _, route := range routes {
			part := route.Profile
			if route.MediaFamily != "" {
				part = route.MediaFamily + "=" + part
			}
			if route.Error != "" {
				part += " (" + route.Error + ")"
			} else if route.ConsentState != "active" {
				part += " (waiting on consent: " + route.ConsentState + ")"
			}
			parts = append(parts, part)
		}
		if len(parts) > 0 {
			processing = strings.Join(parts, ", ")
		}
		rows = append(rows, []string{item.Name, status, capture, strconv.QuoteToASCII(item.Source),
			strconv.QuoteToASCII(item.Destination), tags, item.SettleTime, item.MinimumAge, item.ScanInterval,
			strconv.Itoa(len(item.Exclude) + len(item.ExcludePatterns)), problem, processing})
	}
	if err := termtext.WriteTable(w, rows); err != nil {
		return fmt.Errorf("writing watched-inbox list: %w", err)
	}
	return nil
}
