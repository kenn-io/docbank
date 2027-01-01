package daemonconn

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/mailbox"
	"go.kenn.io/docbank/internal/productionstore"
)

func (c *Connection) BeginMailboxContainer(ctx context.Context, r productionstore.MailboxContainerRequest) (productionstore.MailboxContainer, error) {
	var out productionstore.MailboxContainer
	var response *http.Response
	input := api.MailboxContainerInput{ID: r.ID, SHA256: r.SHA256, Size: r.Size, Format: r.Format}
	_, err := c.apiWithResponse(&response).BeginMailboxContainer(runtime.WithStreamingResponse(ctx), &apiclient.BeginMailboxContainerRequestOptions{Body: &input}, limitMailboxRequest)
	if err == nil {
		err = decodeMailbox(response, &out, 8<<20)
	}
	if err == nil && (out.ID != r.ID || out.SHA256 != r.SHA256 || out.Size != r.Size || out.Format != r.Format) {
		return out, integrityErrorf("mailbox container receipt differs from declared source")
	}
	return out, err
}
func (c *Connection) MailboxContainer(ctx context.Context, id string) (productionstore.MailboxContainer, error) {
	var out productionstore.MailboxContainer
	var response *http.Response
	_, err := c.apiWithResponse(&response).GetMailboxContainer(runtime.WithStreamingResponse(ctx), &apiclient.GetMailboxContainerRequestOptions{PathParams: &apiclient.GetMailboxContainerPath{ID: url.PathEscape(id)}})
	if err == nil {
		err = decodeMailbox(response, &out, 8<<20)
	}
	if err == nil && out.ID != id {
		return out, integrityErrorf("mailbox container identity mismatch")
	}
	return out, err
}
func (c *Connection) UploadMailboxChunk(ctx context.Context, id string, index int, hash string, size int64, r io.Reader) error {
	if index < 0 || index >= productionstore.MailboxMaxChunks || size < 1 || size > productionstore.MailboxChunkBytes {
		return productionstore.ErrMailboxInvalid
	}
	var response *http.Response
	_, err := c.apiWithResponse(&response).UploadMailboxChunk(runtime.WithStreamingResponse(ctx), &apiclient.UploadMailboxChunkRequestOptions{
		PathParams: &apiclient.UploadMailboxChunkPath{ID: url.PathEscape(id), Index: index},
		Header:     &apiclient.UploadMailboxChunkHeaders{XDocbankBlobHash: hash, XDocbankBlobSize: size},
	}, func(_ context.Context, request *http.Request) error {
		request.Body = io.NopCloser(io.LimitReader(r, size+1))
		return nil
	})
	if err != nil {
		return err
	}
	var chunk productionstore.MailboxChunk
	if err = decodeMailbox(response, &chunk, 4096); err != nil {
		return err
	}
	if chunk.Index != index || chunk.Size != size || chunk.SHA256 != hash {
		return integrityErrorf("mailbox chunk receipt mismatch")
	}
	return nil
}
func (c *Connection) SealMailboxContainer(ctx context.Context, id string) (productionstore.MailboxContainer, error) {
	var out productionstore.MailboxContainer
	var response *http.Response
	_, err := c.apiWithResponse(&response).SealMailboxContainer(runtime.WithStreamingResponse(ctx), &apiclient.SealMailboxContainerRequestOptions{PathParams: &apiclient.SealMailboxContainerPath{ID: url.PathEscape(id)}})
	if err == nil {
		err = decodeMailbox(response, &out, 8<<20)
	}
	if err == nil && (out.ID != id || out.State != "sealed") {
		return out, integrityErrorf("mailbox seal receipt mismatch")
	}
	return out, err
}
func (c *Connection) AbortMailboxContainer(ctx context.Context, id string) error {
	_, err := c.API().AbortMailboxContainer(ctx, &apiclient.AbortMailboxContainerRequestOptions{PathParams: &apiclient.AbortMailboxContainerPath{ID: url.PathEscape(id)}})
	return err
}
func (c *Connection) PreviewMailbox(ctx context.Context, id, dialect string) (mailbox.Preview, error) {
	var out mailbox.Preview
	var response *http.Response
	_, err := c.apiWithResponse(&response).PreviewMailboxContainer(runtime.WithStreamingResponse(ctx), &apiclient.PreviewMailboxContainerRequestOptions{PathParams: &apiclient.PreviewMailboxContainerPath{ID: url.PathEscape(id)}, Body: &apiclient.PreviewMailboxContainerBody{Dialect: &dialect}}, limitMailboxRequest)
	if err == nil {
		err = decodeMailbox(response, &out, 8<<20)
	}
	return out, err
}
func (c *Connection) BeginMailboxJob(ctx context.Context, r productionstore.MailboxJobRequest) (productionstore.MailboxJob, error) {
	var out productionstore.MailboxJob
	var response *http.Response
	input := mailboxJobInput(r)
	_, err := c.apiWithResponse(&response).BeginMailboxJob(runtime.WithStreamingResponse(ctx), &apiclient.BeginMailboxJobRequestOptions{Body: &input}, limitMailboxRequest)
	if err == nil {
		err = decodeMailbox(response, &out, 8<<20)
	}
	if err == nil && (out.ID != r.ID || out.ContainerSHA256 != r.ContainerSHA256 || out.ContainerID != r.ContainerID) {
		return out, integrityErrorf("mailbox job receipt mismatch")
	}
	return out, err
}
func (c *Connection) MailboxJob(ctx context.Context, id string) (productionstore.MailboxJob, error) {
	var out productionstore.MailboxJob
	var response *http.Response
	_, err := c.apiWithResponse(&response).GetMailboxJob(runtime.WithStreamingResponse(ctx), &apiclient.GetMailboxJobRequestOptions{PathParams: &apiclient.GetMailboxJobPath{ID: url.PathEscape(id)}})
	if err == nil {
		err = decodeMailbox(response, &out, 8<<20)
	}
	if err == nil && out.ID != id {
		return out, integrityErrorf("mailbox job identity mismatch")
	}
	return out, err
}
func (c *Connection) MailboxJobs(ctx context.Context, after string, limit int) ([]productionstore.MailboxJob, error) {
	var out []productionstore.MailboxJob
	if limit < 1 || limit > 100 {
		return nil, productionstore.ErrMailboxLimit
	}
	var response *http.Response
	_, err := c.apiWithResponse(&response).ListMailboxJobs(runtime.WithStreamingResponse(ctx), &apiclient.ListMailboxJobsRequestOptions{Query: &apiclient.ListMailboxJobsQuery{After: &after, Limit: &limit}})
	if err == nil {
		err = decodeMailbox(response, &out, 8<<20)
	}
	return out, err
}
func (c *Connection) MailboxOccurrences(ctx context.Context, id string, after int64, limit int) ([]productionstore.MailboxOccurrence, error) {
	return c.MailboxOccurrencesWithOutcome(ctx, id, after, limit, "")
}
func (c *Connection) MailboxOccurrencesWithOutcome(ctx context.Context, id string, after int64, limit int, outcome string) ([]productionstore.MailboxOccurrence, error) {
	var out []productionstore.MailboxOccurrence
	if after < 0 || limit < 1 || limit > 100 {
		return nil, productionstore.ErrMailboxLimit
	}
	var response *http.Response
	query := &apiclient.MailboxOccurrencesQuery{After: &after, Limit: &limit}
	if outcome != "" {
		o := apiclient.MailboxOccurrencesQueryOutcome(outcome)
		query.Outcome = &o
	}
	_, err := c.apiWithResponse(&response).MailboxOccurrences(runtime.WithStreamingResponse(ctx), &apiclient.MailboxOccurrencesRequestOptions{PathParams: &apiclient.MailboxOccurrencesPath{ID: url.PathEscape(id)}, Query: query})
	if err == nil {
		err = decodeMailbox(response, &out, 8<<20)
	}
	return out, err
}
func (c *Connection) CancelMailboxJob(ctx context.Context, id string) error {
	_, err := c.API().CancelMailboxJob(ctx, &apiclient.CancelMailboxJobRequestOptions{PathParams: &apiclient.CancelMailboxJobPath{ID: url.PathEscape(id)}})
	return err
}
func (c *Connection) ResumeMailboxJob(ctx context.Context, r productionstore.MailboxJobRequest, continuation bool) (productionstore.MailboxJob, error) {
	var out productionstore.MailboxJob
	var response *http.Response
	_, err := c.apiWithResponse(&response).ResumeMailboxJob(runtime.WithStreamingResponse(ctx), &apiclient.ResumeMailboxJobRequestOptions{PathParams: &apiclient.ResumeMailboxJobPath{ID: url.PathEscape(r.ID)}, Body: &apiclient.ResumeMailboxJobBody{Request: mailboxJobInput(r), Continuation: continuation}}, limitMailboxRequest)
	if err == nil {
		err = decodeMailbox(response, &out, 8<<20)
	}
	return out, err
}

func mailboxJobInput(r productionstore.MailboxJobRequest) api.MailboxJobInput {
	return api.MailboxJobInput{ID: r.ID, ContainerID: r.ContainerID, ContainerSHA256: r.ContainerSHA256, Settings: api.MailboxSettingsInput(r.Settings)}
}

func (c *Connection) RegisterMailboxArchive(ctx context.Context, a productionstore.MailboxArchive) error {
	var response *http.Response
	input := api.MailboxArchiveInput{ID: a.ID, Description: a.Description}
	_, err := c.apiWithResponse(&response).RegisterMailboxArchive(runtime.WithStreamingResponse(ctx), &apiclient.RegisterMailboxArchiveRequestOptions{Body: &input}, limitMailboxRequest)
	if err != nil {
		return err
	}
	return decodeMailbox(response, nil, 8<<20)
}
func ValidateMailboxTransferRequest(r productionstore.MailboxTransferRequest) error {
	_, err := encodeMailboxTransferHeader(r)
	return err
}

func encodeMailboxTransferHeader(r productionstore.MailboxTransferRequest) (string, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	if len(b) > 24000 || r.Size < 1 || r.Size > 128<<20 {
		return "", productionstore.ErrMailboxLimit
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (c *Connection) TransferMailboxEML(ctx context.Context, r productionstore.MailboxTransferRequest, source io.Reader) (productionstore.MailboxTransferReceipt, error) {
	var out productionstore.MailboxTransferReceipt
	header, err := encodeMailboxTransferHeader(r)
	if err != nil {
		return out, err
	}
	var response *http.Response
	_, err = c.apiWithResponse(&response).TransferMailboxEML(runtime.WithStreamingResponse(ctx), &apiclient.TransferMailboxEMLRequestOptions{Header: &apiclient.TransferMailboxEMLHeaders{XDocbankTransfer: header}}, func(_ context.Context, request *http.Request) error {
		request.Body = io.NopCloser(io.LimitReader(source, r.Size+1))
		return nil
	})
	if err == nil {
		err = decodeMailbox(response, &out, 1<<20)
	}
	if err == nil && out.Outcome != "tombstone" && (out.Target.SHA256 != r.SHA256 || out.Target.Size != r.Size || out.Request.ArchiveID != r.ArchiveID || out.Request.Reference != r.Reference) {
		return out, integrityErrorf("EML transfer receipt mismatch")
	}
	return out, err
}

// MailboxDestination resolves the import folder, creating missing parents first.
func (c *Connection) MailboxDestination(ctx context.Context, dest, jobID string) (*api.Node, error) {
	var missing []string
	for {
		dir, err := c.API().ResolvePath(ctx, &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: dest}})
		if errors.Is(err, corestore.ErrNotFound) {
			canonical, err := canonicalDirectoryPath(dest)
			if err != nil {
				return nil, err
			}
			missing = append(missing, canonical)
			dest = path.Dir(canonical)
			continue
		}
		if err != nil {
			return nil, err
		}
		if dir.Kind != "dir" {
			return nil, corestore.ErrNotDir
		}
		if len(missing) == 0 {
			return dir, nil
		}
		return c.createMailboxDestination(ctx, missing, jobID)
	}
}

func (c *Connection) createMailboxDestination(ctx context.Context, missing []string, jobID string) (*api.Node, error) {
	// A new folder can't match an existing job's destination ID.
	if jobID != "" {
		_, err := c.MailboxJob(ctx, jobID)
		if err == nil {
			return nil, corestore.ErrMailboxConflict
		}
		if !errors.Is(err, corestore.ErrNotFound) {
			return nil, err
		}
	}
	var dir api.Node
	for _, folder := range slices.Backward(missing) {
		var err error
		dir, err = c.MkdirPath(ctx, folder)
		if errors.Is(err, corestore.ErrExists) {
			// Another import created it first.
			return c.MailboxDestination(ctx, missing[0], jobID)
		}
		if err != nil {
			return nil, err
		}
	}
	return &dir, nil
}
