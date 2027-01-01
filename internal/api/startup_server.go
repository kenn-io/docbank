package api

import (
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/telemetry"
	"go.kenn.io/docbank/internal/version"
)

// ProblemVaultUpgrading identifies requests rejected while the vault upgrades.
const ProblemVaultUpgrading = "vault_upgrading"

// upgradingPage stands in for the web application during an upgrade. It copies
// the card of the application's sign-in screen in the default theme.
const upgradingPage = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <meta name="color-scheme" content="light dark">
  <title>Docbank</title>
  <style>
    body { display: grid; place-items: center; min-height: 100vh; box-sizing: border-box;
      margin: 0; padding: 16px; background: #f0f0ee; color: #17191c;
      font: 14px/1.55 -apple-system, BlinkMacSystemFont, "Segoe UI", system-ui, sans-serif; }
    main { width: min(100%, 520px); box-sizing: border-box; padding: 12px 16px;
      background: #fafaf8; border: 1px solid #d0d0ca; border-radius: 8px;
      box-shadow: 0 1px 2px #0000000d; }
    div { display: flex; align-items: center; gap: 8px; font-size: 15px; font-weight: 600; }
    svg { box-sizing: border-box; width: 26px; height: 26px; padding: 5.5px; border-radius: 6px;
      background: #1d4ed8; color: #fafaf8; }
    h1 { margin: 24px 0 8px; font-size: 18px; font-weight: 600; line-height: 1.45; text-wrap: balance; }
    p { margin: 0; color: #42454c; }
    code { font-family: ui-monospace, "SF Mono", SFMono-Regular, Menlo, Consolas, "Liberation Mono", monospace;
      font-size: 0.92em; }
    @media (hover: none) and (pointer: coarse) {
      body { font-size: 16px; }
      div { font-size: 17px; }
      h1 { font-size: 20px; }
    }
    @media (prefers-color-scheme: dark) {
      body { background: #0c0d10; color: #f2f2f4; }
      main { background: #181a20; border-color: #2a2c35; box-shadow: 0 1px 2px #00000080; }
      svg { background: #6cb0ff; color: #14151a; }
      p { color: #b2b7c4; }
    }
  </style>
</head>
<body>
  <main aria-live="polite">
    <div>
      <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"
        stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
        <path d="m16 6 4 14"/><path d="M12 6v14"/><path d="M8 8v12"/><path d="M4 4v16"/>
      </svg>
      Docbank
    </div>
    <section>
      <h1>Upgrading your vault</h1>
      <p>Docbank opens here when it's done.</p>
    </section>
    <section hidden>
      <h1>Upgrade may have been interrupted</h1>
      <p>If the upgrade failed, the daemon logs may say why. If Docbank isn't running, run <code>docbank web</code> on the computer it runs on, or start its server or container. If Docbank comes back at this address, it opens&nbsp;here.</p>
    </section>
  </main>
  <script>
    const sections = document.querySelectorAll("section");
    async function check() {
      const answer = await fetch(location.href, { cache: "no-store", redirect: "manual", signal: AbortSignal.timeout(10000) }).catch(() => null);
      // A Refresh header only jumps within the page when the address has a fragment.
      if (answer?.ok || answer?.type === "opaqueredirect" || [401, 403].includes(answer?.status)) return location.reload();
      // A reverse proxy's own 503 may carry Retry-After, so look for Docbank's header.
      // A container that keeps restarting answers between failures, so the second message stays.
      if (!answer?.headers.has("Docbank-Upgrading")) {
        sections[0].hidden = true;
        sections[1].hidden = false;
      }
      setTimeout(check, 2000);
    }
    setTimeout(check, 2000);
  </script>
</body>
</html>
`

// StartupDeps configures the lightweight readiness server used while a daemon
// runs a released-schema database upgrade in the background before the full
// vault API is ready.
type StartupDeps struct {
	Cfg             config.Config
	Logger          *slog.Logger
	StartedAt       time.Time
	ShutdownToken   string
	Shutdown        func(bool)
	Stopping        <-chan struct{}
	Tracker         *ActivityTracker
	Jobs            *jobs.Supervisor
	WebURL          string
	WebLoginEnabled bool
	APIAddress      string
	// Status reports whether background startup has failed and, if so, its
	// problem code and detail message. A false result means startup is still in
	// progress.
	Status func() (failed bool, code, detail string)
}

// NewStartupServer builds an HTTP server that serves daemon readiness,
// ownership challenge, shutdown, and job-status routes while returning 503
// Service Unavailable for vault routes until background startup completes.
// Web application addresses answer with a page that opens the application then.
// Once a check gets no upgrade answer, the page says what to do until Docbank is ready.
func NewStartupServer(d StartupDeps) *Server {
	if d.Cfg.Server.APIKey == "" {
		panic("api: NewStartupServer requires a non-empty Cfg.Server.APIKey")
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.StartedAt.IsZero() {
		d.StartedAt = time.Now()
	}
	deps := Deps{
		Cfg:             d.Cfg,
		Logger:          d.Logger,
		StartedAt:       d.StartedAt,
		ShutdownToken:   d.ShutdownToken,
		Shutdown:        d.Shutdown,
		Stopping:        d.Stopping,
		Tracker:         d.Tracker,
		Jobs:            d.Jobs,
		WebURL:          d.WebURL,
		WebLoginEnabled: d.WebLoginEnabled,
		APIAddress:      d.APIAddress,
	}
	s := &Server{
		deps:        deps,
		masterOwner: randomSnapshotOwner(),
	}
	s.webSessions = newWebSessionRegistry(nil)
	s.webSessions.login = newWebLoginPolicy(deps)

	mux := http.NewServeMux()
	s.registerHealth(mux)
	mux.Handle("GET "+kitPingPath, kitdaemon.NewPingHandler(kitdaemon.PingHandlerOptions{
		Service: "docbank", Version: version.Version, PID: os.Getpid(),
	}))
	s.registerChallenge(mux)
	s.registerKeyChallenge(mux)
	s.registerShutdown(mux)
	mux.HandleFunc("GET /api/v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		redactErrors := browserSessionRequest(r.Context())
		list := JobList{Items: []Job{}, Lanes: []LaneControl{}}
		if d.Jobs != nil {
			for _, snapshot := range d.Jobs.Snapshot() {
				if snapshot.Name == telemetry.HeartbeatJobName {
					continue
				}
				job := observableJob(snapshot)
				if redactErrors && job.Error != "" {
					job.Error = snapshot.ErrorSummary
					if job.Error == "" {
						job.Error = "background job failed; inspect with the Docbank CLI for details"
					}
				}
				list.Items = append(list.Items, job)
			}
		}
		slices.SortFunc(list.Items, func(a, b Job) int {
			return strings.Compare(a.Name, b.Name)
		})
		writeJSON(w, http.StatusOK, list)
	})
	unavailable := func(page bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if d.Status != nil {
				if failed, code, detail := d.Status(); failed {
					if code == "" {
						code = "vault_upgrade_failed"
					}
					auth, _ := r.Context().Value(authenticationContextKey{}).(string)
					if auth != "master" || detail == "" {
						detail = "vault startup failed; inspect daemon logs or /api/v1/jobs for details"
					}
					writeError(w, NewError(http.StatusServiceUnavailable, code, detail))
					return
				}
			}
			w.Header().Set("Retry-After", "2")
			if page {
				w.Header().Set("Docbank-Upgrading", "true")
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, upgradingPage)
				return
			}
			writeError(w, NewError(http.StatusServiceUnavailable, ProblemVaultUpgrading,
				"vault database schema upgrade is running in the background; check /api/v1/jobs and retry once ready"))
		}
	}
	mux.HandleFunc("/", unavailable(false))
	if d.Cfg.Web.Enabled {
		handleWebPages(mux, unavailable(true))
	}

	var h http.Handler = mux
	h = authMiddleware(h, d.Cfg.Server.APIKey, s.webSessions, s.masterOwner)
	h = webHostMiddleware(h, s.webSessions.login)
	h = loopbackMiddleware(h)
	h = timeoutMiddleware(h)
	h = webBasePathMiddleware(h, d.Cfg.Web.BasePath)
	h = hostMiddleware(h, d.Cfg.Server, d.WebURL, s.webSessions.login.signInHosts())
	s.requestLog = newRequestLogger(d.Logger)
	h = recoverMiddleware(h, d.Logger)
	h = logMiddleware(h, s.requestLog)
	h = trackMiddleware(h, d.Tracker)
	s.handler = h
	return s
}
