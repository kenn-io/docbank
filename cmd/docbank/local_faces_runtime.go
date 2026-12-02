package main

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/processing"
	kitdaemon "go.kenn.io/kit/daemon"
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

// faceSetupStartup approves the download after the reviewed plan is accepted.
func faceSetupStartup(origin func(context.Context, string, func(context.Context, int64) (bool, error)) (string, error), stop func(context.Context, int) error) func(context.Context, bool, int64) error {
	return func(ctx context.Context, restart bool, reviewedBytes int64) error {
		confirm := func(_ context.Context, bytes int64) (bool, error) {
			if bytes != reviewedBytes {
				return false, processing.ErrPlanChanged
			}
			return true, nil
		}
		_, err := origin(ctx, embedlocal.FaceModel, confirm)
		old, needsRestart := errors.AsType[*embedlocal.RestartRequiredError](err)
		if !restart || !needsRestart {
			return err
		}
		if err := stop(ctx, old.PID); err != nil {
			return err
		}
		_, err = origin(ctx, embedlocal.FaceModel, confirm)
		return err
	}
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

func stopOldEmbeddingServer(ctx context.Context, pid int) error {
	dir, err := embedlocal.DefaultDir()
	if err != nil {
		return fmt.Errorf("find embeddings directory: %w", err)
	}
	return stopOldEmbeddingServerInDir(ctx, dir, pid)
}

func stopOldEmbeddingServerInDir(ctx context.Context, dir string, pid int) error {
	store := kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}
	release, err := store.AcquireStartLock(ctx)
	if err != nil {
		return fmt.Errorf("lock embeddings startup: %w", err)
	}
	defer release()
	_, err = embedlocal.Endpoint(ctx, embedlocal.Options{DataDir: dir, Model: embedlocal.FaceModel, SkipOllama: true})
	old, needsRestart := errors.AsType[*embedlocal.RestartRequiredError](err)
	if !needsRestart || old.PID != pid {
		return errors.New("embeddings helper changed; retry setup")
	}
	manager := kitdaemon.Manager{Store: store, Discover: kitdaemon.DiscoverOptions{RequirePIDAlive: true, Probe: kitdaemon.ProbeOptions{ExpectedService: embedlocal.Service}}, Compatible: func(_ kitdaemon.RuntimeRecord, info kitdaemon.PingInfo) bool {
		return info.Version == embedlocal.Version
	}}
	rec, _, ok, err := manager.Find(ctx)
	if err != nil {
		return fmt.Errorf("discover embeddings helper: %w", err)
	}
	if !ok || rec.Service != embedlocal.Service || rec.PID != pid {
		return errors.New("embeddings helper changed; retry setup")
	}
	return daemonconn.StopRuntimeRecord(ctx, rec)
}
