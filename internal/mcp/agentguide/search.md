# Find document evidence

## MCP search

Use `search_documents` with a query and an explicit scope. For example:

```json
{"query":"invoice 2026","filters":{},"mode":"lexical"}
```

`query` is required. Select exactly
one scope: `filters` (an empty object selects all current live files), or
`content_version_ids` containing 1–4,096 unique version IDs. Do not send both.
Use the tool schema for supported filters. The result `limit` is at most 100.

`profile` is optional. When you omit it, the server selects a profile the same
way `answer_question` does. The result's `profile` may be empty when lexical
search spans profiles; check `skipped_reasons` for `keyword_only_across_profiles`.
An unknown `profile` returns `processing_profile_unavailable` with available
names. The list fits the error size limit, so it may omit names; ask the
operator for any profile it does not show. `binding_id` requires `profile`. The operator configures profiles through
the CLI.

`mode` defaults to `auto`; explicit modes are `lexical`, `semantic` and `hybrid`.
Without `profile`, `auto` tries hybrid search. It can send the query text to a
query-capable provider under existing query-text consent, and it falls back to
lexical results when search by meaning is unavailable. With an explicit
`profile`, `auto` searches lexically. Read `requested_mode`, `actual_mode`,
`coverage`, `skipped_reasons` and `reranking` before interpreting the hits.
Degraded or incomplete retrieval can omit evidence. An empty result is not
proof that a document does not exist. Opt-in `rerank` sends the query and
bounded candidate excerpts to the configured provider under existing reranking
consent. No search argument grants consent.

To gather evidence for a question, call `answer_question` with a `question` and
`filters` or `content_version_ids`, not both. It returns matched `passages`,
`leads` and a `status`, and it writes no answer. `ANSWERED` means an excerpt
matched. It does not mean the excerpt answers the question. `NO_MATCH` does
not prove the vault lacks an answer, and `INCOMPLETE_COVERAGE` means evidence
may be missing.

To compare figures in a single scope, call `find_conflicts` with a configured
profile, for example:

```json
{"query":"cooling period","profile":"local","filters":{},"limit":10}
```

Here `local` is a profile configured by the operator. Get a profile name from
a prior `search_documents` result's `profile` field or from the operator.
If that field is empty or `skipped_reasons` includes
`keyword_only_across_profiles`, ask the operator for a profile or rerun
`search_documents` with a named profile.
Select exactly one scope: `filters` or `content_version_ids`. The example's
empty filters select all current live files. The tool searches lexically;
omit `mode`, which it does not accept. `limit` must be between 1 and 20.

For passages saying "The cooling period is 7 days." and "The cooling period
is 15 days.", the tool can return `CONFLICTING` with both quoted sentences.
Check each passage's `compared` flag and the result's `truncated` flag: an
uncompared passage or truncated search can leave the comparison incomplete.
Each figure's `passage` number is a 1-based position in the `passages` array,
not its `rank`. Use it to find the source, then verify the quote and its
context against that node and version.

`NOT_COMPARABLE` means the tool found no comparable pair; `NO_CONFLICT` means
it compared at least one pair and found no differing figures. For a pair to be
comparable, each sentence must contain one supported figure with the same kind
and unit, and the surrounding words must match. Paraphrases do not match;
ambiguous or incomplete sentences and sentences with multiple figures are
skipped. Only sentences touched by each search excerpt are eligible for
comparison, so `NO_CONFLICT` does not mean the documents agree. If no pair can
be compared, the result is `NOT_COMPARABLE`, not agreement. Neither status
establishes which source is correct.

Search results include exact node/version identities. Call `get_document` with
that pair, select an active rendition, and use `read_rendition_text` to verify text.
If there is no active rendition, follow the original-byte procedure in
`docbank_skills {"name":"workflow"}` to verify the source.
For outlines or focused sections use `get_text_outline` and `read_text_section`.
Use `resolve_text_citation` to resolve a retained text reference. Consult each
tool's schema for its exact selectors; a search excerpt alone is not full evidence.

## MCP differences

| CLI command | MCP tool | Difference |
| --- | --- | --- |
| `docbank search` | `search_documents` | Uses the processing search API with an optional profile and explicit scope. |
| `docbank document stat` | `get_document` | Requires the hit's node and version identities. |
| `docbank rendition window` | `read_rendition_text` | Requires vault/node/version/attachment identities; follows Unicode offsets. |

CLI `--agent` and `--json` are output flags, not MCP arguments. MCP does not
promise CLI folder hits, fuzzy flags, or plain-search fallback behavior. The
server selects the vault at startup; a call cannot change `DOCBANK_HOME`.
