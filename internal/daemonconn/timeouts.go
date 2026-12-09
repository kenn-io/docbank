package daemonconn

import "time"

const (
	// ShutdownTimeout is the one deadline of a daemon shutdown. It covers
	// draining requests, joining background jobs, and releasing every
	// resource. What is still running when it passes keeps the store and the
	// vault lock until the process exits.
	ShutdownTimeout = 30 * time.Second
	// HTTPDrainTimeout is the share of ShutdownTimeout that requests in
	// flight get to finish before their contexts are canceled.
	HTTPDrainTimeout = 10 * time.Second
	// HostedReleaseTimeout is the share of ShutdownTimeout that ending the
	// daemon's hosted vault opens gets. It calls other machines, so it never
	// gets all of what remains.
	HostedReleaseTimeout = 10 * time.Second

	// GracefulExitTimeout must exceed ShutdownTimeout. The margin covers
	// scheduling before the process exits; clients must not force termination
	// inside this window.
	GracefulExitTimeout = ShutdownTimeout + 5*time.Second
	ForcedExitTimeout   = 10 * time.Second
)
