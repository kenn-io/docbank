package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"

	"go.kenn.io/docbank/internal/daemonconn"
)

func validateExportID(field, value string) error {
	return usageError(daemonconn.ValidateExportID(field, value))
}

func readExportRequest(path string) (daemonconn.ExportPreviewRequest, error) {
	var request daemonconn.ExportPreviewRequest
	if path == "" {
		return request, usageError(errors.New("export preview requires --request"))
	}
	f, err := os.Open(path)
	if err != nil {
		return request, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil {
		return request, err
	}
	if len(raw) > 1<<20 {
		return request, usageError(errors.New("request JSON exceeds 1 MiB"))
	}
	if err := json.Unmarshal(raw, &request, json.RejectUnknownMembers(true)); err != nil {
		return request, usageError(fmt.Errorf("invalid export request JSON: %w", err))
	}
	return request, usageError(daemonconn.ValidateExportRequest(request))
}
