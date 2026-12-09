package main

import (
	"bytes"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/answercard"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/store"

	"github.com/stretchr/testify/require"
)

func TestCardsCheckListsFiles(t *testing.T) {
	setupVaultHome(t)
	file := writeSourceFile(t, "notes.txt", "ordinary synthetic text")
	_, err := runCLI(t, "add", file, "--dest", "/answer-cards")
	require.NoError(t, err)
	out, err := runCLI(t, "cards", "check", "--json")
	require.NoError(t, err)
	require.Contains(t, out, `"state":"not_a_card"`)
	require.Contains(t, out, "notes.txt")
}

func TestCardsCheckReportsSourceChange(t *testing.T) {
	setupVaultHome(t)
	source := writeSourceFile(t, "source.txt", "test")
	_, err := runCLI(t, "add", source, "--dest", "/sources")
	require.NoError(t, err)
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	info, err := c.API().VaultInfo(t.Context())
	require.NoError(t, err)
	node, err := c.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/sources/source.txt"}})
	require.NoError(t, err)
	digest := strings.Repeat("a", 64)
	content := fmt.Sprintf(`---
docbank_answer_card: 1
question: What is the source text?
citations:
  - version: 1
    vault_uid: %s
    node_id: %d
    content_version_id: %s
    content_sha256: %s
    rendition_attachment_id: %s
    build_id: %s
    rendition_sha256: %s
    start: 0
    end: 4
    quote: test
state: draft
---
Test answer.
`, info.VaultID, node.ID, node.CurrentVersionID, node.BlobHash, digest, digest, digest)
	card, err := answercard.Parse([]byte(content))
	require.NoError(t, err)
	for _, name := range []string{"card.md", "card.txt"} {
		file := writeSourceFile(t, name, content)
		_, err = runCLI(t, "add", file, "--dest", "/answer-cards")
		require.NoError(t, err)
	}
	imported, err := c.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/answer-cards/card.txt"}})
	require.NoError(t, err)
	require.Equal(t, "text/plain; charset=utf-8", imported.MimeType)
	foreign := writeSourceFile(t, "foreign.md", strings.Replace(content, info.VaultID, "00000000-0000-4000-8000-000000000099", 1))
	_, err = runCLI(t, "add", foreign, "--dest", "/answer-cards")
	require.NoError(t, err)
	out, err := runCLI(t, "cards", "check", "--deep", "--json")
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(out, `"state":"draft"`))
	require.Contains(t, out, `"state":"invalid"`)
	require.Contains(t, out, "citation belongs to another vault")
	require.Contains(t, out, `"reason":"quote_unavailable"`)
	content = strings.Replace(content, "state: draft", "state: approved\napproved_hash: "+card.Hash(), 1)
	approved := writeSourceFile(t, "card.md", content)
	_, err = runCLI(t, "put", approved, "/answer-cards/card.md")
	require.NoError(t, err)
	out, err = runCLI(t, "cards", "check", "--json")
	require.NoError(t, err)
	require.Contains(t, out, `"state":"approved"`)
	replacement := writeSourceFile(t, "new.txt", "changed")
	_, err = runCLI(t, "put", replacement, "/sources/source.txt")
	require.NoError(t, err)
	out, err = runCLI(t, "cards", "check", "--json")
	require.NoError(t, err)
	require.Contains(t, out, `"reason":"new_version"`)
	table, err := runCLI(t, "cards", "check", "--deep", "--json=false")
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(table, "/answer-cards/card.md"))
	require.Equal(t, 2, strings.Count(table, "new_version"))
	require.Contains(t, table, "citation 0: new_version")
	out, err = runCLI(t, "cards", "check", "--run", "--json")
	require.NoError(t, err)
	require.Contains(t, out, `"reason":"new_version"`)
	latched := resolveApprovalCard(t, c)
	_, err = runCLI(t, "cards", "check", "--run")
	require.NoError(t, err)
	require.Equal(t, latched.Revision, resolveApprovalCard(t, c).Revision)
	_, err = runCLI(t, "rm", "/sources/source.txt")
	require.NoError(t, err)
	out, err = runCLI(t, "cards", "check", "--json")
	require.NoError(t, err)
	require.Contains(t, out, `"reason":"new_version"`)
}

func TestCardsCheckInvalidCardHasSingleRow(t *testing.T) {
	setupVaultHome(t)
	file := writeSourceFile(t, "broken.md", "---\ndocbank_answer_card: 1\nunknown_field: value\n---\nAnswer.\n")
	_, err := runCLI(t, "add", file, "--dest", "/answer-cards")
	require.NoError(t, err)
	file = writeSourceFile(t, "future.md", "---\ndocbank_answer_card: 2\n---\nAnswer.\n")
	_, err = runCLI(t, "add", file, "--dest", "/answer-cards")
	require.NoError(t, err)
	out, err := runCLI(t, "cards", "check")
	require.NoError(t, err)
	rows := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, rows, 3)
	require.Contains(t, rows[1], "broken.md")
	require.Contains(t, rows[2], "future.md")
}

// Seed synthetic retained evidence before the daemon acquires vault ownership.
// Approval itself and every assertion use the ordinary daemon API.
func setupApprovalCard(t *testing.T, quote string, currentText ...string) (*daemonconn.Connection, api.Node) {
	t.Helper()
	root := t.TempDir()
	f := newReportRenditionFixture(t)
	catalog, err := store.Open(t.Context(), filepath.Join(root, "docbank.db"))
	require.NoError(t, err)
	blobs, err := blob.New(store.NewPackCatalog(catalog), filepath.Join(root, "blobs"))
	require.NoError(t, err)
	writeBlob := func(text string) (blob.WriteReceipt, store.BlobPhysical) {
		r, err := blobs.WriteDetailedContext(t.Context(), strings.NewReader(text))
		require.NoError(t, err)
		enc, err := r.EncodingName()
		require.NoError(t, err)
		return r, store.BlobPhysical{Encoding: enc, StoredBytes: r.StoredSize, PackEligible: r.PackEligible, MD5: r.MD5, Created: r.Created}
	}
	pageEvidence := func(text string) document.SourceEvidenceV1 {
		return document.SourceEvidenceV1{
			ContractVersion: document.SourceEvidenceContractV1, Completeness: document.EvidenceComplete,
			Family: "pdf", UnitKind: document.EvidenceUnitPage,
			Units: []document.SourceEvidenceUnitV1{{Order: 0, Text: text,
				Locator: document.SourceEvidenceLocatorV1{Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginOne, Start: 1, End: 1}}},
		}
	}
	receipt, phys := writeBlob("synthetic source")
	written, err := catalog.CreateFileWithReceipt(t.Context(), catalog.RootID(), "source.pdf", receipt.Hash, receipt.Size, "application/pdf", phys)
	require.NoError(t, err)
	attachment := f.publish(t, catalog, blobs, written.Node, pageEvidence("test"))
	build, err := catalog.RenditionBuild(t.Context(), attachment.BuildID)
	require.NoError(t, err)
	reader, err := blobs.OpenContext(t.Context(), build.MarkdownChecksum)
	require.NoError(t, err)
	markdown, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	prefix, _, found := strings.Cut(string(markdown), "test")
	require.True(t, found)
	start := utf8.RuneCountInString(prefix)
	content := fmt.Sprintf("---\ndocbank_answer_card: 1\nquestion: What is the source text?\nalternates:\n  - source text\ncitations:\n  - version: 1\n    vault_uid: %s\n    node_id: %d\n    content_version_id: %s\n    content_sha256: %s\n    rendition_attachment_id: %s\n    build_id: %s\n    rendition_sha256: %s\n    start: %d\n    end: %d\n    quote: %q\nstate: draft\n---\nTest answer.\n",
		catalog.VaultID(), written.Node.ID, written.Node.CurrentVersionID, written.Node.BlobHash,
		attachment.ID, build.ID, build.MarkdownChecksum, start, start+4, quote)
	if len(currentText) > 0 {
		r2, p2 := writeBlob("replacement synthetic source")
		node, _, err := catalog.ReplaceContent(t.Context(), written.Node.ID, written.Node.Revision, r2.Hash, r2.Size, "application/pdf", p2)
		require.NoError(t, err)
		if currentText[0] != "unavailable" {
			f.publish(t, catalog, blobs, node, pageEvidence(currentText[0]))
		}
	}
	require.NoError(t, blobs.Close())
	require.NoError(t, catalog.Close())
	fixture := pdfReportFixture{reportRenditionFixture: f, root: root}
	t.Cleanup(fixture.start(t, root))
	file := writeSourceFile(t, "card.md", content)
	_, err = runCLI(t, "add", file, "--dest", "/answer-cards")
	require.NoError(t, err)
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	return c, resolveApprovalCard(t, c)
}

func resolveApprovalCard(t *testing.T, c *daemonconn.Connection) api.Node {
	t.Helper()
	node, err := c.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{
		Query: &apiclient.ResolvePathQuery{Path: "/answer-cards/card.md"},
	})
	require.NoError(t, err)
	return *node
}

func readApprovalCard(t *testing.T, c *daemonconn.Connection, node api.Node) ([]byte, answercard.Card) {
	t.Helper()
	stream, err := c.VersionContent(t.Context(), node.CurrentVersionID)
	require.NoError(t, err)
	defer func() { require.NoError(t, stream.Close()) }()
	var data bytes.Buffer
	_, err = stream.CopyVerified(&data)
	require.NoError(t, err)
	card, err := answercard.Parse(data.Bytes())
	require.NoError(t, err)
	return data.Bytes(), card
}

func TestCardsApproveLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name, quote string
		interactive bool
	}{
		{"filled", "test", false},
		{"empty quote filled", "", false},
		{"final line y without newline", "test", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, before := setupApprovalCard(t, tc.quote)
			args := []string{"cards", "approve", "/answer-cards/card.md"}
			if tc.interactive {
				rootCmd.SetIn(strings.NewReader("y"))
				t.Cleanup(func() { rootCmd.SetIn(nil) })
			} else {
				args = append(args, "--yes")
			}
			out, err := runCLI(t, args...)
			require.NoError(t, err)
			require.Contains(t, out, "Question: What is the source text?")
			require.Contains(t, out, "Alternate: source text")
			require.Contains(t, out, "[1] /source.pdf: test")
			after := resolveApprovalCard(t, c)
			require.NotEqual(t, before.CurrentVersionID, after.CurrentVersionID)
			_, card := readApprovalCard(t, c, after)
			require.Equal(t, "test", card.Citations[0].Quote)
			require.Equal(t, answercard.Approved, card.Effective(nil).State)
			require.NotEmpty(t, card.ApprovedAt)
		})
	}
	t.Run("normalized unicode root", func(t *testing.T) {
		c, before := setupApprovalCard(t, "test")
		_, err := runCLI(t, "mv", "/answer-cards", "/Café")
		require.NoError(t, err)
		_, err = runCLI(t, "cards", "approve", fmt.Sprintf("id:%d", before.ID), "--root", "/Cafe\u0301", "--yes")
		require.NoError(t, err)
		after, err := c.API().GetNode(t.Context(), &apiclient.GetNodeRequestOptions{PathParams: &apiclient.GetNodePath{ID: before.ID}})
		require.NoError(t, err)
		require.NotEqual(t, before.CurrentVersionID, after.CurrentVersionID)
	})
	t.Run("latched trash stays stale until reapproved", func(t *testing.T) {
		c, before := setupApprovalCard(t, "test")
		_, original := readApprovalCard(t, c, before)
		_, err := runCLI(t, "cards", "approve", "/answer-cards/card.md", "--yes")
		require.NoError(t, err)
		_, err = runCLI(t, "rm", "/source.pdf")
		require.NoError(t, err)
		_, err = runCLI(t, "cards", "check", "--run")
		require.NoError(t, err)
		latched := resolveApprovalCard(t, c)
		_, card := readApprovalCard(t, c, latched)
		require.Equal(t, answercard.Stale, card.Effective(nil).State)
		require.Equal(t, "trashed", card.Stale.Reason)
		_, err = runCLI(t, "restore", formatNodeSelector(original.Citations[0].NodeID))
		require.NoError(t, err)
		out, err := runCLI(t, "cards", "check", "--json")
		require.NoError(t, err)
		require.Contains(t, out, `"state":"stale"`)
		_, err = runCLI(t, "cards", "approve", "/answer-cards/card.md", "--yes")
		require.NoError(t, err)
		_, card = readApprovalCard(t, c, resolveApprovalCard(t, c))
		require.Nil(t, card.Stale)
		require.Equal(t, answercard.Approved, card.Effective(nil).State)
	})
}

func TestCardsApproveRefusals(t *testing.T) {
	t.Run("quote mismatch", func(t *testing.T) {
		c, before := setupApprovalCard(t, "fake")
		_, err := runCLI(t, "cards", "approve", "/answer-cards/card.md", "--yes")
		require.ErrorContains(t, err, "quote_mismatch")
		require.Equal(t, before.CurrentVersionID, resolveApprovalCard(t, c).CurrentVersionID)
	})
	t.Run("unavailable quote", func(t *testing.T) {
		c, before := setupApprovalCard(t, "test")
		data, card := readApprovalCard(t, c, before)
		file := writeSourceFile(t, "missing.md", strings.Replace(string(data), card.Citations[0].RenditionAttachmentID, strings.Repeat("f", 64), 1))
		_, err := runCLI(t, "put", file, "/answer-cards/card.md")
		require.NoError(t, err)
		before = resolveApprovalCard(t, c)
		_, err = runCLI(t, "cards", "approve", "/answer-cards/card.md", "--yes")
		require.ErrorContains(t, err, "citation_unavailable")
		require.Equal(t, before.CurrentVersionID, resolveApprovalCard(t, c).CurrentVersionID)
	})
	t.Run("concurrent card edit", func(t *testing.T) {
		c, before := setupApprovalCard(t, "test")
		data, _ := readApprovalCard(t, c, before)
		var edited api.Node
		err := answercard.Approve(t.Context(), c, before, false, func(answercard.Card, []string) (bool, error) {
			file := writeSourceFile(t, "edited.md", strings.Replace(string(data), "Test answer.", "Edited answer.", 1))
			_, err := runCLI(t, "put", file, "/answer-cards/card.md")
			require.NoError(t, err)
			edited = resolveApprovalCard(t, c)
			return true, nil
		})
		require.ErrorContains(t, err, "stale_revision")
		c, err = daemonconn.Ensure(t.Context())
		require.NoError(t, err)
		_, card := readApprovalCard(t, c, resolveApprovalCard(t, c))
		require.Equal(t, edited.CurrentVersionID, resolveApprovalCard(t, c).CurrentVersionID)
		require.Equal(t, answercard.Draft, card.Effective(nil).State)
	})
	t.Run("cancelled empty quote writes nothing", func(t *testing.T) {
		c, before := setupApprovalCard(t, "")
		err := answercard.Approve(t.Context(), c, before, false, func(card answercard.Card, paths []string) (bool, error) {
			require.Equal(t, "test", card.Citations[0].Quote)
			require.Equal(t, []string{"/source.pdf"}, paths)
			return false, nil
		})
		require.ErrorContains(t, err, "approval cancelled")
		require.Equal(t, before.CurrentVersionID, resolveApprovalCard(t, c).CurrentVersionID)
	})
}

func TestCardsMatchCLI(t *testing.T) {
	c, _ := setupApprovalCard(t, "test")
	for _, limit := range []string{"0", "11"} {
		_, err := runCLI(t, "cards", "match", "policy renewal", "--limit", limit)
		require.ErrorContains(t, err, "limit must be between 1 and 10")
	}
	_, err := runCLI(t, "cards", "approve", "/answer-cards/card.md", "--yes")
	require.NoError(t, err)
	for _, q := range []string{"What is the source text?", "source text"} {
		out, err := runCLI(t, "cards", "match", q, "--json")
		require.NoError(t, err)
		require.Contains(t, out, `"status":"matched"`)
		require.Contains(t, out, `"quote":"test"`)
	}
	out, err := runCLI(t, "cards", "match", "unrelated library hours", "--json")
	require.NoError(t, err)
	require.Contains(t, out, `"status":"no_match"`)
	_, card := readApprovalCard(t, c, resolveApprovalCard(t, c))
	source, err := c.API().GetNode(t.Context(), &apiclient.GetNodeRequestOptions{PathParams: &apiclient.GetNodePath{ID: card.Citations[0].NodeID}})
	require.NoError(t, err)
	replacement := writeSourceFile(t, "replacement.txt", "changed synthetic source")
	_, err = runCLI(t, "put", replacement, source.Path)
	require.NoError(t, err)
	out, err = runCLI(t, "cards", "match", "source text", "--json")
	require.NoError(t, err)
	require.Contains(t, out, `"status":"no_match"`)
	require.Contains(t, out, `"reason":"new_version"`)
}

func TestCardsApproveRebind(t *testing.T) {
	t.Run("current rendition after prune", func(t *testing.T) {
		c, before := setupApprovalCard(t, "test", "雪 prefix test suffix")
		_, old := readApprovalCard(t, c, before)
		_, err := runCLI(t, "cards", "approve", "/answer-cards/card.md", "--yes")
		require.ErrorContains(t, err, "citation_not_current")
		_, err = runCLI(t, "versions", "prune", "/source.pdf", "--all-prior", "--run")
		require.NoError(t, err)
		_, err = c.ResolveTextCitation(t.Context(), old.Citations[0].TextCitation())
		require.Error(t, err)
		out, err := runCLI(t, "cards", "approve", "/answer-cards/card.md", "--rebind", "--yes")
		require.NoError(t, err)
		require.Contains(t, out, "[1] /source.pdf: test")
		_, card := readApprovalCard(t, c, resolveApprovalCard(t, c))
		require.Equal(t, answercard.Approved, card.Effective(nil).State)
		require.NotEqual(t, old.Citations[0].Start, card.Citations[0].Start)
		resolved, err := c.ResolveTextCitation(t.Context(), card.Citations[0].TextCitation())
		require.NoError(t, err)
		require.Equal(t, "test", resolved.Text)
	})
	for _, tc := range []struct{ quote, current, reason string }{
		{"test", "test test", "ambiguous"},
		{"test", "gone", "missing"},
		{"test", "unavailable", "rendition unavailable"},
		{"", "test", "empty"},
	} {
		t.Run("refuses "+tc.reason, func(t *testing.T) {
			c, before := setupApprovalCard(t, tc.quote, tc.current)
			data, _ := readApprovalCard(t, c, before)
			_, err := runCLI(t, "cards", "approve", "/answer-cards/card.md", "--rebind", "--yes")
			require.ErrorContains(t, err, tc.reason)
			unchanged, _ := readApprovalCard(t, c, resolveApprovalCard(t, c))
			require.Equal(t, data, unchanged)
		})
	}
	t.Run("later citation failure writes nothing", func(t *testing.T) {
		c, before := setupApprovalCard(t, "test", "prefix test suffix")
		data, _ := readApprovalCard(t, c, before)
		s := string(data)
		start, end := strings.Index(s, "  - version:"), strings.Index(s, "state: draft")
		second := strings.Replace(s[start:end], `quote: "test"`, `quote: "fake"`, 1)
		file := writeSourceFile(t, "two.md", s[:end]+second+s[end:])
		_, err := runCLI(t, "put", file, "/answer-cards/card.md")
		require.NoError(t, err)
		before = resolveApprovalCard(t, c)
		_, err = runCLI(t, "cards", "approve", "/answer-cards/card.md", "--rebind", "--yes")
		require.ErrorContains(t, err, "citation 1: rebind_refused: missing")
		require.Equal(t, before.CurrentVersionID, resolveApprovalCard(t, c).CurrentVersionID)
	})
	for _, change := range []string{"source", "card", "cancel"} {
		t.Run("rechecks after confirm "+change, func(t *testing.T) {
			c, before := setupApprovalCard(t, "test", "prefix test suffix")
			data, _ := readApprovalCard(t, c, before)
			want, expected := "approval cancelled", before.CurrentVersionID
			err := answercard.Approve(t.Context(), c, before, true, func(card answercard.Card, paths []string) (bool, error) {
				switch change {
				case "source":
					file := writeSourceFile(t, "changed.pdf", "new synthetic bytes")
					_, err := runCLI(t, "put", file, "/source.pdf")
					require.NoError(t, err)
					want = "citation_not_current"
				case "card":
					file := writeSourceFile(t, "edited.md", strings.Replace(string(data), "Test answer.", "Edited answer.", 1))
					_, err := runCLI(t, "put", file, "/answer-cards/card.md")
					require.NoError(t, err)
					expected = resolveApprovalCard(t, c).CurrentVersionID
					want = "stale_revision"
				}
				return change != "cancel", nil
			})
			require.ErrorContains(t, err, want)
			c, err = daemonconn.Ensure(t.Context())
			require.NoError(t, err)
			require.Equal(t, expected, resolveApprovalCard(t, c).CurrentVersionID)
		})
	}
}
