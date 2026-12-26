package daemonserver

import (
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processing"
)

func startExportWorker(supervisor *jobs.Supervisor, worker *processing.ExportWorker) error {
	return supervisor.StartWorker("exports:write", worker.Run)
}
