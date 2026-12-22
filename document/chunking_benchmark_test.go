package document

import (
	"strings"
	"testing"
)

func BenchmarkLongUnit(b *testing.B) {
	e := NormalizedEvidenceV1{Units: []NormalizedEvidenceUnitV1{{Text: strings.Repeat("invoice ", 18900)}}}
	tok := runeTokenizer("unicode-runes", true)
	for b.Loop() {
		tokens, _, err := tokenizeEvidence(e, tok)
		if err != nil || len(tokens) != 151200 {
			b.Fatal(len(tokens), err)
		}
	}
}

func BenchmarkBuildEmbeddingInputs(b *testing.B) {
	for _, tc := range []struct {
		name           string
		units, repeats int
	}{
		{"small", 1, 128}, {"medium", 1, 2048}, {"issue", 1, 18900}, {"short_sections", 400, 32}, {"many_sections", 2000, 8}, {"multi_page", 40, 512},
	} {
		b.Run(tc.name, func(b *testing.B) {
			units := make([]sourceChunkUnit, tc.units)
			for i := range units {
				units[i].text = strings.Repeat("invoice ", tc.repeats)
			}
			sourceUnits := make([]SourceEvidenceUnitV1, len(units))
			for i, unit := range units {
				sourceUnits[i] = SourceEvidenceUnitV1{Order: i, Text: unit.text, Locator: SourceEvidenceLocatorV1{Kind: EvidenceLocatorPage, IndexOrigin: EvidenceIndexOriginOne, Start: int64(i + 1), End: int64(i + 1)}}
			}
			source := SourceEvidenceV1{ContractVersion: SourceEvidenceContractV1, Completeness: EvidenceComplete, Family: "pdf", UnitKind: EvidenceUnitPage, Units: sourceUnits}
			ep, err := NewEvidencePolicy(1000000)
			if err != nil {
				b.Fatal(err)
			}
			evidence, err := NormalizeEvidenceV1(source, ep)
			if err != nil {
				b.Fatal(err)
			}
			policy := testInputPolicy(b, 1024, 128)
			useTokenizer(&policy, runeTokenizer("unicode-runes", true))
			policy.MaxInputTokens = 4096
			limits := testGenerationLimits()
			limits.MaxInputs = 100000
			limits.MaxTotalContentTokens = 10000000
			limits.MaxTotalRenderedTokens = 10000000
			limits.MaxTotalContentBytes = 1 << 30
			limits.MaxTotalRenderedBytes = 1 << 30
			limits.MaxFittingWorkTokens = 10000000
			limits.MaxFittingWorkBytes = 1 << 30
			b.ResetTimer()
			for b.Loop() {
				if _, err := BuildEmbeddingInputs(evidence, policy, limits); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
