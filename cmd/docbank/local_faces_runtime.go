package main

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/kit/embedlocal"
)

func localFaceProfile() (processing.ProfileConfig, error) {
	profile, descriptor, err := config.LocalFaces()
	if err != nil {
		return processing.ProfileConfig{}, err
	}
	provider, err := document.NewLocalFaceProvider(descriptor, func(ctx context.Context) (string, error) { return localEmbeddingOrigin(ctx, embedlocal.FaceModel, nil) })
	if err != nil {
		return processing.ProfileConfig{}, err
	}
	return processing.ProfileConfig{Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{config.LocalFacesProfile: provider}}, nil
}

// faceDownloadBytes asks the installer to verify its cache without approving network access.
func faceDownloadBytes(ctx context.Context) (int64, error) {
	dir, err := embedlocal.DefaultDir()
	if err != nil {
		return 0, fmt.Errorf("find embeddings directory: %w", err)
	}
	return faceDownloadBytesInDir(ctx, dir)
}

type faceDownloadSizeError struct{ bytes int64 }

func (e *faceDownloadSizeError) Error() string { return "face download size" }

func faceDownloadBytesInDir(ctx context.Context, dir string) (int64, error) {
	_, err := embedlocal.Install(ctx, embedlocal.InstallOptions{DataDir: dir, Model: embedlocal.FaceModel, Confirm: func(_ context.Context, bytes int64) (bool, error) {
		return false, &faceDownloadSizeError{bytes: bytes}
	}})
	if size, ok := errors.AsType[*faceDownloadSizeError](err); ok {
		return size.bytes, nil
	}
	if err != nil {
		return 0, fmt.Errorf("inspect face download: %w", err)
	}
	return 0, nil
}
