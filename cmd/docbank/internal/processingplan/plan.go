// Package processingplan prints the processing plan shown before consent.
package processingplan

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"go.kenn.io/docbank/internal/api"
)

const OfficeReferenceWarning = "the converter may contact external sites or read linked files. To proceed once, add --allow-office-external-references to processing build"

// Write prints a processing plan and its provider flow.
func Write(out io.Writer, plan api.ProcessingPlan, nodeSelector string) error {
	w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintf(w, "plan:\t%s\n", plan.Fingerprint)
	_, _ = fmt.Fprintf(w, "vault:\t%s\n", plan.VaultUID)
	_, _ = fmt.Fprintf(w, "document:\t%s version %s\n",
		nodeSelector, plan.Selector.ContentVersionID)
	_, _ = fmt.Fprintf(w, "profile:\t%s (%s)\n", plan.Selector.Profile, plan.ProfileFingerprint)
	_, _ = fmt.Fprintf(w, "discloses:\t%s\n", displayList(plan.DisclosedClasses))
	_, _ = fmt.Fprintf(w, "retains:\t%s\n", displayList(plan.RetainedClasses))
	_, _ = fmt.Fprintf(w, "estimate:\t%d provider call(s), %d vector space(s), %d source byte(s)\n",
		plan.Estimate.ProviderCalls, plan.Estimate.VectorSpaces, plan.Estimate.SourceBytes)
	if plan.Estimate.Scope != "" {
		_, _ = fmt.Fprintf(w, "scope:\t%s\n", plan.Estimate.Scope)
	}
	_, _ = fmt.Fprintf(w, "consent required:\t%t\n", plan.ConsentRequired)
	if watch := plan.WatchEmbeddingConsent; watch != nil {
		_, _ = fmt.Fprintf(w, "watch embedding consent:\t%s\n", watch.State)
		_, _ = fmt.Fprintf(w, "watch embedding scope:\t%s\n", watch.Scope)
		_, _ = fmt.Fprintf(w, "watch embedding fingerprint:\t%s\n", watch.Fingerprint)
	}
	_, _ = fmt.Fprintf(w, "backup:\t%s\n", plan.BackupConsequence)
	if plan.RenditionIneligibleReason != "" {
		_, _ = fmt.Fprintf(w, "ineligible:\t%s\n", plan.RenditionIneligibleReason)
		if plan.RenditionIneligibleReason == "office_external_reference" {
			_, _ = fmt.Fprintln(w, "warning:\t"+OfficeReferenceWarning)
		}
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("writing processing plan: %w", err)
	}
	return WriteFlow(out, plan.Flow)
}

// WriteFlow prints the provider disclosures shared by plan and local setup.
func WriteFlow(out io.Writer, hops []api.ProcessingFlowHop) error {
	if len(hops) == 0 {
		return nil
	}
	flow := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(flow, "CAPABILITY\tPROVIDER\tBOUNDARY\tINPUTS\tFILENAME")
	for _, hop := range hops {
		_, _ = fmt.Fprintf(flow, "%s\t%s\t%s\t%s\t%s\n", hop.Capability, hop.ProviderID,
			hop.TrustBoundary, displayList(hop.InputClasses), hop.Filename)
		runtime := hop.RuntimeDisclosure
		_, _ = fmt.Fprintf(flow, "  processors\t%s -> %s\n", runtime.ImmediateProcessor, runtime.UltimateProcessor)
		_, _ = fmt.Fprintf(flow, "  endpoint\t%s\n", runtime.Endpoint)
		_, _ = fmt.Fprintf(flow, "  deployment\t%s\n", runtime.Deployment)
		if runtime.Model != "" || runtime.ModelRevision != "" {
			_, _ = fmt.Fprintf(flow, "  model\t%s\n", processingModelIdentity(runtime.Model, runtime.ModelRevision))
		}
		if runtime.VectorSpace != "" {
			_, _ = fmt.Fprintf(flow, "  vector space\t%s\n", runtime.VectorSpace)
		}
		_, _ = fmt.Fprintf(flow, "  provider metadata\t%s\n", displayList(runtime.MetadataClasses))
		_, _ = fmt.Fprintf(flow, "  retained artifacts\t%s\n", displayList(runtime.RetainedArtifactRoles))
	}
	if err := flow.Flush(); err != nil {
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
