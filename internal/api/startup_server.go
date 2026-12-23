package api

import (
	"html"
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

// upgradingPage stands in for the web application during an upgrade. Its
// colors match the application's default theme.
const upgradingPage = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <meta name="color-scheme" content="light dark">
  <title>Docbank</title>
  <style>
    body { margin: 0; padding: 20vh 24px; text-align: center; font-family: system-ui, sans-serif;
      line-height: 1.45; background: #f0f0ee; color: #17191c; }
    h1 { margin: 0 0 8px; font-size: 1.5rem; }
    p { margin: 0; color: #42454c; }
    @media (prefers-color-scheme: dark) {
      body { background: #0c0d10; color: #f2f2f4; }
      p { color: #b2b7c4; }
    }
  </style>
</head>
<body>
  <h1>Upgrading your vault</h1>
  <p>Docbank opens here when it's done.</p>
  <script src="{{reload}}"></script>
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
	Shutdown        func()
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
// Web application addresses answer with a page that reloads itself until then.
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
	unavailable := func(w http.ResponseWriter, r *http.Request) {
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
		writeError(w, NewError(http.StatusServiceUnavailable, ProblemVaultUpgrading,
			"vault database schema upgrade is running in the background; check /api/v1/jobs and retry once ready"))
	}
	mux.HandleFunc("/", unavailable)
	if d.Cfg.Web.Enabled {
		loginOrigin := ""
		if s.webSessions.login != nil {
			loginOrigin = s.webSessions.login.origin
		}
		page := strings.Replace(upgradingPage, "{{reload}}",
			html.EscapeString(d.Cfg.Web.BasePath+upgradeReloadPath), 1)
		handleWebPages(mux, func(w http.ResponseWriter, r *http.Request) {
			if d.Status != nil {
				if failed, _, _ := d.Status(); failed {
					unavailable(w, r)
					return
				}
			}
			setWebHeaders(w, "'self'", d.WebURL, loginOrigin)
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, page)
		})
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
