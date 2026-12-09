package mcp

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/answercard"
	"go.kenn.io/docbank/internal/daemonconn"
)

var answerCardsTool = toolDefinition{
	name: "match_answer_cards", title: "Match answer cards",
	description: "Match a question to owner-approved answer cards, checking current sources and exact quotations live. On no_match use search_documents. Card files found by raw search are not evidence.",
	schemas:     matchAnswerCardsSchemas,
}

type matchAnswerCardsOutput struct {
	answercard.MatchResult
	privateCache
}

func matchAnswerCards(ctx context.Context, lease *daemonLease, raw []byte) (matchAnswerCardsOutput, error) {
	var input struct {
		Question string `json:"question"`
		Root     string `json:"root"`
		Limit    int    `json:"limit"`
	}
	if err := decodeReadArguments(raw, &input); err != nil {
		return matchAnswerCardsOutput{}, err
	}
	if !utf8.ValidString(input.Question) || utf8.RuneCountInString(input.Question) > 300 || strings.TrimSpace(input.Question) == "" {
		return matchAnswerCardsOutput{}, invalidToolArgumentsError()
	}
	if input.Limit != 0 && (input.Limit < 1 || input.Limit > 10) {
		return matchAnswerCardsOutput{}, invalidToolArgumentsError()
	}
	root, err := answercard.NormalizeRoot(input.Root)
	if err != nil {
		return matchAnswerCardsOutput{}, invalidToolArgumentsError()
	}
	var limitErr error
	result, err := daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (answercard.MatchResult, error) {
		result, err := answercard.Match(ctx, c, input.Question, root, input.Limit)
		if errors.Is(err, answercard.ErrCardLimit) {
			limitErr = err
			return result, nil
		}
		return result, err
	})
	if err != nil {
		return matchAnswerCardsOutput{}, err
	}
	if limitErr != nil {
		return matchAnswerCardsOutput{}, limitErr
	}
	output := matchAnswerCardsOutput{MatchResult: result, privateCache: newPrivateCache()}
	const envelopeBudget = maxToolResponseBytes - 8<<10
	envelope, err := toolEnvelopeBytes(output, nil)
	if err != nil {
		return matchAnswerCardsOutput{}, err
	}
	if envelope > envelopeBudget {
		return matchAnswerCardsOutput{}, answercard.ErrCardLimit
	}
	return output, nil
}

func matchAnswerCardsSchemas() (schema, schema) {
	const nodeField, versionField, typeField, pathField, minField = "node_id", "content_version_id", "type", "path", "minimum"
	question := stringSchema(300)
	question["minLength"] = 1
	root := stringSchema(maxPathCharacters)
	root["pattern"] = "^/"
	citation, required := textCitationProperties()
	citation["quote"] = stringSchema(answercard.MaxBytes)
	required = append(required, "quote")
	match := objectSchema(schema{
		"card":             objectSchema(schema{nodeField: integerSchema(1, 0), versionField: uuidSchema(), pathField: stringSchema(maxPathCharacters)}, nodeField, versionField, pathField),
		"question":         question,
		"matched_phrasing": question,
		"score":            schema{typeField: "number", minField: answercard.MatchThreshold, "maximum": 1},
		"answer":           stringSchema(4000),
		"citations":        arraySchema(objectSchema(citation, required...), 16),
	}, "card", "question", "matched_phrasing", "score", "answer", "citations")
	excluded := objectSchema(schema{
		"stale":      integerSchema(0, answercard.MaxFiles),
		"draft":      integerSchema(0, answercard.MaxFiles),
		"invalid":    integerSchema(0, answercard.MaxFiles),
		"not_a_card": integerSchema(0, answercard.MaxFiles),
	}, "stale", "draft", "invalid", "not_a_card")
	return rootObjectSchema(schema{
			"question":       question,
			"root":           root,
			schemaLimitField: integerSchema(1, 10),
		}, "question"), rootObjectSchema(withPrivateCache(schema{
			"status":      enumSchema("matched", "no_match"),
			"matches":     arraySchema(match, 10),
			"excluded":    excluded,
			"stale_cards": arraySchema(objectSchema(schema{pathField: stringSchema(maxPathCharacters), "reason": stringSchema(answercard.MaxStaleReasonChars)}, pathField, "reason"), 10),
		}), cacheRequired("status", "matches", "excluded", "stale_cards")...)
}
