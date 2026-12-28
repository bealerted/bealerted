package service

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/cluster"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/mcp"
	"github.com/bealerted/bealerted/internal/web"
)

// program is the name of bealerted for its accounts.
const program = "bealerted"

var healthPaths = []string{"/-/healthy", "/-/ready", "/health"}

// Handler returns the web interface and the HTTP API. The rules and alerts have the format of Prometheus, and
// the received alerts the one of Alertmanager.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/rules", s.rules)
	mux.HandleFunc("GET /api/v1/alerts", s.alerts)
	s.alertmanagerAPI(mux)
	s.webInterface(mux)
	s.ownAPI(mux)
	mux.Handle("GET /metrics", s.feature(config.Metrics, http.StatusNotFound, s.metrics()))
	for _, path := range healthPaths {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "OK\n") })
	}
	reload := s.feature(config.HTTPReload, http.StatusForbidden, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := s.Reload(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.record(r, audit.Event{Action: "configuration reloaded"})
		_, _ = io.WriteString(w, "OK\n")
	}))
	mux.Handle("POST /-/reload", reload)
	// The browser only sends the session under /api.
	mux.Handle("POST /api/ui/v1/reload", s.feature(config.WebInterface, http.StatusNotFound, reload))
	// Web pages of other sites must not reload the configuration.
	origins := http.NewCrossOriginProtection()
	if s.accounts != nil {
		origins.AddInsecureBypassPattern("POST " + accounts.Callback(program)) // What it sends is signed.
	}
	return s.options.Web.Handler(s.checkHost(origins.Handler(s.identified(mux))), s.open)
}

// identified adds to each request who sends it, and only lets the editors change something.
func (s *Service) identified(next http.Handler) http.Handler {
	if s.accounts != nil {
		next = accounts.EditorsOnly(next)
	}
	// An assistant sends each question with POST: its tools go through the check above.
	with := http.NewServeMux()
	with.Handle("/", next)
	with.Handle(mcp.Path, s.assistants(next))
	next = with
	if s.accounts == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, accounts.With(r, accounts.Identity{Editor: true}))
		})
	}
	return s.accounts.Handler(next, s.open, func(*http.Request) bool { return false })
}

// by adds the account that sends a request to a log.
func (s *Service) by(r *http.Request) *slog.Logger {
	if name := accounts.From(r).Name; name != "" {
		return s.log.With("account", logText(name))
	}
	return s.log
}

// checkHost refuses the requests for a name that is not in allowed_hosts, if there are some.
func (s *Service) checkHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.open(r) && !s.knownHost(r.Host) {
			web.RefuseHost(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Service) knownHost(address string) bool {
	s.mu.Lock()
	c, set := s.config, s.channels
	s.mu.Unlock()
	if c == nil {
		return true
	}
	external, _ := url.Parse(c.External.URL) // It is already checked.
	others := append([]*url.URL{external}, s.options.Peers...)
	if set != nil {
		others = append(others, set.ExternalURL())
	}
	return web.KnownHost(address, c.Settings.AllowedHosts, others...)
}

// feature answers with an error while the configuration disables a feature.
func (s *Service) feature(f config.Feature, status int, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.enabled(f) {
			http.Error(w, "the feature "+string(f)+" is disabled in the configuration", status)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// open tells which requests need no password: the health checks, which say nothing else, and
// the other instances of the cluster, which give their token.
func (s *Service) open(r *http.Request) bool {
	return slices.Contains(healthPaths, r.URL.Path) || r.URL.Path == cluster.Path && s.options.PeerToken != ""
}

type apiGroup struct {
	Name           string    `json:"name"`
	File           string    `json:"file"`
	Datasource     string    `json:"datasource"`
	Interval       float64   `json:"interval"`
	Limit          int       `json:"limit"`
	EvaluationTime float64   `json:"evaluationTime"`
	LastEvaluation time.Time `json:"lastEvaluation"`
	Rules          []any     `json:"rules"`
}

type apiRule struct {
	Name           string            `json:"name"`
	Query          string            `json:"query"`
	Labels         map[string]string `json:"labels"`
	Health         string            `json:"health"`
	LastError      string            `json:"lastError,omitempty"`
	EvaluationTime float64           `json:"evaluationTime"`
	LastEvaluation time.Time         `json:"lastEvaluation"`
	Type           string            `json:"type"`
	// MissingData has the selectors that no longer find any series.
	MissingData []string `json:"missingData,omitempty"`
}

type apiAlertingRule struct {
	apiRule
	State         string            `json:"state"`
	Duration      float64           `json:"duration"`
	KeepFiringFor float64           `json:"keepFiringFor"`
	Annotations   map[string]string `json:"annotations"`
	Alerts        []apiAlert        `json:"alerts"`
}

type apiAlert struct {
	Labels          map[string]string `json:"labels"`
	Annotations     map[string]string `json:"annotations"`
	State           string            `json:"state"`
	ActiveAt        time.Time         `json:"activeAt"`
	KeepFiringSince time.Time         `json:"keepFiringSince,omitzero"`
	Value           string            `json:"value"`
}

func newAPIAlerts(alerts []evaluation.Alert) []apiAlert {
	list := make([]apiAlert, len(alerts))
	for i, a := range alerts {
		list[i] = apiAlert{
			Labels: a.Labels, Annotations: a.Annotations, State: string(a.State), ActiveAt: a.ActiveAt,
			KeepFiringSince: a.KeepFiringSince, Value: strconv.FormatFloat(a.Value, 'e', -1, 64),
		}
	}
	return list
}

func (s *Service) alerts(w http.ResponseWriter, _ *http.Request) {
	list := []apiAlert{}
	for _, group := range s.status().Groups {
		for _, rule := range group.Rules {
			list = append(list, newAPIAlerts(rule.Alerts)...)
		}
	}
	reply(w, map[string]any{"alerts": list})
}

func (s *Service) rules(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	for _, name := range []string{"match[]", "group_limit", "group_next_token"} {
		if query.Has(name) {
			badRequest(w, fmt.Sprintf("the parameter %s is not supported", name))
			return
		}
	}
	kind := query.Get("type")
	if kind != "" && kind != "alert" && kind != "record" {
		badRequest(w, fmt.Sprintf("invalid type %q, want alert or record", kind))
		return
	}
	excludeAlerts := false
	if text := query.Get("exclude_alerts"); text != "" {
		var err error
		if excludeAlerts, err = strconv.ParseBool(text); err != nil {
			badRequest(w, "invalid exclude_alerts, want true or false")
			return
		}
	}
	selected := func(name, value string) bool {
		return !query.Has(name) || slices.Contains(query[name], value)
	}

	groups := []apiGroup{}
	for _, g := range s.ruleStatus(excludeAlerts).Groups {
		if !selected("rule_group[]", g.Config.Name) || !selected("file[]", g.File) {
			continue
		}
		group := apiGroup{
			Name: g.Config.Name, File: g.File, Datasource: g.Config.Datasource, Interval: g.Interval.Seconds(),
			EvaluationTime: g.Duration.Seconds(), LastEvaluation: g.LastEvaluation,
		}
		if g.Config.Limit != nil {
			group.Limit = *g.Config.Limit
		}
		for _, rule := range g.Rules {
			alerting := rule.Config.Alert != ""
			if !selected("rule_name[]", rule.Config.Name()) || kind == "alert" && !alerting || kind == "record" && alerting {
				continue
			}
			group.Rules = append(group.Rules, newAPIRule(rule, alerting, excludeAlerts))
		}
		if len(group.Rules) > 0 {
			groups = append(groups, group)
		}
	}
	reply(w, map[string]any{"groups": groups})
}

func newAPIRule(rule evaluation.RuleStatus, alerting, excludeAlerts bool) any {
	common := apiRule{
		Name: rule.Config.Name(), Query: rule.Config.Expr, Labels: rule.Labels, Health: "ok", LastError: rule.LastError,
		EvaluationTime: rule.Duration.Seconds(), LastEvaluation: rule.LastEvaluation, Type: "recording", MissingData: rule.MissingData,
	}
	switch {
	case rule.LastEvaluation.IsZero():
		common.Health = "unknown"
	case rule.LastError != "":
		common.Health = "err"
	}
	if !alerting {
		return common
	}
	common.Type = "alerting"
	state := "inactive"
	if rule.Firing > 0 {
		state = string(evaluation.Firing)
	} else if rule.Pending > 0 {
		state = string(evaluation.Pending)
	}
	annotations := rule.Config.Annotations
	if annotations == nil {
		annotations = map[string]string{}
	}
	result := apiAlertingRule{
		apiRule: common, State: state, Duration: rule.Config.For.Seconds(), KeepFiringFor: rule.Config.KeepFiringFor.Seconds(),
		Annotations: annotations, Alerts: []apiAlert{},
	}
	if !excludeAlerts {
		result.Alerts = newAPIAlerts(rule.Alerts)
	}
	return result
}

func reply(w http.ResponseWriter, data any) {
	write(w, http.StatusOK, map[string]any{"status": "success", "data": data})
}

func badRequest(w http.ResponseWriter, message string) {
	write(w, http.StatusBadRequest, map[string]any{"status": "error", "errorType": "bad_data", "error": message})
}

func write(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) // The client may be gone.
}
