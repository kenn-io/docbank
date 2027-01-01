package mailbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/productionstore"
)

func (s *Service) sourceEntries(ctx context.Context, c productionstore.MailboxContainer) ([]Entry, *ChunkReaderAt, error) {
	r, err := s.ReaderAt(ctx, c)
	if err != nil {
		return nil, nil, err
	}
	if c.Format == "zip" {
		_, entries, err := zipDirectory(r, c.Size, DefaultArchiveLimits())
		return entries, r, err
	}
	if c.Format != "mbox" || c.Size > 50<<30 {
		return nil, nil, productionstore.ErrMailboxLimit
	}
	return []Entry{{Index: 0, Name: "source.mbox", SHA256: c.SHA256, Size: c.Size}}, r, nil
}
func openEntry(ctx context.Context, e Entry, r *ChunkReaderAt, offset int64) (io.ReadCloser, error) {
	if offset < 0 || offset > e.Size {
		return nil, corestore.ErrMailboxConflict
	}
	if e.File != nil {
		stream, err := e.File.Open()
		if err != nil {
			return nil, fmt.Errorf("open mailbox entry: %w", err)
		}
		// Deflate has no seek primitive. Discard the validated prefix without
		// rescanning or spooling already committed messages.
		if _, err = io.CopyN(io.Discard, contextReader{ctx, stream}, offset); err != nil {
			return nil, errors.Join(err, stream.Close())
		}
		return stream, nil
	}
	return io.NopCloser(contextReader{ctx, io.NewSectionReader(r, offset, e.Size-offset)}), nil
}
func (s *Service) RunJob(ctx context.Context, j productionstore.MailboxJob) error {
	return s.runJob(ctx, j, productionstore.MailboxSegmentMessages)
}
func (s *Service) runJob(ctx context.Context, j productionstore.MailboxJob, segmentMessages int64) (retErr error) {
	if segmentMessages < 1 || segmentMessages > productionstore.MailboxSegmentMessages {
		return productionstore.ErrMailboxLimit
	}
	defer func() {
		if retErr != nil && ctx.Err() == nil {
			retErr = errors.Join(retErr, s.failJob(ctx, j, retErr))
		}
	}()
	c, err := s.Store.MailboxContainer(ctx, j.Owner, j.ContainerID)
	if err != nil {
		return err
	}
	if c.SHA256 != j.ContainerSHA256 {
		return corestore.ErrMailboxConflict
	}
	if err = j.Settings.ValidateContinuation(); err != nil {
		return err
	}
	entries, reader, err := s.sourceEntries(ctx, c)
	if err != nil {
		return err
	}
	if c.Format == "zip" {
		if len(j.EntryHashes) == 0 {
			entries, err = PreflightZIP(ctx, reader, c.Size, DefaultArchiveLimits())
			if err != nil {
				return err
			}
			for _, entry := range entries {
				j.EntryHashes = append(j.EntryHashes, entry.SHA256)
			}
			if err = s.mutate(ctx, func() error { return s.Store.VerifyMailboxJobEntries(ctx, j.ID, j.Claim, j.EntryHashes) }); err != nil {
				return err
			}
		} else {
			if len(j.EntryHashes) != len(entries) {
				return corestore.ErrMailboxConflict
			}
			for i := range entries {
				entries[i].SHA256 = j.EntryHashes[i]
			}
		}
	}
	checkpoint, err := s.resumeCheckpoint(ctx, j, c, entries)
	if err != nil {
		return err
	}
	archive := "mailbox:" + j.CollectionID
	if err = s.mutate(ctx, func() error {
		return s.Store.RegisterMailboxArchive(ctx, productionstore.MailboxArchive{ID: archive, Owner: j.Owner, Description: "Explicit mailbox archive import"})
	}); err != nil {
		return err
	}
	settings, err := j.Settings.Canonical()
	if err != nil {
		return err
	}
	ordinal := j.Checkpoint
	for _, entry := range mailboxes(entries) {
		var offset, sequence int64
		if checkpoint.Sequence > 0 {
			if entry.Index < checkpoint.EntryIndex {
				continue
			}
			if entry.Index == checkpoint.EntryIndex {
				offset, sequence = checkpoint.End, checkpoint.Sequence
			}
		}
		if offset == entry.Size {
			continue
		}
		stream, err := openEntry(ctx, entry, reader, offset)
		if err != nil {
			return err
		}
		scan, err := NewScanner(contextReader{ctx, stream}, j.Settings.Dialect, s.Spool, 128<<20)
		if err != nil {
			return errors.Join(err, stream.Close())
		}
		scan.offset, scan.sequence = offset, sequence
		scan.legacySeparators = strings.HasPrefix(j.Settings.Recipe, productionstore.MailboxFormatV1)
		finished, scanErr := func() (bool, error) {
			for {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				current, err := s.Store.MailboxJob(ctx, j.Owner, j.ID)
				if err != nil {
					return false, err
				}
				if current.State != "running" || current.Claim != j.Claim {
					return false, corestore.ErrMailboxConflict
				}
				// The unscanned tail remains explicit. Continuation may discover EOF.
				if current.Checkpoint-j.SegmentStart >= segmentMessages {
					return true, s.finishJob(ctx, j, "partial", "Segment limit reached; continue this immutable source to scan the remaining tail.", false)
				}
				m, err := scan.Next(ctx)
				if errors.Is(err, io.EOF) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
				ordinal++
				if err = s.importOccurrence(ctx, j, entry, m, ordinal, settings); err != nil {
					return false, err
				}
			}
		}()
		if err = errors.Join(scanErr, stream.Close()); err != nil {
			if c.Format == "zip" {
				err = fmt.Errorf("ZIP entry %q: %w", entry.Name, err)
			}
			return err
		}
		if finished {
			return nil
		}
	}
	current, err := s.Store.MailboxJob(ctx, j.Owner, j.ID)
	if err != nil {
		return err
	}
	state := "complete"
	reason := ""
	if current.Rejected > 0 {
		state = "partial"
		reason = "All occurrences scanned; some messages were rejected."
	}
	return s.finishJob(ctx, j, state, reason, true)
}

func (s *Service) importOccurrence(ctx context.Context, j productionstore.MailboxJob, entry Entry, m *Message, ordinal int64, settings string) (retErr error) {
	defer func() { retErr = errors.Join(retErr, m.Close()) }()
	location := productionstore.MailboxLocation{ContainerID: j.ContainerID, Entry: entry.Name, EntryIndex: entry.Index, EntrySHA256: entry.SHA256, Sequence: m.Sequence, Start: m.Start, End: m.End, Separator: m.Separator, RawSHA256: m.RawSHA256, EMLSHA256: m.EMLSHA256, EMLSize: m.EMLSize, Labels: []string{}}
	o := productionstore.MailboxOccurrence{JobID: j.ID, Ordinal: ordinal, Location: location, Outcome: "rejected", Reason: cmp.Or(scannerRejectionReason(m.Rejection), m.Note)}
	if err := s.mutate(ctx, func() error { return s.Store.StartMailboxOccurrence(ctx, j.ID, j.Claim, o) }); err != nil {
		return err
	}
	if m.Rejection == "" {
		request := productionstore.MailboxTransferRequest{ArchiveID: "mailbox:" + j.CollectionID, Reference: fmt.Sprintf("%d:%d", entry.Index, m.Sequence), SHA256: m.EMLSHA256, Size: m.EMLSize, Settings: settings, DestinationID: j.Settings.DestinationID, Name: "message.eml"}
		commit := &occurrenceCommit{job: j, occurrence: o}
		_, err := s.transferSource(ctx, j.Owner, j.IngestRun(), request, m.EML, &location, commit)
		if !errors.Is(err, ErrRejected) {
			return err
		}
		o.Subject = commit.occurrence.Subject
		o.From = commit.occurrence.From
		o.Date = commit.occurrence.Date
		o.Reason = strings.TrimPrefix(err.Error(), ErrRejected.Error()+": ")
	}
	fillRejectedSummary(&o, m.headerSnippet, m.Separator)
	return s.mutate(ctx, func() error { return s.Store.CommitMailboxOccurrence(ctx, j.ID, j.Claim, o, nil) })
}

func scannerRejectionReason(code string) string {
	switch code {
	case "empty_message":
		return "message is empty"
	case "message_too_large":
		return "message exceeds the 128 MiB size limit"
	default:
		return code
	}
}

func (s *Service) resumeCheckpoint(ctx context.Context, j productionstore.MailboxJob, c productionstore.MailboxContainer, entries []Entry) (productionstore.MailboxLocation, error) {
	if j.Checkpoint == 0 {
		return productionstore.MailboxLocation{}, nil
	}
	previous, err := s.Store.MailboxOccurrences(ctx, j.Owner, j.ID, j.Checkpoint-1, 1)
	if err != nil {
		return productionstore.MailboxLocation{}, err
	}
	if len(previous) != 1 || previous[0].Ordinal != j.Checkpoint {
		return productionstore.MailboxLocation{}, corestore.ErrMailboxConflict
	}
	location := previous[0].Location
	if location.ContainerID != c.ID || location.Sequence < 1 || location.Start < 0 || location.End <= location.Start {
		return productionstore.MailboxLocation{}, corestore.ErrMailboxConflict
	}
	for _, entry := range entries {
		if location.EntryIndex != entry.Index {
			continue
		}
		if location.Entry != entry.Name || location.EntrySHA256 != entry.SHA256 || location.End > entry.Size {
			return productionstore.MailboxLocation{}, corestore.ErrMailboxConflict
		}
		return location, nil
	}
	return productionstore.MailboxLocation{}, corestore.ErrMailboxConflict
}

// RunWorker belongs to the daemon supervisor. At most two workers claim work;
// the catalog enforces both global and owner bounds across all callers.
func (s *Service) RunWorker(ctx context.Context) error {
	jobs.ReportBusy(ctx, false)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	// found records whether the worker ran a job, or met work it could not
	// claim yet, since it last waited.
	found := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var j productionstore.MailboxJob
		err := s.mutate(ctx, func() error { var err error; j, err = s.Store.ClaimMailboxJob(ctx); return err })
		if err == nil {
			if err = s.runCancelableJob(ctx, j); err != nil && ctx.Err() == nil {
				logger := s.Logger
				if logger == nil {
					logger = slog.Default()
				}
				logger.ErrorContext(ctx, "mailbox job failed", "job", j.ID, "error", err)
			}
			found = true
			continue
		}
		if !errors.Is(err, corestore.ErrNotFound) && !errors.Is(err, productionstore.ErrMailboxLimit) && !s.Store.RenditionJobErrorRetryable(err) {
			return err
		}
		found = found || !errors.Is(err, corestore.ErrNotFound)
		settle, resume := jobs.Park(ctx, found)
		select {
		case <-ctx.Done():
			resume()
			return ctx.Err()
		case <-ticker.C:
		case <-settle:
		}
		resume()
		found = false
	}
}
func (s *Service) runCancelableJob(ctx context.Context, j productionstore.MailboxJob) error {
	jobs.ReportBusy(ctx, true)
	defer jobs.ReportBusy(ctx, false)
	parent := ctx
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(context.Canceled)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				current, err := s.Store.MailboxJob(ctx, j.Owner, j.ID)
				if s.Store.RenditionJobErrorRetryable(err) {
					continue
				}
				if err != nil || current.State != "running" || current.Claim != j.Claim {
					if err == nil {
						err = corestore.ErrMailboxConflict
					}
					cancel(err)
					return
				}
			}
		}
	}()
	err := s.RunJob(ctx, j)
	cause := context.Cause(ctx)
	cancel(context.Canceled)
	<-done
	if err != nil && parent.Err() == nil && cause != nil {
		err = errors.Join(err, cause, s.failJob(parent, j, cause))
	}
	return err
}

func (s *Service) finishJob(ctx context.Context, j productionstore.MailboxJob, state, reason string, tail bool) error {
	return s.mutate(ctx, func() error { return s.Store.FinishMailboxJob(ctx, j.ID, j.Claim, state, reason, tail) })
}

func (s *Service) failJob(ctx context.Context, j productionstore.MailboxJob, cause error) error {
	reason := cause.Error()
	if len(reason) > 4096 {
		reason = "mailbox import failed"
	}
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		state := "failed"
		current, err := s.Store.MailboxJob(ctx, j.Owner, j.ID)
		if err == nil {
			if current.Checkpoint > 0 {
				state = "partial"
			}
			err = s.finishJob(ctx, j, state, reason, false)
		}
		if err == nil || errors.Is(err, corestore.ErrMailboxConflict) {
			return struct{}{}, nil
		}
		if !s.Store.RenditionJobErrorRetryable(err) {
			return struct{}{}, backoff.Permanent(err)
		}
		return struct{}{}, err
	}, backoff.WithBackOff(backoff.NewConstantBackOff(250*time.Millisecond)), backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0))
	if err != nil {
		retryErr := backoff.AsRetryError(err)
		if !errors.Is(retryErr.Cause, backoff.ErrPermanent) && ctx.Err() != nil {
			return ctx.Err()
		}
		return retryErr.LastErr
	}
	return nil
}
