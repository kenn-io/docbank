package api

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"
)

const uploadInactivity = 5 * time.Minute

// uploadBody limits time spent waiting for the next bytes, excluding work
// performed by the consumer between reads.
type uploadBody struct {
	io.ReadCloser

	controller *http.ResponseController
	logger     *slog.Logger
	route      string
	bytes      int64
	timeout    error
}

func limitUploadInactivity(w http.ResponseWriter, r *http.Request, logger *slog.Logger) *uploadBody {
	if body, ok := r.Body.(*uploadBody); ok {
		return body
	}
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Time{}); err != nil {
		logger.Warn("upload inactivity limit unavailable", "route", r.URL.Path, "bytes", 0, "error", err)
		w.Header().Set("Connection", "close")
		writeError(w, NewError(http.StatusServiceUnavailable, "unavailable", "upload inactivity limit unavailable"))
		return nil
	}
	body := &uploadBody{ReadCloser: r.Body, controller: controller, logger: logger, route: r.URL.Path}
	r.Body = body
	return body
}

func (b *uploadBody) Read(p []byte) (int, error) {
	if err := b.setReadDeadline(time.Now().Add(uploadInactivity)); err != nil {
		b.timeout = err
		return 0, err
	}
	n, err := b.ReadCloser.Read(p)
	b.bytes += int64(n)
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		b.logger.Warn("upload stopped after inactivity", "route", b.route, "bytes", b.bytes)
		b.timeout = fmt.Errorf("%w: %w", NewError(http.StatusRequestTimeout, "upload_timeout", "upload stopped after inactivity"), err)
		return n, b.timeout
	}
	if clearErr := b.setReadDeadline(time.Time{}); clearErr != nil {
		b.timeout = clearErr
		return n, clearErr
	}
	return n, err
}

// Multipart header parsing can replace a read timeout with a syntax error.
func (b *uploadBody) readError(err error) error {
	if b != nil && b.timeout != nil {
		return b.timeout
	}
	return err
}

func (b *uploadBody) setReadDeadline(deadline time.Time) error {
	if err := b.controller.SetReadDeadline(deadline); err != nil {
		b.logger.Warn("upload inactivity limit unavailable", "route", b.route, "bytes", b.bytes, "error", err)
		return fmt.Errorf("%w: %w", NewError(http.StatusServiceUnavailable, "unavailable", "upload inactivity limit unavailable"), err)
	}
	return nil
}
