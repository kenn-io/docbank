package daemonconn

import (
	"time"

	"go.kenn.io/docbank/internal/jobs"
)

const (
	HTTPDrainTimeout = 10 * time.Second
	JobDrainTimeout  = jobs.DrainTimeout
	// HostedReleaseTimeout bounds ending the daemon's hosted vault opens,
	// which runs between the HTTP and job drains.
	HostedReleaseTimeout = 10 * time.Second

	// GracefulExitTimeout must exceed the daemon's consecutive HTTP drain,
	// hosted release, and job drain windows. The margin covers scheduling and
	// cleanup defers before the process exits; clients must not force
	// termination inside this window.
	GracefulExitTimeout = HTTPDrainTimeout + HostedReleaseTimeout + JobDrainTimeout + 5*time.Second
	ForcedExitTimeout   = 10 * time.Second
)
