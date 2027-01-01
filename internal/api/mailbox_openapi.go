package api

import (
	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/docbank/internal/mailbox"
	"go.kenn.io/docbank/internal/productionstore"
	"net/http"
	"reflect"
	"strings"
)

const (
	mailboxHeaderLocation  = "header"
	mailboxIntegerType     = "integer"
	mailboxInt64Format     = "int64"
	mailboxNDJSONMediaType = "application/x-ndjson"
)

// MailboxContainerInput omits the daemon-owned identity.
type MailboxContainerInput struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Format string `json:"format"`
}

type MailboxSettingsInput struct {
	Recipe        string            `json:"recipe,omitempty"`
	Dialect       string            `json:"dialect,omitempty"`
	DestinationID int64             `json:"destination_id"`
	LabelTags     map[string]string `json:"label_tags,omitempty"`
}

type MailboxJobInput struct {
	ID              string               `json:"id"`
	ContainerID     string               `json:"container_id"`
	ContainerSHA256 string               `json:"container_sha256"`
	Settings        MailboxSettingsInput `json:"settings"`
}

func (r MailboxJobInput) storeRequest() productionstore.MailboxJobRequest {
	return productionstore.MailboxJobRequest{ID: r.ID, ContainerID: r.ContainerID, ContainerSHA256: r.ContainerSHA256, Settings: productionstore.MailboxSettings(r.Settings)}
}

type MailboxResumeInput struct {
	Request      MailboxJobInput `json:"request"`
	Continuation bool            `json:"continuation"`
}

type MailboxArchiveInput struct {
	ID          string `json:"id"`
	Description string `json:"description"`
}

func registerMailboxOpenAPI(api huma.API) {
	registry := api.OpenAPI().Components.Schemas
	type previewRequest struct {
		Dialect string `json:"dialect,omitempty"`
	}
	for _, r := range []struct {
		method, path, id, summary, status string
		input, output                     reflect.Type
	}{
		{http.MethodPost, "/containers", "beginMailboxContainer", "Declare an immutable mailbox container", "201", reflect.TypeFor[MailboxContainerInput](), reflect.TypeFor[productionstore.MailboxContainer]()},
		{http.MethodGet, "/containers", "listUnfinishedMailboxContainers", "List owned uploads that can still be finished", "200", nil, reflect.TypeFor[[]productionstore.MailboxContainer]()},
		{http.MethodGet, "/containers/{id}", "getMailboxContainer", "Read owned source and verified chunks", "200", nil, reflect.TypeFor[productionstore.MailboxContainer]()},
		{http.MethodPut, "/containers/{id}/chunks/{index}", "uploadMailboxChunk", "Verify and retain one declared chunk", "200", nil, reflect.TypeFor[productionstore.MailboxChunk]()},
		{http.MethodPost, "/containers/{id}/seal", "sealMailboxContainer", "Verify full source and seal ordered chunk authority", "200", nil, reflect.TypeFor[productionstore.MailboxContainer]()},
		{http.MethodDelete, "/containers/{id}", "abortMailboxContainer", "Abort an incomplete upload", "204", nil, nil},
		{http.MethodPost, "/containers/{id}/preview", "previewMailboxContainer", "Preview a bounded sample with an explicit dialect", "200", reflect.TypeFor[previewRequest](), reflect.TypeFor[mailbox.Preview]()},
		{http.MethodPost, "/jobs", "beginMailboxJob", "Start an immutable resumable mailbox import", "201", reflect.TypeFor[MailboxJobInput](), reflect.TypeFor[productionstore.MailboxJob]()},
		{http.MethodGet, "/jobs", "listMailboxJobs", "Read a bounded page of owned imports", "200", nil, reflect.TypeFor[[]productionstore.MailboxJob]()},
		{http.MethodGet, "/jobs/{id}", "getMailboxJob", "Read durable progress and remaining tail", "200", nil, reflect.TypeFor[productionstore.MailboxJob]()},
		{http.MethodGet, "/jobs/{id}/occurrences", "mailboxOccurrences", "Read a bounded occurrence receipt page", "200", nil, reflect.TypeFor[[]productionstore.MailboxOccurrence]()},
		{http.MethodGet, "/jobs/{id}/events", "mailboxEvents", "Observe durable import progress as NDJSON", "200", nil, reflect.TypeFor[MailboxEvent]()},
		{http.MethodPost, "/jobs/{id}/cancel", "cancelMailboxJob", "Fence publication and cancel pending work", "204", nil, nil},
		{http.MethodPost, "/jobs/{id}/resume", "resumeMailboxJob", "Resume or explicitly continue the exact source and settings", "200", reflect.TypeFor[MailboxResumeInput](), reflect.TypeFor[productionstore.MailboxJob]()},
		{http.MethodPost, "/archives", "registerMailboxArchive", "Register an application-independent EML archive", "201", reflect.TypeFor[MailboxArchiveInput](), reflect.TypeFor[productionstore.MailboxArchive]()},
		{http.MethodPost, "/transfers", "transferMailboxEML", "Atomically publish an explicitly identified EML and retry receipt", "200", nil, reflect.TypeFor[productionstore.MailboxTransferReceipt]()},
	} {
		op := &huma.Operation{OperationID: r.id, Method: r.method, Path: "/api/v1/mailbox" + r.path, Summary: r.summary, Responses: map[string]*huma.Response{r.status: {Description: r.summary}, "default": {Description: "Mailbox request failed", Content: map[string]*huma.MediaType{emailDocumentJSONMediaType: {Schema: registry.Schema(reflect.TypeFor[Error](), true, "")}}}}}
		if r.output != nil {
			media := emailDocumentJSONMediaType
			if r.id == "mailboxEvents" {
				media = mailboxNDJSONMediaType
			}
			op.Responses[r.status].Content = map[string]*huma.MediaType{media: {Schema: registry.Schema(r.output, true, "")}}
		}
		if r.input != nil {
			op.RequestBody = &huma.RequestBody{Required: true, Description: "JSON body, at most 1 MiB. Owner is derived from authenticated identity.", Content: map[string]*huma.MediaType{emailDocumentJSONMediaType: {Schema: registry.Schema(r.input, true, "")}}}
		}
		if strings.Contains(r.path, "{id}") {
			op.Parameters = append(op.Parameters, &huma.Param{Name: "id", In: openAPIPathLocation, Required: true, Schema: &huma.Schema{Type: openAPIStringType}})
		}
		if r.id == "uploadMailboxChunk" {
			op.Parameters = append(op.Parameters, &huma.Param{Name: "index", In: openAPIPathLocation, Required: true, Schema: &huma.Schema{Type: mailboxIntegerType}}, &huma.Param{Name: BlobHashHeader, In: mailboxHeaderLocation, Required: true, Schema: &huma.Schema{Type: openAPIStringType, Pattern: "^[0-9a-f]{64}$"}}, &huma.Param{Name: BlobSizeHeader, In: mailboxHeaderLocation, Required: true, Schema: &huma.Schema{Type: mailboxIntegerType, Format: mailboxInt64Format}})
			op.RequestBody = &huma.RequestBody{Required: true, Description: "One complete 64 MiB chunk, except the exact shorter final chunk.", Content: map[string]*huma.MediaType{"application/octet-stream": {Schema: &huma.Schema{Type: openAPIStringType, Format: openAPIBinaryFormat}}}}
		}
		if r.id == "transferMailboxEML" {
			op.Parameters = append(op.Parameters, &huma.Param{Name: "X-Docbank-Transfer", In: mailboxHeaderLocation, Required: true, Description: "Base64url JSON MailboxTransferRequest (at most 32768 encoded bytes)", Schema: &huma.Schema{Type: openAPIStringType}})
			op.RequestBody = &huma.RequestBody{Required: true, Description: "Exact declared EML bytes, at most 128 MiB.", Content: map[string]*huma.MediaType{"message/rfc822": {Schema: &huma.Schema{Type: openAPIStringType, Format: openAPIBinaryFormat}}}}
			registry.Schema(reflect.TypeFor[productionstore.MailboxTransferRequest](), true, "")
		}
		if r.id == "listMailboxJobs" || r.id == "mailboxOccurrences" {
			kind, format := openAPIStringType, ""
			if r.id == "mailboxOccurrences" {
				kind, format = mailboxIntegerType, mailboxInt64Format
			}
			op.Parameters = append(op.Parameters, &huma.Param{Name: "after", In: openAPIQueryLocation, Schema: &huma.Schema{Type: kind, Format: format}}, &huma.Param{Name: "limit", In: openAPIQueryLocation, Description: "Page size, 1 through 100", Schema: &huma.Schema{Type: mailboxIntegerType}})
			if r.id == "mailboxOccurrences" {
				op.Parameters = append(op.Parameters, &huma.Param{Name: "outcome", In: openAPIQueryLocation, Description: "Filter receipts by occurrence outcome", Schema: &huma.Schema{Type: openAPIStringType, Enum: []any{"imported", "rejected", "pending", "canceled"}}})
			}
		}
		api.OpenAPI().AddOperation(op)
	}
}
