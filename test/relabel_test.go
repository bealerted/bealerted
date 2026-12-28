package test

import (
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	promlabels "github.com/prometheus/prometheus/model/labels"
	promrelabel "github.com/prometheus/prometheus/model/relabel"
	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/notify"
	"github.com/bealerted/bealerted/internal/relabel"
	"github.com/bealerted/bealerted/internal/service"
)

func relabelRules(t *testing.T, list string) relabel.Rules {
	t.Helper()
	c, err := config.Parse("c.yml", []byte("alert_relabel_configs:\n"+list+"\n"+inSource()))
	if err != nil {
		t.Fatalf("%s: %v", list, err)
	}
	return c.AlertRelabel
}

func TestRelabel(t *testing.T) {
	for _, tt := range []struct{ rules, want string }{
		{"- {regex: replica, action: labeldrop}", "alertname=A,host=web1,team=db"},
		{"- {regex: 'alertname|host', action: labelkeep}", "alertname=A,host=web1"},
		{"- {target_label: env, replacement: prod}", "alertname=A,env=prod,host=web1,replica=r1,team=db"},
		{"- {target_label: team, replacement: ''}", "alertname=A,host=web1,replica=r1"},
		{"- {source_labels: [host], regex: '(\\w+?)\\d+', target_label: kind}", "alertname=A,host=web1,kind=web,replica=r1,team=db"},
		{"- {source_labels: [team, host], separator: '/', target_label: host}", "alertname=A,host=db/web1,replica=r1,team=db"},
		{"- {source_labels: [team], regex: d, action: drop}", "alertname=A,host=web1,replica=r1,team=db"}, // The whole value.
		{"- {source_labels: [team], regex: db, action: drop}", ""},
		{"- {source_labels: [team], regex: db, action: Keep}\n- {source_labels: [none], regex: '', action: drop}", ""},
		{"- {regex: '(.+)', replacement: x_$1, action: labelmap}\n- {regex: 'x_.*', action: labelkeep}", "x_alertname=A,x_host=web1,x_replica=r1,x_team=db"},
		{"- {regex: '.*', action: labeldrop}", ""},
		{"- {regex: 'te(b?)am', action: labelmap}", "alertname=A,host=web1,replica=r1,team=db"},

		// Only in VictoriaMetrics.
		{"- {if: '{team=\"db\", host=~\"web.\"}', target_label: a, replacement: b}", "a=b,alertname=A,host=web1,replica=r1,team=db"},
		{"- {if: '{team=\"d\"}', target_label: a, replacement: b}", "alertname=A,host=web1,replica=r1,team=db"},
		{"- {if: '{host=~\"web\"}', target_label: a, replacement: b}", "alertname=A,host=web1,replica=r1,team=db"},
		{"- {if: ['{team=\"x\"}', '{none=\"\", host!~\"db.*\", team!=\"web\"}'], action: drop}", ""},
		{"- {if: '{team=\"x\" or host=\"web1\"}', action: drop}", ""},
		{"- {if: '{team=\"x\"}', action: drop}", "alertname=A,host=web1,replica=r1,team=db"},
		{"- {if: '{team=\"x\"}', action: keep}", ""},
		{"- {if: '{team=\"db\"}', action: keep}", "alertname=A,host=web1,replica=r1,team=db"},
		{"- {if: '{team=\"db\"}', source_labels: [host], regex: x, action: keep}", ""},
		{"- {source_labels: [team], regex: [web, db], action: drop}", ""},
		{"- {target_label: host, replacement: '{{team}}-{{host}}{{none}}'}", "alertname=A,host=db-web1,replica=r1,team=db"},
		{"- {target_label: a, replacement: '$1'}\n- {target_label: team, replacement: 'a$$1'}\n- {source_labels: [host], target_label: b, replacement: '$1 {{team}}'}", "alertname=A,b=web1 a$1,host=web1,replica=r1,team=a$1"},
		{"- {source_labels: [host], regex: '[a-z]', target_label: host, replacement: x, action: replace_all}", "alertname=A,host=xxx1,replica=r1,team=db"},
		{"- {source_labels: [host], regex: z, target_label: b, replacement: x, action: replace_all}", "alertname=A,host=web1,replica=r1,team=db"},
		{"- {regex: a, replacement: _, action: labelmap_all}", "_lertn_me=A,host=web1,replic_=r1,te_m=db"},
		{"- {source_labels: [team, team], action: drop_if_equal}", ""},
		{"- {source_labels: [team, host], action: drop_if_equal}", "alertname=A,host=web1,replica=r1,team=db"},
		{"- {source_labels: [team, team, host], action: keep_if_equal}", ""},
		{"- {target_label: some, replacement: 'web1,db'}\n- {source_labels: [team, host], target_label: some, action: drop_if_contains}", ""},
		{"- {source_labels: [team, host], target_label: host, action: keep_if_contains}", ""},
		{"- {target_label: x, replacement: db;web1}\n- {source_labels: [team, host], target_label: x, action: dropequal}", ""},
		{"- {target_label: x, replacement: db-web1}\n- {source_labels: [team, host], separator: '-', target_label: x, action: keepequal}\n- {regex: x, action: labeldrop}", "alertname=A,host=web1,replica=r1,team=db"},
	} {
		set := map[string]string{"alertname": "A", "team": "db", "host": "web1", "replica": "r1"}
		got := relabelRules(t, tt.rules).Apply(set)
		if text := labelText(got); text != tt.want {
			t.Errorf("%s\ngot  %s\nwant %s", tt.rules, text, tt.want)
		}
		if len(set) != 4 || set["host"] != "web1" {
			t.Errorf("%s: the labels of the rule are changed: %v", tt.rules, set)
		}
	}
	set := map[string]string{"a": "b"}
	if got := (relabel.Rules)(nil).Apply(set); !maps.Equal(got, set) {
		t.Errorf("without rules: %v", got)
	}
}

func labelText(set map[string]string) string {
	if set == nil {
		return ""
	}
	return strings.Trim(strings.NewReplacer(`"`, "", ", ", ",").Replace(promlabels.FromMap(set).String()), "{}")
}

// The rules of Prometheus give the same labels, and are refused for the same reasons.
func TestRelabelLikePrometheus(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // The same rules each time.
	pick := func(list ...string) string { return list[random.IntN(len(list))] }
	accepted, refused, dropped := 0, 0, 0
	for range 20000 {
		text := "- {action: " + pick("replace", "keep", "drop", "labelmap", "labeldrop", "labelkeep", "hashmod", "lowercase", "UPPERCASE", "keepequal", "dropequal")
		if random.IntN(3) > 0 {
			text += ", source_labels: [" + pick("a", "b", "a, b", "b, none", "é") + "]"
		}
		if random.IntN(3) > 0 {
			text += ", target_label: '" + pick("a", "c", "d$1", "${1}", "", "é") + "'"
		}
		if random.IntN(2) > 0 {
			text += ", regex: '" + pick("(.*)", ".*", "x(.*)", "^(x|y).$", "a|b", "", "(a)(.*)", "x;y", ".+") + "'"
		}
		if random.IntN(3) == 0 {
			text += ", replacement: '" + pick("$1", "", "z", "$2-$1", "n_$1") + "'"
		}
		if random.IntN(5) == 0 {
			text += ", separator: '" + pick("", "-") + "'"
		}
		if random.IntN(3) == 0 || strings.Contains(text, "hashmod") {
			text += ", modulus: " + pick("0", "7", "100")
		}
		text += "}\n"

		var theirs []*promrelabel.Config
		err := yaml.Unmarshal([]byte(text), &theirs)
		if err == nil {
			err = theirs[0].Validate(model.UTF8Validation)
		}
		c, own := config.Parse("c.yml", []byte("alert_relabel_configs:\n"+text+inSource()))
		// Two differences: no source to compare, and the separator of VictoriaMetrics.
		if own != nil && strings.Contains(own.Error(), "needs source_labels or if") || own != nil && strings.Contains(own.Error(), "regex needs source_labels") ||
			err != nil && own == nil && strings.Contains(text, "separator") {
			continue
		}
		if (err == nil) != (own == nil) {
			t.Fatalf("%s: Prometheus: %v, bealerted: %v", text, err, own)
		}
		if err != nil {
			refused++
			continue
		}
		accepted++
		for range 3 {
			set := map[string]string{"a": pick("x1", "y2", "Xy", "é"), "b": pick("x1", "y", "x;y")}
			want := map[string]string(nil)
			if b := promlabels.NewBuilder(promlabels.FromMap(set)); promrelabel.ProcessBuilder(b, theirs...) {
				// Prometheus keeps an empty name, and Alertmanager refuses the alert.
				if b.Del(""); !b.Labels().IsEmpty() {
					want = b.Labels().Map()
				}
			}
			if want == nil {
				dropped++
			}
			if got := c.AlertRelabel.Apply(set); !maps.Equal(got, want) || (got == nil) != (want == nil) {
				t.Fatalf("%s%v: got %v, want %v", text, set, got, want)
			}
		}
	}
	if accepted < 5000 || refused < 1000 || dropped < 1000 {
		t.Errorf("%d rules accepted, %d refused, %d alerts dropped: too few", accepted, refused, dropped)
	}
}

func TestRelabelErrors(t *testing.T) {
	for text, want := range map[string]string{
		"a":                          "alert_relabel_configs must be a list",
		"[a]":                        "alert_relabel_configs must be a mapping",
		"[{}]":                       "requires 'target_label'",
		"[{a: b}]":                   `unknown field "a"`,
		"[{action: explode}]":        `c.yml:1:34: unknown action "explode"`,
		"[{action: [a]}]":            `invalid value for "action"`,
		"[{action: drop}]":           "needs source_labels or if",
		"[{action: keep, regex: a}]": "needs source_labels or if",
		"[{action: drop, regex: a, if: '{b=\"c\"}'}]":                                     "regex needs source_labels",
		"[{action: drop, source_labels: [a], regex: '('}]":                                "invalid regex",
		"[{action: drop, source_labels: [a], regex: {b: c}}]":                             "a text or a list of texts is expected",
		"[{action: drop, source_labels: [a], regex: }]":                                   "invalid regex: it is empty",
		"[{action: drop, source_labels: [a], regex: [[b]]}]":                              "a text or a list of texts is expected",
		"[{action: drop, source_labels: ['']}]":                                           `invalid label name ""`,
		"[{action: drop, if: up}]":                                                        "alerts have no metric name",
		"[{action: drop, if: 'up{a=\"b\"}'}]":                                             "alerts have no metric name",
		"[{action: drop, if: '{a=\"b\"}[5m]'}]":                                           "is not a selector",
		"[{action: drop, if: '{a='}]":                                                     "invalid if",
		"[{action: drop, if: '{a=~\"(\"}'}]":                                              "invalid if",
		"[{action: drop, if: []}]":                                                        "invalid if",
		"[{action: drop, if: '{}'}]":                                                      "invalid if",
		"[{action: drop, if: }]":                                                          "invalid if",
		"[{action: hashmod, source_labels: [a], target_label: b}]":                        "modulus",
		"[{action: keep_metrics, regex: up}]":                                             "alerts do not have",
		"[{action: graphite}]":                                                            "alerts do not have",
		"[{action: replace_all, source_labels: [a], target_label: b}]":                    "needs regex",
		"[{action: replace_all, regex: a, target_label: b}]":                              "needs source_labels and target_label",
		"[{action: labelmap_all, regex: a, target_label: b}]":                             "target_label cannot be used",
		"[{action: drop_if_equal, source_labels: [a]}]":                                   "at least two source_labels",
		"[{action: keep_if_equal, source_labels: [a, b], regex: c}]":                      "regex cannot be used",
		"[{action: keep_if_contains, source_labels: [a]}]":                                "needs source_labels and target_label",
		"[{action: drop_if_contains, source_labels: [a], target_label: b, separator: c}]": "separator cannot be used",
	} {
		_, err := config.Parse("c.yml", []byte("alert_relabel_configs: "+text+"\n"+inSource()))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %q", text, err, want)
		}
	}
	_, err := config.Parse("c.yml", []byte("alertmanagers: [{name: a, url: 'http://a', alert_relabel_configs: [{action: drop}]}]\n"+inSource()))
	if err == nil || !strings.Contains(err.Error(), `Alertmanager "a": the action drop needs`) {
		t.Errorf("error = %v", err)
	}
}

// last lists the alerts of the last request: labels, and whether they are firing.
func (am *fakeAlertmanager) last() string {
	requests := am.all()
	if len(requests) == 0 {
		return ""
	}
	var list []string
	for _, alert := range requests[len(requests)-1] {
		state := "resolved"
		if alert.EndsAt.After(time.Now()) {
			state = "firing"
		}
		list = append(list, labelText(alert.Labels)+" "+state)
	}
	return strings.Join(list, "; ")
}

func TestRelabelServers(t *testing.T) {
	one, two, three := newAlertmanager(t), newAlertmanager(t), newAlertmanager(t)
	c, err := config.Parse("c.yml", fmt.Appendf(nil, `
external_labels: {region: eu, replica: r1}
alert_relabel_configs:
  - {action: labeldrop, regex: replica}
  - {action: drop, source_labels: [region, host], regex: eu;test}
alertmanagers:
  - {name: one, url: '%s'}
  - {name: two, url: '%s', alert_relabel_configs: [{action: drop, source_labels: [host], regex: b}, {target_label: to, replacement: '{{region}}'}]}
  - {name: three, url: '%s', alert_relabel_configs: [{action: keep, if: '{host="none"}'}]}
%s`, one.URL, two.URL, three.URL, inSource()))
	if err != nil {
		t.Fatal(err)
	}
	var local []string
	m, err := notify.New(c.Alertmanagers, c.External.Labels, c.AlertRelabel, "https://alerts.example.com", slog.New(slog.DiscardHandler), func(alerts []notify.Alert) {
		for _, alert := range alerts {
			local = append(local, labelText(alert.Labels))
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	m.Send(firing("a"), firing("b"), firing("test"))
	start(m)()
	const a, b = "alertname=A,host=a,region=eu", "alertname=A,host=b,region=eu"
	if got := one.last(); got != a+" firing; "+b+" firing" {
		t.Errorf("one: %s", got)
	}
	if got := two.last(); got != a+",to=eu firing" {
		t.Errorf("two: %s", got)
	}
	if three.count() != 0 {
		t.Errorf("three: %s", three.last())
	}
	if len(local) != 2 || !strings.Contains(strings.Join(local, " "), a) || !strings.Contains(strings.Join(local, " "), b) {
		t.Errorf("local: %v", local)
	}
}

// Without the label that differs, two alerts are a single one: it ends with the last.
func TestRelabelMerges(t *testing.T) {
	am := newAlertmanager(t)
	var local []notify.Alert
	rules := relabelRules(t, "- {action: labeldrop, regex: host}")
	build := func() *notify.Manager {
		c, err := config.Parse("c.yml", []byte("alertmanagers: [{name: a, url: '"+am.URL+"'}]\n"+inSource()))
		if err != nil {
			t.Fatal(err)
		}
		m, err := notify.New(c.Alertmanagers, nil, rules, "", slog.New(slog.DiscardHandler), func(alerts []notify.Alert) { local = append(local, alerts...) })
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := build()
	ended := func(host string) notify.Alert {
		alert := firing(host)
		alert.EndsAt = time.Now()
		return alert
	}
	send := func(want string, alerts ...notify.Alert) {
		t.Helper()
		before := am.count()
		local = nil
		m.Send(alerts...)
		start(m)()
		if want == "" {
			if am.count() != before || len(local) != 0 {
				t.Errorf("sent %s, local %v, want nothing", am.last(), local)
			}
			return
		}
		// The stop may interrupt a request, which is then sent again.
		if am.count() == before || am.last() != "alertname=A "+want {
			t.Errorf("sent %d requests: %s, want %s", am.count()-before, am.last(), want)
		}
		if len(local) != 1 || local[0].EndsAt.After(time.Now()) != (want == "firing") {
			t.Errorf("local = %v, want one %s", local, want)
		}
	}
	// The order in a request does not matter.
	for range 10 {
		send("firing", firing("a"), ended("b"))
		send("firing", ended("b"), firing("a"))
	}
	send("firing", firing("b"))
	send("", ended("a"))
	previous := m
	m = build() // A reload.
	m.Adopt(previous)
	send("", ended("a"))
	send("resolved", ended("b"))
	send("resolved", ended("a"))
	send("resolved", ended("a"), ended("b"))

	// An alert without news does not count anymore.
	short := firing("a")
	short.EndsAt = time.Now().Add(50 * time.Millisecond)
	send("firing", short)
	time.Sleep(60 * time.Millisecond)
	send("resolved", ended("b"))

	// The oldest alert gives the text, not a different one each time.
	old, recent := firing("z"), firing("a")
	old.StartsAt, old.Annotations = old.StartsAt.Add(-time.Hour), labels{"summary": "old"}
	for range 10 {
		send("firing", recent, old)
		if got := am.all()[am.count()-1][0].Annotations["summary"]; got != "old" || local[0].Annotations["summary"] != "old" {
			t.Fatalf("text = %q", got)
		}
	}

	// Alertmanager does not merge the alerts of two tenants.
	tenant := ended("z")
	tenant.Headers = []document.Header{{Name: "X-Tenant", Value: "2"}}
	before := am.count()
	local = nil
	m.Send(tenant)
	start(m)()
	if am.count() == before || am.last() != "alertname=A resolved" {
		t.Errorf("another tenant: %s", am.last())
	}
	if len(local) != 0 { // There are no tenants here, and another one still fires.
		t.Errorf("local = %v", local)
	}
}

func TestRelabelReload(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a", "b"}})
	am, server := newAlertmanager(t), newChatServer(t)
	conf := strings.Replace(source(m.URL), "resend_delay: 1s\n", "", 1) + "resend_delay: 1h\nalertmanagers: [{name: am, url: '" + am.URL + "'}]\n"
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("bealerted.conf", conf+"alert_relabel_configs: [{action: labeldrop, regex: alertgroup}]\n")
	r.write("r.yml", ruleGroup("g", "alert: A, expr: up"))
	r.write("am.conf", "route: {receiver: ops, group_by: [host], group_wait: 0s}\nreceivers: [{name: ops, webhook_configs: [{url: '"+server.URL+"'}]}]\n")
	s, err := service.New(service.Options{
		Config: filepath.Join(r.dir, "bealerted.conf"), Rules: []string{filepath.Join(r.dir, "*.yml")}, Alertmanager: filepath.Join(r.dir, "am.conf"),
	}, slog.New(slog.NewTextHandler(r.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	r.serve(s)
	waitFor(t, "alerts", func() bool { return strings.Count(am.last(), "firing") == 2 && len(server.all()) == 2 })
	if text := am.last(); strings.Contains(text, "alertgroup") {
		t.Errorf("sent %s", text)
	}
	if text := fmt.Sprint(server.all()); strings.Contains(text, "alertgroup:") {
		t.Errorf("notified %s", text)
	}
	// The rules keep their labels, and all the alerts are sent with their new ones.
	if text := r.alerts(); !strings.Contains(text, "a") {
		t.Errorf("alerts = %s", text)
	}
	r.write("bealerted.conf", conf+"alert_relabel_configs: [{target_label: team, replacement: db}, {action: drop, source_labels: [host], regex: b}]\n")
	r.reload()
	waitFor(t, "new labels", func() bool { return strings.Contains(am.last(), "host=a,team=db firing") })
	if text := am.last(); strings.Contains(text, "host=b") {
		t.Errorf("sent %s", text)
	}
}

func TestRelabelOverlappingNames(t *testing.T) {
	rules := relabelRules(t, "- {action: labelmap_all, regex: '^', replacement: 'x_'}")
	got := rules.Apply(map[string]string{"a": "one", "x_a": "two"})
	if !maps.Equal(got, map[string]string{"x_a": "one", "x_x_a": "two"}) {
		t.Errorf("renamed labels = %v", got)
	}
}

func TestRelabelKey(t *testing.T) {
	set := map[string]string{"z": "é,=\n", "a\"": "\x00\\", "b": ""}
	want := fmt.Sprintf("%q=%q,%q=%q,%q=%q,", "a\"", set["a\""], "b", "", "z", set["z"])
	if got := relabel.Key(set); got != want || relabel.Key(nil) != "" {
		t.Errorf("key %q, want %q", got, want)
	}
}

func TestRelabelKeySizes(t *testing.T) {
	for _, n := range []int{1, 8, 9, 40} {
		set := map[string]string{}
		var want strings.Builder
		for i := range n {
			name := fmt.Sprintf("key%02d", i)
			set[name] = strings.Repeat("x", i) + "\n"
			fmt.Fprintf(&want, "%q=%q,", name, set[name])
		}
		if got := relabel.Key(set); got != want.String() {
			t.Errorf("%d labels: key %q, want %q", n, got, want.String())
		}
	}
}

func BenchmarkRelabelKey(b *testing.B) {
	for _, n := range []int{5, 20} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			set := map[string]string{}
			for i := range n {
				set[fmt.Sprintf("key%d", i)] = "node-123"
			}
			b.ReportAllocs()
			for b.Loop() {
				relabel.Key(set)
			}
		})
	}
}
