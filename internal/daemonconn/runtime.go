package daemonconn

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"go.kenn.io/kit/atomicfile"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/safefileio"

	"go.kenn.io/docbank/internal/version"
)

const (
	// Service is the daemon's runtime-record service name.
	Service = "docbank"
	// EnvBackgroundDaemon marks a process as an auto-spawned background
	// daemon (as opposed to a foreground `docbank daemon run`).
	EnvBackgroundDaemon = "DOCBANK_BACKGROUND_DAEMON"
	// EnvPersistentDaemon carries explicit launch intent to a detached child.
	EnvPersistentDaemon = "DOCBANK_PERSISTENT_DAEMON"
	// MetaExplicitStart records a request to stay running across replacements.
	MetaExplicitStart = "explicit_start"
	// MetaIdleTimeout records the effective idle timeout, or 0s when disabled.
	MetaIdleTimeout     = "idle_timeout"
	MetaIdleReason      = "idle_reason"
	metaShutdownToken   = "shutdown_token"
	metaAPIKey          = "api_key"
	metaProtocolVersion = "protocol_version"
	metaWebAddress      = "web_address"
	// Bump whenever a newer CLI cannot safely use an older daemon's HTTP or
	// runtime-record contract, even when both binaries report the same version.
	daemonProtocolVersion = "147"
)

// EnsureResult reports what EnsureDaemon found or did.
type EnsureResult struct {
	// Record is the version- and protocol-matched daemon now running.
	Record kitdaemon.RuntimeRecord
	// Started is true when EnsureDaemon spawned a new daemon.
	Started bool
	// Replaced is the incompatible daemon EnsureDaemon stopped before
	// starting Record, nil when nothing was replaced.
	Replaced *kitdaemon.RuntimeRecord
}

// Explicit reports whether a user requested a daemon that stays running.
func Explicit(rec kitdaemon.RuntimeRecord) bool {
	return rec.Metadata[MetaExplicitStart] == "true"
}

// RuntimeStore returns the kit runtime-record store rooted at root.
func RuntimeStore(root string) kitdaemon.RuntimeStore {
	return kitdaemon.RuntimeStore{Dir: root, Prefix: "daemon"}
}

// NewRecord builds this process's runtime record. Kit's process identity guards
// the recorded PID against reuse without relying on wall-clock estimates on
// Linux. apiKey is the daemon's effective API key (configured
// or freshly generated); publishing it here, inside owner-private DOCBANK_HOME,
// is how same-user CLI invocations authenticate without a separate secret
// channel — the same pattern the shutdown token already uses. The protocol
// revision prevents a same-version client from trusting an incompatible
// daemon. webAddress is the dedicated per-run browser listener; an empty value
// advertises that this binary cannot serve the compiled web application.
func NewRecord(addr, apiKey, token, webAddress string) kitdaemon.RuntimeRecord {
	rec := kitdaemon.NewRuntimeRecord(Service, version.Version,
		kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: addr})
	if rec.Metadata == nil {
		rec.Metadata = map[string]string{}
	}
	rec.Metadata[metaAPIKey] = apiKey
	rec.Metadata[metaShutdownToken] = token
	rec.Metadata[metaProtocolVersion] = daemonProtocolVersion
	if webAddress != "" {
		rec.Metadata[metaWebAddress] = webAddress
	}
	return rec
}

// WriteRecord publishes rec as the runtime record in root and returns its path.
// The record carries api_key and shutdown_token, so the file is private to the
// current user (mode 0600) from the moment it appears. Kit's
// RuntimeStore.Write publishes 0644, so WriteRecord prepares the directory
// (mode 0700, current owner) and writes the same record through the same store
// path and format with a private file. It secures only the vault root, never
// its contents: on Windows the shallow variant rewrites a protected ACL only
// when it differs, so startup does not slow as the vault grows. This works
// around a gap in Kit: delete it once RuntimeStore.Write can publish a private
// file.
// A canceled ctx stops the write before it publishes anything.
func WriteRecord(ctx context.Context, root string, rec kitdaemon.RuntimeRecord) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("write runtime file: %w", err)
	}
	if rec.Address == "" {
		return "", errors.New("runtime address is empty")
	}
	if rec.StartedAt.IsZero() {
		rec.StartedAt = time.Now().UTC()
	}
	store := RuntimeStore(root)
	path, err := store.Path(rec.PID)
	if err != nil {
		return "", fmt.Errorf("resolving daemon runtime path: %w", err)
	}
	if err := safefileio.EnsurePrivateDirShallow(root); err != nil {
		return "", fmt.Errorf("prepare runtime dir: %w", err)
	}
	body, err := json.Marshal(rec, jsontext.WithIndent("  "))
	if err != nil {
		return "", fmt.Errorf("marshal runtime record: %w", err)
	}
	if err := atomicfile.WriteFile(path, body, atomicfile.WithPrivate()); err != nil {
		if errors.Is(err, atomicfile.ErrPublished) {
			return path, fmt.Errorf("write runtime file: %w", err)
		}
		return "", fmt.Errorf("write runtime file: %w", err)
	}
	return path, nil
}

func validWebAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
