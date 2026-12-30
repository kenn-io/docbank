package processing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"
	"uuid"

	"go.kenn.io/docbank/document/redaction"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/pdfproduction"
	"go.kenn.io/docbank/internal/productionstore"
)

// BuildRecipientPackage packages existing numbered deliveries in order; it never
// renders or publishes an allocation. publish fences the handoff against owner revocation.
func (s *Service) BuildRecipientPackage(ctx context.Context, owner string, request RecipientPackageRequest,
	publish func(func() error) error,
) (result PreparedRecipientPackage, resultErr error) {
	if owner == "" || len(request.Documents) < 1 {
		return result, ErrRecipientPackageInvalid
	}
	if len(request.Documents) > MaxRecipientPackageDocuments {
		return result, ErrRecipientPackageLimit
	}
	seen := make(map[uuid.UUID]bool, len(request.Documents))
	for _, item := range request.Documents {
		if item.AllocationID == uuid.Nil() || !canonical.IsSHA256Hex(item.ReviewSHA256) || seen[item.AllocationID] {
			return result, ErrRecipientPackageInvalid
		}
		seen[item.AllocationID] = true
	}
	if s == nil {
		return result, ErrRedactionPreparationUnavailable
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	e, err := s.reserveRecipientPackage(owner)
	if err != nil {
		return result, err
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(e.ctx, cancel)
	defer func() {
		stop()
		cancel()
		s.recipientPackages.mu.Lock()
		defer s.recipientPackages.mu.Unlock()
		if !e.ready {
			e.retired = true
		}
		resultErr = errors.Join(resultErr, s.unpinRecipientPackageLocked(e))
		if resultErr != nil && s.lifecycle.Err() != nil {
			resultErr = errors.Join(resultErr, ErrRedactionPreparationUnavailable)
		}
	}()
	inputs, documents, err := s.admitRecipientPackage(ctx, request.Documents)
	if err != nil {
		return result, err
	}
	op, err := s.beginNativePDFOperation(ctx, "recipient package")
	if err != nil {
		return result, err
	}
	s.recipientPackages.mu.Lock()
	e.directory = op.directory
	s.recipientPackages.mu.Unlock()
	defer func() {
		op.directory = "" // The one-entry store owns failed cleanup as well as ready files.
		resultErr = errors.Join(resultErr, op.Close())
	}()
	archive, err := os.CreateTemp(op.directory, "recipient-*.zip")
	if err != nil {
		return result, err
	}
	s.recipientPackages.mu.Lock()
	e.file = archive
	s.recipientPackages.mu.Unlock()
	hash := sha256.New()
	receipt, err := WriteRecipientPackage(op.ctx, io.MultiWriter(archive, hash),
		documents, func(ctx context.Context, i int) (io.ReadCloser, []byte, error) {
			item := inputs[i]
			pdf, err := s.stageNumberedArtifact(ctx, op.directory, item.reservation, item.artifact)
			if err != nil {
				return nil, nil, err
			}
			staged := &stagedRecipientPDF{file: pdf.file, path: pdf.file.Name()}
			presentation, err := item.reservation.Recipe.Presentation()
			if err != nil {
				return nil, nil, errors.Join(err, staged.Close())
			}
			if err := pdfproduction.VerifySaved(ctx, pdf.file, pdf.digest.Size,
				item.review.Resolved, item.review.Recipe, presentation); err != nil {
				return nil, nil, errors.Join(err, staged.Close())
			}
			if _, err := pdf.file.Seek(0, io.SeekStart); err != nil {
				return nil, nil, errors.Join(err, staged.Close())
			}
			return staged, item.text, nil
		})
	if err != nil {
		return result, err
	}
	files, err := archive.Stat()
	if err != nil {
		return result, err
	}
	receipt.Documents = documents
	if err = VerifyRecipientPackage(op.ctx, archive, files.Size(), receipt); err != nil {
		return result, err
	}
	result = PreparedRecipientPackage{ID: e.result.ID,
		Receipt: receipt, Size: files.Size(), SHA256: hex.EncodeToString(hash.Sum(nil)),
		ExpiresAt: s.clock().UTC().Add(recipientPackageLifetime)}
	commit := func() error {
		s.recipientPackages.mu.Lock()
		defer s.recipientPackages.mu.Unlock()
		if err := op.ctx.Err(); err != nil {
			return err
		}
		if e.retired || e.ctx.Err() != nil {
			return ErrRecipientPackageUnavailable
		}
		e.result, e.ready = result, true
		e.timer = time.AfterFunc(recipientPackageLifetime, func() {
			s.recipientPackages.mu.Lock()
			defer s.recipientPackages.mu.Unlock()
			if s.recipientPackages.entry != e {
				return
			}
			e.retired = true
			if err := s.cleanRecipientPackageLocked(); err != nil {
				slog.Error("removing expired recipient package", "error", err)
			}
		})
		return nil
	}
	if publish == nil {
		err = commit()
	} else {
		err = publish(commit)
	}
	return result, err
}

type stagedRecipientPDF struct {
	file *os.File
	path string
}

func (s *stagedRecipientPDF) Read(p []byte) (int, error) { return s.file.Read(p) }

func (s *stagedRecipientPDF) Close() error {
	return errors.Join(s.file.Close(), os.Remove(s.path))
}

type recipientPackageInputs struct {
	reservation NumberedReservation
	artifact    productionstore.BatesArtifact
	review      RedactionReview
	text        []byte
}

func (s *Service) admitRecipientPackage(ctx context.Context, requests []RedactionRenderRequest) ([]recipientPackageInputs, []RecipientPackageDocument, error) {
	inputs := make([]recipientPackageInputs, len(requests))
	documents := make([]RecipientPackageDocument, len(requests))
	for i, request := range requests {
		a, err := s.catalog.BatesAllocation(ctx, request.AllocationID.String())
		if errors.Is(err, corestore.ErrNotFound) {
			return nil, nil, ErrNumberedAllocationNotFound
		}
		if err != nil {
			return nil, nil, err
		}
		artifact, err := s.catalog.BatesArtifact(ctx, a.AllocationID)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil, nil, ErrRecipientPackageNotPublished
		}
		if err != nil {
			return nil, nil, err
		}
		ns, err := s.catalog.BatesNamespace(ctx, a.NamespaceID, "", "", 0)
		if err != nil {
			return nil, nil, err
		}
		r, err := CheckBatesArtifact(artifact, a, ns)
		if err != nil {
			return nil, nil, err
		}
		if r == nil {
			return nil, nil, fmt.Errorf("%w: select a completed numbered redaction", ErrRecipientPackageInvalid)
		}
		if err := r.Recipe.Qualify(); err != nil {
			return nil, nil, err
		}
		review, err := MatchRedactionReview(request.Preparation, request.Masks,
			request.Preparation.Selection.Revision, request.ReviewSHA256)
		if err != nil {
			return nil, nil, err
		}
		if err := r.Recipe.MatchReview(review); err != nil {
			return nil, nil, err
		}
		textSize := int64(review.Resolved.PageCount)
		for _, run := range review.Resolved.Runs {
			textSize += int64(len(run.Text))
			if textSize > MaxRecipientPackageTextBytes {
				return nil, nil, ErrRecipientPackageLimit
			}
		}
		text, err := redaction.Text(review.Resolved)
		if err != nil {
			return nil, nil, err
		}
		ordinal := i + 1
		labels := r.Recipe.Labels()
		documents[i] = RecipientPackageDocument{Ordinal: ordinal, DocumentID: labels[0], AllocationID: a.AllocationID,
			NamespaceID: a.NamespaceID, ArtifactManifestSHA256: artifact.ManifestSHA256,
			RecipeSHA256: artifact.RecipeSHA256, ReviewSHA256: review.SHA256,
			PageCount: artifact.PageCount, Labels: labels,
			PDF:  RecipientPackageFile{Path: fmt.Sprintf("VOL001/PDF/%06d.pdf", ordinal), Size: artifact.Size, SHA256: artifact.BlobSHA256},
			Text: recipientFile(fmt.Sprintf("VOL001/TEXT/%06d.txt", ordinal), text)}
		inputs[i] = recipientPackageInputs{reservation: *r, artifact: artifact, review: review, text: text}
	}
	if err := ValidateRecipientDocuments(documents); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrRecipientPackageLimit, err)
	}
	return inputs, documents, nil
}
