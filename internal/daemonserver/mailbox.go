package daemonserver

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

const mailboxWorkerPrefix = "import:mailbox:"

func startMailboxJobs(ctx context.Context, supervisor *jobs.Supervisor, s *store.Store, b *blob.Store, spool string, gate *api.OperationGate, logger *slog.Logger) error {
	if err := s.CleanupMailboxContainers(ctx); err != nil {
		return err
	}
	if err := s.ResetMailboxClaims(ctx); err != nil {
		return err
	}
	service := &mailbox.Service{Store: s, Blobs: b, Spool: spool, Mutate: gate.MutateContext, Logger: logger}
	for i := range 2 {
		if err := supervisor.StartWorker(fmt.Sprintf("%s%d", mailboxWorkerPrefix, i+1), service.RunWorker); err != nil {
			return err
		}
	}
	return nil
}

func pendingMailboxJobs(ctx context.Context, supervisor *jobs.Supervisor, s *store.Store) (bool, error) {
	for _, job := range supervisor.Snapshot() {
		if strings.HasPrefix(job.Name, mailboxWorkerPrefix) && job.Status == jobs.StatusRunning {
			return s.PendingMailboxJobs(ctx)
		}
	}
	return false, nil
}
