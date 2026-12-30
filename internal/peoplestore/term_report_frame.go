package peoplestore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/report"
)

// MaterializeTermReportFrame binds every term to one lexical generation and
// one consistent read snapshot. All current-version identities are captured before
// the read fence is released; later edits cannot alter its match bits.
// textBudget owns native bytes only and can close after date extraction.
func (s *People) MaterializeTermReportFrame(
	ctx context.Context, request report.Request, selection report.CoverageSelection, budget, textBudget report.Budget,
) (report.Frame, error) {
	request, err := report.NormalizeRequest(request)
	if err != nil {
		return report.Frame{}, err
	}
	if budget == nil || textBudget == nil {
		return report.Frame{}, errors.New("missing report budget")
	}
	coverage, err := photostore.NormalizeCoverageSelection(photostore.CoverageSelection{
		Configuration: selection.Configuration, ProfileFingerprint: selection.ProfileFingerprint,
	})
	if err != nil {
		return report.Frame{}, err
	}
	var frame report.Frame
	postgres := s.PostgresSchema != ""
	err = s.WithLexicalGenerationRead(ctx, func(q corestore.MetadataQuerier, generation processingstore.LexicalGeneration) error {
		if coverage.Configuration == "configured" {
			if err := photostore.ValidateSnapshotCoverageProfile(ctx, q, coverage); err != nil {
				return err
			}
		}
		frame = report.Frame{VaultID: s.VaultID(), Request: request, ObservedAt: querystore.ReportObservationTime().UTC(),
			GenerationKind: "native", CoverageSelection: selection}
		if generation.ID != "" {
			frame.GenerationKind = "rendition"
			frame.GenerationID = generation.ID
		}
		matchProfile := &coverage.ProfileFingerprint
		var legacyProfileFingerprint string
		if generation.ID != "" && request.Profile == "" {
			legacyProfile, err := processingstore.LegacyPlainTextProfile()
			if err != nil {
				return err
			}
			legacyProfileFingerprint = legacyProfile.Fingerprint
			matchProfile = nil
		}
		witnesses, err := querystore.ReportCollectionWitnesses(ctx, q, request, budget, postgres)
		if err != nil {
			return err
		}
		versions, versionInfo, err := querystore.ReadTermReportMembers(ctx, q, request, witnesses, budget, &frame, postgres)
		if err != nil {
			return err
		}
		if selected := request.SelectedDocuments; selected != nil {
			if len(selected.Documents) != len(frame.Members) {
				return querystore.ErrReportSelectionChanged
			}
			// Both lists are in node order. Check availability for the whole set
			// before classifying a wrong hash on an otherwise current version.
			for i, id := range selected.Documents {
				current := frame.Members[i].Identity
				if id.NodeID != current.NodeID || id.VersionID != current.VersionID {
					return querystore.ErrReportSelectionChanged
				}
			}
			for i, id := range selected.Documents {
				if id.SHA256 != frame.Members[i].Identity.SHA256 {
					return fmt.Errorf("%w: hash does not match current version", report.ErrInvalidSelection)
				}
			}
		}
		// A named profile reads one text. Otherwise a file's own texts count
		// together, and a sender's supplied text is tested apart from them.
		groups := []*bool{nil}
		if generation.ID != "" && matchProfile == nil {
			var supplied bool
			if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM rendition_lexical_generation_builds gb
				JOIN rendition_builds sb ON sb.build_id=gb.build_id
				WHERE gb.generation_id=$1 AND `+querystore.SuppliedTextBuild(postgres)+`)`, generation.ID).Scan(&supplied); err != nil {
				return err
			}
			if supplied {
				groups = []*bool{new(false), new(true)}
			}
		}
		for row, term := range request.Terms {
			if err := ctx.Err(); err != nil {
				return err
			}
			value := query.Query{V: 1, Text: term.Expression, Syntax: term.Syntax,
				Mode: query.ModeLexical, Sort: query.Sort{Field: string(querystore.DocumentCatalogSortName), Direction: "asc"}}
			for i, group := range groups {
				compiled, err := querystore.CompileTextGroupQuery(ctx, value, querystore.QueryResolver{Q: q, Postgres: postgres}, group)
				if err != nil {
					return fmt.Errorf("term %d: %w", term.Number, err)
				}
				if i == 0 {
					for _, dependency := range compiled.Dependencies {
						frame.Dependencies = append(frame.Dependencies, report.Dependency{
							Kind: string(dependency.Kind), ID: dependency.ID, Revision: dependency.Revision,
						})
					}
				}
				population, err := photostore.MatchedPopulation(compiled, generation.ID, matchProfile)
				if err != nil {
					return err
				}
				statement, args, err := photostore.BindQueryPopulationForBackend(population, coverage, generation.ID, postgres)
				if err != nil {
					return err
				}
				rows, err := q.QueryContext(ctx, `SELECT node_id,content_version_id FROM (`+photostore.BindCompiledRead(statement, postgres)+`) report_matches`, args...)
				if err != nil {
					return fmt.Errorf("term %d population: %w", term.Number, err)
				}
				for rows.Next() {
					var nodeID int64
					var versionID string
					if err := rows.Scan(&nodeID, &versionID); err != nil {
						_ = rows.Close() //nolint:sqlclosecheck // Close the cursor immediately on scan failure.
						return err
					}
					if index, exists := versions[nodeID]; exists && frame.Members[index].Identity.VersionID == versionID {
						frame.Members[index].RawMatches[row] = true
					}
				}
				if err := errors.Join(rows.Err(), rows.Close()); err != nil {
					return err
				}
			}
		}
		for i, info := range versionInfo {
			if err := ctx.Err(); err != nil {
				return err
			}
			if info.HasSourceMetadata {
				// ponytail: load one metadata authority at a time; batch if measured
				// metadata-heavy reports outgrow the preparation deadline.
				if err := s.readTermReportDateAuthority(ctx, q, info, budget, &frame); err != nil {
					return fmt.Errorf("document %d date evidence: %w", info.Identity.NodeID, err)
				}
			}
			switch generation.ID {
			case "":
				if err := querystore.ReadTermReportNativeText(ctx, q, info, i, budget, textBudget, &frame, postgres); err != nil {
					return fmt.Errorf("document %d native text: %w", info.Identity.NodeID, err)
				}
			default:
				if request.Profile == "" {
					if err := querystore.ReadTermReportLegacyPlainText(ctx, q, info, i, legacyProfileFingerprint, generation.ID, budget, textBudget, &frame, postgres); err != nil {
						return fmt.Errorf("document %d native text: %w", info.Identity.NodeID, err)
					}
				}
				if err := querystore.ReadTermReportRendition(ctx, q, info, i, matchProfile, generation.ID, budget, &frame, postgres); err != nil {
					return fmt.Errorf("document %d rendition text: %w", info.Identity.NodeID, err)
				}
			}
		}
		metadata := budget.Child()
		defer func() { _ = metadata.Close() }()
		records, reachable, err := querystore.ReadTermPackageRecords(ctx, q, metadata, &frame, postgres)
		if err != nil {
			return err
		}
		for _, r := range records {
			if err := r.AddDates(ctx, budget, &frame); err != nil {
				return err
			}
		}
		return querystore.ReadTermReportFamilies(ctx, q, budget, &frame, postgres, records, reachable)
	})
	if err != nil {
		return report.Frame{}, err
	}
	return frame, nil
}

func (s *People) readTermReportDateAuthority(ctx context.Context, q corestore.MetadataQuerier,
	info querystore.TermReportVersion, budget report.Budget, frame *report.Frame,
) error {
	target := DocumentEventTarget{ContentVersionID: info.Identity.VersionID,
		BlobHash: info.Identity.SHA256, MIMEType: info.MimeType, RecordedAt: info.RecordedAt,
		NodeID: info.Identity.NodeID, Size: info.Size}
	snapshot, err := s.loadDocumentEventEvidenceTx(ctx, q, target, true)
	if err != nil {
		return err
	}
	for _, field := range snapshot.Metadata.Fields {
		if field.Sensitive {
			continue
		}
		var raw, normalized, precision, timezone string
		if stamp := field.Value.Timestamp; stamp != nil {
			raw, normalized = stamp.Raw, stamp.Normalized
			precision, timezone = string(stamp.Precision), string(stamp.Timezone)
		} else if field.Value.String != nil && strings.HasSuffix(field.Key, ".raw") {
			raw = *field.Value.String
		} else {
			continue
		}
		if _, err := budget.Reserve(ctx, int64(1024+len(raw)+len(normalized))); err != nil {
			return err
		}
		frame.RawDateFields = append(frame.RawDateFields, report.RawDateField{
			Document: info.Identity, Namespace: field.Namespace, SourceField: field.SourceField,
			Key: field.Key, Raw: raw, Normalized: normalized,
			Precision: precision, Timezone: timezone,
			GenerationID:     snapshot.MetadataGeneration.GenerationID,
			GenerationSHA256: snapshot.MetadataGeneration.Checksum,
			InputFingerprint: snapshot.InputsSHA256, ProjectionState: "raw",
		})
	}
	return nil
}
