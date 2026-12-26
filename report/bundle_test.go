package report

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"

	"go.kenn.io/docbank/internal/canonical"
)

func TestBundleRoundTripRecomputesSevenDocumentOracle(t *testing.T) {
	record := oracleFrame()
	record.Members = record.Members[:3]
	record.Members[0].RecordID = "v1"
	record.Members[1].RecordID = "v1"
	record.Relations = record.Relations[1:2]
	record.Relations[0].Parent = record.Members[0].Identity
	for _, tc := range []struct {
		frame          Frame
		hitsPlusFamily int64
	}{{oracleFrame(), 6}, {record, 2}} {
		budget := NewBudget(4 << 20)
		defer func() { _ = budget.Close() }()
		result, err := Calculate(t.Context(), budget, tc.frame)
		if err != nil {
			t.Fatal(err)
		}
		if result.Counts[0].HitsPlusFamily != tc.hitsPlusFamily {
			t.Fatalf("counts=%+v", result.Counts)
		}
		packet, err := BuildBundle(context.Background(), budget, result)
		if err != nil {
			t.Fatal(err)
		}
		verification, err := VerifyBundle(context.Background(), budget, bytes.NewReader(packet), int64(len(packet)))
		if err != nil || !verification.InternallyConsistent || verification.SourceVerified {
			t.Fatalf("verification=%+v err=%v", verification, err)
		}
		again, err := BuildBundle(context.Background(), budget, result)
		if err != nil || !bytes.Equal(packet, again) {
			t.Fatalf("same frozen result produced different bytes: err=%v", err)
		}
	}
}

// Reports from before Docbank dated calendar files keep verifying.
func TestVerifyBundleReadsCalendarDatesAsTheReportDid(t *testing.T) {
	for _, dateCalendars := range []bool{true, false} {
		budget := NewBudget(4 << 20)
		defer func() { _ = budget.Close() }()
		frame := oracleFrame()
		frame.RawDateFields = []RawDateField{{Document: frame.Members[0].Identity, Namespace: "calendar",
			SourceField: "DTSTART;TZID=Asia/Tokyo", Key: "calendar.event.e000001.start.raw", Raw: "20240610T010000",
			GenerationID: "g1", GenerationSHA256: hex.EncodeToString(sha256.New().Sum(nil))}}
		candidates, err := adaptDateFields(t.Context(), budget, frame.RawDateFields, dateCalendars)
		if err != nil {
			t.Fatal(err)
		}
		// The ID that Docbank wrote before it dated calendar files.
		const undated = "e11de0fbf420294a62cb7761bd107853e66bc7ae4ff2229749e231efa9acd0d4"
		if (candidates[0].ID == undated) == dateCalendars || (candidates[0].Value == "") == dateCalendars {
			t.Fatalf("calendars=%t: candidate=%+v", dateCalendars, candidates[0])
		}
		frame.Members[0].Candidates = append(frame.Members[0].Candidates, candidates...)
		result, err := Calculate(t.Context(), budget, frame)
		if err != nil {
			t.Fatal(err)
		}
		packet, err := BuildBundle(t.Context(), budget, result)
		if err != nil {
			t.Fatalf("calendars=%t: %v", dateCalendars, err)
		}
		if _, err := VerifyBundle(t.Context(), budget, bytes.NewReader(packet), int64(len(packet))); err != nil {
			t.Fatalf("calendars=%t: %v", dateCalendars, err)
		}
	}
}

func TestBundleRejectsMutatedCountAndCSV(t *testing.T) {
	budget := NewBudget(4 << 20)
	defer func() { _ = budget.Close() }()
	result, err := Calculate(context.Background(), budget, oracleFrame())
	if err != nil {
		t.Fatal(err)
	}
	result.Counts[0].Hits++
	if _, err := BuildBundle(context.Background(), budget, result); err == nil {
		t.Fatal("accepted count inconsistent with frozen members")
	}
}

func TestBundleRejectsFalseCollectionWitness(t *testing.T) {
	frame := oracleFrame()
	frame.Request.AllDocuments = false
	frame.Request.CollectionIDs = []string{"selected"}
	for i := range frame.Members {
		frame.Members[i].CollectionWitnesses = []CollectionWitness{{
			CollectionID: "selected", MembershipID: "made-up",
			MembershipSHA256: hex.EncodeToString(sha256.New().Sum(nil)),
		}}
	}
	budget := NewBudget(4 << 20)
	defer func() { _ = budget.Close() }()
	result, err := Calculate(context.Background(), budget, frame)
	if err != nil {
		t.Fatal(err)
	}
	_, err = BuildBundle(context.Background(), budget, result)
	if err == nil || errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("accepted false witness or wrong error: %v", err)
	}
}

func TestVerifyBundleRejectsResealedCoverageChanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*packetManifest)
	}{
		{"whole scoped", func(m *packetManifest) { m.Coverage.Scoped++ }},
		{"negative missing text", func(m *packetManifest) { m.Coverage.MissingText = -1 }},
		{"row searchable", func(m *packetManifest) { m.RowCoverage[0].Searchable++ }},
		{"missing row", func(m *packetManifest) { m.RowCoverage = m.RowCoverage[:1] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget := NewBudget(4 << 20)
			defer func() { _ = budget.Close() }()
			result, err := Calculate(t.Context(), budget, oracleFrame())
			if err != nil {
				t.Fatal(err)
			}
			result.Frame.Coverage = Coverage{Scoped: 7, Searchable: 7, FallbackDates: 7}
			result.Frame.RowCoverage = []Coverage{result.Frame.Coverage, result.Frame.Coverage}
			packet, err := BuildBundle(t.Context(), budget, result)
			if err != nil {
				t.Fatal(err)
			}
			changed := resealBundle(t, packet, func(_ map[string][]byte, manifest *packetManifest) {
				tc.edit(manifest)
			})
			if _, err := VerifyBundle(t.Context(), budget, bytes.NewReader(changed), int64(len(changed))); !errors.Is(err, ErrInvalidPacket) {
				t.Fatalf("accepted coverage inconsistent with members: %v", err)
			}
		})
	}
}

func TestVerifyBundleRejectsUnknownMemberCoverage(t *testing.T) {
	for _, state := range []string{"search", "date", "family"} {
		t.Run(state, func(t *testing.T) {
			budget := NewBudget(4 << 20)
			defer func() { _ = budget.Close() }()
			result, err := Calculate(t.Context(), budget, oracleFrame())
			if err != nil {
				t.Fatal(err)
			}
			packet, err := BuildBundle(t.Context(), budget, result)
			if err != nil {
				t.Fatal(err)
			}
			changed := resealBundle(t, packet, func(payloads map[string][]byte, manifest *packetManifest) {
				lines := bytes.Split(payloads["members.jsonl"], []byte{'\n'})
				member, err := canonical.Decode[packetMember](lines[0])
				if err != nil {
					t.Fatal(err)
				}
				switch state {
				case "search":
					member.Coverage.SearchState = "unknown"
					manifest.Coverage.Searchable--
					manifest.Coverage.MissingText++
				case "date":
					member.Coverage.DateEvidenceState = "unknown"
				case "family":
					member.Coverage.FamilyState = "unknown"
					manifest.Coverage.IncompleteFamilies++
				}
				for i := range manifest.RowCoverage {
					manifest.RowCoverage[i] = manifest.Coverage
				}
				lines[0], err = canonical.Marshal(member)
				if err != nil {
					t.Fatal(err)
				}
				payloads["members.jsonl"] = bytes.Join(lines, []byte{'\n'})
			})
			if _, err := VerifyBundle(t.Context(), budget, bytes.NewReader(changed), int64(len(changed))); !errors.Is(err, ErrInvalidPacket) {
				t.Fatalf("accepted unknown %s coverage with matching totals: %v", state, err)
			}
		})
	}
}

func TestVerifyBundleRejectsDisconnectedFamilyEvidence(t *testing.T) {
	budget := NewBudget(4 << 20)
	defer func() { _ = budget.Close() }()
	result, err := Calculate(t.Context(), budget, oracleFrame())
	if err != nil {
		t.Fatal(err)
	}
	packet, err := BuildBundle(t.Context(), budget, result)
	if err != nil {
		t.Fatal(err)
	}
	changed := resealBundle(t, packet, func(payloads map[string][]byte, _ *packetManifest) {
		relation := Relation{
			Parent:     Identity{NodeID: 1001, VersionID: "unrelated-parent", SHA256: packetDigest([]byte("synthetic parent"))},
			Child:      Identity{NodeID: 1002, VersionID: "unrelated-child", SHA256: packetDigest([]byte("synthetic child"))},
			EvidenceID: "unrelated-relation", EvidenceSHA256: packetDigest([]byte("synthetic relation")),
		}
		encoded, err := canonical.Marshal(relation)
		if err != nil {
			t.Fatal(err)
		}
		payloads["families.jsonl"] = append(payloads["families.jsonl"], append(encoded, '\n')...)
	})
	if _, err := VerifyBundle(t.Context(), budget, bytes.NewReader(changed), int64(len(changed))); !errors.Is(err, ErrInvalidPacket) {
		t.Fatalf("accepted family evidence unrelated to the report population: %v", err)
	}
}

func TestVerifyBundleRequiresContentDateTextBinding(t *testing.T) {
	for _, kind := range []string{"native", "rendition"} {
		t.Run(kind, func(t *testing.T) {
			budget := NewBudget(8 << 20)
			defer func() { _ = budget.Close() }()
			frame := oracleFrame()
			text := []byte("Document dated 2024-06-03.")
			binding := nativeDateBinding(frame.Members[0].Identity, text)
			if kind == "rendition" {
				frame.GenerationKind, frame.GenerationID = "rendition", "synthetic-generation"
				binding = TextBinding{Kind: kind, Document: frame.Members[0].Identity,
					Size: int64(len(text)), ArtifactSHA256: packetDigest(text),
					GenerationID: frame.GenerationID, RenditionID: "synthetic-rendition"}
			}
			candidates, err := ExtractContentDates(t.Context(), budget, binding.Document, binding, text, "")
			if err != nil {
				t.Fatal(err)
			}
			frame.Members[0].Candidates = candidates
			frame.Members[0].Selection, err = SelectDate(frame.Members[0].Kind, candidates, nil, frame.Request)
			if err != nil {
				t.Fatal(err)
			}
			frame.Texts = []TextBinding{binding}
			result, err := Calculate(t.Context(), budget, frame)
			if err != nil {
				t.Fatal(err)
			}
			packet, err := BuildBundle(t.Context(), budget, result)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ExtractVerifiedCSV(t.Context(), budget, bytes.NewReader(packet), int64(len(packet))); err != nil {
				t.Fatalf("valid %s content evidence was rejected: %v", kind, err)
			}
			for _, mutation := range []string{"missing binding", "other document", "other hash", "other version", "other generation", "other locator rendition"} {
				t.Run(mutation, func(t *testing.T) {
					changed := resealBundle(t, packet, func(payloads map[string][]byte, _ *packetManifest) {
						lines := bytes.Split(payloads["dates.jsonl"], []byte{'\n'})
						date, err := canonical.Decode[packetDate](lines[0])
						if err != nil {
							t.Fatal(err)
						}
						switch mutation {
						case "missing binding":
							date.Texts = nil
						case "other document":
							date.Texts[0].Document = frame.Members[1].Identity
							if kind == "native" {
								date.Texts[0].Native.SearchableVersionID = frame.Members[1].Identity.VersionID
							}
						case "other hash":
							if kind == "native" {
								date.Texts[0].Native.TextSHA256 = packetDigest([]byte("other text"))
							} else {
								date.Texts[0].ArtifactSHA256 = packetDigest([]byte("other text"))
							}
						case "other version":
							if kind == "native" {
								date.Texts[0].Native.SearchableVersionID = "other-version"
							} else {
								date.Texts[0].RenditionID = "other-rendition"
							}
						case "other generation":
							date.Texts[0].GenerationID = "other-generation"
						case "other locator rendition":
							date.Candidates[0].Locator.RenditionID = "other-rendition"
						}
						lines[0], err = canonical.Marshal(date)
						if err != nil {
							t.Fatal(err)
						}
						payloads["dates.jsonl"] = bytes.Join(lines, []byte{'\n'})
					})
					if _, err := VerifyBundle(t.Context(), budget, bytes.NewReader(changed), int64(len(changed))); !errors.Is(err, ErrInvalidPacket) {
						t.Errorf("accepted content date without matching text evidence: %v", err)
					}
					if csv, err := ExtractVerifiedCSV(t.Context(), budget, bytes.NewReader(changed), int64(len(changed))); !errors.Is(err, ErrInvalidPacket) || csv != nil {
						t.Errorf("extracted CSV without matching text evidence: bytes=%d err=%v", len(csv), err)
					}
				})
			}
		})
	}
}

func resealBundle(t *testing.T, packet []byte, edit func(map[string][]byte, *packetManifest)) []byte {
	t.Helper()
	archive, err := zip.NewReader(bytes.NewReader(packet), int64(len(packet)))
	if err != nil {
		t.Fatal(err)
	}
	payloads := make(map[string][]byte, len(archive.File))
	for _, file := range archive.File {
		reader, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		payload, err := io.ReadAll(reader)
		if closeErr := reader.Close(); err != nil || closeErr != nil {
			t.Fatal(errors.Join(err, closeErr))
		}
		payloads[file.Name] = payload
	}
	manifest, err := canonical.Decode[packetManifest](payloads["manifest.json"])
	if err != nil {
		t.Fatal(err)
	}
	edit(payloads, &manifest)
	for name := range manifest.Inventory {
		manifest.Inventory[name] = packetInventory{Bytes: int64(len(payloads[name])), SHA256: packetDigest(payloads[name])}
	}
	core, err := canonical.Marshal(manifest.packetManifestCore)
	if err != nil {
		t.Fatal(err)
	}
	manifest.ID = packetDigest(core)
	payloads["manifest.json"], err = canonical.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var changed bytes.Buffer
	writer := zip.NewWriter(&changed)
	for _, name := range bundleNames {
		entry, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write(payloads[name]); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return changed.Bytes()
}

func TestVerifyBundleSelectedMembership(t *testing.T) {
	for _, change := range []string{"unchanged", "missing", "extra", "substituted"} {
		t.Run(change, func(t *testing.T) {
			budget := NewBudget(4 << 20)
			defer func() { _ = budget.Close() }()
			f := selectedFrame()
			original := f.Request
			switch change {
			case "missing":
				f.Members = f.Members[:1]
			case "extra":
				m := f.Members[1]
				m.Identity.NodeID = 3
				m.Identity.VersionID = "20000000-0000-4000-8000-000000000003"
				f.Members = append(f.Members, m)
			case "substituted":
				f.Members[1].Identity.VersionID = "20000000-0000-4000-8000-000000000003"
			}
			f.Request.SelectedDocuments = &SelectedDocuments{}
			for _, m := range f.Members {
				f.Request.SelectedDocuments.Documents = append(f.Request.SelectedDocuments.Documents, m.Identity)
			}
			result, err := Calculate(t.Context(), budget, f)
			if err != nil {
				t.Fatal(err)
			}
			packet, err := BuildBundle(t.Context(), budget, result)
			if err != nil {
				t.Fatal(err)
			}
			// Counts, CSV and evidence describe the changed population. Only the fixed
			// manifest selection disagrees; resealing makes all inventory digests valid.
			packet = resealBundle(t, packet, func(_ map[string][]byte, m *packetManifest) { m.Request = original })
			_, verifyErr := VerifyBundle(t.Context(), budget, bytes.NewReader(packet), int64(len(packet)))
			csv, extractErr := ExtractVerifiedCSV(t.Context(), budget, bytes.NewReader(packet), int64(len(packet)))
			if change == "unchanged" {
				if verifyErr != nil || extractErr != nil || len(csv) == 0 {
					t.Fatalf("valid packet: %v %v", verifyErr, extractErr)
				}
			} else if !errors.Is(verifyErr, ErrInvalidPacket) || !errors.Is(extractErr, ErrInvalidPacket) || csv != nil {
				t.Fatalf("unequal selection accepted: verify=%v extract=%v", verifyErr, extractErr)
			}
		})
	}
}
