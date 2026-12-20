//go:build screenshots

package pdfstamp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
)

func init() {
	if os.Getenv("DOCBANK_FIXED_EPOCH") != "" {
		fixtureMetadata = assembleFixturePDF
	}
}

// pdfcpu writes wall-clock dates and a random file ID and can emit objects
// in map order. Assemble the same stamped pages in traversal order, with a
// content-derived ID. The normal page and label checks run on these bytes.
func assembleFixturePDF(ctx context.Context, staged *bytes.Buffer) error {
	input, err := os.CreateTemp("", "stamped-*.pdf")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(input.Name()) }()
	_, err = staged.WriteTo(input)
	if err = errors.Join(err, input.Close()); err != nil {
		return err
	}
	command := exec.CommandContext(ctx, "qpdf", "--empty", "--deterministic-id", "--pages", input.Name(), "--", "-")
	command.Stdout = &limitedStampWriter{Writer: staged, Remaining: MaxOutputBytes}
	if err := command.Run(); err != nil {
		return fmt.Errorf("assembling synthetic stamped PDF: %w", err)
	}
	return nil
}
