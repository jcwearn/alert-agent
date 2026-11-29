// Package controller is the long-running half of alert-agent: it receives
// Alertmanager webhooks, records incidents, queues agent runs, serves the
// runner API and the UI, and (in later phases) hosts the MCP tools that are
// the agent's only write path.
package controller

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/jcwearn/alert-agent/internal/alertmanager"
	"github.com/jcwearn/alert-agent/internal/store"
	"github.com/jcwearn/alert-agent/internal/ui"
)

// Store is what the controller needs from persistence.
type Store interface {
	Ping(ctx context.Context) error
	RecordWebhook(ctx context.Context, raw []byte, p alertmanager.Payload) (store.RecordResult, error)
	ListIncidents(ctx context.Context, limit int) ([]store.Incident, error)
	ListIncidentPage(ctx context.Context, f store.IncidentFilter, before, after *store.Cursor, limit int) (store.IncidentListPage, error)
	IncidentFacets(ctx context.Context) (namespaces, severities []string, err error)
	GetIncident(ctx context.Context, id int64) (store.Incident, []store.IncidentAlert, error)
	EnqueueRun(ctx context.Context, incidentID int64, hold time.Duration) (int64, bool, error)
	RunIncidents(ctx context.Context, runID int64) ([]int64, error)
	LeftoverIncidents(ctx context.Context, runID int64) ([]int64, error)
	RunByTokenHash(ctx context.Context, hash []byte) (store.Run, error)
	AppendRunEvents(ctx context.Context, runID int64, events []store.RunEvent) error
	FinishRun(ctx context.Context, runID int64, res store.RunResult) (bool, error)
	GetRun(ctx context.Context, id int64) (store.Run, error)
	ListRuns(ctx context.Context, incidentID int64) ([]store.Run, error)
	RunEvents(ctx context.Context, runID int64) ([]store.RunEvent, error)

	StartAction(ctx context.Context, runID, incidentID int64, tool string, input json.RawMessage) (int64, error)
	FinishAction(ctx context.Context, id int64, status, result string) error
	CountActions(ctx context.Context, runID int64, tool string) (int, error)
	InsertPullRequest(ctx context.Context, p store.PullRequest) (int64, error)
	PullRequestForIncident(ctx context.Context, incidentID int64) (store.PullRequest, error)
	OpenPullRequests(ctx context.Context) ([]store.PullRequest, error)
	UpdatePullRequest(ctx context.Context, id int64, st store.PRStatus) error
	MarkPullRequestNotified(ctx context.Context, id int64) (bool, error)
	SaveRunSession(ctx context.Context, runID int64, gz []byte, size int) error

	RecordAction(ctx context.Context, a store.ActionStart) (int64, error)
	IncidentActions(ctx context.Context, incidentID int64) ([]store.Action, error)
	MergeIncident(ctx context.Context, childID, intoID int64, mergedBy, reason string) (int64, error)
	UnmergeIncident(ctx context.Context, id int64) (int64, error)
	LinkIncidents(ctx context.Context, x, y int64, reason, actor string, runID int64) (bool, error)
	UnlinkIncidents(ctx context.Context, x, y int64) (bool, error)
	IncidentLinks(ctx context.Context, id int64) ([]store.Link, error)
	IncidentChildren(ctx context.Context, id int64) ([]store.Incident, error)
	RecentIncidents(ctx context.Context, since time.Time, limit int) ([]store.RecentIncident, error)

	GetPullRequest(ctx context.Context, id int64) (store.PullRequest, error)
	UpdatePullRequestHead(ctx context.Context, id int64, fromSHA, headSHA string, files []string) (bool, error)
	SetPullRequestTitle(ctx context.Context, id int64, title string) error
	EnqueueChat(ctx context.Context, m store.ChatMessage, lim store.ChatLimits) (store.ChatEnqueue, error)
	ChatMessages(ctx context.Context, threadID int64) ([]store.ChatMessage, error)
	TurnMessages(ctx context.Context, runID int64) ([]store.ChatMessage, error)
	FinishChatTurn(ctx context.Context, runID int64, answered bool, reply string) (store.ChatMessage, bool, error)
	LatestSession(ctx context.Context, sessionID string, beforeRunID int64) ([]byte, error)
	ActiveChatRun(ctx context.Context, threadID int64) (store.Run, bool, error)
	RunEventsAfter(ctx context.Context, runID int64, seq int) ([]store.RunEvent, error)
	AdvanceCommentsSince(ctx context.Context, prID int64, t time.Time) error
	MarkChatReacted(ctx context.Context, id int64) error
	SetChatMessageURL(ctx context.Context, id int64, url string) error

	GetThread(ctx context.Context, id int64) (store.Thread, error)
	IncidentThread(ctx context.Context, incidentID int64, create bool) (store.Thread, bool, error)
	CreateGeneralThread(ctx context.Context) (store.Thread, error)
	RecentThreads(ctx context.Context, limit int) ([]store.Thread, error)
	HasStoredSession(ctx context.Context, sessionID string, beforeRunID int64) (bool, error)

	StartClusterAction(ctx context.Context, a store.ClusterAction, g store.Guardrails) (int64, string, error)
	PriorClusterActions(ctx context.Context, namespace, alertname string, since time.Time) ([]store.PriorAction, error)
	RequestApproval(ctx context.Context, p store.Approval) (int64, []int64, error)
	DecideApproval(ctx context.Context, id int64, approve bool, by string) (store.Approval, error)
	SetApprovalAction(ctx context.Context, id, actionID int64) error
	ExpireApprovals(ctx context.Context) ([]store.Approval, error)
	PendingApprovals(ctx context.Context) ([]store.Approval, error)
	IncidentApprovals(ctx context.Context, incidentID int64) ([]store.Approval, error)
	ActionsPause(ctx context.Context) (store.Pause, error)
	SetActionsPaused(ctx context.Context, paused bool, by string) (bool, error)

	DeferRun(ctx context.Context, runID int64, until time.Time) (int64, bool, error)
	QueueDepth(ctx context.Context) (map[string]int, time.Duration, error)
	GetClaudeBlock(ctx context.Context) (store.ClaudeBlock, bool, error)
	SetClaudeBlock(ctx context.Context, reason string, until time.Time) (bool, error)
	ClearClaudeBlock(ctx context.Context) (bool, error)
}

// Options configure the agent side of the controller.
type Options struct {
	// AgentEnabled queues a run for every new incident. Off, the controller
	// still records incidents but never starts the agent.
	AgentEnabled bool
	// PublicURL is the UI's address, for links in notifications.
	PublicURL string
	// MaxTurns caps each run's agent loop.
	MaxTurns int
	// RunHold is how long a new incident's run waits before it can start;
	// incidents opening in the same namespace meanwhile join that run.
	RunHold time.Duration
	// RecentWindow is how far back a run's context lists other incidents,
	// and how old a resolved incident may be to take a merge.
	RecentWindow time.Duration
	// ChatMaxPerThreadHour caps the chat turns one conversation can start in
	// an hour.
	ChatMaxPerThreadHour int
	// ChatMaxPerHour caps the chat turns all PRs together start in an hour.
	// Chat turns do not count against the alert runs' RUN_MAX_PER_HOUR.
	ChatMaxPerHour int
	// ListPageSize is how many incident families the home page shows; 0 is
	// the default (50).
	ListPageSize int
	// RunbookURL is linked from notices that need a person to act.
	RunbookURL string
	// UIAuthHeader names the header the authenticating proxy in front of
	// the UI sets to the signed-in user (e.g. X-Auth-Email). Empty turns UI
	// authentication off, which only local development should do.
	UIAuthHeader string
	// UIAllowedUsers are the users the UI admits, matched case-insensitively.
	UIAllowedUsers []string
	// UILocked refuses every UI request but the health checks: UI
	// authentication is not configured, and an open UI was not asked for.
	// The webhook and the runner API carry on, so a deployment that has not
	// caught up with its config still triages alerts.
	UILocked bool
	// WebhookToken, when set, is the bearer token Alertmanager must send.
	WebhookToken string
}

// Waker is told when there may be work for the dispatcher.
type Waker interface{ Wake() }

// maxWebhookBody bounds one delivery. Alertmanager sends every alert in the
// group, so a namespace-wide outage is the large case; this is generous.
const maxWebhookBody = 4 << 20

// Server holds the controller's HTTP surfaces.
type Server struct {
	store    Store
	opts     Options
	metrics  *metrics
	now      func() time.Time
	waker    Waker
	notifier Notifier
	prs      *PRs
	reviewer Reviewer
	comments *Comments
	actions  *Actions

	blockNotify []BlockNotifier
}

// New returns a Server backed by st. waker and notifier may be nil.
func New(st Store, opts Options, waker Waker, notifier Notifier) *Server {
	m := newMetrics()
	m.registry.MustRegister(newStateCollector(st))
	return &Server{store: st, opts: opts, metrics: m, now: time.Now, waker: waker, notifier: notifier}
}

// EnablePRs turns on the PR path: propose_pr for runners, the PR poller,
// and review notifications through reviewer (which may be nil).
func (s *Server) EnablePRs(p *PRs, reviewer Reviewer) {
	s.prs, s.reviewer = p, reviewer
}

func (s *Server) incidentURL(id int64) string {
	return strings.TrimRight(s.opts.PublicURL, "/") + "/incidents/" + strconv.FormatInt(id, 10)
}

// UIHandler serves the UI, health checks and metrics. It is the port the
// gateway and Prometheus reach.
func (s *Server) UIHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /readyz", s.readyz)
	// Also on the metrics port. Kept here so a deployment still scraping
	// this port keeps its metrics (and AlertAgentDown stays quiet) across an
	// image bump; behind the gateway's sign-in it is no more exposed than
	// the UI.
	mux.Handle("GET /metrics", s.metricsHandler())
	mux.HandleFunc("GET /{$}", s.incidentList)
	mux.HandleFunc("GET /incidents/{id}", s.incidentDetail)
	mux.HandleFunc("GET /runs/{id}", s.runDetail)
	mux.HandleFunc("POST /incidents/{id}/merge", s.uiMerge)
	mux.HandleFunc("POST /incidents/{id}/unmerge", s.uiUnmerge)
	mux.HandleFunc("POST /incidents/{id}/link", s.uiLink)
	mux.HandleFunc("POST /incidents/{id}/unlink", s.uiUnlink)
	mux.HandleFunc("POST /approvals/{id}/approve", s.uiApprove)
	mux.HandleFunc("POST /approvals/{id}/reject", s.uiReject)
	mux.HandleFunc("POST /actions/pause", s.uiPause)
	mux.HandleFunc("POST /actions/resume", s.uiResume)
	mux.HandleFunc("GET /runs/{id}/stream", s.runStream)
	mux.Handle("GET /static/", ui.StaticHandler())
	mux.Handle("GET /favicon.ico", ui.FaviconHandler())
	mux.HandleFunc("GET /api/chat/threads", s.apiThreads)
	mux.HandleFunc("POST /api/chat/threads", s.apiCreateThread)
	mux.HandleFunc("GET /api/chat/threads/{id}", s.apiThread)
	mux.HandleFunc("POST /api/chat/threads/{id}/messages", s.apiPostMessage)
	// Sign-in happens at the proxy, so the browser carries the session: a
	// form post from another site in the same browser must not be able to
	// merge incidents.
	return securityHeaders(s.uiAuth(http.NewCrossOriginProtection().Handler(mux)))
}

// MetricsHandler serves /metrics on a port of its own, so Prometheus needs
// no way into the UI port, which admits the authenticating proxy alone.
func (s *Server) MetricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", s.metricsHandler())
	return mux
}

func (s *Server) metricsHandler() http.Handler {
	return promhttp.HandlerFor(s.metrics.registry, promhttp.HandlerOpts{})
}

// contentSecurityPolicy keeps every page to this origin. The agent's
// Markdown is rendered without raw HTML, but an image in it would still load
// from wherever its URL points, with data in the URL, the moment the page
// opened. Styles may be inline: the layout carries its own <style>.
const contentSecurityPolicy = "default-src 'self'; img-src 'self' data:; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// uiAuth admits only allowlisted users, as named by the proxy's header. The
// NetworkPolicy lets only the proxy reach this port, and the proxy
// overwrites the header, so a client cannot supply its own. Health checks
// come from the kubelet, not through the proxy, and stay open, as does
// /metrics (see UIHandler). Every change
// is logged with who made it.
func (s *Server) uiAuth(next http.Handler) http.Handler {
	if s.opts.UIAuthHeader == "" && !s.opts.UILocked {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		if s.opts.UILocked {
			http.Error(w, "The UI is locked: UI authentication is not configured. Set UI_AUTH_HEADER and UI_ALLOWED_USERS "+
				"(or UI_INSECURE_NO_AUTH=true to leave it open) on the controller.", http.StatusServiceUnavailable)
			return
		}
		user := strings.TrimSpace(r.Header.Get(s.opts.UIAuthHeader))
		if user == "" || !slices.ContainsFunc(s.opts.UIAllowedUsers, func(u string) bool { return strings.EqualFold(u, user) }) {
			slog.Warn("ui request refused", "user", user, "method", r.Method, "path", r.URL.Path)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			slog.Info("ui change", "user", user, "method", r.Method, "path", r.URL.Path)
		}
		next.ServeHTTP(w, r)
	})
}

// WebhookHandler serves the Alertmanager receiver. It is a separate port so
// the NetworkPolicy can admit Alertmanager to it and nothing else.
func (s *Server) WebhookHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhook/alertmanager", s.alertmanagerWebhook)
	return mux
}

// readyz checks the database: an outage there takes the pod out of the
// Service, but liveness stays green so it is not restarted for it.
func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	_, _ = io.WriteString(w, "ok\n")
}

func (s *Server) alertmanagerWebhook(w http.ResponseWriter, r *http.Request) {
	if s.opts.WebhookToken != "" {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(token), []byte(s.opts.WebhookToken)) != 1 {
			s.metrics.webhooks.WithLabelValues("unauthorized").Inc()
			slog.Warn("rejected webhook: bad or missing bearer token", "remote", r.RemoteAddr)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBody))
	if err != nil {
		s.metrics.webhooks.WithLabelValues("bad_request").Inc()
		http.Error(w, "body too large or unreadable", http.StatusRequestEntityTooLarge)
		return
	}
	p, err := alertmanager.Parse(raw)
	if err != nil {
		s.metrics.webhooks.WithLabelValues("bad_request").Inc()
		slog.Warn("rejected webhook", "err", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	res, err := s.store.RecordWebhook(r.Context(), raw, p)
	if err != nil {
		// 5xx makes Alertmanager retry the delivery, which is what we want:
		// a dropped webhook is a dropped incident.
		s.metrics.webhooks.WithLabelValues("error").Inc()
		slog.Error("recording webhook", "group", p.GroupKey, "err", err)
		http.Error(w, "could not record delivery", http.StatusInternalServerError)
		return
	}

	s.metrics.webhooks.WithLabelValues("ok").Inc()
	if res.Created {
		s.metrics.incidents.WithLabelValues("opened").Inc()
		if p.Status == alertmanager.StatusFiring && s.opts.AgentEnabled {
			s.enqueue(r.Context(), res.IncidentID, s.opts.RunHold)
		}
	}
	if res.Resolved {
		s.metrics.incidents.WithLabelValues("resolved").Inc()
	}
	slog.Info("webhook recorded",
		"status", p.Status, "alertname", p.Label("alertname"), "namespace", p.Label("namespace"),
		"alerts", len(p.Alerts), "incident", res.IncidentID, "created", res.Created, "resolved", res.Resolved)
	w.WriteHeader(http.StatusNoContent)
}

// enqueue queues a diagnosis, held for hold so a burst in one namespace
// becomes one run. A failure here is logged, not returned: the incident is
// recorded, and Alertmanager retrying the delivery would only fold into the
// same incident without queueing anything.
func (s *Server) enqueue(ctx context.Context, incidentID int64, hold time.Duration) {
	runID, batched, err := s.store.EnqueueRun(ctx, incidentID, hold)
	if err != nil {
		slog.Error("queueing run", "incident", incidentID, "err", err)
		return
	}
	if batched {
		slog.Info("incident joined a held run", "run", runID, "incident", incidentID)
		return
	}
	s.metrics.runs.WithLabelValues(store.RunQueued).Inc()
	slog.Info("run queued", "run", runID, "incident", incidentID, "hold", hold)
	if s.waker != nil {
		s.waker.Wake()
		if hold > 0 {
			time.AfterFunc(hold+time.Second, s.waker.Wake)
		}
	}
}

func (s *Server) incidentList(w http.ResponseWriter, r *http.Request) {
	q := parseListQuery(r.URL.Query(), s.now())
	size := s.opts.ListPageSize
	if size <= 0 {
		size = defaultListPageSize
	}
	page, err := s.store.ListIncidentPage(r.Context(), q.filter, q.before, q.after, size)
	if err != nil {
		slog.Error("listing incidents", "err", err)
		http.Error(w, "could not load incidents", http.StatusInternalServerError)
		return
	}
	view := ui.IncidentListView{Rows: ui.GroupIncidents(page.Incidents), Query: q.form, Problems: q.problems,
		Paged: q.before != nil || q.after != nil}
	if page.Newer != nil {
		view.Newer = page.Newer.String()
	}
	if page.Older != nil {
		view.Older = page.Older.String()
	}
	if view.Namespaces, view.Severities, err = s.store.IncidentFacets(r.Context()); err != nil {
		slog.Error("listing incident facets", "err", err)
	}
	var awaiting []store.PullRequest
	if s.prs != nil {
		if awaiting, err = s.store.OpenPullRequests(r.Context()); err != nil {
			slog.Error("listing open PRs", "err", err)
		}
	}
	var approvals []store.Approval
	if s.actions != nil {
		if approvals, err = s.store.PendingApprovals(r.Context()); err != nil {
			slog.Error("listing approvals", "err", err)
		}
	}
	s.render(w, r, ui.IncidentList(view, awaiting, approvals, s.now()))
}

func (s *Server) incidentDetail(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	in, alerts, err := s.store.GetIncident(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		slog.Error("loading incident", "id", id, "err", err)
		http.Error(w, "could not load incident", http.StatusInternalServerError)
		return
	}
	page := ui.IncidentPage{
		Incident: in, Alerts: alerts,
		Notice: r.URL.Query().Get("msg"), Problem: r.URL.Query().Get("error"), Now: s.now(),
	}
	if page.Runs, err = s.store.ListRuns(ctx, id); err != nil {
		slog.Error("loading runs", "incident", id, "err", err)
		http.Error(w, "could not load runs", http.StatusInternalServerError)
		return
	}
	if p, err := s.store.PullRequestForIncident(ctx, id); err == nil {
		page.PR = &p
	} else if !errors.Is(err, store.ErrNotFound) {
		slog.Error("loading PR", "incident", id, "err", err)
	}
	if in.ParentID != nil {
		if parent, _, err := s.store.GetIncident(ctx, *in.ParentID); err == nil {
			page.Parent = &parent
		}
	}
	// The rest decorates the page; a failure is logged and the page still renders.
	if page.Children, err = s.store.IncidentChildren(ctx, id); err != nil {
		slog.Error("loading merged incidents", "incident", id, "err", err)
	}
	if page.Links, err = s.store.IncidentLinks(ctx, id); err != nil {
		slog.Error("loading links", "incident", id, "err", err)
	}
	if page.Actions, err = s.store.IncidentActions(ctx, id); err != nil {
		slog.Error("loading audit trail", "incident", id, "err", err)
	}
	if s.actions != nil {
		if page.Approvals, err = s.store.IncidentApprovals(ctx, id); err != nil {
			slog.Error("loading approvals", "incident", id, "err", err)
		}
	}
	if recent, err := s.store.ListIncidents(ctx, 200); err == nil {
		page.Candidates = ui.MergeCandidates(in, recent, s.now())
	} else {
		slog.Error("loading merge candidates", "incident", id, "err", err)
	}
	s.render(w, r, ui.IncidentDetail(page))
}

func (s *Server) runDetail(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	run, err := s.store.GetRun(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		slog.Error("loading run", "id", id, "err", err)
		http.Error(w, "could not load run", http.StatusInternalServerError)
		return
	}
	// A general conversation's turn has no incident.
	var in store.Incident
	if run.IncidentID != 0 {
		if in, _, err = s.store.GetIncident(r.Context(), run.IncidentID); err != nil {
			slog.Error("loading run incident", "id", id, "err", err)
			http.Error(w, "could not load incident", http.StatusInternalServerError)
			return
		}
	}
	events, err := s.store.RunEvents(r.Context(), id)
	if err != nil {
		slog.Error("loading run events", "id", id, "err", err)
		http.Error(w, "could not load transcript", http.StatusInternalServerError)
		return
	}
	covers, err := s.store.RunIncidents(r.Context(), id)
	if err != nil {
		slog.Error("loading run incidents", "id", id, "err", err)
	}
	s.render(w, r, ui.RunDetail(in, run, covers, ui.Transcript(events)))
}

// render writes a page. With actions on, every page learns the pause
// switch's state, so the layout can show it.
func (s *Server) render(w http.ResponseWriter, r *http.Request, c templ.Component) {
	ctx := r.Context()
	if s.actions != nil {
		st := ui.ActionState{Enabled: true, Path: r.URL.Path}
		if p, err := s.store.ActionsPause(ctx); err != nil {
			slog.Error("reading the pause switch", "err", err)
		} else {
			st.Paused, st.At = p.Paused, p.At
		}
		ctx = ui.WithActionState(ctx, st)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := c.Render(ctx, w); err != nil {
		slog.Error("render", "path", r.URL.Path, "err", err)
	}
}

// Run serves all four handlers until ctx is cancelled, then drains
// in-flight requests for up to ten seconds.
//
// Reads are bounded so a slow client cannot hold a connection open
// indefinitely; the runner port's limit allows for a 32 MB event batch.
// There is no write timeout: the UI streams run transcripts.
func (s *Server) Run(ctx context.Context, uiAddr, webhookAddr, runnerAddr, metricsAddr string) error {
	server := func(addr string, h http.Handler, read time.Duration) *http.Server {
		return &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: read,
			IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
	}
	servers := []*http.Server{
		server(uiAddr, s.UIHandler(), 30*time.Second),
		server(webhookAddr, s.WebhookHandler(), 30*time.Second),
		server(runnerAddr, s.RunnerHandler(), 2*time.Minute),
		server(metricsAddr, s.MetricsHandler(), 30*time.Second),
	}

	if s.actions != nil {
		go s.expireApprovals(ctx)
	}
	if s.prs != nil {
		go s.pollPRs(ctx)
		if s.comments != nil {
			go s.pollComments(ctx)
		}
	}

	errCh := make(chan error, len(servers))
	for _, srv := range servers {
		go func() {
			slog.Info("listening", "addr", srv.Addr)
			errCh <- srv.ListenAndServe()
		}()
	}

	var runErr error
	select {
	case runErr = <-errCh:
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(shutdownCtx); err != nil && runErr == nil {
			runErr = err
		}
	}
	if errors.Is(runErr, http.ErrServerClosed) {
		return nil
	}
	return runErr
}
