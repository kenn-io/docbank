// Package processingplan prints the processing plan shown before consent.
package processingplan

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/kit/tui/termtext"
)

const OfficeReferenceWarning = "the converter may contact external sites or read linked files. To proceed once, add --allow-office-external-references to processing build"

// Write prints a processing plan and its provider flow.
func Write(out io.Writer, plan api.ProcessingPlan, nodeSelector string) error {
	rows := [][]string{
		{"plan:", plan.Fingerprint},
		{"vault:", plan.VaultUID},
		{"document:", fmt.Sprintf("%s version %s", nodeSelector, plan.Selector.ContentVersionID)},
		{"profile:", fmt.Sprintf("%s (%s)", plan.Selector.Profile, plan.ProfileFingerprint)},
		{"discloses:", displayList(plan.DisclosedClasses)},
		{"retains:", displayList(plan.RetainedClasses)},
		{"estimate:", fmt.Sprintf("%d provider call(s), %d vector space(s), %d source byte(s)", plan.Estimate.ProviderCalls, plan.Estimate.VectorSpaces, plan.Estimate.SourceBytes)},
	}
	if plan.Estimate.Scope != "" {
		rows = append(rows, []string{"scope:", plan.Estimate.Scope})
	}
	rows = append(rows, []string{"consent required:", strconv.FormatBool(plan.ConsentRequired)})
	if watch := plan.WatchEmbeddingConsent; watch != nil {
		rows = append(rows, []string{"watch embedding consent:", watch.State})
		rows = append(rows, []string{"watch embedding scope:", watch.Scope})
		rows = append(rows, []string{"watch embedding fingerprint:", watch.Fingerprint})
	}
	rows = append(rows, []string{"backup:", plan.BackupConsequence})
	if plan.RenditionIneligibleReason != "" {
		rows = append(rows, []string{"ineligible:", plan.RenditionIneligibleReason})
		if plan.RenditionIneligibleReason == "office_external_reference" {
			rows = append(rows, []string{"warning:", OfficeReferenceWarning})
		}
	}
	if err := termtext.WriteTable(out, rows); err != nil {
		return fmt.Errorf("writing processing plan: %w", err)
	}
	return WriteFlow(out, plan.Flow)
}

// WriteFlow prints the provider disclosures shared by plan and local setup.
func WriteFlow(out io.Writer, hops []api.ProcessingFlowHop) error {
	if len(hops) == 0 {
		return nil
	}
	rows := [][]string{{"CAPABILITY", "PROVIDER", "BOUNDARY", "INPUTS", "FILENAME"}}
	for _, hop := range hops {
		rows = append(rows, []string{hop.Capability, hop.ProviderID, hop.TrustBoundary, displayList(hop.InputClasses), hop.Filename})
		runtime := hop.RuntimeDisclosure
		rows = append(rows, []string{"  processors", fmt.Sprintf("%s -> %s", runtime.ImmediateProcessor, runtime.UltimateProcessor)})
		rows = append(rows, []string{"  endpoint", runtime.Endpoint})
		rows = append(rows, []string{"  deployment", runtime.Deployment})
		if runtime.Model != "" || runtime.ModelRevision != "" {
			rows = append(rows, []string{"  model", processingModelIdentity(runtime.Model, runtime.ModelRevision)})
		}
		if runtime.VectorSpace != "" {
			rows = append(rows, []string{"  vector space", runtime.VectorSpace})
		}
		rows = append(rows, []string{"  provider metadata", displayList(runtime.MetadataClasses)})
		rows = append(rows, []string{"  retained artifacts", displayList(runtime.RetainedArtifactRoles)})
	}
	if err := termtext.WriteTable(out, rows); err != nil {
		return fmt.Errorf("writing processing flow: %w", err)
	}
	return nil
}

func processingModelIdentity(model, revision string) string {
	if model == "" {
		return revision
	}
	if revision == "" {
		return model
	}
	return model + "@" + revision
}

func displayList(values []string) string {
	if len(values) == 0 {
		return "-"
	}
	return strings.Join(values, ",")
}
