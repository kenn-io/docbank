package main

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"text/tabwriter"
	"uuid"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
)

func documentFactsCommand(kind string) *cobra.Command {
	var asJSON, full bool
	cmd := &cobra.Command{Use: kind + " <path-or-id>", Short: "Show a document's " + kind, Example: "  docbank document " + kind + " /notes.txt", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		selector, err := parseNodeSelector(args[0])
		if err != nil {
			return err
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		node, err := selector.resolveIncludingTrash(cmd.Context(), c)
		if err != nil {
			return err
		}
		if node.CurrentVersionID == "" {
			return errors.New("document has no current content version")
		}
		versionID, err := uuid.Parse(node.CurrentVersionID)
		if err != nil {
			return fmt.Errorf("invalid content version ID: %w", err)
		}
		disclosure := "safe"
		if full {
			disclosure = "full"
		}
		if kind == "dates" {
			d := apiclient.GetVersionDatesQueryDisclosure(disclosure)
			result, err := c.API().GetVersionDates(cmd.Context(), &apiclient.GetVersionDatesRequestOptions{PathParams: &apiclient.GetVersionDatesPath{VersionID: versionID}, Query: &apiclient.GetVersionDatesQuery{Disclosure: &d}})
			if err != nil {
				return err
			}
			if asJSON {
				return writeVersionJSON(cmd.OutOrStdout(), result)
			}
			return writeVersionDatesTable(cmd.OutOrStdout(), result)
		}
		d := apiclient.GetVersionPeopleQueryDisclosure(disclosure)
		result, err := c.API().GetVersionPeople(cmd.Context(), &apiclient.GetVersionPeopleRequestOptions{PathParams: &apiclient.GetVersionPeoplePath{VersionID: versionID}, Query: &apiclient.GetVersionPeopleQuery{Disclosure: &d}})
		if err != nil {
			return err
		}
		if asJSON {
			return writeVersionJSON(cmd.OutOrStdout(), result)
		}
		return writeVersionPeopleTable(cmd.OutOrStdout(), result)
	}}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.Flags().BoolVar(&full, "full", false, "include sensitive claims")
	return cmd
}

func writeVersionDatesTable(out io.Writer, result *apiclient.VersionDates) error {
	if _, err := fmt.Fprintf(out, "State: %s\n", result.State); err != nil {
		return fmt.Errorf("writing dates state: %w", err)
	}
	for _, diagnostic := range result.Diagnostics {
		if _, err := fmt.Fprintf(out, "Diagnostic: %q\n", diagnostic.Detail); err != nil {
			return fmt.Errorf("writing dates diagnostic: %w", err)
		}
	}
	w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	seen := make(map[string]bool)
	for _, claim := range result.Claims {
		mark := " "
		if claim.Primary {
			mark = "*"
		}
		row := fmt.Sprintf("%s %s\t%s\t%q (state=%s, zone=%q)\t%s\t%s\n",
			mark, documentFactLabel(string(claim.DateKind)), claim.DateValue, claim.ZoneText,
			claim.When.State, claim.When.ZoneState, claim.Precision, documentFactLabel(claim.ClaimBasis))
		if seen[row] {
			continue
		}
		seen[row] = true
		_, _ = io.WriteString(w, row)
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("writing dates table: %w", err)
	}
	return nil
}

func writeVersionPeopleTable(out io.Writer, result *apiclient.VersionPeople) error {
	if _, err := fmt.Fprintf(out, "State: %s\n", result.State); err != nil {
		return fmt.Errorf("writing people state: %w", err)
	}
	w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	type personRow struct{ role, name, reason string }
	seen := make(map[personRow]bool)
	writeRow := func(row personRow) {
		if seen[row] {
			return
		}
		seen[row] = true
		_, _ = fmt.Fprintf(w, "%s\t%q\t%s\n", row.role, row.name, row.reason)
	}
	for _, edge := range result.Edges {
		writeRow(personRow{documentFactLabel(edge.Role), edge.DisplayName, documentFactLabel(edge.Basis)})
	}
	for _, assertion := range result.Assertions {
		if assertion.Action == "assert" && slices.ContainsFunc(result.Edges, func(edge apiclient.VersionPersonEdge) bool {
			return edge.EvidenceKind == "operator_assertion" && edge.EvidenceID == assertion.AssertionID && edge.PersonID == assertion.PersonID && edge.Role == assertion.Role
		}) {
			continue
		}
		writeRow(personRow{documentFactLabel(assertion.Role), assertion.DisplayName, assertion.Action})
	}
	for _, unresolved := range result.Unresolved {
		writeRow(personRow{documentFactLabel(unresolved.Role), unresolved.RawLabel, "unresolved"})
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("writing people table: %w", err)
	}
	return nil
}

func documentFactLabel(value string) string {
	switch value {
	case "source_asserted":
		return "From document"
	case "archive_asserted":
		return "From message archive"
	case "docbank_observed":
		return "Recorded by Docbank"
	case "package_column":
		return "From package"
	case "transfer_record":
		return "From transfer"
	case "blind_copy":
		return "Bcc"
	case "vault_recorded":
		return "Recorded"
	case "last_saved_by":
		return "Last editor"
	case "identifier_match":
		return "Matched by identity"
	case "external_uid":
		return "External identity"
	case "operator_assigned":
		return "Assigned by you"
	default:
		return value
	}
}

func init() {
	documentCmd.AddCommand(documentFactsCommand("dates"))
	documentCmd.AddCommand(documentFactsCommand("people"))
}
