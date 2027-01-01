package kataevidence

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/docbank/internal/config"
	wire "go.kenn.io/kata/pkg/client/generated"
)

const (
	operationTimeout = 10 * time.Second
	maxRequestBytes  = 1 << 20
	maxResponseBytes = 2 << 20
)

type Issue struct {
	UID          string                    `json:"uid"`
	ShortID      string                    `json:"short_id"`
	Title        string                    `json:"title"`
	Body         string                    `json:"body"`
	Metadata     map[string]jsontext.Value `json:"metadata"`
	QualifiedRef string                    `json:"qualified_ref"`

	// Set by reads; writes use them to address the issue that was checked.
	projectID, revision int64
}

// ClientError exposes only an HTTP status and a recognized machine code. Remote
// error messages and transport details can contain credentials or issue data.
type ClientError struct {
	Status int
	Code   string
	// Ref names the issue a wrong_project refusal is about.
	Ref   string
	cause error
}

// SupportedSchemaRange describes the Kata API schemas accepted by this client.
func SupportedSchemaRange() string {
	return ">=0.21.0, <1.0.0"
}

func (e *ClientError) Error() string {
	if e.Code == "incompatible_api" {
		return "unsupported Kata API schema: require " + SupportedSchemaRange()
	}
	return fmt.Sprintf("Kata request failed (status %d, code %s)", e.Status, e.Code)
}

func (e *ClientError) Unwrap() error { return e.cause }

// IsGuardConflict reports a write refused because the issue changed after it was read.
func IsGuardConflict(err error) bool {
	var target *ClientError
	return errors.As(err, &target) && (target.Status == http.StatusConflict && target.Code == "metadata_guard_failed" ||
		target.Status == http.StatusPreconditionFailed && target.Code == "revision_conflict")
}

// Client uses only the explicitly resolved Docbank connection.
type Client struct {
	project         string
	allowedProjects []string
	api             *wire.Client
	http            *http.Client
	projects        map[string]int64
	schemaChecked   bool
}

func NewClient(cfg config.KataConnection) *Client {
	c := &Client{project: cfg.Project, allowedProjects: cfg.AllowedProjects, projects: make(map[string]int64),
		http: &http.Client{Timeout: operationTimeout, Transport: boundedTransport{base: http.DefaultTransport},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	// NewDefaultClient fails only when an option fails; both options are infallible.
	c.api, _ = wire.NewDefaultClient(cfg.Endpoint, runtime.WithHTTPClient(httpDoer{c.http}), runtime.WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		// Unknown write outcomes belong to evidence reconciliation, not HTTP retries.
		req.GetBody = nil
		return nil
	}))
	return c
}

type httpDoer struct{ *http.Client }

func (d httpDoer) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	return d.Client.Do(req.WithContext(ctx)) // #nosec G704 -- Generated Kata routes use the operator-configured endpoint.
}

func requestError(ctx context.Context, err error) error {
	if own, ok := errors.AsType[*ClientError](err); ok {
		return own
	}
	failure := &ClientError{Code: "request_failed", cause: safeCause(ctx, err)}
	if status, ok := errors.AsType[*runtime.ClientAPIError](err); ok {
		failure.Status = status.StatusCode()
	}
	if network, ok := errors.AsType[*net.OpError](err); ok && network.Op == "dial" {
		failure.Code = "unreachable"
	}
	if envelope, ok := errors.AsType[wire.ErrorEnvelope](err); ok {
		switch envelope.ErrorData.Code {
		case "metadata_guard_failed", "revision_conflict", "token_invalid", "idempotency_deleted":
			failure.Code = envelope.ErrorData.Code
		}
	}
	return failure
}

// CheckProject applies the configured write scope to a reference. An old name
// still resolves after a move, so writes also check the issue's current name.
func (c *Client) CheckProject(ref string) error {
	_, _, err := c.splitRef(ref, true)
	return err
}

func (c *Client) ensureSchema(ctx context.Context) error {
	if c.schemaChecked {
		return nil
	}
	var response wire.HealthResponseBody
	raw, err := c.api.HealthWithResponse(ctx)
	if err != nil {
		return requestError(ctx, err)
	}
	if err := decodeResponseNumbers(raw.Body, &response); err != nil {
		return err
	}
	if response.APISchemaVersion == nil || !supportedSchema(*response.APISchemaVersion) {
		return &ClientError{Code: "incompatible_api"}
	}
	c.schemaChecked = true
	return nil
}

func (c *Client) projectID(ctx context.Context, project string) (int64, error) {
	if err := c.ensureSchema(ctx); err != nil {
		return 0, err
	}
	if id := c.projects[project]; id != 0 {
		return id, nil
	}
	var response wire.ListProjectsResponseBody
	raw, err := c.api.ListProjectsWithResponse(ctx, &wire.ListProjectsRequestOptions{})
	if err != nil {
		return 0, requestError(ctx, err)
	}
	if err := decodeResponseNumbers(raw.Body, &response); err != nil {
		return 0, err
	}
	for _, p := range response.Projects {
		if p.Name == project && p.Active && p.ID > 0 && p.DeletedAt == nil {
			c.projects[project] = p.ID
			return p.ID, nil
		}
	}
	return 0, &ClientError{Code: "project_unavailable"}
}

func (c *Client) Get(ctx context.Context, ref string) (Issue, error) {
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	project, id, err := c.splitRef(ref, false)
	if err != nil {
		return Issue{}, err
	}
	return c.get(ctx, project, id)
}

func (c *Client) get(ctx context.Context, project, id string) (Issue, error) {
	if !validID(id) {
		return Issue{}, &ClientError{Code: "invalid_response"}
	}
	projectID, err := c.projectID(ctx, project)
	if err != nil {
		return Issue{}, err
	}
	// Depth zero returns only the source issue, without its discussion or neighbors.
	var response wire.ReachableGraphResponseBody
	raw, err := c.api.ReachableIssueGraphWithResponse(ctx, &wire.ReachableIssueGraphRequestOptions{PathParams: &wire.ReachableIssueGraphPath{ProjectID: projectID, Ref: id}, Query: &wire.ReachableIssueGraphQuery{Depth: new("0")}})
	if err != nil {
		return Issue{}, requestError(ctx, err)
	}
	if err := decodeResponseNumbers(raw.Body, &response); err != nil {
		return Issue{}, err
	}
	if len(response.Nodes) != 1 || response.Nodes[0].UID != response.SourceUID {
		return Issue{}, &ClientError{Code: "invalid_response"}
	}
	node := response.Nodes[0]
	// Kata finds a moved issue under its old name, so report the current one.
	current, ok := strings.CutSuffix(node.QualifiedID, "#"+node.ShortID)
	if !ok || current == "" || node.ProjectID <= 0 {
		return Issue{}, &ClientError{Code: "invalid_response"}
	}
	issue, err := fromIssue(wire.ShowIssueOut{UID: node.UID, ShortID: node.ShortID, Title: node.Title, Body: node.Body, Metadata: node.Metadata}, current)
	issue.projectID, issue.revision = node.ProjectID, node.Revision
	return issue, err
}

// writeTarget reads an issue just before a write and checks the project it is
// in now. The write addresses it by UID, so it reaches the issue checked here.
func (c *Client) writeTarget(ctx context.Context, ref string) (Issue, error) {
	project, id, err := c.splitRef(ref, true)
	if err != nil {
		return Issue{}, err
	}
	issue, err := c.get(ctx, project, id)
	if err != nil {
		return Issue{}, err
	}
	return issue, c.CheckProject(issue.QualifiedRef)
}

func fromIssue(source wire.ShowIssueOut, project string) (Issue, error) {
	issue := Issue{UID: source.UID, ShortID: source.ShortID, Title: source.Title, Body: source.Body, Metadata: make(map[string]jsontext.Value, len(source.Metadata))}
	if !validID(issue.UID) || !validID(issue.ShortID) {
		return Issue{}, &ClientError{Code: "invalid_response"}
	}
	for key, value := range source.Metadata {
		data, err := json.Marshal(value)
		if err != nil {
			return Issue{}, &ClientError{Code: "invalid_response"}
		}
		issue.Metadata[key] = data
	}
	issue.QualifiedRef = project + "#" + issue.ShortID
	return issue, nil
}

func validKey(key string) bool {
	return strings.TrimSpace(key) != "" && len(key) <= 4096 && !strings.ContainsAny(key, "\r\n")
}

func (c *Client) Create(ctx context.Context, key, title, body string, metadata map[string]jsontext.Value) (Issue, error) {
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	if !validKey(key) || strings.TrimSpace(title) == "" {
		return Issue{}, &ClientError{Code: "invalid_request"}
	}
	projectID, err := c.projectID(ctx, c.project)
	if err != nil {
		return Issue{}, err
	}
	values := make(map[string]any, len(metadata))
	for key, value := range metadata {
		values[key] = value
	}
	var response wire.MutationResponseBody
	raw, err := c.api.CreateIssueWithResponse(ctx, &wire.CreateIssueRequestOptions{PathParams: &wire.CreateIssuePath{ProjectID: strconv.FormatInt(projectID, 10)}, Header: &wire.CreateIssueHeaders{IdempotencyKey: &key}, Body: &wire.CreateIssueBody{Actor: new("docbank"), ForceNew: new(true), Title: title, Body: &body, Metadata: values}})
	if err != nil {
		return Issue{}, requestError(ctx, err)
	}
	if err := decodeResponseNumbers(raw.Body, &response); err != nil {
		return Issue{}, err
	}
	return c.get(ctx, c.project, response.Issue.UID)
}

// FindMarker includes closed issues and follows issues moved to another project.
func (c *Client) FindMarker(ctx context.Context, marker string) (*Issue, error) {
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	if marker == "" || len(marker) > maxRequestBytes {
		return nil, &ClientError{Code: "invalid_request"}
	}
	if err := c.ensureSchema(ctx); err != nil {
		return nil, err
	}
	query := &wire.ListAllIssuesQuery{Meta: []string{"docbank.action=" + marker}, Sort: new(wire.ListAllIssuesQuerySort("oldest")), Limit: new(int64(1))}
	raw, err := c.api.ListAllIssuesWithResponse(ctx, &wire.ListAllIssuesRequestOptions{Query: query})
	if err != nil {
		failure, ok := errors.AsType[*runtime.ClientAPIError](err)
		if ok && (failure.StatusCode() == 401 || failure.StatusCode() == 403 || failure.StatusCode() == 404) {
			// A scoped credential can see several projects while lacking global
			// search authority. Search its complete visible catalog before creating.
			projects, listErr := c.api.ListProjectsWithResponse(ctx, &wire.ListProjectsRequestOptions{})
			if listErr != nil {
				return nil, requestError(ctx, listErr)
			}
			var catalog wire.ListProjectsResponseBody
			if decodeErr := decodeResponseNumbers(projects.Body, &catalog); decodeErr != nil {
				return nil, decodeErr
			}
			for _, project := range catalog.Projects {
				query.ProjectID = &project.ID
				raw, err = c.api.ListAllIssuesWithResponse(ctx, &wire.ListAllIssuesRequestOptions{Query: query})
				if err != nil {
					return nil, requestError(ctx, err)
				}
				var matches wire.ListAllIssuesResponseBody
				if decodeErr := decodeResponseNumbers(raw.Body, &matches); decodeErr != nil {
					return nil, decodeErr
				}
				if len(matches.Issues) > 0 {
					break
				}
			}
			if len(catalog.Projects) == 0 {
				return nil, nil //nolint:nilnil // No visible projects means no visible marker.
			}
		}
	}
	if err != nil {
		return nil, requestError(ctx, err)
	}
	var response wire.ListAllIssuesResponseBody
	if err := decodeResponseNumbers(raw.Body, &response); err != nil {
		return nil, err
	}
	if len(response.Issues) == 0 {
		return nil, nil //nolint:nilnil // A missing marker is a successful lookup.
	}
	found := response.Issues[0]
	if !config.ValidKataProject(found.ProjectName) {
		return nil, &ClientError{Code: "invalid_response"}
	}
	issue, err := fromIssue(wire.ShowIssueOut{UID: found.UID, ShortID: found.ShortID, Title: found.Title, Body: found.Body, Metadata: found.Metadata}, found.ProjectName)
	return &issue, err
}

func (c *Client) Patch(ctx context.Context, ref, key string, previous, value jsontext.Value) (Issue, error) {
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	if err := c.CheckProject(ref); err != nil {
		return Issue{}, err
	}
	if key == "" || !value.IsValid() || previous != nil && (!previous.IsValid() || string(bytes.TrimSpace(previous)) == "null") {
		return Issue{}, &ClientError{Code: "invalid_request"}
	}
	guard := &wire.MetadataPatchGuard_OneOf{}
	if previous == nil {
		guard.N, guard.B = 2, wire.MetadataPatchGuard_OneOf_1{Key: key, IfAbsent: wire.True}
	} else {
		guard.N, guard.A = 1, wire.MetadataPatchGuard_OneOf_0{Key: key, IfValue: string(previous)}
	}
	current, err := c.writeTarget(ctx, ref)
	if err != nil {
		return Issue{}, err
	}
	var response wire.PatchIssueMetadataResponseBody
	raw, err := c.api.PatchIssueMetadataWithResponse(ctx, &wire.PatchIssueMetadataRequestOptions{PathParams: &wire.PatchIssueMetadataPath{ProjectID: current.projectID, Ref: current.UID},
		// A move raises the revision, so it cannot slip in after the check.
		Header: &wire.PatchIssueMetadataHeaders{IfMatch: new(fmt.Sprintf(`"rev-%d"`, current.revision))}, Body: &wire.PatchIssueMetadataBody{Actor: new("docbank"), Patch: map[string]any{key: value}, Guard: &wire.MetadataPatchGuard{MetadataPatchGuard_OneOf: guard}}})
	if err != nil {
		return Issue{}, requestError(ctx, err)
	}
	if err := decodeResponseNumbers(raw.Body, &response); err != nil {
		return Issue{}, err
	}
	saved := response.Issue
	issue, err := fromIssue(wire.ShowIssueOut{UID: saved.UID, ShortID: saved.ShortID, Title: saved.Title, Body: saved.Body, Metadata: saved.Metadata}, "")
	issue.QualifiedRef = current.QualifiedRef
	return issue, err
}

func (c *Client) Comment(ctx context.Context, ref, key, body string) error {
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	if err := c.CheckProject(ref); err != nil {
		return err
	}
	if !validKey(key) {
		return &ClientError{Code: "invalid_request"}
	}
	// Kata has no precondition for comments: a move between this read and the
	// post is not detected, so keep them adjacent.
	current, err := c.writeTarget(ctx, ref)
	if err != nil {
		return err
	}
	_, err = c.api.CreateCommentWithResponse(ctx, &wire.CreateCommentRequestOptions{PathParams: &wire.CreateCommentPath{ProjectID: strconv.FormatInt(current.projectID, 10), Ref: current.UID}, Header: &wire.CreateCommentHeaders{IdempotencyKey: &key}, Body: &wire.CreateCommentBody{Actor: new("docbank"), Body: body}})
	if err != nil {
		return requestError(ctx, err)
	}
	return nil
}

// GetComments reads the issue discussion once, within the response limit.
func (c *Client) GetComments(ctx context.Context, ref string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	project, id, err := c.splitRef(ref, true)
	if err != nil {
		return nil, err
	}
	projectID, err := c.projectID(ctx, project)
	if err != nil {
		return nil, err
	}
	raw, err := c.api.ShowIssueWithResponse(ctx, &wire.ShowIssueRequestOptions{PathParams: &wire.ShowIssuePath{ProjectID: projectID, Ref: id}})
	if err != nil {
		return nil, requestError(ctx, err)
	}
	var response wire.ShowIssueResponseBody
	if err := decodeResponseNumbers(raw.Body, &response); err != nil {
		return nil, err
	}
	comments := make([]string, 0, len(response.Comments))
	for _, comment := range response.Comments {
		comments = append(comments, comment.Body)
	}
	return comments, nil
}

// boundedTransport enforces Docbank's limits without owning Kata wire types.
type boundedTransport struct{ base http.RoundTripper }

func (b boundedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		data, err := io.ReadAll(io.LimitReader(req.Body, maxRequestBytes+1))
		_ = req.Body.Close()
		if err != nil || len(data) > maxRequestBytes {
			return nil, &ClientError{Code: "request_too_large"}
		}
		req.Body = io.NopCloser(bytes.NewReader(data))
	}
	response, err := b.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	_ = response.Body.Close()
	if err != nil {
		return nil, &ClientError{Status: response.StatusCode, Code: "response_read_failed", cause: safeCause(req.Context(), err)}
	}
	if len(data) > maxResponseBytes {
		return nil, &ClientError{Status: response.StatusCode, Code: "response_too_large"}
	}
	response.Body = io.NopCloser(bytes.NewReader(data))
	return response, nil
}

func validID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

func (c *Client) splitRef(ref string, write bool) (string, string, error) {
	project, id := c.project, ref
	if p, tail, ok := strings.Cut(ref, "#"); ok {
		project, id = p, tail
	}
	if !config.ValidKataProject(project) || !validID(id) {
		return "", "", &ClientError{Code: "invalid_reference"}
	}
	if write && project != c.project && !slices.Contains(c.allowedProjects, project) {
		return "", "", &ClientError{Code: "wrong_project", Ref: project + "#" + id}
	}
	return project, id, nil
}

func supportedSchema(version string) bool {
	version = strings.TrimPrefix(version, "v")
	core, _, _ := strings.Cut(version, "+")
	core, prerelease, _ := strings.Cut(core, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false
	}
	var numbers [3]int
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || strconv.Itoa(n) != part {
			return false
		}
		numbers[i] = n
	}
	if numbers[0] != 0 {
		return false
	}
	if numbers[1] > 21 {
		return true
	}
	return numbers[1] == 21 && (numbers[2] > 0 || prerelease == "")
}

// Retain only standard cancellation causes, never transport errors containing URLs.
func safeCause(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return nil
}

// Generated metadata maps use any. Keep opaque JSON integers exact when
// adapting them back into raw evidence for subsequent guarded writes.
func decodeResponseNumbers(data []byte, target any) error {
	rawValues := json.UnmarshalFunc(func(data []byte, value *any) error {
		*value = jsontext.Value(data).Clone()
		return nil
	})
	if err := json.Unmarshal(data, target, json.WithUnmarshalers(rawValues)); err != nil {
		return &ClientError{Code: "invalid_response"}
	}
	return nil
}
