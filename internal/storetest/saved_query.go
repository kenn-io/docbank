package storetest

const SavedQueryFullExpression = `{
  "text": "tag:urgent AND (budget OR forecast)",
  "syntax": "advanced",
  "mode": "hybrid",
  "filters": {
    "paths": ["/zeta", "/alpha"],
    "tag_ids": ["11111111-1111-4111-8111-111111111111"],
    "modified_after": "2026-01-02T03:04:05+02:00",
    "size_min": 42
  },
  "sort": {"field": "modified_at", "direction": "desc"}
}`

const SavedHighlightPayload = `{"v":1,"terms":[{"text":"literal <mark>","color":"#aabbcc"}]}`
