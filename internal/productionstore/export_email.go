package productionstore

import (
	"context"
	"errors"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

func resolveExportEmailPDF(ctx context.Context, q corestore.MetadataQuerier, version, generation string, policy bundle.RolePolicy, base string) (bundle.Role, error) {
	var receipt photostore.EmailPDFReceipt
	var err error
	if policy.ProfileFingerprint != "" {
		receipt, err = peoplestore.LoadEmailPDFReceipt(ctx, q, version, policy.ProfileFingerprint)
	} else {
		receipt, err = exportEmailPDFForRecipe(ctx, q, version, generation, policy.RecipeSHA256)
	}
	if err != nil {
		return bundle.Role{}, err
	}
	if generation != "" && receipt.Binding.GenerationID != generation {
		return bundle.Role{}, corestore.ErrNotFound
	}
	raw, err := canonical.Marshal(receipt)
	if err != nil {
		return bundle.Role{}, err
	}
	return bundle.Role{Role: "email_pdf", Status: RoleAvailable, Path: base + "email.pdf", SHA256: receipt.Output.PDFSHA256, Size: receipt.Output.PDFSize, MediaType: "application/pdf", Recipe: raw}, nil
}

// Recipes are common across source-specific profiles. Select only a retained
// receipt for the requested recipe and attachment generation, when selected.
// Multiple remaining generations require an explicit profile.
func exportEmailPDFForRecipe(ctx context.Context, q corestore.MetadataQuerier, version, generation, recipeSHA string) (photostore.EmailPDFReceipt, error) {
	var selected *photostore.EmailPDFReceipt
	after := ""
	for {
		profiles, err := exportEmailPDFProfiles(ctx, q, version, after)
		if err != nil {
			return photostore.EmailPDFReceipt{}, err
		}
		for _, profile := range profiles {
			receipt, err := peoplestore.LoadEmailPDFReceipt(ctx, q, version, profile)
			if err != nil {
				return photostore.EmailPDFReceipt{}, err
			}
			if generation != "" && receipt.Binding.GenerationID != generation {
				continue
			}
			raw, err := canonical.Marshal(receipt.Binding.Recipe)
			if err != nil {
				return photostore.EmailPDFReceipt{}, err
			}
			if processingstore.PageChecksum(raw) != recipeSHA {
				continue
			}
			if selected != nil {
				return photostore.EmailPDFReceipt{}, bundle.ErrConflict
			}
			selected = &receipt
		}
		if len(profiles) < 100 {
			break
		}
		after = profiles[len(profiles)-1]
	}
	if selected == nil {
		return photostore.EmailPDFReceipt{}, corestore.ErrNotFound
	}
	return *selected, nil
}

func exportEmailPDFProfiles(ctx context.Context, q corestore.MetadataQuerier, version, after string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT a.profile_fingerprint FROM rendition_attachments a JOIN rendition_artifacts r ON r.build_id=a.build_id WHERE a.content_version_id=$1 AND r.role=$2 AND a.profile_fingerprint>$3 ORDER BY a.profile_fingerprint LIMIT 100`, version, string(document.EvidenceArtifactPDF), after)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	profiles := make([]string, 0, 100)
	for rows.Next() {
		var profile string
		if err = rows.Scan(&profile); err != nil {
			return nil, err
		}
		profiles = append(profiles, profile)
	}
	return profiles, errors.Join(rows.Err(), rows.Close())
}
