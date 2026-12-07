//go:build rerankeval

package rerankeval_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	embeddingeval "go.kenn.io/docbank/document/embedding/eval"
)

func TestPassagePreparationUsesOwningServiceSearch(t *testing.T) {
	profile, err := passageEmbeddingProfile()
	require.NoError(t, err)
	corpus := embeddingeval.Corpus{ID: "synthetic", Version: "1", Documents: []embeddingeval.Document{{ID: "a", Text: "clantern " + strings.Repeat("界", 600) + " lantern archive answer. " + strings.Repeat("界", 100)}}, Queries: []embeddingeval.Query{{ID: "q", Text: "lantern archive", Judgments: []embeddingeval.Judgment{{DocumentID: "a", Grade: 1}}}}}
	fixture, err := preparePassageCorpus(t.Context(), t.TempDir(), corpus, &passageFakeEmbeddings{descriptor: profile.Descriptor})
	require.NoError(t, err)
	defer func() { require.NoError(t, fixture.close()) }()
	prepared, err := fixture.prepare(t.Context(), corpus.Queries[0])
	require.NoError(t, err)
	report, err := fixture.service.Search(t.Context(), fixture.request("lantern archive"))
	require.NoError(t, err)
	require.Len(t, prepared.Candidates, 1)
	require.Equal(t, report.Results[0].Excerpt, prepared.Candidates[0].Excerpt)
	selected, diagnostics, err := prepared.Select(t.Context(), 3)
	require.NoError(t, err)
	require.NotEmpty(t, selected[0].Passages)
	require.Positive(t, diagnostics.Chunks+diagnostics.Lexical)
	require.NotEqual(t, corpus.Documents[0].Text, prepared.Candidates[0].Excerpt)
	for _, query := range []string{"lantern? missing?"} {
		t.Run(query, func(t *testing.T) {
			prepared, err := fixture.prepare(t.Context(), embeddingeval.Query{Text: query})
			require.NoError(t, err)
			selected, diagnostics, err := prepared.Select(t.Context(), 3)
			require.NoError(t, err)
			wantLexical := 1
			if query == "lantern? missing?" {
				wantLexical = 0
			}
			require.Equal(t, wantLexical, diagnostics.Lexical)
			require.Equal(t, 1, diagnostics.Chunks)
			require.Len(t, selected[0].Passages, wantLexical+1)
			for _, passage := range selected[0].Passages {
				require.Contains(t, passage, " lantern archive answer")
				require.LessOrEqual(t, len(passage), 1536)
			}
		})
	}
}

type passageFakeEmbeddings struct {
	descriptor document.EmbeddingDescriptor
	fail       bool
	calls      int
	queryCalls int
}

func (p *passageFakeEmbeddings) Descriptor() document.EmbeddingDescriptor { return p.descriptor }
func (p *passageFakeEmbeddings) Embed(_ context.Context, inputs []document.EmbeddingInput, _ document.EmbeddingAuthorization) (document.EmbeddingResult, error) {
	p.calls++
	if p.fail {
		return document.EmbeddingResult{}, errors.New("synthetic embedding failure")
	}
	var result document.EmbeddingResult
	for _, input := range inputs {
		if input.Role == document.EmbeddingRoleQuery {
			p.queryCalls++
		}
		values := make([]float32, p.descriptor.Dimension)
		values[0] = 1
		result.Vectors = append(result.Vectors, document.EmbeddingVector{Key: input.Key, Values: values})
	}
	return result, nil
}

func TestPassageBootstrapInterval(t *testing.T) {
	require.Equal(t, [2]float64{0.25, 0.25}, passageInterval([]float64{0.25, 0.25, 0.25}))
	// Binomial(10, 0.5) bootstrap means have exact 95% bounds of 0.2 and 0.8.
	interval := passageInterval([]float64{0, 0, 0, 0, 0, 1, 1, 1, 1, 1})
	require.InDeltaSlice(t, []float64{0.2, 0.8}, interval[:], 1e-12)
}

func passageLongCorpus() embeddingeval.Corpus {
	corpus := embeddingeval.Corpus{ID: "synthetic-long", Version: "20261030v1"}
	for i := range 24 {
		text := strings.Repeat("Ordinary synthetic filing discusses routine maintenance. ", 200) + fmt.Sprintf("Lantern archive record %d states that its access key is cerulean.", i)
		corpus.Documents = append(corpus.Documents, embeddingeval.Document{ID: strconv.Itoa(i), Text: text})
	}
	for i := range 4 {
		corpus.Queries = append(corpus.Queries, embeddingeval.Query{ID: strconv.Itoa(i), Text: fmt.Sprintf("lantern archive record %d access key", i), Judgments: []embeddingeval.Judgment{{DocumentID: strconv.Itoa(i), Grade: 1}}})
	}
	return corpus
}

func TestPassageGateRequiresEveryQueryAndControl(t *testing.T) {
	report := passageGateReport{}
	report.finish()
	require.Equal(t, "inconclusive", report.Summary.Decision)
	arm := embeddingeval.PassageArm{InputBytes: 200, LogicalBytes: 220, LocalTokens: 60, RequestBytes: 1024, Usage: embeddingeval.Usage{Latency: time.Millisecond}}
	// All arms permute the same candidates; document 0 is the sole positive.
	rankedArm := func(rank int) embeddingeval.PassageArm {
		value := arm
		for i := range 20 {
			value.Ranking = append(value.Ranking, strconv.Itoa(i))
		}
		value.Ranking[0], value.Ranking[rank-1] = value.Ranking[rank-1], value.Ranking[0]
		return value
	}
	score := func(observation *passageObservation) {
		metrics, err := embeddingeval.ScorePassageComparison(observation.Comparison, []embeddingeval.Judgment{{DocumentID: "0", Grade: 1}})
		require.NoError(t, err)
		observation.Metrics = metrics
		observation.NDCGAt10 = [4]*float64{&metrics.Baseline.NDCGAt10, &metrics.Current.NDCGAt10, &metrics.P1.NDCGAt10, &metrics.P3.NDCGAt10}
		observation.HitAt1 = [4]*float64{&metrics.Baseline.HitAt1, &metrics.Current.HitAt1, &metrics.P1.HitAt1, &metrics.P3.HitAt1}
	}
	observations := []passageObservation{}
	for _, sample := range []struct {
		name  string
		count int
	}{{"public", 100}, {"short", 2}, {"synthetic", 4}} {
		for query := range sample.count {
			for repeat := range 3 {
				current, p1 := 2+query%2, 2+query%2
				if repeat == 0 {
					current = 1
				}
				if repeat < 2 {
					p1 = 1
				}
				observation := passageObservation{
					Corpus: sample.name, Query: strconv.Itoa(query), Repeat: repeat, Proxy: query%2 == 0,
					Comparison: embeddingeval.PassageComparison{Baseline: rankedArm(3 - query%2).Ranking, Current: rankedArm(current), P1: rankedArm(p1), P3: rankedArm(1)},
				}
				score(&observation)
				observations = append(observations, observation)
			}
		}
	}
	report = passageGateReport{Observations: observations}
	report.finish()
	require.Equal(t, "pass", report.Summary.Decision)
	encoded, err := json.MarshalIndent(report.Summary, "", "  ")
	require.NoError(t, err)
	var published passageGateSummary
	require.NoError(t, json.Unmarshal(encoded, &published))
	for _, corpus := range []string{"public", "proxy", "short", "synthetic"} {
		wantNDCG := []float64{.5654648767857288, .7103099178571525, .8551549589285762, 1}
		if corpus == "proxy" {
			wantNDCG = []float64{.5, .7539531690476383, .8769765845238192, 1}
		}
		for arm, name := range []string{"no-rerank", "current", "p1", "p3"} {
			quality := published.Quality[corpus][arm]
			require.Equal(t, name, quality.Name)
			require.InDelta(t, wantNDCG[arm], quality.NDCGAt10, 1e-12)
			require.InDelta(t, []float64{0, 1.0 / 3, 2.0 / 3, 1}[arm], quality.HitAt1, 1e-12)
		}
	}
	markdown, err := report.markdown()
	require.NoError(t, err)
	require.Contains(t, markdown, string(encoded), "Markdown must publish the same four-arm values")
	require.Contains(t, markdown, "critical-span evidence: unavailable")
	raw, err := json.Marshal(report)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "CriticalMisses", "unknown evidence must not serialize as zero")
	report.Summary.Arms[0].MeanJSONBytes = math.NaN()
	_, err = report.markdown()
	require.Error(t, err, "nonfinite evidence must not silently publish empty JSON")
	for _, missing := range []string{"public", "short", "proxy"} {
		incomplete := make([]passageObservation, 0, len(observations))
		for _, observation := range observations {
			if observation.Corpus == missing && observation.Query == "0" {
				continue
			}
			if missing == "proxy" {
				query, err := strconv.Atoi(observation.Query)
				require.NoError(t, err)
				observation.Proxy = query < 29
			}
			incomplete = append(incomplete, observation)
		}
		report = passageGateReport{Observations: incomplete}
		report.finish()
		require.Equal(t, "inconclusive", report.Summary.Decision, missing)
	}
	for arm, selected := range []*embeddingeval.PassageArm{&observations[0].Comparison.P1, &observations[0].Comparison.P3} {
		original := *selected
		selected.Selection.Capped = true
		selected.Failure = "selection capped"
		selected.Ranking = observations[0].Comparison.Baseline
		report = passageGateReport{Observations: observations}
		report.finish()
		require.Equal(t, "inconclusive", report.Summary.Decision)
		require.True(t, report.Summary.Arms[arm].Selection.Capped, "aggregate must disclose the cap that makes the gate inconclusive")
		*selected = original
	}
	report = passageGateReport{Observations: observations[:len(observations)-3]}
	report.finish()
	require.Equal(t, "inconclusive", report.Summary.Decision, "all four synthetic control queries are required")
	for i := range observations {
		if observations[i].Corpus == "synthetic" {
			observations[i].Comparison.P3 = rankedArm(20)
			score(&observations[i])
		}
	}
	report = passageGateReport{Observations: observations}
	report.finish()
	require.Equal(t, "fail", report.Summary.Decision, "live control loss must gate the result")
	report = passageGateReport{Observations: observations[:len(observations)-1]}
	report.finish()
	require.Equal(t, "inconclusive", report.Summary.Decision)
}

func TestPassageSyntheticDriverKeepsFrozenBaselineAcrossRepeats(t *testing.T) {
	profile, err := passageEmbeddingProfile()
	require.NoError(t, err)
	report := passageGateReport{}
	provider := &passageFakeEmbeddings{descriptor: profile.Descriptor}
	corpus := passageLongCorpus()
	err = runPassageCorpus(t.Context(), t.TempDir(), "synthetic", corpus, provider, passageConstantRunner{}, &report)
	require.NoError(t, err)
	require.Equal(t, 4, provider.queryCalls, "each query is prepared once across three repeats")
	require.Len(t, report.Observations, 12)
	for i, o := range report.Observations {
		require.Empty(t, o.Failure)
		require.Len(t, o.Comparison.Baseline, 20)
		require.Equal(t, report.Observations[i-i%3].Comparison.Baseline, o.Comparison.Baseline)
	}
	encoded, err := json.Marshal(report)
	require.NoError(t, err)
	var saved struct {
		Versions map[string]map[string]string `json:"Versions"`
	}
	require.NoError(t, json.Unmarshal(encoded, &saved))
	require.Len(t, saved.Versions["synthetic"], 24, "external observations retain the exact corpus-to-vault mapping")
	for _, doc := range corpus.Documents {
		require.NotEmpty(t, saved.Versions["synthetic"][doc.ID])
	}
	for _, version := range report.Observations[0].Comparison.Baseline {
		require.Contains(t, slices.Collect(maps.Values(saved.Versions["synthetic"])), version)
	}
}

type passageConstantRunner struct {
	after func()
	fail  func() bool
}

func (r passageConstantRunner) RerankPassages(_ context.Context, _ string, inputs []embeddingeval.PassageInput) (embeddingeval.PassageScores, error) {
	if r.fail != nil && r.fail() {
		return embeddingeval.PassageScores{}, errors.New("synthetic arm failure")
	}
	scores := make([]embeddingeval.PassageScore, len(inputs))
	for i, input := range inputs {
		scores[i] = embeddingeval.PassageScore{DocumentID: input.DocumentID, Passage: input.Passage, Score: 1}
	}
	if r.after != nil {
		r.after()
	}
	return embeddingeval.PassageScores{Scores: scores}, nil
}

func TestPassageCancellationPreservesPartialReportAndClosesFixture(t *testing.T) {
	profile, err := passageEmbeddingProfile()
	require.NoError(t, err)
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt)
	defer stop()
	corpus := embeddingeval.Corpus{Documents: []embeddingeval.Document{{ID: "a", Text: "lantern archive answer"}}, Queries: []embeddingeval.Query{{ID: "first", Text: "lantern", Judgments: []embeddingeval.Judgment{{DocumentID: "a", Grade: 1}}}, {ID: "interrupted", Text: "archive", Judgments: []embeddingeval.Judgment{{DocumentID: "a", Grade: 1}}}}}
	root, output := t.TempDir(), t.TempDir()
	report := passageGateReport{}
	calls := 0
	err = runPassageCorpus(ctx, root, "short", corpus, &passageFakeEmbeddings{descriptor: profile.Descriptor}, passageConstantRunner{after: func() {
		calls++
		if calls == 10 {
			stop() // NotifyContext's stop cancels portably, including on Windows.
		}
	}}, &report)
	require.NoError(t, err)
	writePassageGateReport(t, output, &passageBudget{started: time.Now()}, &report)
	data, err := os.ReadFile(filepath.Join(output, "observations.json"))
	require.NoError(t, err)
	var saved passageGateReport
	require.NoError(t, json.Unmarshal(data, &saved))
	require.Len(t, saved.Observations, 6)
	require.Empty(t, saved.Observations[0].Failure)
	require.Len(t, saved.Observations[0].Comparison.Current.Ranking, 1)
	require.Contains(t, saved.Observations[3].Failure, "context canceled")
	require.Equal(t, "inconclusive", saved.Summary.Decision)
	require.NoError(t, os.RemoveAll(root), "fixture shutdown must release its files on Windows")
}

func TestPassagePreparationDoesNotRetryFailure(t *testing.T) {
	profile, err := passageEmbeddingProfile()
	require.NoError(t, err)
	provider := &passageFakeEmbeddings{descriptor: profile.Descriptor, fail: true}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err = preparePassageCorpus(ctx, t.TempDir(), embeddingeval.Corpus{Documents: []embeddingeval.Document{{ID: "a", Text: "synthetic failure input"}}}, provider)
	require.EqualError(t, err, "embedding preparation incomplete: state=failed phase=embedding code=input_rejected")
	require.Equal(t, 1, provider.calls, "a failed preparation call must be visible without retries")
}

func TestPassageLiveOutputCollisionPreservesEvidence(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"observations.json", "aggregate.json", "report.md"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("retained complete evidence"), 0600))
	}
	binary, err := os.Executable()
	require.NoError(t, err)
	repo, err := filepath.Abs("../..")
	require.NoError(t, err)
	link := filepath.Join(dir, "repo-link")
	if err := os.Symlink(repo, link); err != nil {
		t.Logf("symlink unavailable: %v", err)
		link = repo
	}
	repo, err = filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	cases := []struct{ output, failure string }{
		{dir, "output directory must not exist"},
		{repo, "output must be outside the repository"},
		{filepath.Join(link, "missing", "output"), "output must be outside the repository"},
		{filepath.Join(repo, ".superpowers", "rejected-output"), "output must be outside the repository"},
		{"relative-output", "output must be absolute"},
	}
	alias := filepath.Join(filepath.Dir(repo), strings.ToUpper(filepath.Base(repo)))
	original, err := os.Stat(repo)
	require.NoError(t, err)
	alternate, err := os.Stat(alias)
	if err == nil && alias != repo && os.SameFile(original, alternate) {
		cases = append(cases, struct{ output, failure string }{filepath.Join(alias, "missing", "output"), "output must be outside the repository"})
	} else {
		t.Log("repository volume does not provide this case alias")
	}
	for _, test := range cases {
		cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestLivePassageGate$", "-test.count=1")
		cmd.Env = []string{"RERANK_EVAL_LIVE=1", "RERANK_PASSAGE_OUTPUT=" + test.output, "RERANK_PASSAGE_CORPUS=" + filepath.Join(dir, "missing-corpus.json")}
		output, err := cmd.CombinedOutput()
		require.Error(t, err)
		require.Contains(t, string(output), test.failure)
		require.NotContains(t, string(output), "missing-corpus.json")
	}
	invalidCorpus := filepath.Join(dir, "invalid-corpus.json")
	require.NoError(t, os.WriteFile(invalidCorpus, []byte(`{"synthetic":true}`), 0600))
	for i, corpus := range []string{filepath.Join(dir, "missing-corpus.json"), invalidCorpus} {
		outputDir := filepath.Join(dir, fmt.Sprintf("rejected-%d", i))
		cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestLivePassageGate$", "-test.count=1")
		cmd.Env = []string{"RERANK_EVAL_LIVE=1", "RERANK_PASSAGE_OUTPUT=" + outputDir, "RERANK_PASSAGE_CORPUS=" + corpus}
		_, err := cmd.CombinedOutput()
		require.Error(t, err)
		_, err = os.Stat(outputDir)
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	for _, name := range []string{"observations.json", "aggregate.json", "report.md"} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		require.Equal(t, "retained complete evidence", string(got))
	}
}

func TestPassageSavedPreparationFailureMetricsUnavailable(t *testing.T) {
	profile, err := passageEmbeddingProfile()
	require.NoError(t, err)
	corpus := embeddingeval.Corpus{Documents: []embeddingeval.Document{{ID: "a", Text: "synthetic lantern"}}, Queries: []embeddingeval.Query{{ID: "q", Text: "", Judgments: []embeddingeval.Judgment{{DocumentID: "a", Grade: 1}}}}}
	report := passageGateReport{}
	require.NoError(t, runPassageCorpus(t.Context(), t.TempDir(), "short", corpus, &passageFakeEmbeddings{descriptor: profile.Descriptor}, passageConstantRunner{}, &report))
	output := t.TempDir()
	writePassageGateReport(t, output, &passageBudget{started: time.Now()}, &report)
	data, err := os.ReadFile(filepath.Join(output, "observations.json"))
	require.NoError(t, err)
	var saved struct {
		Observations []struct {
			NDCGAt10 [4]*float64 `json:"NDCGAt10"`
			HitAt1   [4]*float64 `json:"HitAt1"`
			Failure  string      `json:"Failure"`
		} `json:"Observations"`
		Summary struct {
			Decision string `json:"Decision"`
			Failures int    `json:"Failures"`
		} `json:"Summary"`
	}
	require.NoError(t, json.Unmarshal(data, &saved))
	require.Len(t, saved.Observations, 3)
	for _, observation := range saved.Observations {
		require.NotEmpty(t, observation.Failure)
		require.Equal(t, [4]*float64{}, observation.NDCGAt10)
		require.Equal(t, [4]*float64{}, observation.HitAt1)
	}
	require.Equal(t, "inconclusive", saved.Summary.Decision)
	require.Equal(t, 3, saved.Summary.Failures)
}

func TestPassageSavedOtherMetricAvailability(t *testing.T) {
	profile, err := passageEmbeddingProfile()
	require.NoError(t, err)
	for _, name := range []string{"early", "partial", "score"} {
		t.Run(name, func(t *testing.T) {
			corpus := embeddingeval.Corpus{Documents: []embeddingeval.Document{{ID: "a", Text: "synthetic lantern"}}, Queries: []embeddingeval.Query{{ID: "q", Text: "lantern", Judgments: []embeddingeval.Judgment{{DocumentID: "a", Grade: 1}}}}}
			var runner embeddingeval.PassageRunner = passageConstantRunner{}
			if name == "early" {
				runner = nil
			}
			if name == "score" {
				corpus.Queries[0].Judgments = nil
			}

			calls := 0
			if name == "partial" {
				runner = passageConstantRunner{fail: func() bool { calls++; return calls == 2 }}
			}
			report := passageGateReport{}
			require.NoError(t, runPassageCorpus(t.Context(), t.TempDir(), "short", corpus, &passageFakeEmbeddings{descriptor: profile.Descriptor}, runner, &report))
			output := t.TempDir()
			writePassageGateReport(t, output, &passageBudget{started: time.Now()}, &report)
			data, err := os.ReadFile(filepath.Join(output, "observations.json"))
			require.NoError(t, err)
			var saved struct {
				Observations []struct {
					NDCGAt10   [4]*float64 `json:"NDCGAt10"`
					HitAt1     [4]*float64 `json:"HitAt1"`
					Comparison struct {
						Baseline []string `json:"Baseline"`
						P1       struct {
							Failure string   `json:"Failure"`
							Ranking []string `json:"Ranking"`
						} `json:"P1"`
					} `json:"Comparison"`
				} `json:"Observations"`
				Summary struct {
					Decision string `json:"Decision"`
				} `json:"Summary"`
			}
			require.NoError(t, json.Unmarshal(data, &saved))
			require.Len(t, saved.Observations, 3)
			o := saved.Observations[0]
			require.Equal(t, "inconclusive", saved.Summary.Decision)
			for i := range 4 {
				available := name == "partial" && i != 2
				if available {
					require.NotNil(t, o.NDCGAt10[i])
					require.NotNil(t, o.HitAt1[i])
				} else {
					require.Nil(t, o.NDCGAt10[i])
					require.Nil(t, o.HitAt1[i])
				}
			}
			if name == "partial" {
				require.NotEmpty(t, o.Comparison.P1.Failure)
				require.Equal(t, o.Comparison.Baseline, o.Comparison.P1.Ranking)
			}
		})
	}
}

func TestPassageEmptyRankingIsMeasuredZero(t *testing.T) {
	comparison, err := embeddingeval.EvaluatePassages(t.Context(), "synthetic query", nil, passageConstantRunner{}, embeddingeval.PassageOptions{})
	require.NoError(t, err)
	metrics, err := embeddingeval.ScorePassageComparison(comparison, []embeddingeval.Judgment{{DocumentID: "missing", Grade: 1}})
	require.NoError(t, err)
	observation := passageObservation{Comparison: comparison, Metrics: metrics}
	for i, metric := range []*embeddingeval.MetricSet{&metrics.Baseline, &metrics.Current, &metrics.P1, &metrics.P3} {
		observation.NDCGAt10[i], observation.HitAt1[i] = &metric.NDCGAt10, &metric.HitAt1
	}
	data, err := json.Marshal(observation)
	require.NoError(t, err)
	var saved struct {
		NDCGAt10 [4]*float64 `json:"NDCGAt10"`
		HitAt1   [4]*float64 `json:"HitAt1"`
	}
	require.NoError(t, json.Unmarshal(data, &saved))
	for i := range 4 {
		require.NotNil(t, saved.NDCGAt10[i])
		require.Zero(t, *saved.NDCGAt10[i])
		require.NotNil(t, saved.HitAt1[i])
		require.Zero(t, *saved.HitAt1[i])
	}
}
