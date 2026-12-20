package mcp

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"sync"
	"time"
	"uuid"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"go.kenn.io/docbank/docbank/provider"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/hostedvault"
)

// Hosted vault tools read a vault that a hosting provider serves through the
// daemon's /hosted route. The daemon adds this computer's credential for that
// vault, so an agent uses the same approval as Docbank on this computer.

const (
	maxHostedQueryCharacters = 1024
	maxHostedSearchHits      = 100
	maxHostedFolderItems     = 250
	maxHostedReadBytes       = 256 << 10
	defaultHostedReadBytes   = 64 << 10
	maxHostedProviders       = 64
	maxHostedVaults          = 500
	hostedDiscoverTimeout    = 30 * time.Second
)

var (
	hostedVaultsTool = toolDefinition{
		name: "list_hosted_vaults", title: "List hosted vaults", openWorld: true,
		description: "List connected hosting providers and the vaults each lets this computer open.",
		schemas:     hostedVaultsSchemas,
	}
	hostedSearchTool = toolDefinition{
		name: "search_hosted_vault", title: "Search hosted vault", openWorld: true,
		description: "Search a hosted vault by name and text-file words. An approval_required error has approval_url for the person to open.",
		schemas:     hostedSearchSchemas,
	}
	hostedFolderTool = toolDefinition{
		name: "list_hosted_folder", title: "List hosted folder", openWorld: true,
		description: "List a page of a hosted vault folder.",
		schemas:     hostedFolderSchemas,
	}
	hostedReadTool = toolDefinition{
		name: "read_hosted_document", title: "Read hosted document", openWorld: true,
		description: "Read up to 256 KiB of a hosted file as base64. Pass blob_hash and next_offset until eof; check SHA-256 against blob_hash.",
		schemas:     hostedReadSchemas,
	}
)

type hostedVaultInput struct {
	Provider string    `json:"provider"`
	VaultID  uuid.UUID `json:"vault_id"`
}

func hostedVaultInputProperties(properties schema) schema {
	properties["provider"] = schema{"type": "string", "pattern": "^[a-z0-9][a-z0-9_-]{0,62}$"} //nolint:goconst // JSON Schema vocabulary is intentionally repeated.
	properties[schemaVaultIDField] = anyUUIDSchema()
	return properties
}

type hostedItem struct {
	NodeID     int64  `json:"node_id"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Size       int64  `json:"size"`
	MediaType  string `json:"media_type,omitzero"`
	ModifiedAt string `json:"modified_at"`
}

func newHostedItem(node api.Node) hostedItem {
	return hostedItem{
		NodeID: node.ID, Name: node.Name, Kind: node.Kind, Size: node.Size,
		MediaType: node.MimeType, ModifiedAt: node.ModifiedAt,
	}
}

func hostedItemSchema() schema {
	return objectSchema(schema{
		schemaNodeIDField: integerSchema(1, 0), "name": stringSchema(0), conflictKindField: enumSchema("dir", "file"),
		schemaSizeField: integerSchema(0, 0), "media_type": stringSchema(255), "modified_at": stringSchema(64),
	}, schemaNodeIDField, "name", conflictKindField, schemaSizeField, "modified_at")
}

func hostedVaultsSchemas() (schema, schema) {
	input := rootObjectSchema(schema{})
	vault := objectSchema(schema{schemaVaultIDField: anyUUIDSchema(), "name": stringSchema(0)}, schemaVaultIDField, "name")
	provider := objectSchema(schema{
		"name": stringSchema(63), "vaults": arraySchema(vault, maxHostedVaults),
		"unavailable_code": stringSchema(64),
	}, "name", "vaults")
	output := rootObjectSchema(withPrivateCache(schema{"providers": arraySchema(provider, maxHostedProviders)}),
		cacheRequired("providers")...)
	return input, output
}

type hostedVaultsOutput struct {
	privateCache

	Providers []hostedProviderVaults `json:"providers"`
}

type hostedProviderVaults struct {
	Name   string             `json:"name"`
	Vaults []hostedVaultEntry `json:"vaults"`
	// UnavailableCode is the refusal code when the provider could not list
	// its vaults, such as sign_in_required.
	UnavailableCode string `json:"unavailable_code,omitzero"`
}

type hostedVaultEntry struct {
	VaultID uuid.UUID `json:"vault_id"`
	Name    string    `json:"name"`
}

func listHostedVaults(ctx context.Context, lease *daemonLease, raw []byte) (hostedVaultsOutput, error) {
	var input struct{}
	if err := decodeReadArguments(raw, &input); err != nil {
		return hostedVaultsOutput{}, err
	}
	return daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (hostedVaultsOutput, error) {
		providers, err := c.HostedProviders(ctx)
		if err != nil {
			return hostedVaultsOutput{}, err
		}
		entries, err := discoverHostedProviders(ctx, providers, hostedDiscoverTimeout,
			func(discoverCtx context.Context, providerName string) (hostedvault.DiscoveryResult, error) {
				// Each provider gets its own daemon connection (repeating
				// ownership proof when c is pinned) because a proven daemon
				// connection uses MaxConnsPerHost: 1 and a stalled provider
				// would otherwise block every other provider until the deadline.
				conn, err := c.TransferConnection(discoverCtx)
				if err != nil {
					return hostedvault.DiscoveryResult{}, err
				}
				defer func() { _ = conn.Close() }()
				return conn.DiscoverHostedVaults(discoverCtx, providerName)
			})
		if err != nil {
			return hostedVaultsOutput{}, err
		}
		return hostedVaultsOutput{privateCache: newPrivateCache(), Providers: entries}, nil
	})
}

// discoverHostedProviders queries up to maxHostedProviders concurrently under
// one shared timeout below the MCP HTTP request deadline so stalled providers
// report provider_unavailable instead of discarding healthy providers.
func discoverHostedProviders(
	ctx context.Context,
	providers []hostedvault.ProviderSummary,
	timeout time.Duration,
	discover func(context.Context, string) (hostedvault.DiscoveryResult, error),
) ([]hostedProviderVaults, error) {
	selected := providers[:min(len(providers), maxHostedProviders)]
	entries := make([]hostedProviderVaults, len(selected))
	if len(selected) == 0 {
		return entries, nil
	}
	discoverCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	for i, providerSummary := range selected {
		entries[i] = hostedProviderVaults{Name: providerSummary.Name, Vaults: []hostedVaultEntry{}}
		wg.Go(func() {
			discovery, err := discover(discoverCtx, providerSummary.Name)
			if err != nil {
				if facts, ok := daemonconn.ExtractProblemFacts(err); ok {
					// One provider that cannot answer leaves the others listed.
					entries[i].UnavailableCode = facts.Code
					return
				}
				if ctx.Err() == nil && errors.Is(discoverCtx.Err(), context.DeadlineExceeded) {
					entries[i].UnavailableCode = "provider_unavailable"
					return
				}
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
				return
			}
			for _, vault := range discovery.Vaults[:min(len(discovery.Vaults), maxHostedVaults)] {
				entries[i].Vaults = append(entries[i].Vaults, hostedVaultEntry{VaultID: vault.ID, Name: vault.Name})
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return entries, nil
}

func hostedSearchSchemas() (schema, schema) {
	input := rootObjectSchema(hostedVaultInputProperties(schema{
		"query":          schema{"type": "string", "minLength": 1, "maxLength": maxHostedQueryCharacters}, //nolint:goconst // JSON Schema vocabulary is intentionally repeated.
		schemaLimitField: integerSchema(1, maxHostedSearchHits),
	}), "provider", schemaVaultIDField, "query")
	hit := objectSchema(schema{schemaPathField: stringSchema(0), "match": stringSchema(32), "item": hostedItemSchema()},
		schemaPathField, "match", "item")
	output := rootObjectSchema(withPrivateCache(schema{
		"hits": arraySchema(hit, maxHostedSearchHits), "truncated": booleanSchema(),
	}), cacheRequired("hits", "truncated")...)
	return input, output
}

type hostedSearchOutput struct {
	privateCache

	Hits      []hostedSearchHit `json:"hits"`
	Truncated bool              `json:"truncated"`
}

type hostedSearchHit struct {
	Path  string     `json:"path"`
	Match string     `json:"match"`
	Item  hostedItem `json:"item"`
}

func searchHostedVault(ctx context.Context, lease *daemonLease, raw []byte) (hostedSearchOutput, error) {
	var input struct {
		hostedVaultInput

		Query string `json:"query"`
		Limit int64  `json:"limit"`
	}
	if err := decodeReadArguments(raw, &input); err != nil {
		return hostedSearchOutput{}, err
	}
	if input.VaultID == uuid.Nil() {
		return hostedSearchOutput{}, invalidToolArgumentsError()
	}
	if input.Limit == 0 {
		input.Limit = 20
	}
	return daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (hostedSearchOutput, error) {
		vault, err := c.HostedAPI(input.Provider, input.VaultID)
		if err != nil {
			return hostedSearchOutput{}, invalidToolArgumentsError()
		}
		report, err := vault.Search(ctx, &apiclient.SearchRequestOptions{Query: &apiclient.SearchQuery{
			Q: &input.Query, Limit: &input.Limit,
		}})
		if err != nil {
			return hostedSearchOutput{}, err
		}
		output := hostedSearchOutput{privateCache: newPrivateCache(), Hits: []hostedSearchHit{}, Truncated: report.Truncated}
		for _, hit := range report.Hits[:min(len(report.Hits), maxHostedSearchHits)] {
			output.Hits = append(output.Hits, hostedSearchHit{Path: hit.Path, Match: hit.Match, Item: newHostedItem(hit.Node)})
		}
		return output, nil
	})
}

func hostedFolderSchemas() (schema, schema) {
	input := rootObjectSchema(hostedVaultInputProperties(schema{
		schemaPathField:   schema{"type": "string", "minLength": 1, "maxLength": maxPathCharacters, "pattern": "^/"},
		schemaLimitField:  integerSchema(1, maxHostedFolderItems),
		schemaOffsetField: integerSchema(0, 1_000_000),
	}), "provider", schemaVaultIDField)
	output := rootObjectSchema(withPrivateCache(schema{
		"items": arraySchema(hostedItemSchema(), maxHostedFolderItems), schemaTotalField: integerSchema(0, 0), //nolint:goconst // Field name matches API schema.
	}), cacheRequired("items", schemaTotalField)...)
	return input, output
}

type hostedFolderOutput struct {
	privateCache

	Items []hostedItem `json:"items"`
	Total int          `json:"total"`
}

func listHostedFolder(ctx context.Context, lease *daemonLease, raw []byte) (hostedFolderOutput, error) {
	var input struct {
		hostedVaultInput

		Path   string `json:"path"`
		Limit  int64  `json:"limit"`
		Offset int64  `json:"offset"`
	}
	if err := decodeReadArguments(raw, &input); err != nil {
		return hostedFolderOutput{}, err
	}
	if input.VaultID == uuid.Nil() {
		return hostedFolderOutput{}, invalidToolArgumentsError()
	}
	if input.Path == "" {
		input.Path = "/"
	}
	if input.Limit == 0 {
		input.Limit = 100
	}
	return daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (hostedFolderOutput, error) {
		vault, err := c.HostedAPI(input.Provider, input.VaultID)
		if err != nil {
			return hostedFolderOutput{}, invalidToolArgumentsError()
		}
		folder, err := vault.ResolvePath(ctx, &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: input.Path}})
		if err != nil {
			return hostedFolderOutput{}, err
		}
		page, err := vault.ListChildren(ctx, &apiclient.ListChildrenRequestOptions{
			PathParams: &apiclient.ListChildrenPath{ID: folder.ID},
			Query:      &apiclient.ListChildrenQuery{Limit: &input.Limit, Offset: &input.Offset},
		})
		if err != nil {
			return hostedFolderOutput{}, err
		}
		output := hostedFolderOutput{privateCache: newPrivateCache(), Items: []hostedItem{}, Total: page.Total}
		for _, node := range page.Items[:min(len(page.Items), maxHostedFolderItems)] {
			output.Items = append(output.Items, newHostedItem(node))
		}
		return output, nil
	})
}

func hostedReadSchemas() (schema, schema) {
	input := rootObjectSchema(hostedVaultInputProperties(schema{
		schemaNodeIDField: integerSchema(1, 0),
		"blob_hash":       sha256Schema(),
		schemaOffsetField: integerSchema(0, 0),
		"max_bytes":       integerSchema(1, maxHostedReadBytes),
	}), "provider", schemaVaultIDField, schemaNodeIDField)
	output := rootObjectSchema(withPrivateCache(schema{
		schemaSizeField: integerSchema(0, 0), "blob_hash": stringSchema(64), schemaNextOffsetField: integerSchema(0, 0),
		"eof": booleanSchema(), "data_base64": stringSchema(0),
	}), cacheRequired(schemaSizeField, "blob_hash", schemaNextOffsetField, "eof", "data_base64")...)
	return input, output
}

type hostedReadOutput struct {
	privateCache

	Size       int64  `json:"size"`
	BlobHash   string `json:"blob_hash"`
	NextOffset int64  `json:"next_offset"`
	EOF        bool   `json:"eof"`
	DataBase64 string `json:"data_base64"`
}

// hostedError is a refusal the hosted tools make themselves.
type hostedError struct{ code string }

func (e *hostedError) Error() string { return hostedRefusalMessages[e.code] }

func readHostedDocument(ctx context.Context, lease *daemonLease, raw []byte) (hostedReadOutput, error) {
	var input struct {
		hostedVaultInput

		NodeID   int64  `json:"node_id"`
		BlobHash string `json:"blob_hash"`
		Offset   int64  `json:"offset"`
		MaxBytes int64  `json:"max_bytes"`
	}
	if err := decodeReadArguments(raw, &input); err != nil {
		return hostedReadOutput{}, err
	}
	if input.VaultID == uuid.Nil() {
		return hostedReadOutput{}, invalidToolArgumentsError()
	}
	if input.MaxBytes == 0 {
		input.MaxBytes = defaultHostedReadBytes
	}
	return daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (hostedReadOutput, error) {
		vault, err := c.HostedAPI(input.Provider, input.VaultID)
		if err != nil {
			return hostedReadOutput{}, invalidToolArgumentsError()
		}
		node, err := vault.GetNode(ctx, &apiclient.GetNodeRequestOptions{PathParams: &apiclient.GetNodePath{ID: input.NodeID}})
		if err != nil {
			return hostedReadOutput{}, err
		}
		if node.Kind != "file" {
			return hostedReadOutput{}, &hostedError{code: "not_file"}
		}
		if node.CurrentVersionID == "" {
			return hostedReadOutput{}, &hostedError{code: "version_unavailable"}
		}
		if input.BlobHash != "" && node.BlobHash != input.BlobHash {
			return hostedReadOutput{}, &hostedError{code: "stale_version"}
		}
		output := hostedReadOutput{privateCache: newPrivateCache(), Size: node.Size, BlobHash: node.BlobHash}
		if input.Offset >= node.Size {
			output.NextOffset, output.EOF = node.Size, true
			return output, nil
		}
		end := min(node.Size, input.Offset+input.MaxBytes)
		stream, err := c.HostedVersionContentRange(ctx, input.Provider, input.VaultID, node.CurrentVersionID, input.Offset, end)
		if err != nil {
			return hostedReadOutput{}, err
		}
		defer func() { _ = stream.Close() }()
		if stream.BlobHash != node.BlobHash || stream.Size != node.Size {
			return hostedReadOutput{}, &hostedError{code: "stale_version"}
		}
		data, err := io.ReadAll(io.LimitReader(stream, end-input.Offset+1))
		if err != nil {
			return hostedReadOutput{}, err
		}
		if int64(len(data)) != end-input.Offset {
			return hostedReadOutput{}, errors.New("hosted content window has the wrong length")
		}
		output.NextOffset, output.EOF = end, end == node.Size
		output.DataBase64 = base64.StdEncoding.EncodeToString(data)
		return output, nil
	})
}

// hostedRefusalMessages are the hosted vault refusals an agent can act on.
var hostedRefusalMessages = map[string]string{
	"approval_required":       "A person must approve this computer for this vault. Give them approval_url, then call again.",
	"sign_in_required":        "Sign in to the provider's own application, then call again.",
	"access_ended":            "This computer's approval for the vault ended. Call again to ask the provider again.",
	"access_denied":           "The provider does not let this computer use the vault.",
	"action_not_granted":      "The provider has not approved this computer to read this vault.",
	"provider_unknown":        "No provider has that name; call list_hosted_vaults.",
	"vault_unknown":           "The provider lists no vault with that ID; call list_hosted_vaults.",
	"provider_reconfigured":   "The provider connection changed; call list_hosted_vaults again.",
	"provider_unavailable":    "The provider did not answer; call again.",
	"provider_invalid":        "The provider returned an invalid response.",
	"credential_refused":      "The vault refused this computer's credential; call again.",
	"open_replaced":           "Docbank is opening the vault again; call again.",
	"stopping":                "Docbank is stopping.",
	"vault_mismatch":          "The address the provider named does not serve that vault.",
	"vault_redirect":          "The hosted vault answered with a redirect, which Docbank does not follow.",
	"vault_unreachable":       "Docbank could not reach the vault.",
	"provider_config_invalid": "Docbank could not read its provider connections.",
	"not_file":                "That node is a folder; use list_hosted_folder.",
	"version_unavailable":     "That file has no current version.",
	"stale_version":           "That file changed while reading; read from offset 0 again.",
}

func isHostedTool(name string) bool {
	switch name {
	case hostedVaultsTool.name, hostedSearchTool.name, hostedFolderTool.name, hostedReadTool.name:
		return true
	default:
		return false
	}
}

// hostedToolErrorResult formats a hosted vault refusal for a hosted MCP tool,
// expanding the error-size ceiling only for verified approval URLs.
func hostedToolErrorResult(err error) (*sdkmcp.CallToolResult, bool) {
	hosted, ok := hostedToolError(err)
	if !ok {
		return nil, false
	}
	limit := maxToolErrorBytes
	if hosted.ApprovalURL != "" {
		// A validated approval URL can expand when JSON-escaped (for example
		// quotes, backslashes, or \uXXXX sequences up to 6x).
		limit += 6 * provider.MaxApprovalURLBytes
	}
	return toolErrorResultWithLimit(hosted, limit)
}

// hostedToolError reports a hosted vault refusal with its code and, for an
// approval, the page where a person approves this computer.
func hostedToolError(err error) (toolErrorOutput, bool) {
	if own, ok := errors.AsType[*hostedError](err); ok {
		return toolErrorOutput{Code: own.code, Message: hostedRefusalMessages[own.code]}, true
	}
	facts, ok := toolProblemFacts(err)
	if !ok {
		return toolErrorOutput{}, false
	}
	message, known := hostedRefusalMessages[facts.Code]
	if !known {
		return toolErrorOutput{}, false
	}
	output := toolErrorOutput{Code: facts.Code, Message: message}
	if facts.Code == "approval_required" {
		if facts.ApprovalURL == "" {
			return toolErrorOutput{}, false
		}
		output.ApprovalURL = facts.ApprovalURL
	}
	return output, true
}
