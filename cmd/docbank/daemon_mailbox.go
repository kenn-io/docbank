package main

import (
	"context"
	"fmt"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/mailbox"
	"go.kenn.io/docbank/internal/store"
	"log/slog"
	"strings"
)

// mailboxMutate overrides the operation gate in tests.
var mailboxMutate func(context.Context, func() error) error

func startMailboxJobs(ctx context.Context, supervisor *jobs.Supervisor, s *store.Store, b *blob.Store, spool string, gate *api.OperationGate, tracker *api.ActivityTracker, logger *slog.Logger) (func(context.Context) (bool, error), error) {
	if err := s.CleanupMailboxContainers(ctx); err != nil {
		return nil, err
	}
	if err := s.ResetMailboxClaims(ctx); err != nil {
		return nil, err
	}
	mutate := gate.MutateContext
	if mailboxMutate != nil {
		mutate = mailboxMutate
	}
	service := &mailbox.Service{Store: s, Blobs: b, Spool: spool, Mutate: mutate, Logger: logger, ActivityBegin: tracker.Begin, ActivityEnd: tracker.End}
	for i := range 2 {
		if err := supervisor.StartWorker(fmt.Sprintf("import:mailbox:%d", i+1), service.RunWorker); err != nil {
			return nil, err
		}
	}
	return func(ctx context.Context) (bool, error) {
		for _, job := range supervisor.Snapshot() {
			if strings.HasPrefix(job.Name, "import:mailbox:") && job.Status == jobs.StatusRunning {
				return s.PendingMailboxJobs(ctx)
			}
		}
		return false, nil
	}, nil
}
