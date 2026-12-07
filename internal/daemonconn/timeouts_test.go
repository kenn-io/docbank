package daemonconn

import "testing"

func TestClientGraceExceedsDaemonShutdownDeadline(t *testing.T) {
	if GracefulExitTimeout <= ShutdownTimeout {
		t.Fatalf("graceful exit wait %s must exceed the daemon shutdown deadline %s",
			GracefulExitTimeout, ShutdownTimeout)
	}
	if HTTPDrainTimeout >= ShutdownTimeout || HostedReleaseTimeout >= ShutdownTimeout {
		t.Fatalf("request grace %s and hosted release %s must each leave part of the shutdown deadline %s",
			HTTPDrainTimeout, HostedReleaseTimeout, ShutdownTimeout)
	}
}
