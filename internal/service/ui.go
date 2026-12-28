package service

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/channels"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/delivery"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/ui"
	"github.com/bealerted/bealerted/internal/web"
	"github.com/bealerted/bealerted/internal/webconfig"
)

func (s *Service) webInterface(mux *http.ServeMux) {
	handle := func(pattern string, next http.Handler, others ...config.Feature) {
		for _, f := range others {
			next = s.feature(f, http.StatusNotFound, next)
		}
		mux.Handle(pattern, s.feature(config.WebInterface, http.StatusNotFound, next))
	}
	handle("GET /{$}", web.Redirect(ui.Path))
	handle("GET /ba-ui", web.Redirect(ui.Path))
	handle("GET "+ui.Path, ui.Handler())
	handle("GET /api/ui/v1/status", http.HandlerFunc(s.uiStatus))
	handle("GET /api/ui/v1/navigation", http.HandlerFunc(s.uiNavigation))
	handle("GET /api/ui/v1/datasources", http.HandlerFunc(s.uiSources))
	handle("GET /api/ui/v1/home", http.HandlerFunc(s.uiHome), config.HomePage)
	handle("GET /api/ui/v1/history", http.HandlerFunc(s.uiPastAlerts))
	handle("GET /api/ui/v1/digests", http.HandlerFunc(s.uiDigests), config.Digests)
	handle("GET /api/ui/v1/digests/preview", http.HandlerFunc(s.uiDigestPreview), config.Digests)
	handle("POST /api/ui/v1/digests/send", http.HandlerFunc(s.sendDigest), config.Digests)
	handle("POST /api/ui/v1/digests/test", s.feature(config.ReceiverTests, http.StatusNotFound, http.HandlerFunc(s.testDigest)), config.Digests)
	handle("POST /api/ui/v1/receivers/test", http.HandlerFunc(s.testReceiver), config.ReceiverTests)
}

// uiNavigation gives the links to the other programs, as each of them does for its own page.
func (s *Service) uiNavigation(w http.ResponseWriter, _ *http.Request) {
	var section webconfig.Section
	s.mu.Lock()
	if s.config != nil {
		section = s.config.Settings.Section
	}
	s.mu.Unlock()
	write(w, http.StatusOK, section.Bar())
}

type uiChannel struct {
	Name           string `json:"name"`
	SendResolved   bool   `json:"sendResolved"`
	Sent           uint64 `json:"sent"`
	Failed         uint64 `json:"failed"`
	FailedRequests uint64 `json:"failedRequests"`
	// State is error if the last attempt failed, ok if it succeeded, or unused.
	State       string    `json:"state"`
	LastSent    time.Time `json:"lastSent,omitzero"`
	LastError   string    `json:"lastError"`
	LastErrorAt time.Time `json:"lastErrorAt,omitzero"`
	// Failures are the recent ones, the oldest first.
	Failures []channels.Failure `json:"failures"`
	// RecentlySent and RecentlyLost count the notifications that are kept.
	RecentlySent int `json:"recentlySent"`
	RecentlyLost int `json:"recentlyLost"`
	// Limit is null without a limit of messages.
	Limit *uiLimit `json:"limit"`
}

// uiLimit is the limit of messages of a channel. The durations are in seconds.
type uiLimit struct {
	Messages int     `json:"messages"`
	Within   float64 `json:"within"`
	Summary  float64 `json:"summary"`
	// Sent counts the messages in the period of the limit.
	Sent    int  `json:"sent"`
	Reached bool `json:"reached"`
	// Waiting counts the messages that a summary will replace, at SummaryAt or later.
	Waiting   int       `json:"waiting"`
	SummaryAt time.Time `json:"summaryAt,omitzero"`
}

type uiReceiver struct {
	Name string `json:"name"`
	// Fallback is the receiver to use when a channel fails, or is empty.
	Fallback string      `json:"fallback,omitempty"`
	Channels []uiChannel `json:"channels"`
}

type uiServer struct {
	Name           string `json:"name"`
	Sent           uint64 `json:"sent"`
	Refused        uint64 `json:"refused"`
	Dropped        uint64 `json:"dropped"`
	FailedRequests uint64 `json:"failedRequests"`
	Pending        int    `json:"pending"`
	// Failing tells that the last request failed.
	Failing bool `json:"failing"`
}

func newUIServers(list []delivery.Status) []uiServer {
	servers := make([]uiServer, len(list))
	for i, s := range list {
		servers[i] = uiServer{s.Name, s.Sent, s.Refused, s.Dropped, s.Failures, s.Pending, s.Failing}
	}
	return servers
}

// uiDiscovery is the state of the discovery of some servers.
type uiDiscovery struct {
	Name    string `json:"name,omitempty"`
	Servers int    `json:"servers"`
	Error   string `json:"error"`
}

type uiFile struct {
	Name    string    `json:"name"`
	Saved   bool      `json:"saved"`
	SavedAt time.Time `json:"savedAt,omitzero"`
}

type uiPeer struct {
	Address string `json:"address"`
	Running bool   `json:"running"`
}

type uiCluster struct {
	Ready    bool     `json:"ready"`
	Position int      `json:"position"`
	Peers    []uiPeer `json:"peers"`
}

func (s *Service) serverStatus() evaluation.Status {
	if s.engine == nil {
		return evaluation.Status{}
	}
	return s.engine.ServerStatus()
}

// uiStatus gives to the web interface what the other APIs do not have. It has names, and
// no address of a server or a channel, which may be a secret.
func (s *Service) uiStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	routing, set, failed, reloadedAt, disabled := s.routing, s.channels, s.reloadFailed, s.reloadedAt, s.config.Disabled()
	s.mu.Unlock()
	engine := s.serverStatus()
	answer := struct {
		Version string `json:"version"`
		// Rules and Notifications tell which parts of bealerted are used.
		Rules         bool `json:"rules"`
		Notifications bool `json:"notifications"`
		// Objectives tells whether there are some, and their page is enabled.
		Objectives       bool         `json:"objectives"`
		LogNotifications bool         `json:"logNotifications"`
		StartedAt        time.Time    `json:"startedAt"`
		ReloadedAt       time.Time    `json:"reloadedAt"`
		ReloadFailed     bool         `json:"reloadFailed"`
		Receivers        []uiReceiver `json:"receivers"`
		Alertmanagers    []uiServer   `json:"alertmanagers"`
		// Discoveries are those of the Alertmanagers.
		Discoveries []uiDiscovery `json:"discoveries"`
		// KubernetesRules has where the rules that are objects of Kubernetes are read.
		KubernetesRules []uiKubernetes `json:"kubernetesRules"`
		RemoteWrite     []uiServer     `json:"remoteWrite"`
		Storage         []uiFile       `json:"storage"`
		Cluster         *uiCluster     `json:"cluster"`
		// History is null if it is disabled.
		History *uiHistory `json:"history"`
		// NotifierHistory tells how the results of the notifications are kept, or is null.
		NotifierHistory *uiHistory `json:"notifierHistory"`
		// Audit tells how what people change is kept, or is null.
		Audit *uiHistory `json:"audit"`
		// Disabled has the features that the configuration disables.
		Disabled []config.Feature `json:"disabled"`
		// Session is who sends the request.
		Session accounts.Session `json:"session"`
	}{
		Session: accounts.SessionOf(r),
		Version: s.options.Version, Rules: s.engine != nil, Notifications: routing != nil, LogNotifications: s.options.LogNotifications,
		StartedAt: s.startedAt, ReloadedAt: reloadedAt, ReloadFailed: failed,
		Receivers: []uiReceiver{}, Alertmanagers: newUIServers(engine.Alertmanagers), RemoteWrite: newUIServers(engine.RemoteWrite), Storage: []uiFile{}, Disabled: append([]config.Feature{}, disabled...),
	}
	answer.Objectives = s.enabled(config.Objectives) && s.engine != nil && s.engine.HasObjectives()
	answer.KubernetesRules = newUIKubernetes(s.kubernetesSet().Status())
	answer.Discoveries = []uiDiscovery{}
	for _, name := range slices.Sorted(maps.Keys(engine.Discoveries)) {
		d := engine.Discoveries[name]
		answer.Discoveries = append(answer.Discoveries, uiDiscovery{name, d.Targets, d.LastError})
	}
	if routing != nil {
		counters := map[[2]string]uiChannel{}
		for _, c := range set.Status() {
			state := "ok"
			if c.LastError != "" {
				state = "error"
			} else if c.LastSent.IsZero() {
				state = "unused"
			}
			recentlySent, recentlyLost := c.Recent(time.Time{})
			counters[[2]string{c.Receiver, c.Channel}] = uiChannel{
				RecentlySent: recentlySent, RecentlyLost: recentlyLost,
				Sent: c.Sent, Failed: c.Failed, FailedRequests: c.FailedRequests,
				State: state, LastSent: c.LastSent, LastError: c.LastError, LastErrorAt: c.LastErrorAt, Failures: append([]channels.Failure{}, c.Failures...),
			}
		}
		limits := map[[2]string]*uiLimit{}
		for _, l := range s.dispatcher.Limits() {
			limits[[2]string{l.Receiver, l.Channel}] = &uiLimit{l.Limit.Messages, l.Limit.Within.Seconds(), l.Limit.Summary.Seconds(), l.Sent, l.Reached(), l.Waiting, l.SummaryAt}
		}
		for _, receiver := range routing.Receivers {
			one := uiReceiver{receiver.Name, receiver.Fallback, []uiChannel{}}
			for _, channel := range receiver.Channels() {
				c := counters[[2]string{receiver.Name, channel.String()}]
				c.Name, c.SendResolved = channel.String(), channel.SendResolved
				c.Limit = limits[[2]string{receiver.Name, c.Name}]
				one.Channels = append(one.Channels, c)
			}
			answer.Receivers = append(answer.Receivers, one)
		}
	}
	for _, f := range s.persistence.status() {
		answer.Storage = append(answer.Storage, uiFile{f.name, !f.failed, f.savedAt})
	}
	if s.dispatcher != nil && s.options.NotifierRetention > 0 && !s.options.LogNotifications {
		answer.NotifierHistory = &uiHistory{s.persistence != nil, s.options.NotifierRetention.Seconds()}
	}
	if s.audit != nil && !slices.Contains(disabled, config.AuditLog) {
		answer.Audit = &uiHistory{s.audit.Stored(), s.audit.Retention().Seconds()}
	}
	if s.history != nil {
		answer.History = &uiHistory{s.history.Stored(), s.history.Retention().Seconds()}
	}
	if s.cluster != nil {
		status := s.cluster.Status()
		answer.Cluster = &uiCluster{status.Ready, status.Position, []uiPeer{}}
		for _, p := range status.Peers {
			answer.Cluster.Peers = append(answer.Cluster.Peers, uiPeer{p.Address, p.Running})
		}
	}
	write(w, http.StatusOK, answer)
}

type uiSource struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Language string `json:"language"`
	// Address has no path and no parameter, which may hold a secret.
	// With a discovery, it is the server that receives the queries, or empty.
	Address string `json:"address"`
	// Discovery is null if the address is in the configuration.
	Discovery *uiDiscovery `json:"discovery"`
	// State is up, down or unknown.
	State         string    `json:"state"`
	Since         time.Time `json:"since,omitzero"`
	LastCheck     time.Time `json:"lastCheck,omitzero"`
	CheckDuration float64   `json:"checkDuration"`
	LastError     string    `json:"lastError"`
	Groups        int       `json:"groups"`
	Rules         int       `json:"rules"`
	Queries       uint64    `json:"queries"`
	Failures      uint64    `json:"failures"`
	Partial       uint64    `json:"partial"`
	LastFailure   string    `json:"lastFailure"`
	LastFailureAt time.Time `json:"lastFailureAt,omitzero"`
}

// uiSources gives the health of the data sources.
func (s *Service) uiSources(w http.ResponseWriter, _ *http.Request) {
	list := []uiSource{}
	for _, source := range s.serverStatus().Sources {
		state := "down"
		if source.CheckedAt.IsZero() {
			state = "unknown"
		} else if source.Up() {
			state = "up"
		}
		var found *uiDiscovery
		if d := source.Discovery; d != nil {
			found = &uiDiscovery{Servers: d.Targets, Error: d.LastError}
		}
		list = append(list, uiSource{
			Discovery: found,
			Name:      source.Name, Type: string(source.Type), Language: string(source.Type.Language()), Address: source.Address,
			State: state, Since: source.Since, LastCheck: source.CheckedAt, CheckDuration: source.CheckDuration.Seconds(), LastError: source.CheckError,
			Groups: source.Groups, Rules: source.Rules, Queries: source.Queries, Failures: source.Failures, Partial: source.Partial,
			LastFailure: source.LastFailure, LastFailureAt: source.LastFailureAt,
		})
	}
	write(w, http.StatusOK, list)
}

// maxTestBody is far more than some labels and annotations need.
const maxTestBody = 1 << 20

// testReceiver sends a test alert to a receiver, and answers when it knows the result.
func (s *Service) testReceiver(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	routing, set := s.routing, s.channels
	s.mu.Unlock()
	if routing == nil || s.options.LogNotifications {
		write(w, http.StatusConflict, "this bealerted does not send notifications")
		return
	}
	var posted struct {
		Receiver    string            `json:"receiver"`
		Channel     string            `json:"channel"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxTestBody)).Decode(&posted); err != nil {
		write(w, http.StatusBadRequest, "invalid test: "+err.Error())
		return
	}
	receiver, err := channels.FindReceiver(routing, posted.Receiver)
	if err != nil {
		write(w, http.StatusNotFound, err.Error())
		return
	}
	results, err := set.Try(r.Context(), channels.Trial{Receiver: receiver, Channel: posted.Channel, Labels: posted.Labels, Annotations: posted.Annotations})
	if err != nil {
		write(w, http.StatusBadRequest, err.Error())
		return
	}
	s.record(r, audit.Event{Action: "receiver tested", Target: receiver.Name, Details: map[string]string{"channel": posted.Channel}})
	type result struct {
		Channel      string `json:"channel"`
		SendResolved bool   `json:"sendResolved"`
		Firing       bool   `json:"firing"`
		Resolved     bool   `json:"resolved"`
		Error        string `json:"error"`
	}
	answer := make([]result, len(results))
	for i, one := range results {
		answer[i] = result{one.Channel, one.SendResolved, one.Firing, one.Resolved, ""}
		if one.Err != nil {
			answer[i].Error = one.Err.Error()
		}
	}
	write(w, http.StatusOK, answer)
}
