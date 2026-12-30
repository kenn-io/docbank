package querystore_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func discoveryFile(t *testing.T, s *store.Store, parent int64, name string) corestore.Node {
	t.Helper()
	n := storetest.MustFile(t, s, parent, name, storetest.FakeHash("ad"), 4, "application/pdf")
	return n
}

func TestSearchDiscoveryPrecedence(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	name := discoveryFile(t, s, s.RootID(), "invocie.pdf")
	content := storetest.MustFile(t, s, s.RootID(), "memo.txt", storetest.FakeHash("bc"), 4, "text/plain")
	typo := discoveryFile(t, s, s.RootID(), "invoice.pdf")
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: content.BlobHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "invocie"}))
	ordinary, oldTruncated, err := s.SearchPageWithOptions(ctx, "invocie", 20, querystore.SearchOptions{})
	require.NoError(t, err)
	hits, truncated, receipt, err := storetest.DiscoverUnbudgeted(t, s, "invocie", 20, querystore.SearchOptions{})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(hits), len(ordinary))
	require.Equal(t, ordinary, hits[:len(ordinary)])
	require.Equal(t, oldTruncated, truncated)
	require.Equal(t, "complete", receipt.Status)
	require.NotNil(t, receipt.Reasons)
	require.Empty(t, receipt.Reasons)
	// Exact names and extracted text retain their order ahead of the typo.
	require.Equal(t, name.ID, hits[0].Node.ID)
	seen := map[int64]bool{}
	for _, h := range hits {
		require.False(t, seen[h.Node.ID])
		seen[h.Node.ID] = true
	}
	require.True(t, seen[typo.ID])
	for _, limit := range []int{1, 2} {
		ordinary, tr, err := s.SearchPageWithOptions(ctx, "invocie", limit, querystore.SearchOptions{})
		require.NoError(t, err)
		hits, gotTr, r, err := storetest.DiscoverUnbudgeted(t, s, "invocie", limit, querystore.SearchOptions{})
		require.NoError(t, err)
		require.Equal(t, ordinary, hits)
		require.Equal(t, tr, gotTr)
		require.Equal(t, querystore.FuzzyReceipt{Status: "not_run", Reasons: []string{"result_limit"}}, r)
	}
}

func TestSearchDiscoverySupplementalAndPaths(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	nested := storetest.MustDir(t, s, s.RootID(), "資料")
	cases := storetest.MustDir(t, s, nested.ID, "cases")
	acme := storetest.MustDir(t, s, cases.ID, "acme")
	target := discoveryFile(t, s, acme.ID, "invoice.pdf")
	hits, _, receipt, err := storetest.DiscoverUnbudgeted(t, s, `"invocie"`, 20, querystore.SearchOptions{})
	require.NoError(t, err)
	require.Empty(t, hits)
	require.Equal(t, "not_run", receipt.Status)
	hits, _, receipt, err = storetest.DiscoverUnbudgeted(t, s, `"invocie`, 20, querystore.SearchOptions{})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, target.ID, hits[0].Node.ID)
	require.Equal(t, "complete", receipt.Status)
	for _, query := range []string{"invocie", "cases/acme/invocie", "caess/acme/invoice"} {
		hits, tr, r, err := storetest.DiscoverUnbudgeted(t, s, query, 20, querystore.SearchOptions{})
		require.NoError(t, err)
		require.False(t, tr)
		require.Equal(t, "complete", r.Status)
		require.Len(t, hits, 1)
		require.Equal(t, target.ID, hits[0].Node.ID)
		require.Equal(t, "/資料/cases/acme/invoice.pdf", hits[0].Path)
		source := "fuzzy_name"
		if strings.Contains(query, "/") {
			source = "fuzzy_path"
		}
		require.Equal(t, source, hits[0].Match)
	}
	for _, query := range []string{"/cases/acme/invoice", "caess/acme/invocie"} {
		h, _, _, err := storetest.DiscoverUnbudgeted(t, s, query, 20, querystore.SearchOptions{})
		require.NoError(t, err)
		require.Empty(t, h)
	}
	// Ineligible supplemental queries must still preserve ordinary hits.
	for _, query := range []string{"inv", "資料"} {
		ordinary, ordinaryTruncated, err := s.SearchPageWithOptions(ctx, query, 20, querystore.SearchOptions{})
		require.NoError(t, err)
		require.NotEmpty(t, ordinary)
		hits, truncated, receipt, err := storetest.DiscoverUnbudgeted(t, s, query, 20, querystore.SearchOptions{})
		require.NoError(t, err)
		require.Equal(t, ordinary, hits)
		require.Equal(t, ordinaryTruncated, truncated)
		require.Equal(t, querystore.FuzzyReceipt{Status: "not_run", Reasons: []string{"query_ineligible"}}, receipt)
	}
	_, _, r, err := storetest.DiscoverUnbudgeted(t, s, "ab", 20, querystore.SearchOptions{})
	require.NoError(t, err)
	require.Equal(t, querystore.FuzzyReceipt{Status: "not_run", Reasons: []string{"query_ineligible"}}, r)
	blank, _, _, err := storetest.DiscoverUnbudgeted(t, s, " ", 20, querystore.SearchOptions{})
	require.ErrorIs(t, err, querystore.ErrFuzzyQuery)
	require.Nil(t, blank)
	// Text outside the supplemental syntax keeps ordinary search working.
	for _, query := range []string{"acme/", "acme//", "../acme"} {
		ordinary, _, err := s.SearchPageWithOptions(ctx, query, 20, querystore.SearchOptions{})
		require.NoError(t, err)
		require.NotEmpty(t, ordinary, query)
		hits, _, receipt, err := storetest.DiscoverUnbudgeted(t, s, query, 20, querystore.SearchOptions{})
		require.NoError(t, err)
		require.Equal(t, ordinary, hits)
		require.Equal(t, querystore.FuzzyReceipt{Status: "not_run", Reasons: []string{"query_ineligible"}}, receipt)
	}
}

// The FTS anchor is only a safe candidate superset when SQLite splits every
// matcher-comparable name into the same words as FuzzyWords.
func TestFuzzyComparableNamesMatchFTSTokens(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	names := []string{
		"Screenshot 2026-01-01 at 10.00.00\u202fAM.png", "invoice – final.pdf",
		"Invoice’s copy.pdf", "a©b€c·d\u200be\U0001F600f.txt", "plain_name-2026.txt",
		"café.pdf", "cas\u0300t.pdf", "m²n.pdf", "oⅠp.pdf", "q\ue000r.pdf", "w\ufe0fx.pdf",
	}
	ids := map[int64]string{}
	for _, name := range names {
		ids[discoveryFile(t, s, s.RootID(), name).ID] = name
	}
	_, err := s.WriteDB.ExecContext(ctx,
		`CREATE VIRTUAL TABLE temp.nodes_fts_terms USING fts5vocab(main, nodes_fts, instance)`)
	require.NoError(t, err)
	rows, err := s.WriteDB.QueryContext(ctx,
		`SELECT doc, term FROM temp.nodes_fts_terms ORDER BY doc, offset`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	terms := map[int64][]string{}
	for rows.Next() {
		var doc int64
		var term string
		require.NoError(t, rows.Scan(&doc, &term))
		terms[doc] = append(terms[doc], term)
	}
	require.NoError(t, rows.Err())
	compared := 0
	for id, name := range ids {
		if querystore.FuzzyComparable(name) {
			compared++
			require.Equal(t, querystore.FuzzyWords(name), terms[id], name)
		}
	}
	require.Equal(t, 5, compared)
}

func TestSearchDiscoveryNonASCIISeparators(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	screenshot := discoveryFile(t, s, s.RootID(), "Screenshot 2026-01-01 at 10.00.00\u202fAM.png")
	hits, _, receipt, err := storetest.DiscoverUnbudgeted(t, s, "screnshot", 20, querystore.SearchOptions{})
	require.NoError(t, err)
	require.Equal(t, "complete", receipt.Status)
	require.Len(t, hits, 1)
	require.Equal(t, screenshot.ID, hits[0].Node.ID)
}

func TestSearchDiscoveryScopeAndSnapshot(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	scope := storetest.MustDir(t, s, s.RootID(), "cases")
	target := discoveryFile(t, s, scope.ID, "invoice.pdf")
	discoveryFile(t, s, s.RootID(), "invoice-other.pdf")
	tag := storetest.MustTag(t, s, "reviewed")
	storetest.MustAssignTag(t, s, tag.ID, target.ID, target.Revision)
	opts := querystore.SearchOptions{UnderNodeID: scope.ID, TagID: tag.ID, MIMEType: "APPLICATION/PDF", ModifiedSince: target.ModifiedAt, ModifiedBefore: time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano), ContentVersionIDs: []string{target.CurrentVersionID}}
	h, _, _, err := storetest.DiscoverUnbudgeted(t, s, "invocie", 20, opts)
	require.NoError(t, err)
	require.Len(t, h, 1)
	require.Equal(t, target.ID, h[0].Node.ID)
	opts.ModifiedBefore = target.ModifiedAt
	opts.ModifiedSince = ""
	h, _, _, err = storetest.DiscoverUnbudgeted(t, s, "invocie", 20, opts)
	require.NoError(t, err)
	require.Empty(t, h)
	h, _, _, err = storetest.DiscoverUnbudgeted(t, s, "invocie", 20, querystore.SearchOptions{UnderNodeID: target.ID})
	require.Nil(t, h)
	require.ErrorIs(t, err, corestore.ErrNotDir)
	// Establish the supplemental transaction, mutate via the real writer, then
	// let candidate selection and paths finish inside the existing snapshot.
	deps := s.DiscoveryDependencies()
	// The injected writer proves snapshot isolation, not deadline performance.
	deps.Budget = context.WithCancel
	deps.Normalize = func(child context.Context, q corestore.RowQuerier, o querystore.SearchOptions) (querystore.SearchOptions, error) {
		normalized, e := s.NormalizeSearchOptionsWithQuerier(child, q, o)
		if e != nil {
			return normalized, e
		}
		var count int
		require.NoError(t, q.QueryRowContext(child, "SELECT count(*) FROM nodes").Scan(&count))
		current, e := s.NodeByID(ctx, scope.ID)
		require.NoError(t, e)
		_, _, e = s.Move(ctx, scope.ID, s.RootID(), "renamed", current.Revision)
		require.NoError(t, e)
		return normalized, nil
	}
	h, _, _, err = s.DiscoverySearchPage(ctx, "invocie", 20, querystore.SearchOptions{UnderNodeID: scope.ID}, deps)
	require.NoError(t, err)
	require.Len(t, h, 1)
	require.Equal(t, "/cases/invoice.pdf", h[0].Path)
	h, _, _, err = storetest.DiscoverUnbudgeted(t, s, "invocie", 20, querystore.SearchOptions{UnderNodeID: scope.ID})
	require.NoError(t, err)
	require.Equal(t, "/renamed/invoice.pdf", h[0].Path)
	current := storetest.MustNode(t, s, target.ID)
	storetest.MustTrash(t, s, target.ID, current.Revision)
	h, _, _, err = storetest.DiscoverUnbudgeted(t, s, "invocie", 20, querystore.SearchOptions{UnderNodeID: scope.ID})
	require.NoError(t, err)
	require.Empty(t, h)
}

// A child deadline while normalizing is covered by
// TestSearchDiscoveryRollbackOutcomes. Production never cancels the child
// before discovery returns, so these cases only expire or cancel the parent.
func TestSearchDiscoveryCancellation(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"expired", "parent", "validation"} {
		t.Run(phase, func(t *testing.T) {
			s := storetest.New(t)
			parent, cancelParent := context.WithCancel(t.Context())
			defer cancelParent()
			discoveryFile(t, s, s.RootID(), "invoice.pdf")
			discoveryFile(t, s, s.RootID(), "invocie.txt")
			ordinary, ordinaryTruncated, err := s.SearchPageWithOptions(parent, "invocie", 20, querystore.SearchOptions{})
			require.NoError(t, err)
			require.NotEmpty(t, ordinary, "timeout preservation needs an ordinary hit")
			deps := s.DiscoveryDependencies()
			deps.Budget = func(ctx context.Context) (context.Context, context.CancelFunc) {
				if phase == "expired" {
					child, cancel := context.WithDeadline(ctx, time.Time{})
					require.ErrorIs(t, child.Err(), context.DeadlineExceeded)
					return child, cancel
				}
				return context.WithTimeout(ctx, time.Minute)
			}
			// Snapshot acquisition and scope validation spend the budget too.
			check := func(child context.Context) {
				require.NotEqual(t, parent, child)
				_, ok := child.Deadline()
				require.True(t, ok)
			}
			if phase != "expired" {
				deps.BeginRead = func(child context.Context) (*sql.Tx, error) {
					check(child)
					return s.DB.BeginTx(child, &sql.TxOptions{ReadOnly: true})
				}
				deps.Normalize = func(child context.Context, q corestore.RowQuerier, o querystore.SearchOptions) (querystore.SearchOptions, error) {
					check(child)
					if phase == "validation" {
						return querystore.SearchOptions{}, corestore.ErrNotDir
					}
					cancelParent()
					var value int
					if e := q.QueryRowContext(child, "SELECT 1").Scan(&value); e != nil {
						return querystore.SearchOptions{}, e
					}
					return s.NormalizeSearchOptionsWithQuerier(child, q, o)
				}
			}
			h, truncated, r, err := s.DiscoverySearchPage(parent, "invocie", 20, querystore.SearchOptions{}, deps)
			switch phase {
			case "parent":
				require.ErrorIs(t, err, context.Canceled)
			case "validation":
				require.ErrorIs(t, err, corestore.ErrNotDir)
			default:
				require.NoError(t, err)
				require.Equal(t, ordinary, h)
				require.Equal(t, ordinaryTruncated, truncated)
				require.Equal(t, querystore.FuzzyReceipt{Status: "limited", Reasons: []string{"time_budget"}}, r)
			}
		})
	}
}

func TestSearchDiscoveryRollbackOutcomes(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"child_deadline", "parent_cancellation", "unrelated_storage"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := storetest.New(t)
				parent, cancelParent := context.WithCancel(t.Context())
				defer cancelParent()
				discoveryFile(t, s, s.RootID(), "invoice.pdf")
				discoveryFile(t, s, s.RootID(), "invocie.txt")
				ordinary, ordinaryTruncated, err := s.SearchPageWithOptions(parent, "invocie", 20, querystore.SearchOptions{})
				require.NoError(t, err)
				require.NotEmpty(t, ordinary)
				deps := s.DiscoveryDependencies()
				deps.Normalize = func(child context.Context, q corestore.RowQuerier, _ querystore.SearchOptions) (querystore.SearchOptions, error) {
					switch outcome {
					case "parent_cancellation":
						cancelParent()
					default:
						// Fake time advances to the real discovery deadline without a sleep.
						<-child.Done()
						require.ErrorIs(t, child.Err(), context.DeadlineExceeded)
					}
					// Let database/sql finish its automatic rollback before observing
					// the transaction. A live query context exposes ErrTxDone instead
					// of short-circuiting at the canceled query context's preflight.
					synctest.Wait()
					var value int
					txErr := q.QueryRowContext(context.WithoutCancel(parent), "SELECT 1").Scan(&value)
					require.ErrorIs(t, txErr, sql.ErrTxDone)
					if outcome == "unrelated_storage" {
						return querystore.SearchOptions{}, corestore.ErrNotDir
					}
					return querystore.SearchOptions{}, fmt.Errorf("normalizing scope: %w", txErr)
				}
				hits, truncated, receipt, err := s.DiscoverySearchPage(parent, "invocie", 20, querystore.SearchOptions{}, deps)
				switch outcome {
				case "parent_cancellation":
					require.ErrorIs(t, err, context.Canceled)
				case "unrelated_storage":
					require.ErrorIs(t, err, corestore.ErrNotDir)
				default:
					require.NoError(t, err)
					require.Equal(t, ordinary, hits)
					require.Equal(t, ordinaryTruncated, truncated)
					require.Equal(t, querystore.FuzzyReceipt{Status: "limited", Reasons: []string{"time_budget"}}, receipt)
				}
			})
		})
	}
}

// Direct bounded inserts keep synthetic cap fixtures fast and free of blobs.
func discoveryNames(t *testing.T, s *store.Store, parent int64, count int) {
	t.Helper()
	tx, err := s.WriteDB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(t.Context(), `INSERT INTO nodes(parent_id,name,kind,revision,created_at,modified_at) VALUES(?,?,'dir',1,?,?)`)
	require.NoError(t, err)
	defer func() { _ = stmt.Close() }()
	for i := range count {
		_, err = stmt.ExecContext(t.Context(), parent, fmt.Sprintf("invoice-%04d", i), "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z")
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
}

func TestSearchDiscoveryLimits(t *testing.T) {
	t.Parallel()
	t.Run("candidate", func(t *testing.T) {
		s := storetest.New(t)
		discoveryNames(t, s, s.RootID(), 2048)
		h, tr, r, err := storetest.DiscoverUnbudgeted(t, s, "invocie", 1, querystore.SearchOptions{})
		require.NoError(t, err)
		require.Len(t, h, 1)
		require.True(t, tr)
		require.Equal(t, "complete", r.Status)
		discoveryFile(t, s, s.RootID(), "invoice-tail.pdf")
		_, tr, r, err = storetest.DiscoverUnbudgeted(t, s, "invocie", 1, querystore.SearchOptions{})
		require.NoError(t, err)
		require.True(t, tr)
		require.Equal(t, querystore.FuzzyReceipt{Status: "limited", Reasons: []string{"candidate_limit"}}, r)
		scoped := storetest.MustDir(t, s, s.RootID(), "scoped")
		target := discoveryFile(t, s, scoped.ID, "invoice.pdf")
		h, _, r, err = storetest.DiscoverUnbudgeted(t, s, "invocie", 20, querystore.SearchOptions{UnderNodeID: scoped.ID})
		require.NoError(t, err)
		require.Len(t, h, 1)
		require.Equal(t, target.ID, h[0].Node.ID)
		require.Equal(t, "complete", r.Status)
	})
	t.Run("name", func(t *testing.T) {
		s := storetest.New(t)
		discoveryFile(t, s, s.RootID(), "invoice-"+strings.Repeat("a", 504))
		discoveryFile(t, s, s.RootID(), "invoice-"+strings.Repeat("a", 505))
		h, _, r, err := storetest.DiscoverUnbudgeted(t, s, "invocie", 20, querystore.SearchOptions{})
		require.NoError(t, err)
		require.Len(t, h, 1)
		require.Equal(t, querystore.FuzzyReceipt{Status: "limited", Reasons: []string{"name_limit"}}, r)
	})
	t.Run("ancestors", func(t *testing.T) {
		s := storetest.New(t)
		parent := s.RootID()
		for i := range 64 {
			n := storetest.MustDir(t, s, parent, fmt.Sprintf("a%d", i))
			parent = n.ID
			if i == 62 {
				discoveryFile(t, s, parent, "invoice-ok.pdf")
			}
		}
		discoveryFile(t, s, parent, "invoice-deep.pdf")
		h, _, r, err := storetest.DiscoverUnbudgeted(t, s, "invocie", 20, querystore.SearchOptions{})
		require.NoError(t, err)
		require.Len(t, h, 1)
		require.Equal(t, querystore.FuzzyReceipt{Status: "limited", Reasons: []string{"path_limit"}}, r)
		// A path query compares a suffix the bounded walk already resolved, so
		// a deep candidate is either possibly matching or provably excluded.
		for _, tc := range []struct {
			query  string
			status string
		}{
			{"a63/invocie", "limited"}, {"other/invocie", "complete"},
			{"/a0/invocie", "complete"}, {"/a63/invocie", "complete"},
		} {
			h, _, r, err := storetest.DiscoverUnbudgeted(t, s, tc.query, 20, querystore.SearchOptions{})
			require.NoError(t, err)
			require.Empty(t, h, tc.query)
			require.Equal(t, tc.status, r.Status, tc.query)
		}
	})
	t.Run("path-bytes", func(t *testing.T) {
		for _, extra := range []int{0, 1} {
			s := storetest.New(t)
			parent := s.RootID()
			for range 7 {
				n := storetest.MustDir(t, s, parent, strings.Repeat("a", 512))
				parent = n.ID
			}
			n := storetest.MustDir(t, s, parent, strings.Repeat("b", 492+extra))
			discoveryFile(t, s, n.ID, "invoice.pdf")
			h, _, r, err := storetest.DiscoverUnbudgeted(t, s, "invocie", 20, querystore.SearchOptions{})
			require.NoError(t, err)
			if extra == 0 {
				require.Len(t, h, 1)
				require.Len(t, h[0].Path, 4096)
				require.Equal(t, "complete", r.Status)
			} else {
				require.Empty(t, h)
				require.Equal(t, querystore.FuzzyReceipt{Status: "limited", Reasons: []string{"path_limit"}}, r)
			}
		}
	})
	t.Run("known-suffix", func(t *testing.T) {
		// The oversized ancestor stops the walk after [wrong, invoice.pdf].
		s := storetest.New(t)
		huge := storetest.MustDir(t, s, s.RootID(), strings.Repeat("x", 600))
		wrong := storetest.MustDir(t, s, huge.ID, "wrong")
		discoveryFile(t, s, wrong.ID, "invoice.pdf")
		for _, tc := range []struct {
			query  string
			status string
		}{
			{"invocie", "limited"}, {"wrong/invocie", "limited"}, {"/x/wrong/invocie", "limited"},
			{"acme/invocie", "complete"}, {"foo/acme/invocie", "complete"},
			{"/wrong/invocie", "complete"},
		} {
			h, _, r, err := storetest.DiscoverUnbudgeted(t, s, tc.query, 20, querystore.SearchOptions{})
			require.NoError(t, err)
			require.Empty(t, h, tc.query)
			require.Equal(t, tc.status, r.Status, tc.query)
		}
	})
	t.Run("enormous-ancestor", func(t *testing.T) {
		s := storetest.New(t)
		n := storetest.MustDir(t, s, s.RootID(), strings.Repeat("x", 100000))
		discoveryFile(t, s, n.ID, "invoice.pdf")
		h, _, r, err := storetest.DiscoverUnbudgeted(t, s, "invocie", 20, querystore.SearchOptions{})
		require.NoError(t, err)
		require.Empty(t, h)
		require.Equal(t, querystore.FuzzyReceipt{Status: "limited", Reasons: []string{"path_limit"}}, r)
	})
}
