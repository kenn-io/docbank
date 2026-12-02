package api

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"
)

const uploadInactivity = 5 * time.Minute

func uploadTimeoutError(err error) *Error {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return NewError(http.StatusRequestTimeout, "upload_timeout", "upload stopped after inactivity")
	}
	return nil
}

// uploadBody limits time spent waiting for the next bytes, excluding work
// performed by the consumer between reads.
type uploadBody struct {
	io.ReadCloser
	controller *http.ResponseController
	logger     *slog.Logger
	route      string
	bytes      int64
}

func limitUploadInactivity(w http.ResponseWriter, r *http.Request, logger *slog.Logger) {
	r.Body = &uploadBody{ReadCloser: r.Body, controller: http.NewResponseController(w), logger: logger, route: r.URL.Path}
}

func (b *uploadBody) Read(p []byte) (int, error) {
	if err := b.controller.SetReadDeadline(time.Now().Add(uploadInactivity)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, err
	}
	n, err := b.ReadCloser.Read(p)
	b.bytes += int64(n)
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		b.logger.Warn("upload stopped after inactivity", "route", b.route, "bytes", b.bytes)
		return n, err
	}
	if clearErr := b.controller.SetReadDeadline(time.Time{}); clearErr != nil && !errors.Is(clearErr, http.ErrNotSupported) && err == nil {
		return n, clearErr
	}
	return n, err
}
