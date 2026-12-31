package api

import (
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
	"uuid"

	"go.kenn.io/kit/localrequest"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/hostedvault"
)

const (
	// HostedProviderRevisionHeader binds browser requests to the provider
	// connection digest returned by GET /api/v1/providers or discovery.
	HostedProviderRevisionHeader = "X-Docbank-Provider-Revision"

	hostedBrowserMaxResponseBytes  = 16 << 20
	hostedBrowserMaxErrorBytes     = 16 << 10
	hostedBrowserMaxPathQueryLen   = 16384
	hostedBrowserMaxSearchQueryLen = 8192
	hostedBrowserMaxErrorDetailLen = 1024
)

type localWebListenerContextKey struct{}
type browserSessionLoginContextKey struct{}

type hostedVaultService interface {
	ListProviders() ([]hostedvault.ProviderSummary, error)
	Discover(ctx context.Context, name string) (hostedvault.DiscoveryResult, error)
	EnsureAccess(ctx context.Context, providerName string, vaultID uuid.UUID, configRevision string, upload bool) error
	CancelPendingUpload(ctx context.Context, providerName string, vaultID uuid.UUID) error
	Do(ctx context.Context, req hostedvault.Request) (*http.Response, error)
}

type hostedProblem struct {
	Title         string `json:"title"`
	Status        int    `json:"status"`
	Code          string `json:"code"`
	Detail        string `json:"detail"`
	ApprovalURL   string `json:"approval_url,omitzero"`
	PendingUpload bool   `json:"pending_upload,omitzero"`
}

type hostedBrowserOp int

const (
	hostedOpPath hostedBrowserOp = iota + 1
	hostedOpNode
	hostedOpChildren
	hostedOpVersions
	hostedOpVersion
	hostedOpSearch
	hostedOpSearchTextCoverage
	hostedOpVerify
)

type hostedBrowserRoute struct {
	op             hostedBrowserOp
	provider       string
	vaultID        uuid.UUID
	method         string
	upstreamPath   string
	upstreamQuery  string
	forwardIfMatch bool
}

func hostedService(d Deps) (hostedVaultService, bool) {
	svc, ok := d.Hosted.(hostedVaultService)
	return svc, ok
}

func browserLoginSession(ctx context.Context) bool {
	isLogin, _ := ctx.Value(browserSessionLoginContextKey{}).(bool)
	return isLogin
}

func isLocalWebListener(ctx context.Context) bool {
	local, _ := ctx.Value(localWebListenerContextKey{}).(bool)
	return local
}

// hostedBrowserAllowed enforces the local-browser admission boundary for all
// hosted-vault browser entrypoints: launcher session (not key-login), loopback
// peer, dedicated local web listener when enforced, exact local web Host,
// non-cross-site Sec-Fetch-Site, and matching local web Origin.
func hostedBrowserAllowed(r *http.Request, d Deps, isLogin, requireOrigin bool) bool {
	if !d.Cfg.Web.Enabled || d.WebURL == "" || isLogin {
		return false
	}
	if d.EnforceLocalWebListener && !isLocalWebListener(r.Context()) {
		return false
	}
	if !localrequest.IsDirect(r) {
		return false
	}
	webOrigin := strings.TrimSuffix(d.WebURL, "/")
	parsed, err := url.Parse(webOrigin)
	if err != nil || parsed.Host == "" {
		return false
	}
	if !strings.EqualFold(r.Host, parsed.Host) {
		return false
	}
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	origin := r.Header.Get("Origin")
	if requireOrigin {
		return origin == webOrigin
	}
	return origin == "" || origin == webOrigin
}

func isHostedVaultPage(path string) bool {
	rest, ok := strings.CutPrefix(path, "/vaults/")
	if !ok {
		return false
	}
	providerName, vaultID, found := strings.Cut(rest, "/")
	if !found || strings.Contains(vaultID, "/") {
		return false
	}
	if !config.ValidHostedProviderName(providerName) {
		return false
	}
	_, ok = parseCanonicalUUID(vaultID)
	return ok
}

func parseCanonicalUUID(raw string) (uuid.UUID, bool) {
	parsed, err := uuid.Parse(raw)
	if err != nil || parsed == uuid.Nil() || parsed.String() != raw {
		return uuid.Nil(), false
	}
	return parsed, true
}

func isCanonicalPositiveInt64(raw string) bool {
	if raw == "" || raw[0] < '1' || raw[0] > '9' {
		return false
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	return err == nil && v > 0 && strconv.FormatInt(v, 10) == raw
}

func isCanonicalConfigRevision(raw string, required bool) bool {
	if raw == "" {
		return !required
	}
	if len(raw) != 64 {
		return false
	}
	_, err := hex.DecodeString(raw)
	return err == nil && strings.ToLower(raw) == raw
}

func hostedProviderRouteAllowed(r *http.Request) bool {
	if r.URL.RawQuery != "" || r.URL.EscapedPath() != r.URL.Path {
		return false
	}
	if r.URL.Path == "/api/v1/providers" {
		return r.Method == http.MethodGet
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/v1/providers/")
	if !ok {
		return false
	}
	parts := strings.Split(rest, "/")
	if len(parts) == 2 && r.Method == http.MethodGet && parts[1] == "vaults" {
		return config.ValidHostedProviderName(parts[0])
	}
	if len(parts) == 4 && r.Method == http.MethodPost && parts[1] == "vaults" && parts[3] == "cancel-upload" {
		if !config.ValidHostedProviderName(parts[0]) {
			return false
		}
		_, validID := parseCanonicalUUID(parts[2])
		return validID
	}
	return false
}

// parseHostedBrowserRoute validates and canonicalizes the 8 browser-allowed
// hosted read operations from r.URL.EscapedPath(). Any dot segment, percent
// escape in the path, unknown query parameter, or non-allowlisted route fails.
func parseHostedBrowserRoute(r *http.Request) (hostedBrowserRoute, bool) {
	escaped := r.URL.EscapedPath()
	if escaped != r.URL.Path || strings.Contains(escaped, "%") {
		return hostedBrowserRoute{}, false
	}
	rest, ok := strings.CutPrefix(escaped, hostedvault.Prefix+"/")
	if !ok {
		return hostedBrowserRoute{}, false
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 5 {
		return hostedBrowserRoute{}, false
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return hostedBrowserRoute{}, false
		}
	}
	providerName := parts[0]
	if !config.ValidHostedProviderName(providerName) {
		return hostedBrowserRoute{}, false
	}
	vaultID, validID := parseCanonicalUUID(parts[1])
	if !validID || parts[2] != "api" || parts[3] != "v1" {
		return hostedBrowserRoute{}, false
	}
	sub := parts[4:]
	switch r.Method {
	case http.MethodGet:
		return parseHostedBrowserGet(providerName, vaultID, sub, r.URL.RawQuery)
	case http.MethodPost:
		if len(sub) == 3 && sub[0] == "nodes" && sub[2] == "verify" &&
			r.URL.RawQuery == "" && isCanonicalPositiveInt64(sub[1]) {
			return hostedBrowserRoute{
				op:             hostedOpVerify,
				provider:       providerName,
				vaultID:        vaultID,
				method:         http.MethodPost,
				upstreamPath:   "/api/v1/nodes/" + sub[1] + "/verify",
				forwardIfMatch: true,
			}, true
		}
	}
	return hostedBrowserRoute{}, false
}

func parseHostedBrowserGet(
	providerName string,
	vaultID uuid.UUID,
	sub []string,
	rawQuery string,
) (hostedBrowserRoute, bool) {
	base := hostedBrowserRoute{
		provider: providerName,
		vaultID:  vaultID,
		method:   http.MethodGet,
	}
	switch {
	case len(sub) == 1 && sub[0] == openAPIPathLocation:
		values, err := url.ParseQuery(rawQuery)
		if err != nil || len(values) != 1 || len(values[openAPIPathLocation]) != 1 {
			return hostedBrowserRoute{}, false
		}
		target := values.Get(openAPIPathLocation)
		if target == "" || len(target) > hostedBrowserMaxPathQueryLen || !strings.HasPrefix(target, "/") {
			return hostedBrowserRoute{}, false
		}
		base.op = hostedOpPath
		base.upstreamPath = "/api/v1/path"
		base.upstreamQuery = url.Values{openAPIPathLocation: {target}}.Encode()
		return base, true

	case len(sub) == 2 && sub[0] == "nodes":
		if rawQuery != "" || !isCanonicalPositiveInt64(sub[1]) {
			return hostedBrowserRoute{}, false
		}
		base.op = hostedOpNode
		base.upstreamPath = "/api/v1/nodes/" + sub[1]
		return base, true

	case len(sub) == 3 && sub[0] == "nodes" && sub[2] == "children":
		if !isCanonicalPositiveInt64(sub[1]) {
			return hostedBrowserRoute{}, false
		}
		query, ok := parseBoundedPageQuery(rawQuery, 5000, map[string][]string{
			"sort":      {corestore.ChildSortName, corestore.ChildSortType, corestore.ChildSortSize, corestore.ChildSortModified},
			"direction": {"asc", "desc"},
		})
		if !ok {
			return hostedBrowserRoute{}, false
		}
		base.op = hostedOpChildren
		base.upstreamPath = "/api/v1/nodes/" + sub[1] + "/children"
		base.upstreamQuery = query
		return base, true

	case len(sub) == 3 && sub[0] == "nodes" && sub[2] == "versions":
		if !isCanonicalPositiveInt64(sub[1]) {
			return hostedBrowserRoute{}, false
		}
		query, ok := parseBoundedPageQuery(rawQuery, 1000, nil)
		if !ok {
			return hostedBrowserRoute{}, false
		}
		base.op = hostedOpVersions
		base.upstreamPath = "/api/v1/nodes/" + sub[1] + "/versions"
		base.upstreamQuery = query
		return base, true

	case len(sub) == 2 && sub[0] == "versions":
		if rawQuery != "" {
			return hostedBrowserRoute{}, false
		}
		if _, ok := parseCanonicalUUID(sub[1]); !ok {
			return hostedBrowserRoute{}, false
		}
		base.op = hostedOpVersion
		base.upstreamPath = "/api/v1/versions/" + sub[1]
		return base, true

	case len(sub) == 1 && sub[0] == "search":
		query, ok := parseHostedSearchQuery(rawQuery)
		if !ok {
			return hostedBrowserRoute{}, false
		}
		base.op = hostedOpSearch
		base.upstreamPath = "/api/v1/search"
		base.upstreamQuery = query
		return base, true

	case len(sub) == 2 && sub[0] == "search" && sub[1] == "text-coverage":
		if rawQuery != "" {
			return hostedBrowserRoute{}, false
		}
		base.op = hostedOpSearchTextCoverage
		base.upstreamPath = "/api/v1/search/text-coverage"
		return base, true
	}
	return hostedBrowserRoute{}, false
}

// parseBoundedPageQuery accepts limit, offset, and each parameter named in
// choices with one of its listed values.
func parseBoundedPageQuery(rawQuery string, maxLimit int, choices map[string][]string) (string, bool) {
	if rawQuery == "" {
		return "", true
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", false
	}
	clean := url.Values{}
	for key, entries := range values {
		if len(entries) != 1 {
			return "", false
		}
		switch key {
		case webLimitQuery:
			limit, err := strconv.Atoi(entries[0])
			if err != nil || limit < 1 || limit > maxLimit {
				return "", false
			}
			clean.Set(webLimitQuery, strconv.Itoa(limit))
		case "offset":
			offset, err := strconv.Atoi(entries[0])
			if err != nil || offset < 0 {
				return "", false
			}
			clean.Set("offset", strconv.Itoa(offset))
		default:
			if !slices.Contains(choices[key], entries[0]) {
				return "", false
			}
			clean.Set(key, entries[0])
		}
	}
	return clean.Encode(), true
}

func parseHostedSearchQuery(rawQuery string) (string, bool) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", false
	}
	clean := url.Values{}
	hasQ := false
	for key, entries := range values {
		if len(entries) != 1 {
			return "", false
		}
		switch key {
		case "q":
			if len(entries[0]) > hostedBrowserMaxSearchQueryLen {
				return "", false
			}
			clean.Set("q", entries[0])
			hasQ = true
		case webLimitQuery:
			limit, err := strconv.Atoi(entries[0])
			if err != nil || limit < 1 || limit > 1000 {
				return "", false
			}
			clean.Set(webLimitQuery, strconv.Itoa(limit))
		default:
			return "", false
		}
	}
	if !hasQ {
		return "", false
	}
	return clean.Encode(), true
}

func registerHostedProviderRoutes(mux *http.ServeMux, d Deps) {
	mux.HandleFunc("GET /api/v1/providers", func(w http.ResponseWriter, r *http.Request) {
		if browserSessionRequest(r.Context()) && !hostedBrowserAllowed(r, d, browserLoginSession(r.Context()), false) {
			writeHostedBrowserDisabled(w)
			return
		}
		if r.URL.RawQuery != "" {
			writeHostedProblem(w, http.StatusBadRequest, "validation", "provider listing does not accept query parameters")
			return
		}
		svc, ok := hostedService(d)
		if !ok {
			writeHostedJSON(w, "", struct {
				Providers []hostedvault.ProviderSummary `json:"providers"`
			}{})
			return
		}
		providers, err := svc.ListProviders()
		if err != nil {
			writeHostedError(w, err)
			return
		}
		writeHostedJSON(w, "", struct {
			Providers []hostedvault.ProviderSummary `json:"providers"`
		}{Providers: providers})
	})

	mux.HandleFunc("GET /api/v1/providers/{name}/vaults", func(w http.ResponseWriter, r *http.Request) {
		if browserSessionRequest(r.Context()) && !hostedBrowserAllowed(r, d, browserLoginSession(r.Context()), false) {
			writeHostedBrowserDisabled(w)
			return
		}
		if r.URL.RawQuery != "" {
			writeHostedProblem(w, http.StatusBadRequest, "validation", "vault discovery does not accept query parameters")
			return
		}
		name := r.PathValue("name")
		if !config.ValidHostedProviderName(name) {
			writeHostedProblem(w, http.StatusNotFound, "provider_unknown", "No provider is named "+name)
			return
		}
		svc, ok := hostedService(d)
		if !ok {
			writeHostedProblem(w, http.StatusNotFound, "provider_unknown", "No provider is named "+name)
			return
		}
		result, err := svc.Discover(r.Context(), name)
		if err != nil {
			writeHostedError(w, err)
			return
		}
		writeHostedJSON(w, "", result)
	})

	mux.HandleFunc("POST /api/v1/providers/{name}/vaults/{vault_id}/cancel-upload", func(w http.ResponseWriter, r *http.Request) {
		if browserSessionRequest(r.Context()) && !hostedBrowserAllowed(r, d, browserLoginSession(r.Context()), true) {
			writeHostedBrowserDisabled(w)
			return
		}
		if r.URL.RawQuery != "" {
			writeHostedProblem(w, http.StatusBadRequest, "validation", "cancel-upload does not accept query parameters")
			return
		}
		name := r.PathValue("name")
		vaultID, validID := parseCanonicalUUID(r.PathValue("vault_id"))
		if !config.ValidHostedProviderName(name) || !validID {
			writeHostedProblem(w, http.StatusBadRequest, "validation", "invalid provider or vault identifier")
			return
		}
		svc, ok := hostedService(d)
		if !ok {
			writeHostedProblem(w, http.StatusNotFound, "provider_unknown", "No provider is named "+name)
			return
		}
		if err := svc.CancelPendingUpload(r.Context(), name, vaultID); err != nil {
			writeHostedError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusNoContent)
	})
}

func hostedRouteHandler(d Deps) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !browserSessionRequest(r.Context()) {
			d.Hosted.ServeHTTP(w, r)
			return
		}
		requireOrigin := r.Method != http.MethodGet && r.Method != http.MethodHead
		if !hostedBrowserAllowed(r, d, browserLoginSession(r.Context()), requireOrigin) {
			writeHostedBrowserDisabled(w)
			return
		}
		route, ok := parseHostedBrowserRoute(r)
		if !ok {
			writeHostedProblem(w, http.StatusForbidden, "web_session_read_only", "browser sessions cannot use this hosted vault endpoint")
			return
		}
		svc, ok := hostedService(d)
		if !ok {
			writeHostedProblem(w, http.StatusServiceUnavailable, "hosted_unavailable", "Hosted vaults are not available in this daemon")
			return
		}
		configRevision := r.Header.Get(HostedProviderRevisionHeader)
		if !isCanonicalConfigRevision(configRevision, false) {
			writeHostedProblem(w, http.StatusUnprocessableEntity, "validation", "invalid provider configuration revision header")
			return
		}
		headers := http.Header{"Accept": []string{jsonMediaType}}
		if route.forwardIfMatch {
			if ifMatch := r.Header.Get("If-Match"); ifMatch != "" {
				headers.Set("If-Match", ifMatch)
			}
		}
		resp, err := svc.Do(r.Context(), hostedvault.Request{
			Provider:       route.provider,
			VaultID:        route.vaultID,
			ConfigRevision: configRevision,
			Method:         route.method,
			Path:           route.upstreamPath,
			RawQuery:       route.upstreamQuery,
			Headers:        headers,
		})
		if err != nil {
			writeHostedError(w, err)
			return
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			writeHostedUpstreamProblem(w, resp)
			return
		}
		raw, err := readBoundedBody(resp.Body, hostedBrowserMaxResponseBytes)
		if err != nil {
			writeHostedProblem(w, http.StatusBadGateway, "vault_response_invalid", "The hosted vault returned an unreadable or oversized response")
			return
		}
		writeProjectedHostedResponse(w, route.op, raw)
	})
}

func writeProjectedHostedResponse(w http.ResponseWriter, op hostedBrowserOp, raw []byte) {
	switch op {
	case hostedOpPath, hostedOpNode:
		var node Node
		if err := json.Unmarshal(raw, &node); err != nil {
			writeHostedInvalidPayload(w)
			return
		}
		redactSourceMetadata(node.SourceMetadata)
		etag := ""
		if node.Revision > 0 {
			etag = fmt.Sprintf("%q", strconv.FormatInt(node.Revision, 10))
		}
		writeHostedJSON(w, etag, node)

	case hostedOpChildren:
		var page NodePage
		if err := json.Unmarshal(raw, &page); err != nil {
			writeHostedInvalidPayload(w)
			return
		}
		redactSourceMetadata(page.Directory.SourceMetadata)
		for i := range page.Items {
			redactSourceMetadata(page.Items[i].SourceMetadata)
		}
		writeHostedJSON(w, "", page)

	case hostedOpVersions:
		var page ContentVersionPage
		if err := json.Unmarshal(raw, &page); err != nil {
			writeHostedInvalidPayload(w)
			return
		}
		for i := range page.Items {
			redactSourceMetadata(page.Items[i].SourceMetadata)
		}
		writeHostedJSON(w, "", page)

	case hostedOpVersion:
		var version ContentVersion
		if err := json.Unmarshal(raw, &version); err != nil {
			writeHostedInvalidPayload(w)
			return
		}
		redactSourceMetadata(version.SourceMetadata)
		writeHostedJSON(w, "", version)

	case hostedOpSearch:
		var report SearchReport
		if err := json.Unmarshal(raw, &report); err != nil {
			writeHostedInvalidPayload(w)
			return
		}
		for i := range report.Hits {
			redactSourceMetadata(report.Hits[i].Node.SourceMetadata)
		}
		writeHostedJSON(w, "", report)

	case hostedOpSearchTextCoverage:
		var coverage SearchTextCoverage
		if err := json.Unmarshal(raw, &coverage); err != nil {
			writeHostedInvalidPayload(w)
			return
		}
		writeHostedJSON(w, "", coverage)

	case hostedOpVerify:
		var verification ContentVerification
		if err := json.Unmarshal(raw, &verification); err != nil {
			writeHostedInvalidPayload(w)
			return
		}
		writeHostedJSON(w, "", verification)
	}
}

func redactSourceMetadata(meta *SourceMetadata) {
	if meta == nil || len(meta.Fields) == 0 {
		return
	}
	meta.Fields = slices.DeleteFunc(meta.Fields, func(field document.SourceMetadataFieldV1) bool {
		return field.Sensitive
	})
}

func truncateValidUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("response body exceeds limit")
	}
	return data, nil
}

func parseHostedUpstreamProblem(status int, body []byte) (int, string, string) {
	if status < http.StatusBadRequest || status > 599 {
		status = http.StatusBadGateway
	}
	var parsed struct {
		Code   string `json:"code"`
		Detail string `json:"detail"`
		Title  string `json:"title"`
	}
	_ = json.Unmarshal(body, &parsed)
	code := strings.TrimSpace(parsed.Code)
	if code == "" {
		code = "hosted_error"
	}
	if code == "approval_required" {
		// Only daemon helper refusals may ask the browser to open an approval URL.
		code = "access_denied"
	}
	detail := strings.TrimSpace(parsed.Detail)
	if detail == "" {
		detail = strings.TrimSpace(parsed.Title)
	}
	if detail == "" {
		detail = http.StatusText(status)
	}
	detail = truncateValidUTF8(detail, hostedBrowserMaxErrorDetailLen)
	return status, code, detail
}

func writeHostedUpstreamProblem(w http.ResponseWriter, resp *http.Response) {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, hostedBrowserMaxErrorBytes))
	status, code, detail := parseHostedUpstreamProblem(resp.StatusCode, body)
	writeHostedProblem(w, status, code, detail)
}

func writeHostedError(w http.ResponseWriter, err error) {
	if refused, ok := errors.AsType[*hostedvault.RefusalError](err); ok {
		writeHostedRefusal(w, refused)
		return
	}
	switch {
	case errors.Is(err, context.Canceled):
		writeHostedProblem(w, 499, "canceled", "The request was canceled")
	case errors.Is(err, context.DeadlineExceeded):
		writeHostedProblem(w, http.StatusGatewayTimeout, "timeout", "The hosted vault request timed out")
	default:
		writeHostedProblem(w, http.StatusServiceUnavailable, "provider_unavailable", "The hosted vault is unavailable; try again")
	}
}

func writeHostedRefusal(w http.ResponseWriter, refused *hostedvault.RefusalError) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(refused.Status)
	_ = json.MarshalWrite(w, hostedProblem{ //nolint:errchkjson // the status is already sent, so a failed body write has nowhere to go
		Title:         http.StatusText(refused.Status),
		Status:        refused.Status,
		Code:          refused.Code,
		Detail:        refused.Detail,
		ApprovalURL:   refused.ApprovalURL,
		PendingUpload: refused.PendingUpload,
	})
}

func writeHostedProblem(w http.ResponseWriter, status int, code, detail string) {
	writeHostedRefusal(w, &hostedvault.RefusalError{
		Status: status,
		Code:   code,
		Detail: detail,
	})
}

func writeHostedBrowserDisabled(w http.ResponseWriter) {
	writeHostedProblem(w, http.StatusForbidden, "hosted_browser_disabled", "Hosted vaults are only available from the local browser session")
}

func writeHostedInvalidPayload(w http.ResponseWriter) {
	writeHostedProblem(w, http.StatusBadGateway, "vault_response_invalid", "The hosted vault returned an unexpected JSON response")
}

func writeHostedJSON(w http.ResponseWriter, etag string, v any) {
	w.Header().Set("Content-Type", jsonMediaType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.WriteHeader(http.StatusOK)
	_ = json.MarshalWrite(w, v) //nolint:errchkjson // the status is already sent, so a failed body write has nowhere to go
}
