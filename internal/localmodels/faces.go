package localmodels

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/processing"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
)

func FaceProfile() (processing.ProfileConfig, error) {
	profile, descriptor, err := config.LocalFaces()
	if err != nil {
		return processing.ProfileConfig{}, err
	}
	provider, err := document.NewLocalFaceProvider(descriptor, func(ctx context.Context) (string, error) {
		return modelruntime.LocalEmbeddingOrigin(ctx, embedlocal.FaceModel, nil)
	})
	if err != nil {
		return processing.ProfileConfig{}, err
	}
	return processing.ProfileConfig{Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{config.LocalFacesProfile: provider}}, nil
}

// FaceDownloadBytes reports the installer's nonblocking estimate.
func FaceDownloadBytes(ctx context.Context) (int64, error) {
	dir, err := embedlocal.DefaultDir()
	if err != nil {
		return 0, fmt.Errorf("find embeddings directory: %w", err)
	}
	return faceDownloadBytesInDir(ctx, dir)
}

func faceDownloadBytesInDir(ctx context.Context, dir string) (int64, error) {
	status, err := embedlocal.Inspect(ctx, embedlocal.Options{DataDir: dir, Model: embedlocal.FaceModel, SkipOllama: true})
	if err != nil {
		return 0, fmt.Errorf("inspect face download: %w", modelruntime.BuiltInModelError(runtime.GOOS, runtime.GOARCH, err))
	}
	return status.DownloadBytes, nil
}

// FaceStartup approves a download no larger than the size the person reviewed.
func FaceStartup(origin func(context.Context, string, func(context.Context, int64) (bool, error)) (string, error), stop func(context.Context, int) error) func(context.Context, bool, int64) error {
	return func(ctx context.Context, restart bool, reviewed int64) error {
		confirm := func(_ context.Context, bytes int64) (bool, error) {
			if bytes > reviewed {
				return false, &processing.FaceDownloadChangedError{Bytes: bytes}
			}
			return true, nil
		}
		if restart {
			return StartWithRestart(ctx, origin, stop, embedlocal.FaceModel, confirm)
		}
		_, err := origin(ctx, embedlocal.FaceModel, confirm)
		return err
	}
}

func StartWithRestart(ctx context.Context, origin func(context.Context, string, func(context.Context, int64) (bool, error)) (string, error), stop func(context.Context, int) error, model string, confirm func(context.Context, int64) (bool, error)) error {
	_, err := origin(ctx, model, confirm)
	var old *embedlocal.RestartRequiredError
	if !errors.As(err, &old) {
		return err
	}
	if err := stop(ctx, old.PID); err != nil {
		return err
	}
	_, err = origin(ctx, model, confirm)
	return err
}

func StopOldEmbeddingServer(ctx context.Context, pid int) error {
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
		return fmt.Errorf("lock embeddings helper startup: %w", err)
	}
	defer release()
	manager := kitdaemon.Manager{Store: store, Discover: kitdaemon.DiscoverOptions{RequirePIDAlive: true, Probe: kitdaemon.ProbeOptions{ExpectedService: embedlocal.Service}}, Compatible: func(_ kitdaemon.RuntimeRecord, info kitdaemon.PingInfo) bool {
		return info.Version == embedlocal.Version
	}}
	rec, _, ok, err := manager.Find(ctx)
	if err != nil {
		return fmt.Errorf("find embeddings helper: %w", err)
	}
	if !ok || rec.PID != pid {
		return errors.New("embeddings helper changed; retry setup")
	}
	return daemonconn.StopRuntimeRecord(ctx, rec)
}
