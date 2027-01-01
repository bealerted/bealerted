package test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/incident"
	"github.com/bealerted/bealerted/internal/watch"
)

// relay is in front of a server. It can be down, or lose the answers to the new silences.
type relay struct {
	*httptest.Server
	down, lose atomic.Bool
	posts      atomic.Int32
	// hold makes the next new silence wait until it is closed.
	hold atomic.Pointer[chan struct{}]
}

func newRelay(t *testing.T, to string) *relay {
	t.Helper()
	address, err := url.Parse(to)
	if err != nil {
		t.Fatal(err)
	}
	p := httputil.NewSingleHostReverseProxy(address)
	r := &relay{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if r.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if request.Method == "POST" {
			r.posts.Add(1)
			if hold := r.hold.Swap(nil); hold != nil {
				<-*hold
			}
			if r.lose.Load() {
				p.ServeHTTP(httptest.NewRecorder(), request)
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
		}
		p.ServeHTTP(w, request)
	}))
	t.Cleanup(r.Close)
	return r
}

// maintain sends a change of a maintenance.
func (b *board) maintain(method, path string, c incident.Change) incident.Maintenance {
	b.t.Helper()
	if c.Author == "" {
		c.Author = "alex"
	}
	body, err := json.Marshal(c)
	if err != nil {
		b.t.Fatal(err)
	}
	response, answer := b.logged(nil, method, incidentAPI+path, string(body))
	var m incident.Maintenance
	if err := json.Unmarshal([]byte(answer), &m); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("%s %s: status %d: %s", method, path, response.StatusCode, answer)
	}
	return m
}

func (b *board) maintenances(query string) incident.Maintenances {
	b.t.Helper()
	var list incident.Maintenances
	response, answer := b.ask("GET", incidentAPI+"maintenances"+query)
	if err := json.Unmarshal([]byte(answer), &list); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("status %d: %s", response.StatusCode, answer)
	}
	return list
}

// muting writes the silences of a maintenance, such as "active paris=set".
func (b *board) muting(id int64) string {
	b.t.Helper()
	for _, query := range []string{"", "?past=true"} {
		for _, m := range b.maintenances(query).Maintenances {
			if m.ID == id {
				text := m.State
				for _, s := range m.Silences {
					text += " " + s.Server + "=" + s.State
					if s.Error != "" {
						text += "(" + s.Error + ")"
					}
				}
				return text
			}
		}
	}
	return ""
}

func (b *board) waitMuting(id int64, want string) {
	b.t.Helper()
	got := ""
	for range 600 { // More than the 10 s between two attempts.
		if got = b.muting(id); got == want {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	b.t.Fatalf("maintenance %d: %s, want %s", id, got, want)
}

// silencesOf returns the silences of a server that are not over and whose comment starts with a text.
func silencesOf(t *testing.T, server, text string) []watch.ServerSilence {
	t.Helper()
	response, err := http.Get(server + "/api/v2/silences") //nolint:gosec,noctx // A server of the test.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	var list []watch.ServerSilence
	if err := json.NewDecoder(response.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(list, func(s watch.ServerSilence) bool {
		return s.Status.State == "expired" || !strings.HasPrefix(s.Comment, text)
	})
}

func endOn(t *testing.T, server, id string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, server+"/api/v2/silence/"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil || response.StatusCode != 200 {
		t.Fatal(response, err)
	}
	_ = response.Body.Close()
}

func TestMaintenance(t *testing.T) {
	testMaintenance(t, `{path: "`+filepath.Join(t.TempDir(), "a.db")+`"}`, startReceiver(t).url)
}

// testMaintenance uses a server that may already have silences.
func testMaintenance(t *testing.T, database, server string) {
	title := fmt.Sprintf("Upgrade é %d", time.Now().UnixNano())
	paris, lyon := newRelay(t, server), startReceiver(t)
	b := startProgram(t, incident.Run, `servers: [{name: paris, url: "`+paris.URL+`"}, {name: lyon, url: "`+lyon.url+`"}]`+"\ndatabase: "+database+"\n")
	post := func(alerts string) {
		t.Helper()
		response, err := http.Post(server+"/api/v2/alerts", "application/json", strings.NewReader(alerts)) //nolint:gosec,noctx // A server of the test.
		if err != nil || response.StatusCode != 200 {
			t.Fatal(response, err)
		}
		_ = response.Body.Close()
	}
	post(`[{"labels":{"alertname":"MaintA","host":"db-1"}}]`)
	alertState := func() string {
		for _, a := range b.incidentAlerts().Alerts {
			if a.Labels["alertname"] == "MaintA" {
				return a.State
			}
		}
		return ""
	}
	waitFor(t, "the alert", func() bool { return alertState() == "firing" })

	// The silence of someone else, even for the same alerts, is never changed.
	response, err := http.Post(server+"/api/v2/silences", "application/json", strings.NewReader(fmt.Sprintf( //nolint:gosec,noctx // A server of the test.
		`{"matchers":[{"name":"alertname","value":"Other","isRegex":false}],"startsAt":"2026-01-01T00:00:00Z","endsAt":%q,"createdBy":"sam","comment":"other %s [maintenance #1, ffff]"}`, time.Now().Add(time.Hour).Format(time.RFC3339), title)))
	if err != nil || response.StatusCode != 200 {
		t.Fatal(response, err)
	}
	_ = response.Body.Close()
	defer func() {
		all := silencesOf(t, server, "other "+title)
		if len(all) != 1 || all[0].CreatedBy != "sam" {
			t.Errorf("silences of someone else = %+v", all)
			return
		}
		endOn(t, server, all[0].ID)
	}()
	different := false
	hour := time.Now().Add(time.Hour).Truncate(time.Millisecond)
	c := incident.Change{
		Title: title, Text: "New disks", Servers: []string{"paris", "lyon"}, StartsAt: time.Now().Add(-time.Hour), EndsAt: hour,
		Matchers: []watch.Matcher{{Name: "alertname", Value: "Maint.*", IsRegex: true}, {Name: "host", Value: "web", IsEqual: &different}},
	}
	m := b.maintain("POST", "maintenances", c)
	at := fmt.Sprintf("maintenances/%d", m.ID)
	if m.State != "active" || time.Since(m.StartsAt) > time.Minute || !m.EndsAt.Equal(hour) || m.CreatedBy != "alex" || m.Text != "New disks" {
		t.Errorf("maintenance = %+v", m)
	}
	b.waitMuting(m.ID, "active paris=set lyon=set")
	waitFor(t, "the silenced alert", func() bool { return alertState() == "silenced" })
	all := silencesOf(t, server, title)
	if len(all) != 1 || all[0].CreatedBy != "alex" || !all[0].EndsAt.Equal(hour) || len(all[0].Matchers) != 2 || !strings.HasPrefix(all[0].Comment, fmt.Sprintf("%s [maintenance #%d, ", title, m.ID)) {
		t.Fatalf("silences = %+v", all)
	}

	// A change replaces the silence, and a server that is left out loses it.
	c.Matchers, c.EndsAt, c.Servers, c.Author = c.Matchers[:1], hour.Add(time.Hour), []string{"paris"}, "robin"
	b.maintain("PUT", at, c)
	b.waitMuting(m.ID, "active paris=set")
	if all = silencesOf(t, server, title); len(all) != 1 || len(all[0].Matchers) != 1 || !all[0].EndsAt.Equal(c.EndsAt) || all[0].CreatedBy != "robin" {
		t.Errorf("silences = %+v", all)
	}
	if left := silencesOf(t, lyon.url, title); len(left) != 0 {
		t.Errorf("silences of lyon = %+v", left)
	}
	// Only the labels change.
	c.Matchers = []watch.Matcher{{Name: "alertname", Value: "MaintA"}}
	b.maintain("PUT", at, c)
	b.waitMuting(m.ID, "active paris=set")
	if all = silencesOf(t, server, title); len(all) != 1 || all[0].Matchers[0].Value != "MaintA" {
		t.Errorf("silences = %+v", all)
	}
	// A change during an attempt is not lost.
	hold, posts := make(chan struct{}), paris.posts.Load()
	paris.hold.Store(&hold)
	c.EndsAt = hour.Add(2 * time.Hour)
	b.maintain("PUT", at, c)
	waitFor(t, "the attempt", func() bool { return paris.posts.Load() == posts+1 })
	c.EndsAt = hour.Add(3 * time.Hour)
	b.maintain("PUT", at, c)
	close(hold)
	b.waitMuting(m.ID, "active paris=set")
	if all = silencesOf(t, server, title); len(all) != 1 || !all[0].EndsAt.Equal(c.EndsAt) {
		t.Errorf("silences = %+v", all)
	}
	c.Servers = []string{"paris", "lyon"}
	if m = b.maintain("PUT", at, c); m.UpdatedBy != "robin" || m.CreatedBy != "alex" {
		t.Errorf("maintenance = %+v", m)
	}
	b.waitMuting(m.ID, "active paris=set lyon=set")

	// Someone who ends the silence wants the alerts: only a person creates it again.
	endOn(t, server, silencesOf(t, server, title)[0].ID)
	b.waitMuting(m.ID, "active paris=ended lyon=set")
	c.Title = title + " 2"
	c.StartsAt = m.StartsAt
	b.maintain("PUT", at, c)
	b.waitMuting(m.ID, "active paris=ended lyon=set")
	if all = silencesOf(t, server, title); len(all) != 0 {
		t.Errorf("silences = %+v", all)
	}
	if all = silencesOf(t, lyon.url, title+" 2"); len(all) != 1 {
		t.Errorf("silences of lyon = %+v", all)
	}
	b.maintain("POST", at+"/mute", incident.Change{})
	b.waitMuting(m.ID, "active paris=set lyon=set")

	// If the answer is lost, the silence is found and not created twice.
	paris.lose.Store(true)
	before := paris.posts.Load()
	c.Title, c.EndsAt = title+" lost", hour
	other := b.maintain("POST", "maintenances", c)
	b.waitMuting(other.ID, "active paris=set lyon=set")
	if n := paris.posts.Load() - before; n != 1 || len(silencesOf(t, server, title+" lost")) != 1 {
		t.Errorf("%d requests, silences = %+v", n, silencesOf(t, server, title+" lost"))
	}
	paris.lose.Store(false)

	// The end removes the silences, even if a server does not answer at that time.
	paris.down.Store(true)
	if m = b.maintain("POST", at+"/end", incident.Change{}); m.State != "over" || time.Since(m.EndsAt) > time.Minute {
		t.Errorf("maintenance = %+v", m)
	}
	waitFor(t, "the failure", func() bool {
		return strings.HasPrefix(b.muting(m.ID), "over paris=removing(HTTP status 503") && strings.HasSuffix(b.muting(m.ID), "lyon=removed")
	})
	if _, metrics := b.ask("GET", "/metrics"); !strings.Contains(metrics, "\nba_incident_failing_maintenance_silences 1\n") {
		t.Errorf("metrics = %s", metrics)
	}
	if logs := b.logs.String(); !strings.Contains(logs, `level=ERROR msg="the silence of a maintenance is not changed: it is tried again until the end"`) || !strings.Contains(logs, `msg="someone ended the silence of a maintenance"`) {
		t.Errorf("logs = %s", logs)
	}
	paris.down.Store(false)
	b.waitMuting(m.ID, "over paris=removed lyon=removed")
	if all = append(silencesOf(t, server, title+" 2"), silencesOf(t, lyon.url, title+" 2")...); len(all) != 0 {
		t.Errorf("silences = %+v", all)
	}
	b.maintain("POST", fmt.Sprintf("maintenances/%d/end", other.ID), incident.Change{})
	b.waitMuting(other.ID, "over paris=removed lyon=removed")
	waitFor(t, "the alert that fires again", func() bool { return alertState() == "firing" })

	// Before its start, a maintenance has a pending silence, and can be canceled.
	c.Title, c.StartsAt, c.EndsAt = title+" later", hour, hour.Add(time.Hour)
	later := b.maintain("POST", "maintenances", c)
	b.waitMuting(later.ID, "planned paris=set lyon=set")
	if all = silencesOf(t, server, title); len(all) != 1 || all[0].Status.State != "pending" || !all[0].StartsAt.Equal(hour) {
		t.Errorf("silences = %+v", all)
	}
	c.StartsAt = hour.Add(30 * time.Minute)
	b.maintain("PUT", fmt.Sprintf("maintenances/%d", later.ID), c)
	b.waitMuting(later.ID, "planned paris=set lyon=set")
	if all = silencesOf(t, server, title); len(all) != 1 || !all[0].StartsAt.Equal(c.StartsAt) {
		t.Errorf("silences = %+v", all)
	}
	b.maintain("POST", fmt.Sprintf("maintenances/%d/end", later.ID), incident.Change{})
	b.waitMuting(later.ID, "canceled paris=removed lyon=removed")
	if all = silencesOf(t, server, title); len(all) != 0 {
		t.Errorf("silences = %+v", all)
	}
	for path, want := range map[string]string{
		"PUT " + at:            "409 this maintenance is over",
		"POST " + at + "/end":  "409 this maintenance is over",
		"POST " + at + "/mute": "409 this maintenance is over",
		fmt.Sprintf("POST maintenances/%d/end", later.ID): "409 this maintenance is canceled",
		"POST maintenances/999999/end":                    "404 this maintenance does not exist",
	} {
		b.refused(path, c, want)
	}
}

func (b *board) refused(request string, c incident.Change, want string) {
	b.t.Helper()
	c.Author = "alex"
	body, err := json.Marshal(c)
	if err != nil {
		b.t.Fatal(err)
	}
	method, path, _ := strings.Cut(request, " ")
	response, answer := b.logged(nil, method, incidentAPI+path, string(body))
	if got := fmt.Sprintf("%d %s", response.StatusCode, answer); !strings.HasPrefix(got, want[:4]) || !strings.Contains(got, want[4:]) {
		b.t.Errorf("%s: %s, want %s", request, got, want)
	}
}

func TestMaintenanceRefused(t *testing.T) {
	r := startReceiver(t)
	b := startProgram(t, incident.Run, `servers: [{name: a, url: "`+r.url+`"}]`)
	good := incident.Change{Title: "a", Servers: []string{"a"}, Matchers: []watch.Matcher{{Name: "a", Value: "b"}}, StartsAt: time.Now(), EndsAt: time.Now().Add(time.Hour)}
	no := false
	for want, change := range map[string]func(c *incident.Change){
		"a title is required": func(c *incident.Change) { c.Title = " " },
		"a start and an end":  func(c *incident.Change) { c.StartsAt = time.Time{} },
		"the end must be in the future": func(c *incident.Change) {
			c.StartsAt, c.EndsAt = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
		},
		"the end is too far": func(c *incident.Change) {
			// In UTC, its year has five digits: no answer could contain it.
			c.EndsAt = time.Date(9999, 12, 31, 23, 30, 0, 0, time.FixedZone("", -3600))
		},
		"the end must be after":      func(c *incident.Change) { c.StartsAt = c.EndsAt },
		"choose at least one server": func(c *incident.Change) { c.Servers = nil },
		"unknown server":             func(c *incident.Change) { c.Servers = []string{"x"} },
		"is given twice":             func(c *incident.Change) { c.Servers = []string{"a", "a"} },
		"want from 1 to 50 labels":   func(c *incident.Change) { c.Matchers = nil },
		"the name of a label":        func(c *incident.Change) { c.Matchers = []watch.Matcher{{Value: "b"}} },
		"invalid regular expression": func(c *incident.Change) { c.Matchers = []watch.Matcher{{Name: "a", Value: "(", IsRegex: true}} },
		"at least one label must have a": func(c *incident.Change) {
			c.Matchers = []watch.Matcher{{Name: "a", Value: ".*", IsRegex: true}, {Name: "b", Value: "c", IsEqual: &no}}
		},
	} {
		c := good
		change(&c)
		b.refused("POST maintenances", c, "400 "+want)
	}
	for _, query := range []string{"?before=x", "?past=x"} {
		if response, _ := b.ask("GET", incidentAPI+"maintenances"+query); response.StatusCode != 400 {
			t.Errorf("%s: status %d", query, response.StatusCode)
		}
	}
	if list := b.maintenances(""); len(list.Maintenances) != 0 || list.More {
		t.Errorf("list = %+v", list)
	}
	b.refused("POST maintenances/1/mute", good, "404 ")
	m := b.maintain("POST", "maintenances", good)
	b.waitMuting(m.ID, "active a=set")
	b.refused(fmt.Sprintf("POST maintenances/%d/mute", m.ID), good, "409 no silence of this maintenance")

	// The first to start is first, and the past ones are in pages.
	soon := good
	soon.StartsAt = time.Now().Add(-time.Minute)
	for i := range 51 {
		soon.StartsAt = time.Now().Add(time.Duration(30-i%2) * time.Minute)
		b.maintain("POST", fmt.Sprintf("maintenances/%d/end", b.maintain("POST", "maintenances", soon).ID), incident.Change{})
	}
	last := b.maintain("POST", "maintenances", soon)
	soon.StartsAt = soon.StartsAt.Add(-time.Minute)
	first := b.maintain("POST", "maintenances", soon)
	if list := b.maintenances("").Maintenances; len(list) != 3 || list[0].ID != m.ID || list[1].ID != first.ID || list[2].ID != last.ID {
		t.Errorf("list = %+v", list)
	}
	page := b.maintenances("?past=true")
	if len(page.Maintenances) != 50 || !page.More || page.Maintenances[0].ID != last.ID-1 {
		t.Errorf("%d past, more: %t", len(page.Maintenances), page.More)
	}
	page = b.maintenances(fmt.Sprintf("?past=true&before=%d", page.Maintenances[49].ID))
	if len(page.Maintenances) != 1 || page.More {
		t.Errorf("%d older, more: %t", len(page.Maintenances), page.More)
	}
}

// A server that does not answer gets the silence once it does, even after a restart.
func TestMaintenanceOutage(t *testing.T) {
	r := startReceiver(t)
	proxy := newRelay(t, r.url)
	proxy.down.Store(true)
	m := newMetrics(t, map[string][]string{"up": {"a"}})
	rules := startService(t, source(m.URL), map[string]string{"r.yml": ruleGroup("g", "alert: B, expr: up")})
	configuration := `servers: [{name: a, url: "` + proxy.URL + `"}, {name: rules, url: "` + rules.url + `"}]` + "\ndatabase: {path: \"" + filepath.Join(t.TempDir(), "a.db") + "\"}\n"
	c := incident.Change{Title: "a", Servers: []string{"a", "rules"}, Matchers: []watch.Matcher{{Name: "a", Value: "b"}}, StartsAt: time.Now(), EndsAt: time.Now().Add(time.Hour)}
	t.Run("down", func(t *testing.T) {
		b := startProgram(t, incident.Run, configuration)
		long := b.maintain("POST", "maintenances", c)
		c.Title, c.EndsAt = "short", time.Now().Add(time.Second)
		short := b.maintain("POST", "maintenances", c)
		b.waitMuting(short.ID, "over a=missed rules=missed")
		waitFor(t, "the errors", func() bool {
			return strings.HasPrefix(b.muting(long.ID), "active a=setting(HTTP status 503") && strings.HasSuffix(b.muting(long.ID), "rules=setting(this server has no silences: it only evaluates rules)")
		})
		if logs := b.logs.String(); strings.Count(logs, "it is tried again until the end") > 4 || !strings.Contains(logs, "was not created before its end") {
			t.Errorf("logs = %s", logs)
		}
	})
	proxy.down.Store(false)
	t.Run("up", func(t *testing.T) {
		b := startProgram(t, incident.Run, configuration)
		waitFor(t, "the silence", func() bool { return strings.HasPrefix(b.muting(1), "active a=set ") })
		// An outage is not the end of the silence.
		proxy.down.Store(true)
		waitFor(t, "the outage", func() bool { return b.incidentAlerts().Servers[0].State == "down" })
		if got := b.muting(1); !strings.HasPrefix(got, "active a=set ") {
			t.Errorf("maintenance = %s", got)
		}
	})
	if all := silencesOf(t, r.url, "a [maintenance #1, "); len(all) != 1 {
		t.Errorf("silences = %+v", all)
	}
	proxy.down.Store(false)
	// The server is no longer in the configuration.
	b := startProgram(t, incident.Run, strings.Replace(configuration, "{name: a,", "{name: b,", 1))
	b.maintain("POST", "maintenances/1/end", incident.Change{})
	waitFor(t, "the error", func() bool {
		return strings.HasPrefix(b.muting(1), "over a=removing(this server is no longer in the configuration)")
	})
}

// The end comes closer while the server does not answer: its silence ends later, and must not stay.
func TestMaintenanceShortened(t *testing.T) {
	r := startReceiver(t)
	proxy := newRelay(t, r.url)
	b := startProgram(t, incident.Run, `servers: [{name: a, url: "`+proxy.URL+`"}]`+"\ndatabase: {path: \""+filepath.Join(t.TempDir(), "a.db")+"\"}\n")
	c := incident.Change{Title: "a", Servers: []string{"a"}, Matchers: []watch.Matcher{{Name: "a", Value: "b"}}, StartsAt: time.Now(), EndsAt: time.Now().Add(8 * time.Hour)}
	m := b.maintain("POST", "maintenances", c)
	b.waitMuting(m.ID, "active a=set")
	proxy.down.Store(true)
	c.StartsAt, c.EndsAt = m.StartsAt, time.Now().Add(1500*time.Millisecond)
	b.maintain("PUT", fmt.Sprintf("maintenances/%d", m.ID), c)
	for range 600 { // More than the 10 s between two attempts.
		if strings.HasPrefix(b.muting(m.ID), "over a=removing(") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	proxy.down.Store(false)
	b.waitMuting(m.ID, "over a=removed")
	if list := silencesOf(t, r.url, "a ["); len(list) != 0 {
		t.Errorf("silences = %+v", list)
	}
}

func TestIntegrationMaintenance(t *testing.T) {
	testMaintenance(t, `{path: "`+filepath.Join(t.TempDir(), "a.db")+`"}`, serverURL(t, "BEALERTED_TEST_ALERTMANAGER_URL"))
}

// A server that lost its data gets the silence again: nobody ended it.
func TestMaintenanceLost(t *testing.T) {
	first, second := startReceiver(t), startReceiver(t)
	var used atomic.Pointer[url.URL]
	use := func(address string) {
		to, err := url.Parse(address)
		if err != nil {
			t.Fatal(err)
		}
		used.Store(to)
	}
	use(first.url)
	server := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(used.Load()) }})
	defer server.Close()
	b := startProgram(t, incident.Run, `servers: [{name: a, url: "`+server.URL+`"}]`)
	m := b.maintain("POST", "maintenances", incident.Change{Title: "a", Servers: []string{"a"}, Matchers: []watch.Matcher{{Name: "a", Value: "b"}}, StartsAt: time.Now(), EndsAt: time.Now().Add(time.Hour)})
	b.waitMuting(m.ID, "active a=set")
	use(second.url)
	waitForLong(t, "the silence", func() bool { return len(silencesOf(t, second.url, "a [")) == 1 })
	b.waitMuting(m.ID, "active a=set")
	if logs := b.logs.String(); !strings.Contains(logs, "lost the silence") {
		t.Errorf("logs = %s", logs)
	}
	endOn(t, second.url, silencesOf(t, second.url, "a [")[0].ID)
	b.waitMuting(m.ID, "active a=ended")
}

// Sam makes the maintenance longer while Alex corrects its title in an open form.
func TestIncidentMaintenanceTwoPeople(t *testing.T) {
	r := startReceiver(t)
	b := startProgram(t, incident.Run, `servers: [{name: a, url: "`+r.url+`"}]`)
	start := time.Now().Truncate(time.Second)
	c := incident.Change{Title: "Databse", Servers: []string{"a"}, Matchers: []watch.Matcher{{Name: "a", Value: "b"}}, StartsAt: start.Add(time.Hour), EndsAt: start.Add(2 * time.Hour)}
	m := b.maintain("POST", "maintenances", c)
	path := fmt.Sprintf("maintenances/%d", m.ID)
	time.Sleep(2 * time.Millisecond)
	c.UpdatedAt = m.UpdatedAt
	longer, title := c, c
	longer.EndsAt, longer.Author = start.Add(6*time.Hour), "sam"
	title.Title = "Database"
	m = b.maintain("PUT", path, longer)
	if status, _, answer := b.call("PUT", path, title); status != 409 || !strings.Contains(answer, "sam changed this maintenance since you read it") {
		t.Errorf("status %d: %s", status, answer)
	}
	title.EndsAt, title.UpdatedAt = longer.EndsAt, m.UpdatedAt
	if m = b.maintain("PUT", path, title); m.Title != "Database" || !m.EndsAt.Equal(longer.EndsAt) {
		t.Errorf("maintenance = %+v", m)
	}
	title.UpdatedAt = time.Time{} // A script that does not use it.
	b.maintain("PUT", path, title)
}
