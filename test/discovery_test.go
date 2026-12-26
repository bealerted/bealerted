package test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/discovery"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/notify"
)

// parseServer returns the settings of a server of the configuration.
func parseServer(t *testing.T, list, fields string) (*config.Config, error) {
	t.Helper()
	text := "datasources:\n  - {name: d, type: prometheus, url: 'http://d'}\n"
	if list == "datasources" {
		text = ""
	}
	kind := ""
	if list == "datasources" {
		kind = ", type: prometheus"
	}
	return config.Parse("c.yml", []byte(text+list+":\n  - {name: x"+kind+", "+fields+"}\n"))
}

// discover returns the first servers found with some settings of an Alertmanager.
func discover(t *testing.T, fields string, edit func(*discovery.Config)) ([]string, discovery.Status) {
	t.Helper()
	c, err := parseServer(t, "alertmanagers", fields)
	if err != nil {
		t.Fatal(err)
	}
	settings := *c.Alertmanagers[0].Discovery
	if edit != nil {
		edit(&settings)
	}
	d, err := discovery.New(settings, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	found := []string{}
	d.Run(ctx, func(targets []*url.URL) {
		found = []string{}
		for _, u := range targets {
			found = append(found, u.String())
		}
		cancel()
	})
	return found, d.Status()
}

// The addresses, with the labels that relabeling sees in their path.
func labelsInPath(names ...string) string {
	return "relabel_configs: [{source_labels: [" + strings.Join(names, ", ") + "], separator: '~', regex: '(.*)', replacement: '/$1/api/v2/alerts', target_label: __alerts_path__}]"
}

func TestDiscoveryStatic(t *testing.T) {
	for fields, want := range map[string][]string{
		"static_configs: [{targets: ['b:2', 'a:1', 'b:2']}, {targets: [c]}]":                                                                              {"http://a:1", "http://b:2", "http://c"},
		"static_configs: [{targets: ['a:1']}], scheme: https, path_prefix: x/y/":                                                                          {"https://a:1/x/y"},
		"static_configs: [{targets: ['https://a:1', 'http://b/p/api/v2/alerts', 'c/q', 'd/']}]":                                                           {"http://b/p", "http://c/q", "http://d", "https://a:1"},
		"static_configs: [{targets: ['http://b/p/api/v2/alerts/', 'http://b/p/api/v2/alerts', 'a/api/v2/alerts/']}]":                                      {"http://a", "http://b/p"},
		"static_configs: [{targets: ['[::1]:9']}]":                                                                                                        {"http://[::1]:9"},
		"static_configs: [{targets: ['a:1', 'b:1'], labels: {l: v}}], relabel_configs: [{source_labels: [__address__, l], regex: 'a:1;v', action: keep}]": {"http://a:1"},
		"static_configs: [{targets: ['a:1']}], relabel_configs: [{target_label: __scheme__, replacement: https}, {target_label: __address__, replacement: 'z:2'}, {target_label: __alerts_path__, replacement: /p/api/v2/alerts}]": {"https://z:2/p"},
		"static_configs: [{targets: ['a:1']}], relabel_configs: [{action: labeldrop, regex: '__scheme__|__alerts_path__'}]":                                                                                                        {"http://a:1"},
		"static_configs: [{targets: ['a:1']}], relabel_configs: [{action: labeldrop, regex: '__address__'}]":                                                                                                                       {},
	} {
		if got, status := discover(t, fields, nil); !reflect.DeepEqual(got, want) || status.Targets != len(want) || status.LastError != "" {
			t.Errorf("%s: %v, %+v, want %v", fields, got, status, want)
		}
	}
	// A server with an invalid address does not hide the others, nor shows a password.
	for _, address := range []string{"http://u:s3cret@h", "h?s3cret", "h#s3cret", "ftp://s3cret", "h:s3cret"} {
		got, status := discover(t, "static_configs: [{targets: ['a:1', '"+address+"']}]", nil)
		if !reflect.DeepEqual(got, []string{"http://a:1"}) || !strings.Contains(status.LastError, "invalid address of a server") || strings.Contains(status.LastError, "s3cret") {
			t.Errorf("%s: %v, %+v", address, got, status)
		}
	}
	// The path of a data source has another label.
	c, err := parseServer(t, "datasources", "path_prefix: /p, static_configs: [{targets: [a, b/api/v2/alerts]}], relabel_configs: [{source_labels: [__path_prefix__], regex: '(.*)', target_label: __path_prefix__, replacement: '/x$1'}]")
	if err != nil {
		t.Fatal(err)
	}
	d, err := discovery.New(*c.Datasources[0].Discovery, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	d.Run(context.Background(), func([]*url.URL) {})
	if targets, ok := d.Targets(); !ok || fmt.Sprint(targets) != "[http://a/x/p http://b/x/api/v2/alerts]" {
		t.Errorf("servers = %v", targets)
	}
}

func TestDiscoveryFiles(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"a.json": `[{"targets": ["a:1", "b:1"], "labels": {"l": "v"}}, {"targets": ["c:1"]}]`, "b.yml": "- targets: ['d:1']\n", "empty.yml": "", "bad.txt": "{", "null.json": "null", "empty.json": "[]",
	})
	file := func(name string) string { return filepath.Join(dir, name) }
	got, _ := discover(t, "file_sd_configs: [{files: ['"+file("{a,empty}.json")+"', '"+file("*.yml")+"']}], "+labelsInPath("l", "__meta_filepath"), nil)
	want := []string{"http://a:1/v~" + file("a.json"), "http://b:1/v~" + file("a.json"), "http://c:1/~" + file("a.json"), "http://d:1/~" + file("b.yml")}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("servers = %v, want %v", got, want)
	}
	for name, want := range map[string]string{"null.json": "array", "none": "no such file", "bad.txt": file("bad.txt")} {
		if got, status := discover(t, "file_sd_configs: [{files: ['"+file(name)+"']}]", nil); len(got) != 0 || !strings.Contains(status.LastError, "file_sd_configs: ") || !strings.Contains(status.LastError, want) || status.Failures != 1 {
			t.Errorf("%s: %v, %+v", name, got, status)
		}
	}
}

func TestDiscoveryHTTP(t *testing.T) {
	var header http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			header = r.Header
			_, _ = io.WriteString(w, `[{"targets": ["a:1"], "labels": {"l": "`+r.Method+r.URL.RawQuery+`"}}]`)
		case "/null":
			_, _ = io.WriteString(w, "null")
		case "/empty":
			_, _ = io.WriteString(w, "[]")
		case "/invalid":
			_, _ = io.WriteString(w, `<html>`)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()
	got, _ := discover(t, "http_sd_configs: [{url: '"+server.URL+"/ok?k=1', bearer_token: t, refresh_interval: 90s}], "+labelsInPath("l"), nil)
	if !reflect.DeepEqual(got, []string{"http://a:1/GETk=1"}) || header.Get("Authorization") != "Bearer t" || header.Get("X-Prometheus-Refresh-Interval-Seconds") != "90" {
		t.Errorf("servers = %v, headers = %v", got, header)
	}
	if _, status := discover(t, "http_sd_configs: [{url: '"+server.URL+"/empty'}]", nil); status.LastError != "" {
		t.Errorf("empty array: %s", status.LastError)
	}
	for path, want := range map[string]string{"/null": "invalid response", "/invalid": "invalid response", "/s3cret": "HTTP status 403"} {
		if got, status := discover(t, "http_sd_configs: [{url: '"+server.URL+path+"'}]", nil); len(got) != 0 || !strings.Contains(status.LastError, want) || strings.Contains(status.LastError, "s3cret") {
			t.Errorf("%s: %v, %+v", path, got, status)
		}
	}
}

// newDNS returns a resolver that uses a small server.
func newDNS(t *testing.T) *net.Resolver {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0") //nolint:noctx // Test.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buffer := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(buffer)
			if err != nil {
				return
			}
			var m dnsmessage.Message
			if m.Unpack(buffer[:n]) != nil || len(m.Questions) != 1 {
				continue
			}
			q := m.Questions[0]
			m.Response, m.Additionals = true, nil
			add := func(body dnsmessage.ResourceBody) {
				m.Answers = append(m.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: q.Class, TTL: 1}, Body: body})
			}
			name, _, _ := strings.Cut(q.Name.String(), ".")
			switch {
			case name == "broken":
				m.RCode = dnsmessage.RCodeServerFailure
			case name != "am":
				m.RCode = dnsmessage.RCodeNameError
			case q.Type == dnsmessage.TypeSRV:
				add(&dnsmessage.SRVResource{Port: 9093, Target: dnsmessage.MustNewName("a.example.")})
				add(&dnsmessage.SRVResource{Port: 9094, Target: dnsmessage.MustNewName("b.example.")})
			case q.Type == dnsmessage.TypeA:
				add(&dnsmessage.AResource{A: netip.MustParseAddr("192.0.2.1").As4()})
			case q.Type == dnsmessage.TypeAAAA:
				add(&dnsmessage.AAAAResource{AAAA: netip.MustParseAddr("2001:db8::1").As16()})
			}
			if packed, err := m.Pack(); err == nil {
				_, _ = conn.WriteTo(packed, from)
			}
		}
	}()
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", conn.LocalAddr().String())
	}}
}

func TestDiscoveryDNS(t *testing.T) {
	resolver := newDNS(t)
	names := labelsInPath("__meta_dns_name", "__meta_dns_srv_record_target", "__meta_dns_srv_record_port")
	for _, tt := range []struct {
		fields string
		want   []string
		err    string
	}{
		{"names: [am.example.]", []string{"http://a.example:9093/am.example.~a.example.~9093", "http://b.example:9094/am.example.~b.example.~9094"}, ""},
		{"names: [am.example.], type: a, port: 80", []string{"http://192.0.2.1:80/am.example.~~"}, ""},
		{"names: [am.example.], type: AAAA, port: 81", []string{"http://[2001:db8::1]:81/am.example.~~"}, ""},
		// The name does not exist: this is an answer.
		{"names: [none.example.]", []string{}, ""},
		{"names: [none.example.], type: A, port: 80", []string{}, ""},
		{"names: [broken.example.]", []string{}, "dns_sd_configs broken.example.: "},
	} {
		got, status := discover(t, "dns_sd_configs: [{"+tt.fields+"}], "+names, func(c *discovery.Config) { c.DNS[0].Resolver = resolver })
		if !reflect.DeepEqual(got, tt.want) || !strings.HasPrefix(status.LastError, tt.err) || (status.LastError == "") != (tt.err == "") {
			t.Errorf("%s: %v, %+v, want %v", tt.fields, got, status, tt.want)
		}
	}
	// A name that fails does not hide the others.
	if got, _ := discover(t, "dns_sd_configs: [{names: [broken.example., am.example.]}]", func(c *discovery.Config) { c.DNS[0].Resolver = resolver }); len(got) != 2 {
		t.Errorf("servers = %v, want 2", got)
	}
}

func TestDiscoveryConsul(t *testing.T) {
	const instance = `{"Node": {"Node": "n1", "Address": "192.0.2.1", "Datacenter": "dc1", "Meta": {"zone-a": "z"}, "TaggedAddresses": {"lan": "192.0.2.9"}},
		"Service": {"ID": "id1", "Address": "%s", "Port": 9093, "Tags": ["prod", "x"], "Meta": {"v": "1"}, "Namespace": "ns1", "Partition": "p1"}, "Checks": [%s]}`
	var (
		mu       sync.Mutex
		requests []string
		header   http.Header
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests, header = append(requests, r.URL.String()), r.Header
		mu.Unlock()
		switch strings.TrimPrefix(r.URL.Path, "/consul") {
		case "/v1/catalog/services":
			_, _ = io.WriteString(w, `{"am": ["prod", "x"], "web": ["x"], "am 2": ["prod"], "broken": ["b"]}`)
		case "/v1/health/service/am":
			_, _ = fmt.Fprintf(w, "["+instance+","+instance+"]", "", `{"Status": "passing"}, {"Status": "critical"}, {"Status": "warning"}`, "192.0.2.2", "")
		case "/v1/health/service/am 2":
			_, _ = fmt.Fprintf(w, "["+instance+","+instance+"]", "192.0.2.3", `{"Status": "critical", "CheckID": "_service_maintenance:x"}`, "192.0.2.4", `{"Status": "warning"}`)
		case "/v1/health/service/web":
			_, _ = io.WriteString(w, `[]`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()
	address := strings.TrimPrefix(server.URL, "http://")
	all := []string{}
	for _, name := range strings.Fields("address node dc service service_address service_port service_id health tags metadata_zone_a service_metadata_v tagged_address_lan namespace partition") {
		all = append(all, "__meta_consul_"+name)
	}
	for _, tt := range []struct {
		fields   string
		want     []string
		requests []string
	}{
		{"services: [am]", []string{
			"http://192.0.2.1:9093/192.0.2.1~n1~dc1~am~~9093~id1~critical~,prod,x,~z~1~192.0.2.9~ns1~p1",
			"http://192.0.2.2:9093/192.0.2.1~n1~dc1~am~192.0.2.2~9093~id1~passing~,prod,x,~z~1~192.0.2.9~ns1~p1",
		}, []string{"/v1/health/service/am?stale="}},
		{"tags: [prod], tag_separator: ';', path_prefix: /consul/, datacenter: dc2, namespace: n, partition: p, node_meta: {b: c, a: b}, filter: f, health_filter: h, allow_stale: false", []string{
			"http://192.0.2.1:9093/192.0.2.1~n1~dc1~am~~9093~id1~critical~;prod;x;~z~1~192.0.2.9~ns1~p1",
			"http://192.0.2.2:9093/192.0.2.1~n1~dc1~am~192.0.2.2~9093~id1~passing~;prod;x;~z~1~192.0.2.9~ns1~p1",
			"http://192.0.2.3:9093/192.0.2.1~n1~dc1~am%202~192.0.2.3~9093~id1~maintenance~;prod;x;~z~1~192.0.2.9~ns1~p1",
			"http://192.0.2.4:9093/192.0.2.1~n1~dc1~am%202~192.0.2.4~9093~id1~warning~;prod;x;~z~1~192.0.2.9~ns1~p1",
		}, []string{
			"/consul/v1/catalog/services?dc=dc2&filter=f&node-meta=a%3Ab&node-meta=b%3Ac&ns=n&partition=p",
			"/consul/v1/health/service/am%202?dc=dc2&filter=h&node-meta=a%3Ab&node-meta=b%3Ac&ns=n&partition=p&tag=prod",
			"/consul/v1/health/service/am?dc=dc2&filter=h&node-meta=a%3Ab&node-meta=b%3Ac&ns=n&partition=p&tag=prod",
		}},
		{"services: [web, am], tags: [x, prod]", nil, []string{"/v1/catalog/services?stale=", "/v1/health/service/am?stale=&tag=x&tag=prod"}},
		{"services: [web, other], filter: f", []string{}, []string{"/v1/catalog/services?filter=f&stale=", "/v1/health/service/web?stale="}},
	} {
		requests = nil
		got, status := discover(t, "consul_sd_configs: [{server: '"+address+"', token: t0k, "+tt.fields+"}], "+labelsInPath(all...), nil)
		slices.Sort(requests)
		if tt.want != nil && !reflect.DeepEqual(got, tt.want) || !reflect.DeepEqual(requests, tt.requests) || status.LastError != "" || header.Get("X-Consul-Token") != "t0k" {
			t.Errorf("%s:\n%v\nwant %v\nrequests %v\nwant %v\n%+v", tt.fields, got, tt.want, requests, tt.requests, status)
		}
	}
	// A part of the services is not enough: the servers of the others would be removed.
	if got, status := discover(t, "consul_sd_configs: [{server: '"+address+"'}]", nil); len(got) != 0 || !strings.Contains(status.LastError, `service "broken": HTTP status 500`) {
		t.Errorf("servers = %v, %+v", got, status)
	}
}

func TestDiscoveryConfigErrors(t *testing.T) {
	for fields, want := range map[string]string{
		"static_configs: [{targets: [a]}], url: 'http://a'":    "static_configs cannot be used with url",
		"scheme: https, url: 'http://a'":                       "scheme is only for the servers of a discovery",
		"relabel_configs: [], url: 'http://a', path_prefix: x": "path_prefix is only for the servers of a discovery",
		"path_prefix: x":                                                   "url is required",
		"static_configs: []":                                               "the discovery is empty",
		"static_configs: [{labels: {a: b}}]":                               "targets is required",
		"static_configs: [{targets: ['']}]":                                "targets must not have an empty text",
		"static_configs: [{targets: [a]}], scheme: ftp":                    `unknown scheme "ftp"`,
		"static_configs: [{targets: [a]}], relabel_configs: [{action: x}]": `unknown action "x"`,
		"file_sd_configs: [{}]":                                            "files is required",
		"file_sd_configs: [{files: [a], refresh_interval: 1ms}]":           "refresh_interval must be at least 1s",
		"http_sd_configs: [{}]":                                            "url is required",
		"http_sd_configs: [{url: 'http://u:s3cret@h'}]":                    "the url must not hold credentials",
		"http_sd_configs: [{url: 'http://h', tls: {}}]":                    "tls requires an https url",
		"dns_sd_configs: [{names: []}]":                                    "names is required",
		"dns_sd_configs: [{names: [a], port: 1}]":                          "port is not allowed with the type SRV",
		"dns_sd_configs: [{names: [a], type: A}]":                          "a port between 1 and 65535 is required with the type A",
		"dns_sd_configs: [{names: [a], type: MX, port: 1}]":                `unknown type "MX"`,
		"consul_sd_configs: [{server: 'http://u:s3cret@h'}]":               "invalid server, want host:port",
		"consul_sd_configs: [{server: ''}]":                                "invalid server, want host:port",
		"consul_sd_configs: [{token: s3cret, bearer_token: s3cret}]":       "token cannot be used with bearer_token",
		"consul_sd_configs: [{username: a, basic_auth: {username: b}}]":    "username cannot be used with basic_auth",
		"consul_sd_configs: [{password: s3cret}]":                          "username is required",
		"consul_sd_configs: [{services: ['']}]":                            "services must not have an empty text",
		"kubernetes_sd_configs: [{role: pod}]":                             `unknown field "kubernetes_sd_configs"`,
	} {
		if _, err := parseServer(t, "alertmanagers", fields); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: error = %v, want %q", fields, err, want)
		}
	}
	if _, err := parseServer(t, "datasources", "dns_sd_configs: [{names: [a]}], tls: {insecure_skip_verify: true}"); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if _, err := parseServer(t, "remote_write", "dns_sd_configs: [{names: [a]}]"); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Errorf("error = %v", err)
	}
	missing := httpclient.Config{URL: &url.URL{}, TLS: httpclient.TLS{CAFile: "/does/not/exist"}}
	for name, c := range map[string]discovery.Config{"http": {HTTP: []discovery.HTTP{{Config: missing}}}, "consul": {Consul: []discovery.Consul{{Config: missing}}}} {
		if _, err := discovery.New(c, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), name+"_sd_configs: ") {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	log := slog.New(slog.DiscardHandler)
	if _, err := notify.New([]notify.Config{{Name: "a", Config: missing, Discovery: &discovery.Config{}}}, nil, nil, "", log); err == nil {
		t.Error("no error for the CA of the Alertmanagers")
	}
	if _, err := datasource.New(datasource.Config{Name: "a", Config: missing, Discovery: &discovery.Config{}}, log); err == nil {
		t.Error("no error for the CA of the data source")
	}
}

// setTargets replaces the file of a discovery at once.
func setTargets(t *testing.T, path string, addresses ...string) {
	t.Helper()
	data, err := json.Marshal([]discovery.Group{{Targets: addresses}})
	if err != nil {
		t.Fatal(err)
	}
	data = bytesReplaceKeys(data)
	if err := os.WriteFile(path+".new", data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func bytesReplaceKeys(data []byte) []byte {
	return []byte(strings.NewReplacer(`"Targets"`, `"targets"`, `"Labels"`, `"labels"`).Replace(string(data)))
}

// hosts lists the hosts of the alerts that an Alertmanager received, with those resolved.
func (am *fakeAlertmanager) hosts() string {
	found := map[string]bool{}
	for _, request := range am.all() {
		for _, a := range request {
			name := a.Labels["host"]
			if a.EndsAt.Before(time.Now()) {
				name += " resolved"
			}
			found[name] = true
		}
	}
	list := []string{}
	for name := range found {
		list = append(list, name)
	}
	slices.Sort(list)
	return strings.Join(list, ", ")
}

func TestDiscoveredAlertmanagers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sd.json")
	first, second := newAlertmanager(t), newAlertmanager(t)
	setTargets(t, path, first.URL)
	settings := func() []notify.Config {
		return []notify.Config{{Name: "am", Config: httpclient.Config{Timeout: 5 * time.Second}, Discovery: &discovery.Config{
			Scheme: "http", PathLabel: discovery.AlertsPath, Files: []discovery.Files{{Patterns: []string{path}, Refresh: 20 * time.Millisecond}},
		}}}
	}
	create := func(logs io.Writer) *notify.Manager {
		m, err := notify.New(settings(), nil, nil, "", slog.New(slog.NewTextHandler(logs, nil)))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	logs := &safeBuffer{}
	m := create(logs)
	names := func() string {
		list := []string{}
		for _, s := range m.Status() {
			list = append(list, s.Name)
		}
		return strings.Join(list, " ")
	}
	// The alerts sent before the first answer of the discovery are not lost.
	m.Send(firing("early"))
	stop := runInBackground(m.Run)
	defer func() { stop() }()
	waitFor(t, "early alert", func() bool { return first.hosts() == "early" })
	resolved := firing("ended")
	resolved.EndsAt = time.Now().Add(-time.Second)
	expired := firing("expired")
	expired.ExpiresAt = time.Now().Add(-time.Second)
	m.Send(firing("late"), resolved, expired)
	waitFor(t, "alerts", func() bool { return first.hosts() == "early, ended resolved, late" })

	// A new one receives the current alerts, and the known one nothing more.
	count := first.count()
	setTargets(t, path, first.URL, second.URL)
	waitFor(t, "alerts of the new one", func() bool { return second.hosts() == "early, ended resolved, late" })
	if first.count() != count {
		t.Errorf("%d requests to the known one, want %d", first.count(), count)
	}
	host := func(am *fakeAlertmanager) string { return "am/" + strings.TrimPrefix(am.URL, "http://") }
	if got := names(); !strings.Contains(got, host(first)) || !strings.Contains(got, host(second)) {
		t.Errorf("names = %s", got)
	}

	// A failure of the discovery changes nothing. A program that writes the file empties it
	// first.
	for _, content := range []string{"", "{"} {
		failures := m.Discoveries()["am"].Failures
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "failure", func() bool { return m.Discoveries()["am"].Failures > failures+2 })
	}
	if s := m.Discoveries()["am"]; s.Targets != 2 || s.LastError == "" || strings.Count(logs.String(), "discovery failed") != 2 { // Once for each error.
		t.Errorf("status = %+v, logs = %s", s, logs)
	}

	// The one that disappears receives nothing more.
	setTargets(t, path, second.URL)
	waitFor(t, "removal", func() bool { return names() == host(second) })
	if s := m.Discoveries()["am"]; s.LastError != "" || !strings.Contains(logs.String(), "discovery works again") {
		t.Errorf("status = %+v, logs = %s", s, logs)
	}
	count = first.count()
	m.Send(firing("last"))
	waitFor(t, "last alert", func() bool { return strings.Contains(second.hosts(), "last") })
	if first.count() != count {
		t.Error("the removed Alertmanager still receives alerts")
	}

	// The requests that failed are not tried again once it is removed.
	refusing := newAlertmanager(t, slices.Repeat([]int{503}, 50)...)
	setTargets(t, path, second.URL, refusing.URL)
	waitFor(t, "failed request", func() bool { return refusing.count() > 0 })
	setTargets(t, path, second.URL)
	waitFor(t, "removal", func() bool { return names() == host(second) })
	count = refusing.count()
	time.Sleep(1500 * time.Millisecond) // The first new attempt is after 1 s.
	if refusing.count() > count {
		t.Error("the removed Alertmanager still receives the alerts that wait")
	}

	// After a reload, those found are used at once, even if the discovery fails.
	stop()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	previous := m
	sent := previous.Status()[0].Sent
	m = create(io.Discard)
	m.Adopt(previous)
	count = second.count()
	stop = runInBackground(m.Run)
	m.Send(firing("reloaded"))
	waitFor(t, "alert after the reload", func() bool { return strings.Contains(second.hosts(), "reloaded") })
	if second.count() != count+1 || m.Status()[0].Sent != sent+1 {
		t.Errorf("%d requests, want %d; %+v", second.count(), count+1, m.Status())
	}
	stop()

	// With other settings, the alerts are still known.
	previous = m
	path = filepath.Join(t.TempDir(), "other.json")
	third := newAlertmanager(t)
	setTargets(t, path, third.URL+"/a", third.URL+"/b")
	m = create(io.Discard)
	m.Adopt(previous)
	if got := names(); got != "" {
		t.Errorf("%s is still used with other settings", got)
	}
	stop = runInBackground(m.Run)
	waitFor(t, "alerts of the other file", func() bool { return strings.Contains(third.hosts(), "early") && third.count() == 2 })
	if got := names(); got != host(third)+" "+host(third)+"#2" {
		t.Errorf("names = %s", got)
	}
}

func TestDiscoveredDatasource(t *testing.T) {
	type instance struct {
		*httptest.Server
		mu     sync.Mutex
		status int
		count  int
	}
	create := func(name string) *instance {
		s := &instance{status: 200}
		s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.count++
			w.WriteHeader(s.status)
			_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"name":"`+name+`"},"value":[1,"1"]}]}}`)
		}))
		t.Cleanup(s.Close)
		return s
	}
	set := func(s *instance, status int) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.status = status
	}
	a, b := create("a"), create("b")
	if a.URL > b.URL {
		a, b = b, a // The first address is used first.
	}
	path := filepath.Join(t.TempDir(), "sd.json")
	settings := datasource.Config{Name: "d", Type: datasource.Prometheus, Config: httpclient.Config{Timeout: 200 * time.Millisecond}, Discovery: &discovery.Config{
		Scheme: "http", PathLabel: discovery.PathPrefix, Files: []discovery.Files{{Patterns: []string{path}, Refresh: 20 * time.Millisecond}},
	}}
	open := func() *datasource.Client {
		c, err := datasource.New(settings, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	client := open()
	query := func() error {
		_, err := client.Query(context.Background(), datasource.Query{Expr: "up", Time: evalTime})
		return err
	}
	// Without an answer of the discovery, a query fails: its result is unknown.
	if err := query(); err == nil || !strings.Contains(err.Error(), "the discovery finds no server") || client.Address() != "" {
		t.Errorf("error = %v, address = %q", err, client.Address())
	}
	stop := runInBackground(client.Run)
	defer func() { stop() }()
	waitFor(t, "failure", func() bool { return client.Discovery().Failures > 0 })
	if err := query(); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Errorf("error = %v, want the one of the discovery", err)
	}
	setTargets(t, path, b.URL, a.URL)
	waitFor(t, "servers", func() bool { return client.Address() != "" })
	expect := func(what string, used *instance, failed bool) {
		t.Helper()
		other := a
		if used == a {
			other = b
		}
		before := other.count
		if err := query(); (err != nil) != failed {
			t.Errorf("%s: error = %v", what, err)
		}
		if client.Address() != used.URL {
			t.Errorf("%s: address = %s, want %s", what, client.Address(), used.URL)
		}
		if !failed && other.count > before+1 {
			t.Errorf("%s: the other server has %d queries", what, other.count-before)
		}
	}
	expect("first", a, false)
	set(a, 422) // The query is wrong: another server would say the same.
	before := b.count
	expect("wrong query", a, true)
	if b.count != before {
		t.Error("a wrong query is sent to the other server")
	}
	for _, status := range []int{502, 503, 504} {
		set(a, status)
		expect("failover", b, false)
		set(b, status)
		set(a, 200)
		expect("failover back", a, false)
		set(b, 200)
	}
	set(a, 503)
	expect("failover", b, false)
	set(a, 200)
	count := a.count
	expect("same server while it works", b, false)
	if a.count != count {
		t.Error("the queries go back to the first server")
	}

	// The server in use disappears, then comes back.
	setTargets(t, path, a.URL)
	waitFor(t, "removal", func() bool { return client.Address() == a.URL })
	expect("removal", a, false)
	setTargets(t, path, a.URL, b.URL)
	waitFor(t, "both", func() bool { return client.Discovery().Targets == 2 })
	set(a, 503)
	expect("failover", b, false)
	set(a, 200)

	// A reload keeps the server.
	stop()
	previous := client
	client = open()
	client.Adopt(previous)
	expect("reload", b, false)
	stop = runInBackground(client.Run)
	b.Close()
	expect("server down", a, false)
	set(a, 503)
	if err := query(); err == nil || !strings.Contains(err.Error(), "no server is available: ") || strings.Count(err.Error(), "127.0.0.1") < 2 {
		t.Errorf("error = %v, want both", err)
	}
	setTargets(t, path)
	waitFor(t, "no server", func() bool { return client.Address() == "" })
	if err := query(); err == nil || !strings.Contains(err.Error(), "the discovery finds no server") {
		t.Errorf("error = %v", err)
	}
}

func TestServiceDiscovery(t *testing.T) {
	m, am := newMetrics(t, map[string][]string{"up": {"a"}}), newAlertmanager(t)
	host := func(address string) string { return strings.TrimPrefix(address, "http://") }
	path := filepath.Join(t.TempDir(), "sd.json")
	setTargets(t, path, host(m.URL))
	conf := "evaluation_interval: 50ms\nresend_delay: 1s\ndatasources: [{name: m, type: prometheus, file_sd_configs: [{files: ['" + path + "']}]}]\n" +
		"alertmanagers: [{name: am, static_configs: [{targets: ['" + host(am.URL) + "']}]}, {name: none, file_sd_configs: [{files: [/does/not/exist]}]}]\n"
	r := startService(t, conf, map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up")})
	waitFor(t, "alert", func() bool { return am.hosts() == "a" })
	waitFor(t, "check", func() bool { return r.sources()["m"].State == "up" })
	if s := r.sources()["m"]; s.Address != m.URL {
		t.Errorf("source = %+v", s)
	}
	for _, line := range []string{
		`bealerted_discovery_servers{kind="datasource",name="m"} 1`, `bealerted_discovery_servers{kind="alertmanager",name="am"} 1`, `bealerted_discovery_servers{kind="alertmanager",name="none"} 0`,
		`bealerted_discovery_failures_total{kind="alertmanager",name="none"} 1`, `bealerted_discovery_failures_total{kind="datasource",name="m"} 0`,
	} {
		if !r.metric(line) {
			t.Errorf("no metric %s", line)
		}
	}
	if _, body := r.request("GET", "/api/ui/v1/status"); !strings.Contains(body, `{"name":"am","servers":1,"error":""}`) || !strings.Contains(body, `{"name":"none","servers":0,"error":"file_sd_configs: `) || !strings.Contains(body, `"name":"am/`+host(am.URL)) {
		t.Errorf("status = %s", body)
	}
	if _, body := r.request("GET", "/api/ui/v1/datasources"); !strings.Contains(body, `"discovery":{"servers":1,"error":""}`) {
		t.Errorf("sources = %s", body)
	}
	// The servers found are kept by a reload, even if the discovery fails now.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	r.reload()
	count := m.count("up")
	waitFor(t, "evaluation after the reload", func() bool { return m.count("up") > count+2 })
	if s := r.sources()["m"]; r.alerts() != "A/a:firing" || s.Failures > 0 || s.State != "up" {
		t.Errorf("alerts = %s, source = %+v", r.alerts(), s)
	}
}

// updates runs a discovery until a function returns, and keeps the servers of each update.
func updates(ctx context.Context, t *testing.T, c discovery.Config, during func(count func() int)) []string {
	t.Helper()
	d, err := discovery.New(c, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu   sync.Mutex
		list []string
		wg   sync.WaitGroup
	)
	ctx, cancel := context.WithCancel(ctx)
	wg.Go(func() {
		d.Run(ctx, func(targets []*url.URL) {
			mu.Lock()
			defer mu.Unlock()
			list = append(list, fmt.Sprint(targets))
		})
	})
	during(func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(list)
	})
	cancel()
	wg.Wait()
	return list
}

func TestDiscoveryUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sd.json")
	files := discovery.Config{Scheme: "http", Files: []discovery.Files{{Patterns: []string{path}, Refresh: time.Hour}}}
	synctest.Test(t, func(t *testing.T) {
		got := updates(t.Context(), t, files, func(count func() int) {
			synctest.Wait()
			setTargets(t, path, "a:1")
			// A failure is tried again sooner than the interval.
			time.Sleep(6 * time.Second)
			synctest.Wait()
			if count() != 2 {
				t.Errorf("%d updates soon after the failure, want 2", count())
			}
			setTargets(t, path, "b:1", "a:1")
			time.Sleep(50 * time.Minute)
			synctest.Wait()
			if count() != 2 {
				t.Errorf("%d updates before the interval, want 2", count())
			}
			// Then nothing changes.
			time.Sleep(5 * time.Hour)
		})
		if want := []string{"[]", "[http://a:1]", "[http://a:1 http://b:1]"}; !reflect.DeepEqual(got, want) {
			t.Errorf("updates = %v, want %v", got, want)
		}
	})

	// An empty first answer waits for the other mechanisms: they may find servers.
	setTargets(t, path)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		_, _ = io.WriteString(w, `[{"targets": ["c:1"]}]`)
	}))
	defer server.Close()
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	files.HTTP = []discovery.HTTP{{Config: httpclient.Config{URL: address, Timeout: 5 * time.Second}, Refresh: time.Hour}}
	got := updates(context.Background(), t, files, func(count func() int) {
		waitFor(t, "servers", func() bool { return count() > 0 })
	})
	if !reflect.DeepEqual(got, []string{"[http://c:1]"}) {
		t.Errorf("updates = %v, want only one", got)
	}
}

func TestReplayDiscovery(t *testing.T) {
	server, storage := newPast(t), newStorage(t)
	conf := strings.Replace(pastConf("prometheus", server.URL, storage.URL), "url: '"+server.URL+"'", "static_configs: [{targets: ['"+server.URL+"']}]", 1)
	options := evaluation.ReplayOptions{From: replayStart, To: replayStart.Add(time.Hour), MaxPoints: 100}
	if logs, err := replayRules(t, conf, ruleGroup("g", "record: r, expr: 'a'"), options); err != nil || storage.count() == 0 {
		t.Errorf("error = %v, %d requests\n%s", err, storage.count(), logs)
	}
}
