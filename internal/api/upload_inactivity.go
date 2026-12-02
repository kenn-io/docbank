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
}

func limitUploadInactivity(w http.ResponseWriter, r *http.Request, logger *slog.Logger) {
	controller := http.NewResponseController(w)
	if errors.Is(controller.SetReadDeadline(time.Time{}), http.ErrNotSupported) {
		logger.Warn("upload inactivity limit unavailable", "route", r.URL.Path)
		return
	}
	r.Body = &uploadBody{ReadCloser: r.Body, controller: controller, logger: logger, route: r.URL.Path}
}

func (b *uploadBody) Read(p []byte) (int, error) {
	_ = b.controller.SetReadDeadline(time.Now().Add(uploadInactivity))
	n, err := b.ReadCloser.Read(p)
	b.bytes += int64(n)
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		b.logger.Warn("upload stopped after inactivity", "route", b.route, "bytes", b.bytes)
		return n, fmt.Errorf("%w: %w", NewError(http.StatusRequestTimeout, "upload_timeout", "upload stopped after inactivity"), err)
	}
	_ = b.controller.SetReadDeadline(time.Time{})
	return n, err
}
