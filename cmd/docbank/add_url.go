package main

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

var addAllowHTTP bool
var addMaxBytes int64

type urlDownload struct {
	file                   *os.File
	name, digest, mimeType string
	size                   int64
	fetch                  ingest.URLFetch
}

func fetchURL(ctx context.Context, client http.Client, raw string, allowHTTP bool, maxBytes int64) (_ *urlDownload, retErr error) {
	if maxBytes < 1 || maxBytes > blob.MaxIngestBytes {
		return nil, usageError(fmt.Errorf("--max-bytes must be between 1 and %d", blob.MaxIngestBytes))
	}
	validate := func(u *url.URL) error {
		if u.User != nil {
			return errors.New("URL credentials are not supported")
		}
		if u.Host == "" || (u.Scheme != "https" && (!allowHTTP || u.Scheme != "http")) {
			return errors.New("URL requires HTTPS; use --allow-http to allow HTTP")
		}
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parsing URL: %w", err)
	}
	if err := validate(u); err != nil {
		return nil, usageError(err)
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return validate(req.URL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch returned HTTP %d", resp.StatusCode)
	}
	file, err := os.CreateTemp("", "docbank-url-*")
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			_ = file.Close()
			_ = os.Remove(file.Name())
		}
		if _, ok := errors.AsType[*http.MaxBytesError](retErr); ok {
			retErr = fmt.Errorf("download exceeds %d bytes", maxBytes)
		}
	}()
	_, params, _ := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
	var name string
	for _, candidate := range []string{params["filename"], path.Base(resp.Request.URL.Path), path.Base(u.Path), "download"} {
		if normalized, err := vaultrecord.NormalizeName(candidate); err == nil && !strings.ContainsFunc(normalized, func(r rune) bool { return r < ' ' || r == 0x7f || r == '\\' }) && strings.IndexByte(normalized, ':') != 1 {
			name = normalized
			break
		}
	}
	var encodings []string
	for _, line := range resp.Header.Values("Content-Encoding") {
		for value := range strings.SplitSeq(line, ",") {
			if coding := strings.ToLower(strings.TrimSpace(value)); coding != "" && coding != "identity" {
				encodings = append(encodings, coding)
			}
		}
	}
	var body io.Reader = resp.Body
	encoding := strings.Join(encodings, ", ")
	ext := strings.ToLower(path.Ext(name))
	switch {
	case encoding == "", encoding == "br" && ext == ".br", encoding == "zstd" && ext == ".zst":
	case encoding == "gzip" || encoding == "x-gzip":
		if !slices.Contains([]string{".gz", ".gzip", ".tgz", ".taz", ".svgz", ".emz", ".wmz", ".vgz"}, ext) {
			reader, err := gzip.NewReader(http.MaxBytesReader(nil, resp.Body, maxBytes))
			if err != nil {
				return nil, fmt.Errorf("downloading: server marked the response as gzip, but it could not be decompressed: %w", err)
			}
			defer func() { _ = reader.Close() }()
			body = reader
		}
	default:
		return nil, fmt.Errorf("server sent unsupported Content-Encoding %q; download the file another way and add it locally", encoding)
	}
	hash := sha256.New()
	size, prefix, err := hashPutSource(name, io.LimitReader(body, maxBytes+1), io.MultiWriter(file, hash))
	if err != nil {
		return nil, fmt.Errorf("downloading: %w", err)
	}
	if size > maxBytes {
		return nil, fmt.Errorf("download exceeds %d bytes", maxBytes)
	}
	fetch := ingest.URLFetch{Version: 1, RequestedURL: vaultrecord.SourceURL(*u), FinalURL: vaultrecord.SourceURL(*resp.Request.URL), FetchedAt: time.Now().UTC().Format(time.RFC3339Nano), ETag: []byte(resp.Header.Get("ETag")), LastModified: []byte(resp.Header.Get("Last-Modified"))}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return &urlDownload{file: file, name: name, digest: hex.EncodeToString(hash.Sum(nil)), mimeType: ingest.DetectMIME(name, prefix), size: size, fetch: fetch}, nil
}

func addURL(cmd *cobra.Command, raw string) (rep api.IngestReport, retErr error) {
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	c, err := daemonconn.EnsureStartup(ctx)
	if err != nil {
		return rep, err
	}
	defer func() { reportFailure(cmd, c, "add", retErr, false) }()
	download, err := fetchURL(ctx, http.Client{}, raw, addAllowHTTP, addMaxBytes)
	if err != nil {
		return rep, err
	}
	defer func() { _ = download.file.Close(); _ = os.Remove(download.file.Name()) }()
	fresh, err := ensureReadyVault(ctx, cmd)
	if err != nil {
		return rep, err
	}
	c = fresh
	receipt, err := c.UploadURL(ctx, addDest, download.name, download.mimeType, download.digest, download.size, download.file, download.fetch)
	if err != nil {
		return rep, err
	}
	if receipt.Status != "added" {
		return api.IngestReport{Skipped: 1}, nil
	}
	reportAction(cmd, c, "document_added", "", "", false)
	return api.IngestReport{Added: 1, IngestID: receipt.IngestID}, nil
}

func isURLSource(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https")
}
