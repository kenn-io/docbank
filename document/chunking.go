package document

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	maxTruncationSearchRunes = 4096
	maxNonMonotonicFitChecks = 4096
	maxGenerationWorkTokens  = int64(100_000_000)
	maxGenerationWorkBytes   = int64(16 << 30)
)

// RenditionChunkHeadingsFormatter includes evidence headings in each model input.
const RenditionChunkHeadingsFormatter = "rendition-chunk-headings/v1"

// InputPolicy is the resolved runtime form of one rendition-chunk binding: the
// operator's identity-bearing chunk policy, the tokenizer implementation that
// proves it, the sealed model-input contract, the lexical evidence identity,
// and the provider's hard rendered-input limits. Everything here enters the
// generation's policy fingerprint.
type InputPolicy struct {
	Chunk                      EmbeddingChunkPolicyV1
	Tokenizer                  Tokenizer
	ModelInput                 ModelInputContract
	LexicalEvidenceFingerprint string
	MaxInputTokens             int
	MaxInputBytes              int64
	AttachmentContext          *AttachmentContextSnapshot
}

// NewInputPolicy resolves one rendition-chunk binding into its runtime form.
// The tokenizer must report exactly the identity the binding declares.
func NewInputPolicy(binding EmbeddingBindingV1, tokenizer Tokenizer, lexicalEvidenceFingerprint string, attachment *AttachmentContextSnapshot) (InputPolicy, error) {
	if binding.InputKind != EmbeddingInputRenditionChunk || binding.Chunk == nil {
		return InputPolicy{}, errors.New("embedding input policy requires a rendition_chunk binding with a chunk policy")
	}
	policy := InputPolicy{
		Chunk: *binding.Chunk, Tokenizer: tokenizer, ModelInput: binding.ModelInput,
		LexicalEvidenceFingerprint: lexicalEvidenceFingerprint,
		MaxInputTokens:             binding.MaxInputTokens, MaxInputBytes: binding.MaxInputBytes,
		AttachmentContext: attachment,
	}
	if err := validateInputPolicy(policy); err != nil {
		return InputPolicy{}, err
	}
	return policy, nil
}

// GenerationLimits bound one BuildEmbeddingInputs call. They can only turn a
// generation into an error and never change a successful output, so they stay
// out of every fingerprint.
type GenerationLimits struct {
	MaxInputs              int
	MaxTotalContentTokens  int64
	MaxTotalRenderedTokens int64
	MaxTotalContentBytes   int64
	MaxTotalRenderedBytes  int64
	MaxFittingWorkTokens   int64
	MaxFittingWorkBytes    int64
}

func (limits GenerationLimits) totals() generationTotals {
	return generationTotals{limits.MaxTotalContentTokens, limits.MaxTotalRenderedTokens, limits.MaxTotalContentBytes, limits.MaxTotalRenderedBytes}
}

func validateInputPolicy(policy InputPolicy) error {
	if nilInterface(policy.Tokenizer) {
		return errors.New("embedding input policy requires a tokenizer")
	}
	if err := validateChunkPolicy(policy.Chunk); err != nil {
		return err
	}
	declared := TokenizerIdentity{Name: policy.Chunk.Tokenizer, Revision: policy.Chunk.TokenizerRevision}
	if identity := policy.Tokenizer.Identity(); identity != declared {
		return fmt.Errorf("tokenizer identity %s/%s does not match declared chunk policy %s/%s", identity.Name, identity.Revision, declared.Name, declared.Revision)
	}
	if err := validateProviderInputLimits(policy.MaxInputTokens, policy.MaxInputBytes); err != nil {
		return err
	}
	if err := validateModelInputContract(policy.ModelInput); err != nil || policy.ModelInput.Profile == "" {
		return errors.New("embedding input policy has invalid model-input contract")
	}
	if err := validateFingerprint(policy.LexicalEvidenceFingerprint, "lexical evidence fingerprint"); err != nil {
		return err
	}
	if policy.AttachmentContext != nil {
		return validateAttachmentContextSnapshot(*policy.AttachmentContext)
	}
	return nil
}

func validateGenerationLimits(limits GenerationLimits) error {
	if limits.MaxInputs < 1 || limits.MaxInputs > maxGeneratedInputs {
		return errors.New("embedding generated input limit is invalid")
	}
	for _, total := range []struct {
		name  string
		value int64
		limit int64
	}{
		{"content token", limits.MaxTotalContentTokens, maxGenerationTotalTokens},
		{"rendered token", limits.MaxTotalRenderedTokens, maxGenerationTotalTokens},
		{"content byte", limits.MaxTotalContentBytes, maxGenerationTotalBytes},
		{"rendered byte", limits.MaxTotalRenderedBytes, maxGenerationTotalBytes},
		{"fitting work token", limits.MaxFittingWorkTokens, maxGenerationWorkTokens},
		{"fitting work byte", limits.MaxFittingWorkBytes, maxGenerationWorkBytes},
	} {
		if total.value < 1 || total.value > total.limit {
			return fmt.Errorf("embedding aggregate %s limit is invalid", total.name)
		}
	}
	return nil
}

// BuildEmbeddingInputs derives provider inputs from canonical evidence only.
// It never reads a retained Markdown or YAML rendition.
func BuildEmbeddingInputs(evidence NormalizedEvidenceV1, policy InputPolicy, limits GenerationLimits) (EmbeddingInputGeneration, error) {
	if err := validateInputPolicy(policy); err != nil {
		return EmbeddingInputGeneration{}, err
	}
	if err := validateGenerationLimits(limits); err != nil {
		return EmbeddingInputGeneration{}, err
	}
	if _, checksum, err := MarshalNormalizedEvidenceV1(evidence); err != nil || checksum != evidence.Checksum {
		if err != nil {
			return EmbeddingInputGeneration{}, fmt.Errorf("validate normalized evidence: %w", err)
		}
		return EmbeddingInputGeneration{}, errors.New("normalized evidence checksum is invalid")
	}
	declaredIdentity := TokenizerIdentity{Name: policy.Chunk.Tokenizer, Revision: policy.Chunk.TokenizerRevision}
	tokens, naturalEnds, err := tokenizeEvidence(evidence, policy.Tokenizer)
	if err != nil {
		return EmbeddingInputGeneration{}, err
	}
	result := EmbeddingInputGeneration{
		Version: EmbeddingInputGenerationVersion, EvidenceChecksum: evidence.Checksum, Chunk: policy.Chunk,
		ModelInputFingerprint: policy.ModelInput.Fingerprint, LexicalEvidenceFingerprint: policy.LexicalEvidenceFingerprint,
		MaxInputTokens: policy.MaxInputTokens, MaxInputBytes: policy.MaxInputBytes,
		Inputs: make([]GeneratedEmbeddingInput, 0, min(limits.MaxInputs, len(tokens), len(evidence.Units)+len(tokens)/(policy.Chunk.MaxTokens-policy.Chunk.OverlapTokens))),
	}
	if policy.Chunk.Formatter == RenditionChunkHeadingsFormatter {
		result.Version = EmbeddingInputGenerationHeadingsVersion
	}
	if policy.AttachmentContext != nil {
		attachment := *policy.AttachmentContext
		result.AttachmentContext = &attachment
	}
	result.PolicyFingerprint, err = inputPolicyFingerprint(result.policyIdentity())
	if err != nil {
		return EmbeddingInputGeneration{}, err
	}
	fitter := newInputFitter(evidence, tokens, naturalEnds, policy, limits)
	chunk := policyChunkLimits(policy)
	var totals generationTotals
	for start := 0; start < len(tokens); {
		if len(result.Inputs) == limits.MaxInputs {
			return EmbeddingInputGeneration{}, errors.New("embedding generated input limit exceeded")
		}
		end := chooseChunkEnd(start, tokens[start].unitEnd, policy.Chunk.MaxTokens, policy.Chunk.OverlapTokens, naturalEnds)
		fitted, err := fitter.fit(start, end, chunk, len(result.Inputs))
		if err != nil {
			return EmbeddingInputGeneration{}, err
		}
		if !totals.add(fitted.input, limits.totals()) {
			return EmbeddingInputGeneration{}, errors.New("embedding generation exceeds aggregate limits")
		}
		result.Inputs = append(result.Inputs, fitted.input)
		start, err = fitter.advance(start, fitted)
		if err != nil {
			return EmbeddingInputGeneration{}, err
		}
	}
	if policy.Tokenizer.Identity() != declaredIdentity {
		return EmbeddingInputGeneration{}, errors.New("embedding tokenizer identity changed during generation")
	}
	result.TotalContentTokens, result.TotalRenderedTokens = totals.contentTokens, totals.renderedTokens
	result.TotalContentBytes, result.TotalRenderedBytes = totals.contentBytes, totals.renderedBytes
	result.Checksum, err = generationChecksum(result)
	if err != nil {
		return EmbeddingInputGeneration{}, err
	}
	return result, nil
}

// chunkLimits are the limits one input may consume. They come from the
// policy only: aggregate generation limits never shape an input, they can
// only reject the generation once its totals overflow.
type chunkLimits struct {
	contentTokens  int
	renderedTokens int
	contentBytes   int64
	renderedBytes  int64
}

func policyChunkLimits(policy InputPolicy) chunkLimits {
	return chunkLimits{
		contentTokens:  policy.Chunk.MaxTokens,
		renderedTokens: policy.MaxInputTokens,
		contentBytes:   policy.MaxInputBytes,
		renderedBytes:  policy.MaxInputBytes,
	}
}

// embeddingToken is one pre-tokenized range of a unit in both rune and byte
// offsets, so fitting probes never rescan the unit text from its start.
type embeddingToken struct {
	unitIndex int
	start     int
	end       int
	byteStart int
	byteEnd   int
	unitEnd   int
}

// tokenizeEvidence pre-tokenizes every unit separately so candidate cuts never
// combine natural units. naturalEnds[i] marks token index i as a preferred cut.
func tokenizeEvidence(evidence NormalizedEvidenceV1, tokenizer Tokenizer) ([]embeddingToken, []bool, error) {
	unitTokensByIndex := make([][]TokenBoundary, len(evidence.Units))
	total := 0
	for unitIndex, unit := range evidence.Units {
		runeCount := utf8.RuneCountInString(unit.Text)
		if runeCount == 0 {
			continue
		}
		remaining := maxEmbeddingTokensPerGeneration - total
		if remaining < 1 {
			return nil, nil, ErrTokenizerLimit
		}
		unitTokens, err := tokenizer.Tokenize(unit.Text, remaining)
		if err != nil {
			if errors.Is(err, ErrTokenizerLimit) {
				return nil, nil, ErrTokenizerLimit
			}
			return nil, nil, fmt.Errorf("tokenize evidence unit %d: %w", unitIndex, err)
		}
		if err := validateTokenBoundaries(unitTokens, runeCount, remaining); err != nil {
			return nil, nil, fmt.Errorf("tokenize evidence unit %d: %w", unitIndex, err)
		}
		unitTokensByIndex[unitIndex] = slices.Clone(unitTokens)
		total += len(unitTokens)
	}
	tokens := make([]embeddingToken, total)
	var naturalEnds []bool
	if total > 0 {
		naturalEnds = make([]bool, total+1)
	}
	base := 0
	for unitIndex, unit := range evidence.Units {
		unitTokens := unitTokensByIndex[unitIndex]
		if len(unitTokens) == 0 {
			continue
		}
		runeCount := utf8.RuneCountInString(unit.Text)
		unitEnd := base + len(unitTokens)
		cuts := naturalRuneEnds(unit, runeCount)
		for localIndex, token := range unitTokens {
			tokens[base+localIndex] = embeddingToken{unitIndex: unitIndex, start: token.Start, end: token.End, unitEnd: unitEnd}
			_, natural := cuts[token.End]
			naturalEnds[base+localIndex+1] = natural
		}
		naturalEnds[unitEnd] = true
		runeIndex, cursor := 0, base
		for byteIndex := range unit.Text {
			if runeIndex == tokens[cursor].end {
				tokens[cursor].byteEnd = byteIndex
				cursor++
				tokens[cursor].byteStart = byteIndex
			}
			runeIndex++
		}
		tokens[unitEnd-1].byteEnd = len(unit.Text)
		base = unitEnd
	}
	return tokens, naturalEnds, nil
}

func naturalRuneEnds(unit NormalizedEvidenceUnitV1, runeCount int) map[int]struct{} {
	result := map[int]struct{}{runeCount: {}}
	for _, region := range unit.Regions {
		result[region.TextRange.Start] = struct{}{}
		result[region.TextRange.End] = struct{}{}
	}
	for _, table := range unit.Tables {
		if len(table.Cells) == 0 {
			continue
		}
		start, end := table.Cells[0].TextRange.Start, table.Cells[0].TextRange.End
		for _, cell := range table.Cells[1:] {
			start = min(start, cell.TextRange.Start)
			end = max(end, cell.TextRange.End)
		}
		result[start] = struct{}{}
		result[end] = struct{}{}
	}
	return result
}

func chooseChunkEnd(start, total, budget, overlap int, naturalEnds []bool) int {
	hardEnd := min(total, start+budget)
	for candidate := hardEnd; candidate > start; candidate-- {
		if naturalEnds[candidate] && (candidate == total || candidate-start > overlap) {
			return candidate
		}
	}
	return hardEnd
}

func preferNaturalFitEnd(start, fittedEnd, overlap int, naturalEnds []bool) int {
	for candidate := fittedEnd; candidate > start; candidate-- {
		if naturalEnds[candidate] && candidate-start > overlap {
			return candidate
		}
	}
	return fittedEnd
}

// inputFitter turns pre-tokenized candidate ranges into exact provider inputs
// under one policy, charging every probe against the fitting work budget.
type inputFitter struct {
	evidence    NormalizedEvidenceV1
	tokens      []embeddingToken
	naturalEnds []bool
	policy      InputPolicy
	attachment  AttachmentContextSnapshot
	monotonic   bool
	work        fittingWorkBudget
}

type fittingWorkBudget struct {
	remainingTokens int64
	remainingBytes  int64
}

type fittedInput struct {
	input             GeneratedEmbeddingInput
	contentBoundaries []TokenBoundary
	end               int
	truncated         bool
}

var errProviderInputLimit = errors.New("provider input limit")
var errContentTokenLimit = errors.New("content token limit")

func fittingLimitError(err error) bool {
	return errors.Is(err, errProviderInputLimit) || errors.Is(err, errContentTokenLimit)
}

func newInputFitter(evidence NormalizedEvidenceV1, tokens []embeddingToken, naturalEnds []bool, policy InputPolicy, limits GenerationLimits) *inputFitter {
	fitter := &inputFitter{
		evidence: evidence, tokens: tokens, naturalEnds: naturalEnds, policy: policy,
		monotonic: policy.Tokenizer.PrefixTokenCountsMonotonic() && strings.HasSuffix(policy.ModelInput.Document.Template, modelInputContentSlot),
		work:      fittingWorkBudget{remainingTokens: limits.MaxFittingWorkTokens, remainingBytes: limits.MaxFittingWorkBytes},
	}
	if policy.AttachmentContext != nil {
		fitter.attachment = *policy.AttachmentContext
	}
	return fitter
}

func (fitter *inputFitter) fit(start, end int, limits chunkLimits, ordinal int) (fittedInput, error) {
	byteEnd, err := fitter.maximalByteFit(start, end, limits)
	if err != nil {
		return fittedInput{}, err
	}
	if byteEnd == 0 {
		return fitter.truncateOrReject(start, limits, ordinal)
	}
	candidates := []int{preferNaturalFitEnd(start, byteEnd, fitter.policy.Chunk.OverlapTokens, fitter.naturalEnds)}
	if candidates[0] != byteEnd {
		candidates = append(candidates, byteEnd)
	}
	for _, candidateEnd := range candidates {
		input, contentBoundaries, err := fitter.make(fitter.tokens[start:candidateEnd], limits, ordinal)
		if err == nil {
			return fittedInput{input: input, contentBoundaries: contentBoundaries, end: candidateEnd}, nil
		}
		if !fittingLimitError(err) {
			return fittedInput{}, err
		}
	}
	bestEnd, err := fitter.tokenFit(start, byteEnd, limits, ordinal)
	if err != nil {
		return fittedInput{}, err
	}
	if bestEnd == 0 {
		return fitter.truncateOrReject(start, limits, ordinal)
	}
	input, contentBoundaries, err := fitter.make(fitter.tokens[start:bestEnd], limits, ordinal)
	if err != nil {
		return fittedInput{}, fmt.Errorf("validate fitted embedding input: %w", err)
	}
	return fittedInput{input: input, contentBoundaries: contentBoundaries, end: bestEnd}, nil
}

// advance returns the next chunk start, moving the source rune cursor by the
// exact emitted tokenization so overlap is measured in real tokens.
func (fitter *inputFitter) advance(start int, fitted fittedInput) (int, error) {
	overlap := fitter.policy.Chunk.OverlapTokens
	if fitted.truncated || fitted.end == fitter.tokens[start].unitEnd || overlap == 0 {
		return fitted.end, nil
	}
	if len(fitted.contentBoundaries) <= overlap {
		return 0, errors.New("provider limits cannot preserve configured token overlap")
	}
	desiredRuneStart := fitted.input.SourceSpan.CharStart + fitted.contentBoundaries[len(fitted.contentBoundaries)-overlap].Start
	// Exact tokenization can place the overlap boundary inside the current
	// pre-tokenized token. The token index may stay unchanged, but the source
	// rune cursor must always advance.
	if desiredRuneStart <= fitter.tokens[start].start {
		return 0, errors.New("exact token overlap does not advance within the source unit")
	}
	next := start
	for next < fitted.end && fitter.tokens[next].end <= desiredRuneStart {
		next++
	}
	if next == fitted.end {
		return 0, errors.New("exact token overlap does not advance within the source unit")
	}
	fitter.tokens[next] = fitter.tokenFrom(fitter.tokens[next], desiredRuneStart)
	return next, nil
}

// tokenFrom moves a token's start forward to runeStart, scanning only the
// bytes inside that token.
func (fitter *inputFitter) tokenFrom(token embeddingToken, runeStart int) embeddingToken {
	text := fitter.evidence.Units[token.unitIndex].Text
	token.byteStart = advanceRunes(text, token.byteStart, runeStart-token.start)
	token.start = runeStart
	return token
}

// tokenUntil shortens a token to end at runeEnd, scanning only the bytes
// inside that token.
func (fitter *inputFitter) tokenUntil(token embeddingToken, runeEnd int) embeddingToken {
	text := fitter.evidence.Units[token.unitIndex].Text
	token.byteEnd = advanceRunes(text, token.byteStart, runeEnd-token.start)
	token.end = runeEnd
	return token
}

func advanceRunes(text string, byteOffset, runes int) int {
	for range runes {
		_, size := utf8.DecodeRuneInString(text[byteOffset:])
		byteOffset += size
	}
	return byteOffset
}

func (fitter *inputFitter) maximalByteFit(start, end int, limits chunkLimits) (int, error) {
	low, high := start+1, end
	bestEnd := 0
	for low <= high {
		candidate := low + (high-low)/2
		fits, err := fitter.fitsByteLimits(fitter.tokens[start:candidate], limits)
		if err != nil {
			return 0, err
		}
		if fits {
			bestEnd = candidate
			low = candidate + 1
		} else {
			high = candidate - 1
		}
	}
	return bestEnd, nil
}

func (fitter *inputFitter) fitsByteLimits(tokens []embeddingToken, limits chunkLimits) (bool, error) {
	_, content, heading, err := fitter.tokenMetadata(tokens)
	if err != nil {
		return false, err
	}
	contentBytes := int64(len(content))
	contentRunes := int64(tokens[len(tokens)-1].end - tokens[0].start)
	prefix := fitter.headingContext(heading, "")
	if err := fitter.work.consume([]int64{contentBytes, int64(len(prefix))}, []int64{contentRunes, int64(utf8.RuneCountInString(prefix))}); err != nil {
		return false, err
	}
	if contentBytes > limits.contentBytes {
		return false, nil
	}
	return renderedDocumentByteLength(fitter.policy.ModelInput.Document, fitter.attachment, contentBytes+int64(len(prefix))) <= limits.renderedBytes, nil
}

// tokenFit finds the longest prefix of tokens[start:end) that fits every
// token limit; it returns 0 when no prefix longer than the first token fits.
func (fitter *inputFitter) tokenFit(start, end int, limits chunkLimits, ordinal int) (int, error) {
	if fitter.monotonic {
		low, high := start+1, end-1
		bestEnd := 0
		for low <= high {
			candidate := low + (high-low)/2
			_, _, err := fitter.make(fitter.tokens[start:candidate], limits, ordinal)
			if err == nil {
				bestEnd = candidate
				low = candidate + 1
				continue
			}
			if !fittingLimitError(err) {
				return 0, err
			}
			high = candidate - 1
		}
		return bestEnd, nil
	}
	lower := max(start+1, end-maxNonMonotonicFitChecks)
	for candidate := end - 1; candidate >= lower; candidate-- {
		_, _, err := fitter.make(fitter.tokens[start:candidate], limits, ordinal)
		if err == nil {
			return candidate, nil
		}
		if !fittingLimitError(err) {
			return 0, err
		}
	}
	if lower > start+1 {
		return 0, errors.New("non-monotonic tokenizer fit search exceeds bounded checks")
	}
	return 0, nil
}

func (fitter *inputFitter) truncateOrReject(start int, limits chunkLimits, ordinal int) (fittedInput, error) {
	if fitter.policy.Chunk.TruncationPolicy == TruncationPolicyReject {
		return fittedInput{}, errors.New("indivisible token exceeds content budget, provider limits, or aggregate limits")
	}
	input, contentBoundaries, err := fitter.truncate(fitter.tokens[start], limits, ordinal)
	if err != nil {
		return fittedInput{}, err
	}
	input.Truncated = true
	return fittedInput{input: input, contentBoundaries: contentBoundaries, end: start + 1, truncated: true}, nil
}

func (fitter *inputFitter) truncate(token embeddingToken, limits chunkLimits, ordinal int) (GeneratedEmbeddingInput, []TokenBoundary, error) {
	if token.end-token.start > maxTruncationSearchRunes {
		return GeneratedEmbeddingInput{}, nil, errors.New("indivisible token exceeds bounded truncation search")
	}
	byteEnd, err := fitter.maximalTruncatedByteFit(token, limits)
	if err != nil {
		return GeneratedEmbeddingInput{}, nil, err
	}
	if byteEnd == 0 {
		return GeneratedEmbeddingInput{}, nil, errors.New("provider or aggregate limits cannot hold attachment context and one source rune")
	}
	prefix := func(end int) []embeddingToken {
		return []embeddingToken{fitter.tokenUntil(token, end)}
	}
	input, contentBoundaries, err := fitter.make(prefix(byteEnd), limits, ordinal)
	if err == nil {
		return input, contentBoundaries, nil
	}
	if !fittingLimitError(err) {
		return GeneratedEmbeddingInput{}, nil, err
	}
	bestEnd, err := fitter.truncatedTokenFit(token.start+1, byteEnd-1, prefix, limits, ordinal)
	if err != nil {
		return GeneratedEmbeddingInput{}, nil, err
	}
	if bestEnd == 0 {
		return GeneratedEmbeddingInput{}, nil, errors.New("provider or aggregate limits cannot hold attachment context and one source rune")
	}
	validated, validatedBoundaries, err := fitter.make(prefix(bestEnd), limits, ordinal)
	if err != nil {
		return GeneratedEmbeddingInput{}, nil, fmt.Errorf("validate truncated embedding input: %w", err)
	}
	return validated, validatedBoundaries, nil
}

func (fitter *inputFitter) truncatedTokenFit(low, high int, prefix func(int) []embeddingToken, limits chunkLimits, ordinal int) (int, error) {
	if fitter.monotonic {
		bestEnd := 0
		for low <= high {
			candidateEnd := low + (high-low)/2
			_, _, err := fitter.make(prefix(candidateEnd), limits, ordinal)
			if err == nil {
				bestEnd = candidateEnd
				low = candidateEnd + 1
				continue
			}
			if !fittingLimitError(err) {
				return 0, err
			}
			high = candidateEnd - 1
		}
		return bestEnd, nil
	}
	for candidateEnd := high; candidateEnd >= low; candidateEnd-- {
		_, _, err := fitter.make(prefix(candidateEnd), limits, ordinal)
		if err == nil {
			return candidateEnd, nil
		}
		if !fittingLimitError(err) {
			return 0, err
		}
	}
	return 0, nil
}

func (fitter *inputFitter) maximalTruncatedByteFit(token embeddingToken, limits chunkLimits) (int, error) {
	low, high := token.start+1, token.end-1
	bestEnd := 0
	for low <= high {
		candidateEnd := low + (high-low)/2
		fits, err := fitter.fitsByteLimits([]embeddingToken{fitter.tokenUntil(token, candidateEnd)}, limits)
		if err != nil {
			return 0, err
		}
		if fits {
			bestEnd = candidateEnd
			low = candidateEnd + 1
		} else {
			high = candidateEnd - 1
		}
	}
	return bestEnd, nil
}

// make builds one exact input from a token range: it reconstructs the content
// from source runes, re-tokenizes it against the content budget, renders the
// document envelope, and re-counts the rendered input against provider limits.
func (fitter *inputFitter) make(tokens []embeddingToken, limits chunkLimits, ordinal int) (GeneratedEmbeddingInput, []TokenBoundary, error) {
	span, content, heading, err := fitter.tokenMetadata(tokens)
	if err != nil {
		return GeneratedEmbeddingInput{}, nil, err
	}
	encoder := fitter.policy.ModelInput.Document
	contentBytes := int64(len(content))
	prefix := fitter.headingContext(heading, "")
	renderedBytes := contentBytes + int64(len(prefix))
	if contentBytes > limits.contentBytes || renderedDocumentByteLength(encoder, fitter.attachment, renderedBytes) > limits.renderedBytes {
		return GeneratedEmbeddingInput{}, nil, errProviderInputLimit
	}
	contentRunes := int64(tokens[len(tokens)-1].end - tokens[0].start)
	renderedRunes := contentRunes + int64(utf8.RuneCountInString(prefix))
	if err := fitter.work.consume(
		[]int64{contentBytes, contextualizedDocumentByteLength(fitter.attachment, renderedBytes), renderedDocumentByteLength(encoder, fitter.attachment, renderedBytes)},
		[]int64{contentRunes, contextualizedDocumentRuneLength(fitter.attachment, renderedRunes), renderedDocumentRuneLength(encoder, fitter.attachment, renderedRunes)},
	); err != nil {
		return GeneratedEmbeddingInput{}, nil, err
	}
	contentBoundaries, err := fitter.policy.Tokenizer.Tokenize(content, limits.contentTokens)
	if errors.Is(err, ErrTokenizerLimit) {
		return GeneratedEmbeddingInput{}, nil, errContentTokenLimit
	}
	if err != nil {
		return GeneratedEmbeddingInput{}, nil, fmt.Errorf("tokenize exact embedding content: %w", err)
	}
	if err := validateTokenBoundaries(contentBoundaries, utf8.RuneCountInString(content), limits.contentTokens); err != nil {
		if errors.Is(err, ErrTokenizerLimit) {
			return GeneratedEmbeddingInput{}, nil, errContentTokenLimit
		}
		return GeneratedEmbeddingInput{}, nil, fmt.Errorf("validate exact embedding content tokens: %w", err)
	}
	rendered := fitter.policy.ModelInput.EncodeDocument(contextualizeDocumentInput(fitter.attachment, fitter.headingContext(heading, content)))
	renderedTokens, err := countRenderedTokens(fitter.policy.Tokenizer, rendered, limits.renderedTokens)
	if errors.Is(err, ErrTokenizerLimit) || int64(len(rendered)) > limits.renderedBytes {
		return GeneratedEmbeddingInput{}, nil, errProviderInputLimit
	}
	if err != nil {
		return GeneratedEmbeddingInput{}, nil, fmt.Errorf("tokenize rendered embedding input: %w", err)
	}
	checksum := sha256Hex([]byte(rendered))
	return GeneratedEmbeddingInput{
		Key: generatedInputKey(ordinal, checksum), Content: content, Rendered: rendered,
		ContentTokens: len(contentBoundaries), RenderedTokens: renderedTokens, Checksum: checksum,
		HeadingPath: heading, SourceSpan: span,
	}, contentBoundaries, nil
}

// FormatRenditionHeadingContext prefixes the evidence headings to text.
func FormatRenditionHeadingContext(headings []string, text string) string {
	if len(headings) == 0 {
		return text
	}
	return strings.Join(headings, " / ") + "\n\n" + text
}

func (fitter *inputFitter) headingContext(headings []string, text string) string {
	if fitter.policy.Chunk.Formatter == RenditionChunkHeadingsFormatter {
		return FormatRenditionHeadingContext(headings, text)
	}
	return text
}

// tokenMetadata resolves a token range to its source span, the exact content
// substring, and the unit heading path.
func (fitter *inputFitter) tokenMetadata(tokens []embeddingToken) (ChunkSpan, string, []string, error) {
	if len(tokens) == 0 {
		return ChunkSpan{}, "", nil, errors.New("embedding input requires at least one token")
	}
	first, last := tokens[0], tokens[len(tokens)-1]
	if first.unitIndex != last.unitIndex || first.unitIndex < 0 || first.unitIndex >= len(fitter.evidence.Units) || first.start < 0 || last.end <= first.start {
		return ChunkSpan{}, "", nil, errors.New("embedding input tokens cross natural units")
	}
	unit := fitter.evidence.Units[first.unitIndex]
	if first.byteStart < 0 || last.byteEnd <= first.byteStart || last.byteEnd > len(unit.Text) {
		return ChunkSpan{}, "", nil, errors.New("embedding input token byte offsets leave the unit")
	}
	span := ChunkSpan{UnitIndex: first.unitIndex, CharStart: first.start, CharEnd: last.end}
	return span, unit.Text[first.byteStart:last.byteEnd], slices.Clone(unit.HeadingPath), nil
}

func (budget *fittingWorkBudget) consume(byteParts, tokenParts []int64) error {
	bytes, ok := boundedWorkTotal(byteParts, budget.remainingBytes)
	if !ok {
		return errors.New("embedding fitting work byte budget exceeded")
	}
	tokens, ok := boundedWorkTotal(tokenParts, budget.remainingTokens)
	if !ok {
		return errors.New("embedding fitting work token budget exceeded")
	}
	budget.remainingBytes -= bytes
	budget.remainingTokens -= tokens
	return nil
}

func boundedWorkTotal(parts []int64, limit int64) (int64, bool) {
	var total int64
	for _, part := range parts {
		if !addWithinAggregate(total, part, limit) {
			return 0, false
		}
		total += part
	}
	return total, true
}

func renderedDocumentByteLength(encoder ModelInputEncoder, attachment AttachmentContextSnapshot, contentBytes int64) int64 {
	if !strings.Contains(encoder.Template, modelInputContentSlot) {
		return math.MaxInt64
	}
	return int64(len(encoder.Template)-len(modelInputContentSlot)) + contextualizedDocumentByteLength(attachment, contentBytes)
}

func renderedDocumentRuneLength(encoder ModelInputEncoder, attachment AttachmentContextSnapshot, contentRunes int64) int64 {
	return int64(utf8.RuneCountInString(encoder.Template)-utf8.RuneCountInString(modelInputContentSlot)) + contextualizedDocumentRuneLength(attachment, contentRunes)
}

func contextualizedDocumentByteLength(attachment AttachmentContextSnapshot, contentBytes int64) int64 {
	return contentBytes + int64(len(contextualizeDocumentInput(attachment, "")))
}

func contextualizedDocumentRuneLength(attachment AttachmentContextSnapshot, contentRunes int64) int64 {
	return contentRunes + int64(utf8.RuneCountInString(contextualizeDocumentInput(attachment, "")))
}

// contextualizeDocumentInput prefixes declared human-authored context. The
// prefix is fixed by EmbeddingInputGenerationVersion.
func contextualizeDocumentInput(attachment AttachmentContextSnapshot, content string) string {
	if attachment == (AttachmentContextSnapshot{}) {
		return content
	}
	var contextualized strings.Builder
	if attachment.Title != "" {
		contextualized.WriteString("Title: ")
		contextualized.WriteString(attachment.Title)
		contextualized.WriteByte('\n')
	}
	if attachment.Context != "" {
		contextualized.WriteString("Context: ")
		contextualized.WriteString(attachment.Context)
		contextualized.WriteByte('\n')
	}
	contextualized.WriteByte('\n')
	contextualized.WriteString(content)
	return contextualized.String()
}

func countRenderedTokens(tokenizer Tokenizer, rendered string, limit int) (int, error) {
	tokens, err := tokenizer.Tokenize(rendered, limit)
	if err != nil {
		return 0, err
	}
	if err := validateTokenBoundaries(tokens, utf8.RuneCountInString(rendered), limit); err != nil {
		return 0, err
	}
	return len(tokens), nil
}
