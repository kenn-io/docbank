package mcp

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
)

type documentClient interface {
	ListDocumentProcessingProfiles(ctx context.Context) ([]api.ProcessingProfileSummary, error)
	VaultInfo(ctx context.Context) (api.VaultInfo, error)
	VaultID(ctx context.Context) (string, error)
	ListDocuments(ctx context.Context, request api.DocumentQuery) (api.DocumentPage, error)
	ResolveDocumentSummaries(ctx context.Context, request api.DocumentSummaryResolveRequest) ([]api.DocumentSummary, error)
	ResolveDocumentSourceFence(ctx context.Context, request api.DocumentSourceFenceResolveRequest) (api.DocumentSourceFenceResolution, error)
	ValidateDocumentSearch(ctx context.Context, request api.DocumentSearchValidationRequest) error
	SearchDocuments(ctx context.Context, request api.DocumentSearchRequest) (api.DocumentSearchReport, error)
}

type daemonDocumentClient struct{ *daemonconn.Connection }

func (c daemonDocumentClient) ListDocumentProcessingProfiles(ctx context.Context) ([]api.ProcessingProfileSummary, error) {
	profiles, err := c.API().ListDocumentProcessingProfiles(ctx, &apiclient.ListDocumentProcessingProfilesRequestOptions{})
	if err != nil {
		return nil, err
	}
	return *profiles, nil
}

func (c daemonDocumentClient) VaultInfo(ctx context.Context) (api.VaultInfo, error) {
	info, err := c.API().VaultInfo(ctx)
	if err != nil {
		return api.VaultInfo{}, err
	}
	return *info, nil
}

func (c daemonDocumentClient) VaultID(ctx context.Context) (string, error) {
	identity, err := c.API().VaultIdentity(ctx)
	if err != nil {
		return "", err
	}
	return identity.VaultID, nil
}

// One session wraps the complete multi-read tool operation. The daemon retains
// its existing retry boundary; the embedded session never discovers a daemon.
type documentReadSession func(context.Context, func(context.Context, documentClient) error) error

func daemonDocumentSession(lease *daemonLease) documentReadSession {
	return daemonClientSession(lease, func(c *daemonconn.Connection) documentClient { return daemonDocumentClient{c} })
}

func daemonClientSession[C documentClient](lease *daemonLease, client func(*daemonconn.Connection) C) func(context.Context, func(context.Context, C) error) error {
	return func(ctx context.Context, call func(context.Context, C) error) error {
		_, err := daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (struct{}, error) {
			return struct{}{}, call(ctx, client(c))
		})
		return err
	}
}
func documentRead[T any, C documentClient](ctx context.Context, session func(context.Context, func(context.Context, C) error) error, call func(context.Context, C) (T, error)) (T, error) {
	var out T
	err := session(ctx, func(ctx context.Context, c C) error {
		var err error
		out, err = call(ctx, c)
		return err
	})
	return out, err
}

type documentToolSchemas struct{ input, output *jsonschema.Resolved }

var embeddedDocumentSchemas = func() map[string]documentToolSchemas {
	out := map[string]documentToolSchemas{}
	for _, tool := range toolCatalog(ServerOptions{}) {
		switch tool.Name {
		case "get_vault_info", "list_documents", "search_documents":
			out[tool.Name] = documentToolSchemas{mustResolveSchema(tool.InputSchema), mustResolveSchema(tool.OutputSchema)}
		}
	}
	return out
}()

// CallDocumentReadTool uses the same schemas, handlers and result bounds as the
// daemon-backed tools. The caller has already admitted access to the whole vault.
func CallDocumentReadTool(ctx context.Context, reader *api.DocumentReader, req *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
	if req == nil || req.Params == nil {
		return nil, invalidToolArgumentsError()
	}
	schemas, ok := embeddedDocumentSchemas[req.Params.Name]
	if !ok {
		return nil, invalidToolArgumentsError()
	}
	args, err := decodeToolArguments(req.Params.Arguments)
	if err != nil {
		return nil, invalidToolArgumentsError()
	}
	if rejected := rejectToolArguments(schemas.input, req.Params.Name, args); rejected != nil {
		return nil, rejected
	}
	session := func(ctx context.Context, call func(context.Context, documentClient) error) error {
		return call(ctx, reader)
	}
	var out any
	var links []*sdkmcp.ResourceLink
	switch req.Params.Name {
	case "list_documents":
		out, links, err = listDocuments(ctx, session, req.Params.Arguments)
	case "search_documents":
		out, links, err = searchDocuments(ctx, session, req.Params.Arguments)
	case "get_vault_info":
		out, err = getVaultInfo(ctx, session, req.Params.Arguments)
	}
	if err == nil {
		result, boundErr := boundedToolSuccess(schemas.output, out, links)
		if boundErr == nil {
			return result, nil
		}
		err = boundErr
	}
	return readToolFailure(slog.Default(), req.Params.Name, err)
}

func readToolFailure(logger *slog.Logger, name string, err error) (*sdkmcp.CallToolResult, error) {
	logOperationError(logger, name, err)
	if name == "list_document_provenance" {
		facts, ok := toolProblemFacts(err)
		if ok && facts.Code == "not_file" {
			if result, ok := toolErrorResult(toolErrorOutput{Code: "not_file", Message: "That node is a folder; choose a document node."}); ok {
				return result, nil
			}
		}
	}
	if (name == "list_collections" || name == "list_collection_members" || name == "list_document_provenance") && errors.Is(err, errToolResultTooLarge) {
		if result, ok := toolErrorResult(toolErrorOutput{Code: "result_too_large", Message: "The response exceeds the limit; reduce limit or use the HTTP route for an oversized item."}); ok {
			return result, nil
		}
	}
	if name == originalDownloadTool.name && errors.Is(err, errProcessingOutcomeUnknown) {
		if result, ok := toolErrorResult(toolErrorOutput{Code: "download_url_unavailable", Message: "The download URL could not be returned; request a fresh URL."}); ok {
			return result, nil
		}
	}
	if name == "answer_question" {
		facts, _ := toolProblemFacts(err)
		code := facts.Code
		if _, ok := answerErrorMessages[code]; ok {
			if result, ok := domainToolErrorResult(code, 0); ok {
				return result, nil
			}
		}
	}
	if isHostedTool(name) {
		if hosted, ok := hostedToolErrorResult(err); ok {
			return hosted, nil
		}
	}
	if domain, ok := domainToolError(err); ok {
		return domain, nil
	}
	if invalid, ok := errors.AsType[*jsonrpc.Error](err); ok && invalid.Code == jsonrpc.CodeInvalidParams {
		return nil, invalid
	}
	return nil, sanitizedRPCError(err)
}
