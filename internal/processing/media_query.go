package processing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

const mediaPageTokenDomain = "media-page/v1\x00" //nolint:gosec // HMAC domain separator, not a credential.

var ErrMediaCursorInvalid = errors.New("invalid media page cursor")

type MediaListOptions struct {
	Cursor, SourceID string
	Limit            int
}

type MediaSourceRow struct {
	SourceID, SourceVersionID, ContentVersionID, Filename, CaptureLabel string
	Outcome, CoverageState, Excerpt                                     string
}

type MediaSourcePage struct {
	Items      []MediaSourceRow
	Total      int
	NextCursor string
}

type MediaOccurrenceRow struct {
	OccurrenceID, SourceID, SourceVersionID, Ref, Revision string
	Filename, PersonRef, SpeakerLabel                      string
	Message                                                MediaTimestamp
}

type MediaOccurrencePage struct {
	Items      []MediaOccurrenceRow
	Total      int
	NextCursor string
}

type mediaPageClaim struct {
	Version, Principal, Kind, SourceID, After string
	Limit                                     int
}

func (service *Service) ListMediaSources(ctx context.Context, options MediaListOptions) (MediaSourcePage, error) {
	after, err := service.mediaPage("sources", options)
	if err != nil {
		return MediaSourcePage{}, err
	}
	items, total, more, err := service.catalog.MediaSources(ctx, service.principal, after, options.Limit)
	if err != nil {
		return MediaSourcePage{}, err
	}
	result := MediaSourcePage{Items: make([]MediaSourceRow, 0, len(items)), Total: total}
	for _, item := range items {
		receipt, receiptErr := service.mediaSourceReceipt(ctx, item)
		if receiptErr != nil {
			return MediaSourcePage{}, receiptErr
		}
		capture := ""
		var timestamp MediaTimestamp
		if json.Unmarshal([]byte(item.CaptureJSON), &timestamp, json.RejectUnknownMembers(true)) == nil {
			capture = timestamp.Normalized
			if capture == "" {
				capture = timestamp.Raw
			}
		}
		result.Items = append(result.Items, MediaSourceRow{SourceID: item.SourceID,
			SourceVersionID: item.SourceVersionID, ContentVersionID: item.ContentVersionID,
			Filename: item.Filename, CaptureLabel: capture, Outcome: receipt.Outcome,
			CoverageState: receipt.CoverageState})
	}
	if more {
		result.NextCursor, err = service.signMediaPage(mediaPageClaim{Version: "v2",
			Principal: service.principal, Kind: "sources",
			After: items[len(items)-1].SourceID, Limit: options.Limit})
	}
	return result, err
}

func (service *Service) MediaStatus(ctx context.Context, sourceID string) (MediaReceipt, error) {
	item, err := service.catalog.MediaSource(ctx, service.principal, sourceID)
	if err != nil {
		return MediaReceipt{}, err
	}
	receipt, err := service.mediaSourceReceipt(ctx, item)
	if err != nil {
		return MediaReceipt{}, err
	}
	receipt.SourceID, receipt.SourceVersionID = item.SourceID, item.SourceVersionID
	receipt.ContentVersionID, receipt.OccurrenceID = item.ContentVersionID, item.OccurrenceID
	return receipt, nil
}

// RemoteRecordingReceipt returns the saved receipt of one remote-recording
// submission under this service's principal.
func (service *Service) RemoteRecordingReceipt(ctx context.Context, operationID string) (MediaReceipt, error) {
	if service == nil {
		return MediaReceipt{}, ErrMediaCapabilityUnavailable
	}
	raw, err := service.catalog.RemoteRecordingReceipt(ctx, service.principal, operationID)
	if err != nil {
		return MediaReceipt{}, err
	}
	stored, err := canonical.Decode[processingstore.MediaPublicationReceipt]([]byte(raw))
	return mediaReceiptFromStore(stored), err
}

func (service *Service) mediaSourceReceipt(
	ctx context.Context, item processingstore.MediaSourceProjection,
) (MediaReceipt, error) {
	processing, coverage, err := service.mediaProcessingAttempts(ctx, item.ProcessingReceipts)
	if err != nil {
		return MediaReceipt{}, err
	}
	return service.mediaSourceReceiptFromAttempts(ctx, item, processing, coverage)
}

func (service *Service) mediaSourceReceiptFromAttempts(
	ctx context.Context, item processingstore.MediaSourceProjection,
	processing, coverage *processingstore.MediaPublicationReceipt,
) (MediaReceipt, error) {
	receipt := mediaReceiptFromStore(item.Receipt)
	if item.Kind == "remote_recording" && item.ContentVersionID != "" {
		receipt.Outcome = "content_available"
		receipt.CoverageState = "unprocessed"
	}
	if processing == nil {
		return receipt, nil
	}
	receipt.OperationState, receipt.OperationID = processing.OperationState, processing.OperationID
	receipt.JobID, receipt.SuppliedInputID = processing.JobID, processing.SuppliedInputID
	receipt.CoverageState = coverage.CoverageState
	if coverage.SuppliedInputID != "" {
		visible, err := service.catalog.MediaInputBindingVisible(ctx, service.principal,
			item.SourceID, coverage.SourceVersionID, coverage.SuppliedInputID)
		if err != nil {
			return MediaReceipt{}, err
		}
		if !visible {
			receipt.CoverageState = "stale"
		}
	}
	return receipt, nil
}

// mediaProcessingAttempts derives the newest-first receipts' states and returns
// the current attempt and the receipt that covers the version: the newest
// success, or the current attempt when none succeeded.
func (service *Service) mediaProcessingAttempts(
	ctx context.Context, receipts []processingstore.MediaPublicationReceipt,
) (processing, coverage *processingstore.MediaPublicationReceipt, err error) {
	for _, stored := range receipts {
		derived, err := service.mediaOperationState(ctx, stored)
		if err != nil {
			return nil, nil, err
		}
		if processing == nil {
			processing, coverage = &derived, &derived
		}
		if derived.OperationState == "succeeded" {
			return processing, &derived, nil
		}
	}
	return processing, coverage, nil
}

func (service *Service) ListMediaOccurrences(ctx context.Context, options MediaListOptions) (MediaOccurrencePage, error) {
	after, err := service.mediaPage("occurrences", options)
	if err != nil {
		return MediaOccurrencePage{}, err
	}
	items, total, more, err := service.catalog.MediaOccurrences(ctx, service.principal, options.SourceID, after, options.Limit)
	if err != nil {
		return MediaOccurrencePage{}, err
	}
	result := MediaOccurrencePage{Items: make([]MediaOccurrenceRow, 0, len(items)), Total: total}
	for _, item := range items {
		var timestamp MediaTimestamp
		if err := json.Unmarshal([]byte(item.MessageJSON), &timestamp, json.RejectUnknownMembers(true)); err != nil {
			return MediaOccurrencePage{}, fmt.Errorf("decoding media occurrence timestamp: %w", err)
		}
		result.Items = append(result.Items, MediaOccurrenceRow{OccurrenceID: item.OccurrenceID,
			SourceID: item.SourceID, SourceVersionID: item.SourceVersionID, Ref: item.Ref,
			Revision: item.Revision, Filename: item.Filename, PersonRef: item.PersonRef,
			SpeakerLabel: item.SpeakerLabel, Message: timestamp})
	}
	if more {
		result.NextCursor, err = service.signMediaPage(mediaPageClaim{Version: "v2",
			Principal: service.principal, Kind: "occurrences", SourceID: options.SourceID,
			After: items[len(items)-1].OccurrenceID, Limit: options.Limit})
	}
	return result, err
}

func (service *Service) DeclareMediaOccurrence(
	ctx context.Context, operationID, sourceID string, occurrence MediaOccurrenceInput,
) (MediaReceipt, error) {
	message, err := canonical.Marshal(occurrence.Message)
	if err != nil {
		return MediaReceipt{}, err
	}
	identity, err := canonical.Marshal(struct {
		SourceID   string
		Occurrence MediaOccurrenceInput
	}{sourceID, occurrence})
	if err != nil {
		return MediaReceipt{}, err
	}
	digest := sha256.Sum256(identity)
	op := processingstore.MediaOperation{ID: operationID, Principal: service.principal,
		Verb: "declare_occurrence", RequestSHA256: hex.EncodeToString(digest[:]), SourceID: sourceID}
	if replay, replayErr := service.catalog.MediaOperationReceipt(ctx, op); replayErr == nil {
		stored, decodeErr := canonical.Decode[processingstore.MediaPublicationReceipt]([]byte(replay))
		return mediaReceiptFromStore(stored), decodeErr
	} else if !errors.Is(replayErr, corestore.ErrNotFound) {
		return MediaReceipt{}, replayErr
	}
	current, err := service.catalog.MediaSource(ctx, service.principal, sourceID)
	if err != nil {
		return MediaReceipt{}, err
	}
	id := mediaOccurrenceID(service.principal, occurrence.Ref, occurrence.Revision)
	var stored processingstore.MediaPublicationReceipt
	err = service.mediaMutation(ctx, func() error {
		var recordErr error
		stored, recordErr = service.catalog.RecordMediaOccurrence(ctx, op, processingstore.MediaOccurrenceInput{ID: id, SourceID: sourceID,
			SourceVersionID: current.SourceVersionID, Principal: service.principal, Ref: occurrence.Ref,
			Revision: occurrence.Revision, Filename: occurrence.Filename, PersonRef: occurrence.PersonRef,
			SpeakerLabel: occurrence.SpeakerLabel, MessageJSON: string(message)})
		return recordErr
	})
	return mediaReceiptFromStore(stored), err
}

func (service *Service) RevokeMediaOccurrence(
	ctx context.Context, operationID, occurrenceID, expectedRevision string,
) (MediaReceipt, error) {
	digest := sha256.Sum256([]byte(occurrenceID + "\x00" + expectedRevision))
	op := processingstore.MediaOperation{ID: operationID, Principal: service.principal, Verb: "revoke_occurrence",
		RequestSHA256: hex.EncodeToString(digest[:])}
	if replay, replayErr := service.catalog.MediaOperationReceipt(ctx, op); replayErr == nil {
		stored, decodeErr := canonical.Decode[processingstore.MediaPublicationReceipt]([]byte(replay))
		return mediaReceiptFromStore(stored), decodeErr
	} else if !errors.Is(replayErr, corestore.ErrNotFound) {
		return MediaReceipt{}, replayErr
	}
	var stored processingstore.MediaPublicationReceipt
	err := service.mediaMutation(ctx, func() error {
		var recordErr error
		stored, recordErr = service.catalog.RecordMediaOccurrenceRevocation(ctx, op, occurrenceID, expectedRevision)
		return recordErr
	})
	return mediaReceiptFromStore(stored), err
}

func (service *Service) mediaPage(kind string, options MediaListOptions) (string, error) {
	if service == nil {
		return "", ErrMediaCapabilityUnavailable
	}
	if options.Limit < 1 || options.Limit > 250 {
		return "", errors.New("media page limit must be between 1 and 250")
	}
	if options.Cursor == "" {
		return "", nil
	}
	claim, err := service.verifyMediaPage(options.Cursor)
	if err != nil || claim.Version != "v2" || claim.Principal != service.principal || claim.Kind != kind ||
		claim.SourceID != options.SourceID || claim.Limit != options.Limit || claim.After == "" {
		return "", ErrMediaCursorInvalid
	}
	return claim.After, nil
}

func (service *Service) signMediaPage(claim mediaPageClaim) (string, error) {
	body, err := canonical.Marshal(claim)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, service.mediaTokenKey[:])
	_, _ = mac.Write([]byte(mediaPageTokenDomain))
	_, _ = mac.Write(body)
	return base64.RawURLEncoding.EncodeToString(body) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func (service *Service) verifyMediaPage(token string) (mediaPageClaim, error) {
	var zero mediaPageClaim
	if len(token) > 4096 {
		return zero, ErrMediaCursorInvalid
	}
	a, b, ok := strings.Cut(token, ".")
	if !ok {
		return zero, ErrMediaCursorInvalid
	}
	body, err := base64.RawURLEncoding.DecodeString(a)
	if err != nil || len(body) > 3072 {
		return zero, ErrMediaCursorInvalid
	}
	signature, err := base64.RawURLEncoding.DecodeString(b)
	if err != nil {
		return zero, ErrMediaCursorInvalid
	}
	mac := hmac.New(sha256.New, service.mediaTokenKey[:])
	_, _ = mac.Write([]byte(mediaPageTokenDomain))
	_, _ = mac.Write(body)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return zero, ErrMediaCursorInvalid
	}
	claim, err := canonical.Decode[mediaPageClaim](body)
	if err != nil {
		return zero, ErrMediaCursorInvalid
	}
	return claim, nil
}

func mediaOccurrenceID(principal, ref, revision string) string {
	h := sha256.New()
	for _, value := range []string{"media-occurrence/v1", principal, ref, revision} {
		_, _ = fmt.Fprintf(h, "%d:%s", len(value), value)
	}
	return hex.EncodeToString(h.Sum(nil))
}
