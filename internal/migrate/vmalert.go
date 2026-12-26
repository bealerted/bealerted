package migrate

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/VictoriaMetrics/VictoriaMetrics/lib/flagutil"
	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v3"
	"golang.org/x/crypto/bcrypt"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/files"
	"github.com/bealerted/bealerted/internal/rules"
)

// vmalertUsed are the options that the code below reads, except the switches.
var vmalertUsed = func() map[string]bool {
	used := map[string]bool{}
	for _, name := range []string{
		"rule", "rule.templates", "rule.resendDelay", "rule.defaultRuleType", "evaluationInterval", "external.label", "external.url",
		"notifier.config", "notifier.sendTimeout", "remoteWrite.sendTimeout", "datasource.queryTimeout", "datasource.roundDigits", "httpListenAddr",
		"httpAuth.username", "httpAuth.password", "tlsCertFile", "tlsKeyFile", "tlsMinVersion",
	} {
		used[name] = true
	}
	for _, server := range []string{"datasource", "notifier", "remoteWrite", "remoteRead"} {
		for _, name := range []string{
			"url", "headers", "basicAuth.username", "basicAuth.password", "basicAuth.passwordFile", "bearerToken", "bearerTokenFile",
			"tlsCAFile", "tlsCertFile", "tlsKeyFile", "tlsServerName",
		} {
			used[server+"."+name] = true
		}
	}
	return used
}()

// vmalertSwitches need no value. The last ones are only here to read the command line.
var vmalertSwitches = []string{
	"datasource.appendTypePrefix", "datasource.tlsInsecureSkipVerify", "notifier.tlsInsecureSkipVerify", "remoteWrite.tlsInsecureSkipVerify",
	"remoteRead.tlsInsecureSkipVerify", "remoteRead.disablePathAppend", "remoteWrite.disablePathAppend", "notifier.blackhole", "tls",
}

// vmalertDefaults are what bealerted does too, or what changes nothing.
var vmalertDefaults = map[string][]string{
	"datasource.queryStep": {"5m", "5m0s", "300s"}, "rule.evalDelay": {"30s"}, "remoteRead.lookback": {"1h", "1h0m0s", "60m"},
	"rule.resultsLimit": {"0"}, "rule.maxResolveDuration": {"0", "0s"}, "datasource.disableStepParam": {"false"}, "disableAlertgroupLabel": {"false"},
	"rule.validateExpressions": {"true"}, "rule.validateTemplates": {"true"}, "configCheckInterval": {"0", "0s"}, "dryRun": {"false"},
	"envflag.enable": {"false"}, "clusterMode": {"false"}, "mtls": {"false"}, "httpListenAddr.useProxyProtocol": {"false"},
	"notifier.sanitizeLabelNames": {"true"},
}

const noOAuth = "bealerted has no OAuth 2.0 for its servers: use a proxy, or another authentication"

// vmalertMissing has the options without equivalent, and what to do. A name that ends with a dot
// is for all those that start with it.
var vmalertMissing = map[string]string{
	"datasource.queryStep":            "bealerted uses 5m with VictoriaMetrics, and nothing with Prometheus: check the queries of data that is written less often",
	"datasource.disableStepParam":     "use --datasource-type prometheus, which sends no step",
	"datasource.oauth2.":              noOAuth,
	"notifier.oauth2.":                noOAuth,
	"remoteWrite.oauth2.":             noOAuth,
	"remoteRead.oauth2.":              noOAuth,
	"rule.evalDelay":                  "write eval_delay in the groups. The default is 30s too with VictoriaMetrics",
	"rule.maxResolveDuration":         "Alertmanager ends an alert without news after its resolve_timeout, and bealerted sends the ends",
	"rule.resultsLimit":               "write limit in the groups",
	"rule.validateExpressions":        "bealerted always checks the expressions",
	"rule.validateTemplates":          "bealerted always checks the templates",
	"disableAlertgroupLabel":          "the alerts always have the label alertgroup: remove it with a labeldrop in alert_relabel_configs, except from the series",
	"external.alert.source":           "the link of an alert is its rule in ba-ui",
	"remoteRead.lookback":             "bealerted reads the state of the last hour",
	"notifier.sanitizeLabelNames":     "the names of the labels do not change",
	"configCheckInterval":             "ask for a reload after a change, with SIGHUP or POST /-/reload",
	"dryRun":                          "use ba-tool check",
	"replay.":                         "use ba-tool replay",
	"envflag.enable":                  "the options in the variables of the environment are not read: write them in the command",
	"envflag.prefix":                  "the options in the variables of the environment are not read: write them in the command",
	"http.pathPrefix":                 "bealerted answers at the root: the proxy must remove the prefix",
	"httpListenAddr.useProxyProtocol": "there is no such setting",
	"metricsAuthKey":                  "use basic_auth_users in the section web, which protects all the API",
	"reloadAuthKey":                   "use basic_auth_users in the section web, which protects all the API",
	"pprofAuthKey":                    "bealerted has no pprof",
	"flagsAuthKey":                    "bealerted does not show its options",
	"mtls":                            "write client_auth_type and client_ca_file in tls_server_config, in the section web",
	"mtlsCAFile":                      "write client_auth_type and client_ca_file in tls_server_config, in the section web",
	"tlsCipherSuites":                 "write cipher_suites in tls_server_config, in the section web",
	"tlsAutocert":                     "use the files of a certificate, or a proxy",
	"pushmetrics.":                    "the metrics are read at /metrics",
	"clusterMode":                     "use a data source for each tenant",
	"defaultTenant.":                  "use a data source for each tenant",
	"s3.":                             "the files of the rules must be on the disk",
	"remoteWrite.retryMaxTime":        "bealerted tries again until the server answers, and keeps what is waiting in memory",
}

// tuning are the options, or their start, that only change the performance, the logs or the page.
var tuning = []string{
	"logger", "memory.", "blockcache.", "internStringC", "internStringD", "internStringM", "fs.", "filestream.", "http.", "secret.flags", "license", "eula", "version", "enableTCP6", "group.maxStartDelay",
	"datasource.disableKeepAlive", "datasource.idleConnTimeout", "datasource.maxIdleConnections", "datasource.showURL",
	"notifier.showURL", "notifier.suppressDuplicateTargetErrors", "remoteRead.showURL", "remoteRead.idleConnTimeout", "remoteWrite.showURL",
	"remoteWrite.concurrency", "remoteWrite.flushInterval", "remoteWrite.idleConnTimeout", "remoteWrite.max", "remoteWrite.retryMinInterval",
	"rule.stripFilePath", "rule.updateEntriesLimit", "vmalert.", "healthcheck", "metrics.exposeMetadata", "promscrape.",
}

// flags has the values of the options. Those that vmalert reads as a list have several.
type flags map[string][]string

// text is the last value: vmalert does the same.
func (f flags) text(name string) string {
	if all := f[name]; len(all) > 0 {
		return all[len(all)-1]
	}
	return ""
}

func (f flags) list(name string) []string {
	var list flagutil.ArrayString
	for _, text := range f[name] {
		_ = list.Set(text) // It never fails.
	}
	return list
}

// at is the value for the server of this index: a single value is for all of them.
func (f flags) at(name string, i int) string {
	list := flagutil.ArrayString(f.list(name))
	return list.GetOptionalArg(i)
}

func isTrue(text string) bool {
	value, err := strconv.ParseBool(text)
	return err == nil && value
}

func (m *migration) vmalert(c Command) error {
	given, err := c.options(func(name string) bool {
		_, other := vmalertDefaults[name]
		return slices.Contains(vmalertSwitches, name) || other && slices.ContainsFunc(vmalertDefaults[name], func(v string) bool { return v == "true" || v == "false" })
	})
	if err != nil {
		return err
	}
	f := flags{}
	for _, o := range given {
		f[o.name] = append(f[o.name], o.value)
		m.vmalertOption(o)
	}

	if !m.receives {
		m.external("-external.url", f.text("external.url"))
	} else if f.text("external.url") != "" {
		m.missing("-external.url", "bealerted has one external_url, for the links of the notifications: the one of Alertmanager is used")
	}
	if err := m.duration(f, "evaluationInterval", "evaluation_interval"); err != nil {
		return err
	}
	if resend := f.text("rule.resendDelay"); resend != "" {
		if d, err := time.ParseDuration(resend); err == nil && d < time.Second {
			m.missing("-rule.resendDelay", "bealerted sends an alert again every minute by default, and every second at most")
		} else if err := m.duration(f, "rule.resendDelay", "resend_delay"); err != nil {
			return err
		}
	}
	labels := newMapping()
	for _, text := range f.list("external.label") {
		if text == "" {
			continue
		}
		name, value, ok := strings.Cut(text, "=")
		if !ok || name == "" {
			return fmt.Errorf("%s: -external.label needs name=value", VMAlert)
		}
		// An explicitly empty label is still part of the configuration.
		n := &yaml.Node{}
		n.SetString(value)
		labels.set(name, n)
	}
	m.root.set("external_labels", labels)
	patterns := m.local("-rule", f.list("rule"))
	m.root.set("rule_files", patterns)
	m.root.set("rule_templates", m.local("-rule.templates", f.list("rule.templates")))
	if err := m.datasources(f, patterns); err != nil {
		return err
	}
	if err := m.notifiers(f); err != nil {
		return err
	}
	return m.protection(f)
}

// vmalertOption tells what the rest of the code does not use.
func (m *migration) vmalertOption(o option) {
	name := "-" + o.name
	if vmalertUsed[o.name] || slices.Contains(vmalertSwitches, o.name) || slices.Contains(vmalertDefaults[o.name], o.value) || o.value == "" {
		return
	}
	if server, ok := strings.CutSuffix(o.name, ".basicAuth.usernameFile"); ok {
		m.missing(name, "write the username in basic_auth, for the server of -"+server+".url")
		return
	}
	for start, advice := range vmalertMissing {
		if o.name == start || strings.HasSuffix(start, ".") && strings.HasPrefix(o.name, start) {
			m.missing(name, advice)
			return
		}
	}
	if hasPrefix(o.name, tuning...) {
		m.Unneeded = append(m.Unneeded, name)
		return
	}
	m.missing(name, "ba-tool does not know this option")
}

func (m *migration) duration(f flags, option, field string) error {
	text := f.text(option)
	if text == "" {
		return nil
	}
	d, err := time.ParseDuration(text)
	if err != nil {
		return fmt.Errorf("%s: -%s is not a duration such as 30s or 1m", VMAlert, option)
	}
	m.root.set(field, model.Duration(d).String())
	return nil
}

// local returns the paths of files that are on the disk.
func (m *migration) local(option string, patterns []string) []string {
	var list []string
	for _, pattern := range patterns {
		if strings.Contains(pattern, "://") {
			m.missing(option, "an address is not possible: the files must be on the disk")
		} else if pattern != "" {
			list = append(list, m.path(m.from, pattern))
		}
	}
	return list
}

// types returns the types of the groups of the rules. It ignores the files that it cannot read: the
// check tells their problems.
func (m *migration) types(patterns []string) map[string]bool {
	found := map[string]bool{}
	for _, pattern := range patterns {
		if !filepath.IsAbs(pattern) {
			pattern = filepath.Join(m.to, pattern)
		}
		paths, _ := files.Match(pattern)
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			var content struct {
				Groups []struct {
					Type string `yaml:"type"`
				} `yaml:"groups"`
			}
			if yaml.Unmarshal(data, &content) != nil {
				continue
			}
			for _, group := range content.Groups {
				found[group.Type] = true
			}
		}
	}
	return found
}

// connection reads the options of a server.
func (f flags) connection(m *migration, server string, i int) connection {
	get := func(name string) string {
		if server == "notifier" {
			return f.at(server+"."+name, i)
		}
		return f.text(server + "." + name)
	}
	c := connection{
		username: get("basicAuth.username"), password: get("basicAuth.password"), passwordFile: m.path(m.from, get("basicAuth.passwordFile")),
		token: get("bearerToken"), tokenFile: m.path(m.from, get("bearerTokenFile")), tls: newMapping(),
	}
	if text := get("headers"); text != "" {
		c.headers = strings.Split(text, "^^")
	}
	c.tls.set("ca_file", m.path(m.from, get("tlsCAFile")))
	c.tls.set("cert_file", m.path(m.from, get("tlsCertFile")))
	c.tls.set("key_file", m.path(m.from, get("tlsKeyFile")))
	c.tls.set("server_name", get("tlsServerName"))
	if isTrue(get("tlsInsecureSkipVerify")) {
		c.tls.set("insecure_skip_verify", true)
	}
	return c
}

// The names of the servers, which vmalert does not have.
const (
	metricsName = "metrics"
	logsName    = "logs"
	stateName   = "state"
)

func (m *migration) datasources(f flags, patterns []string) error {
	address := f.text("datasource.url")
	if address == "" {
		return fmt.Errorf("%s: -datasource.url is required", VMAlert)
	}
	types := m.types(patterns)
	byDefault := f.text("rule.defaultRuleType")
	logs := types[rules.TypeLogs] || byDefault == rules.TypeLogs && (types[""] || len(types) == 0)
	metrics := !logs || types[rules.TypeMetrics] || byDefault != rules.TypeLogs && types[""]
	// The groups without type only use the logs if there is nothing else.
	const writeType = "write type: vlogs in the groups that have no type"
	if byDefault == rules.TypeLogs && metrics && types[""] {
		m.missing("-rule.defaultRuleType", writeType)
	} else if byDefault != "" && byDefault != rules.TypeLogs && byDefault != rules.TypeMetrics {
		m.missing("-rule.defaultRuleType", "bealerted has no rules of this type")
	}
	// It is also about the queries, not only about -remoteRead.url.
	whole := isTrue(f.text("remoteRead.disablePathAppend"))
	var list []mapping
	add := func(name string, kind datasource.Type, server, address, path string) {
		one := newMapping()
		one.set("name", name)
		one.set("type", string(kind))
		c := f.connection(m, server, 0)
		if whole {
			// The query belongs to the base URL, even when it contains a path.
			endpoint, query, hasQuery := strings.Cut(address, "?")
			endpoint = strings.TrimRight(endpoint, "/")
			base, ok := strings.CutSuffix(endpoint, "/api/v1/query")
			if !ok {
				base, ok = strings.CutSuffix(endpoint, "/select/logsql/stats_query")
			}
			if !ok {
				m.missing("-remoteRead.disablePathAppend", "bealerted adds /api/v1/query, or the path of VictoriaLogs, to the url")
			} else {
				address = base
				if hasQuery {
					address += "?" + query
				}
			}
		}
		if digits := f.text("datasource.roundDigits"); digits != "" && digits != "0" && kind == datasource.VictoriaMetrics && server == "datasource" {
			separator := "?"
			if strings.Contains(address, "?") {
				separator = "&"
			}
			address += separator + "round_digits=" + digits
		}
		if m.address(one, "-"+server+".url", address, path, true, &c) {
			one.set("timeout", f.text("datasource.queryTimeout"))
			m.connect(one, c)
			list = append(list, one)
		}
	}
	kind := datasource.VictoriaMetrics
	if m.DatasourceType != "" {
		kind = datasource.Type(m.DatasourceType)
	} else if metrics {
		m.note("The data source has the type victoriametrics. If it is a Prometheus, start again with --datasource-type prometheus.")
	}
	if metrics {
		path := ""
		if isTrue(f.text("datasource.appendTypePrefix")) {
			path = "/prometheus"
		}
		add(metricsName, kind, "datasource", address, path)
	}
	if logs {
		add(logsName, datasource.VictoriaLogs, "datasource", address, "")
	}
	written := m.remoteWrite(f)
	if state := f.text("remoteRead.url"); state != "" && written && strings.TrimSuffix(state, "/") != strings.TrimSuffix(address, "/") {
		switch {
		case metrics:
			m.missing("-remoteRead.url", "bealerted reads the state of the alerts from the data source of the rules. If it is not there, add a data source and its name in restore_from, then datasource in each group")
		case types[""] || len(types) == 0:
			m.missing("-remoteRead.url", writeType+", then add this server to datasources: bealerted reads the state of the alerts there")
		default:
			add(stateName, kind, "remoteRead", state, "")
		}
	}
	m.root.set("datasources", list)
	return nil
}

func (m *migration) remoteWrite(f flags) bool {
	address := f.text("remoteWrite.url")
	if address == "" {
		return false
	}
	path := "/api/v1/write"
	if isTrue(f.text("remoteWrite.disablePathAppend")) {
		path = ""
	}
	one, c := newMapping(), f.connection(m, "remoteWrite", 0)
	one.set("name", metricsName)
	if !m.address(one, "-remoteWrite.url", address, path, false, &c) {
		return false
	}
	one.set("timeout", f.text("remoteWrite.sendTimeout"))
	m.connect(one, c)
	m.root.set("remote_write", []mapping{one})
	return true
}

func (m *migration) notifiers(f flags) error {
	addresses, file := f.list("notifier.url"), f.text("notifier.config")
	switch {
	case m.receives:
		if len(addresses) > 0 || file != "" {
			m.note("The alerts of the rules go to the routes: -notifier.url and -notifier.config are not used. If they were for another Alertmanager, add it to alertmanagers.")
		}
		return nil
	case file != "":
		return m.notifierFile(file)
	}
	if len(addresses) == 0 {
		m.note("There is no Alertmanager: the alerts are only logged.")
	}
	var list []mapping
	for i, address := range addresses {
		one, c := newMapping(), f.connection(m, "notifier", i)
		name := Alertmanager
		if len(addresses) > 1 {
			name = fmt.Sprintf("%s-%d", name, i+1)
		}
		one.set("name", name)
		if m.address(one, "-notifier.url", address, "", true, &c) {
			one.set("timeout", f.at("notifier.sendTimeout", i))
			m.connect(one, c)
			list = append(list, one)
		}
	}
	m.root.set("alertmanagers", list)
	return nil
}

// protection writes the section web.
func (m *migration) protection(f flags) error {
	listen := f.list("httpListenAddr")
	user, password := f.text("httpAuth.username"), f.text("httpAuth.password")
	secure := isTrue(f.at("tls", 0))
	if m.receives {
		if len(listen) > 0 || user != "" || secure {
			m.missing("-httpListenAddr, -httpAuth and -tls", "there is one API: the section web has what Alertmanager uses")
		}
		return nil
	}
	section := newMapping()
	switch {
	case len(listen) == 0:
		m.note("bealerted listens on localhost:8880, and vmalert on the port 8880 of all the addresses. If others need the API, write listen in the section web.")
	case strings.HasPrefix(listen[0], "unix:"):
		section.set("socket", m.path(m.from, strings.TrimPrefix(listen[0], "unix:")))
		section.set("listen", &yaml.Node{Kind: yaml.ScalarNode, Style: yaml.DoubleQuotedStyle})
	default:
		section.set("listen", listen[0])
	}
	if len(listen) > 1 {
		m.missing("-httpListenAddr", "only the first address is used: bealerted listens on one, and on a Unix socket")
	}
	if secure {
		certificate := newMapping()
		certificate.set("cert_file", m.path(m.from, f.at("tlsCertFile", 0)))
		certificate.set("key_file", m.path(m.from, f.at("tlsKeyFile", 0)))
		certificate.set("min_version", strings.ToUpper(f.at("tlsMinVersion", 0)))
		section.set("tls_server_config", certificate)
	}
	if user != "" {
		hash, err := m.hash(password)
		if err != nil {
			return err
		}
		users := newMapping()
		users.set(user, hash)
		section.set("basic_auth_users", users)
		m.note("bealerted keeps the hash of the password of the API, in basic_auth_users, and not the password.")
	}
	m.root.set("web", section)
	return nil
}

// hash reads a password, which may be in a file, and never shows it.
func (m *migration) hash(password string) (string, error) {
	const option = VMAlert + ": -httpAuth.password"
	if path, ok := strings.CutPrefix(password, "file://"); ok {
		if !filepath.IsAbs(path) {
			path = filepath.Join(m.from, path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("%s: %w", option, err)
		}
		password = strings.TrimRight(string(data), " \t\r\n")
	} else if hasPrefix(password, "http://", "https://", "%{") {
		return "", fmt.Errorf("%s: want the password itself, or a file, as only its hash is written", option)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("%s: %w", option, err)
	}
	return string(hash), nil
}

// notifierFile reads the file of -notifier.config.
func (m *migration) notifierFile(name string) error {
	path := name
	if !filepath.IsAbs(path) {
		path = filepath.Join(m.from, path)
	}
	root, err := read(path)
	if err != nil {
		return err
	}
	directory := filepath.Dir(path)
	common := document.Children(plain(root))
	where := " in " + filepath.Base(path)
	mechanisms := []string{"static_configs", "consul_sd_configs", "dns_sd_configs"}
	for _, field := range names(common) {
		if !slices.Contains(mechanisms, field) && !slices.Contains(clientFields, field) &&
			!slices.Contains([]string{"scheme", "path_prefix", "timeout", "relabel_configs", "alert_relabel_configs"}, field) {
			m.missing(field+where, "bealerted does not have it")
		}
	}
	var list []mapping
	add := func(own map[string]*yaml.Node, found map[string][]*yaml.Node) {
		one := newMapping()
		one.set("name", fmt.Sprintf("%s-%d", Alertmanager, len(list)+1))
		for _, field := range []string{"scheme", "path_prefix", "timeout"} {
			if n := common[field]; n != nil {
				one.set(field, n)
			}
		}
		for _, mechanism := range mechanisms {
			if items := found[mechanism]; len(items) > 0 {
				one.set(mechanism, &yaml.Node{Kind: yaml.SequenceNode, Content: items})
			}
		}
		if n := common["relabel_configs"]; n != nil {
			one.set("relabel_configs", n)
		}
		// Those of all the file are applied first.
		var relabeling []*yaml.Node
		for _, n := range []*yaml.Node{common["alert_relabel_configs"], own["alert_relabel_configs"]} {
			if n = document.Resolve(n); n != nil {
				relabeling = append(relabeling, n.Content...)
			}
		}
		if len(relabeling) > 0 {
			one.set("alert_relabel_configs", &yaml.Node{Kind: yaml.SequenceNode, Content: relabeling})
		}
		client := map[string]*yaml.Node{}
		for _, field := range clientFields {
			if client[field] = common[field]; own[field] != nil {
				client[field] = own[field]
			}
		}
		m.client(one, client, directory, where)
		list = append(list, one)
	}
	// Those without their own settings are in a single item.
	shared := map[string][]*yaml.Node{}
	type single struct {
		own   map[string]*yaml.Node
		found map[string][]*yaml.Node
	}
	var singles []single
	for _, mechanism := range mechanisms {
		if n := document.Resolve(common[mechanism]); n != nil {
			for _, item := range n.Content {
				fields := document.Children(item)
				own := map[string]*yaml.Node{"alert_relabel_configs": fields["alert_relabel_configs"]}
				if mechanism == "static_configs" {
					for _, field := range clientFields {
						own[field] = fields[field]
					}
				}
				kept := m.finder(mechanism, fields, directory, where)
				if slices.ContainsFunc(names(own), func(field string) bool { return own[field] != nil }) {
					singles = append(singles, single{own, map[string][]*yaml.Node{mechanism: {kept.node}}})
				} else {
					shared[mechanism] = append(shared[mechanism], kept.node)
				}
			}
		}
	}
	if len(shared) > 0 {
		add(nil, shared)
	}
	for _, one := range singles {
		add(one.own, one.found)
	}
	m.root.set("alertmanagers", list)
	return nil
}

// plain copies a node without its anchors, as only some parts of the file are written.
func plain(n *yaml.Node) *yaml.Node {
	if n.Kind == yaml.AliasNode {
		return plain(n.Alias)
	}
	one := *n
	one.Anchor, one.Content = "", make([]*yaml.Node, len(n.Content))
	for i, child := range n.Content {
		one.Content[i] = plain(child)
	}
	return &one
}

// names returns the names of the fields, sorted.
func names(fields map[string]*yaml.Node) []string {
	list := make([]string, 0, len(fields))
	for name := range fields {
		list = append(list, name)
	}
	slices.Sort(list)
	return list
}

// clientFields are how to connect to a server, in the files of vmalert.
var clientFields = []string{"authorization", "basic_auth", "bearer_token", "bearer_token_file", "oauth2", "tls_config", "headers", "follow_redirects", "proxy_url"}

// finderFields are the settings of each mechanism that have the same name in bealerted.
var finderFields = map[string][]string{
	"static_configs": {"targets"},
	"dns_sd_configs": {"names", "type", "port"},
	"consul_sd_configs": {
		"server", "token", "datacenter", "namespace", "partition", "scheme", "username", "password", "services", "tags", "node_meta",
		"tag_separator", "allow_stale", "filter",
	},
}

// finder copies an item of a mechanism.
func (m *migration) finder(mechanism string, fields map[string]*yaml.Node, directory, where string) mapping {
	one := newMapping()
	for _, field := range finderFields[mechanism] {
		if n := fields[field]; n != nil {
			one.set(field, n)
		}
	}
	m.Secrets = m.Secrets || fields["token"] != nil || fields["password"] != nil
	for _, field := range names(fields) {
		if !slices.Contains(finderFields[mechanism], field) && !slices.Contains(clientFields, field) && field != "alert_relabel_configs" {
			m.missing(field+" of "+mechanism+where, "bealerted does not have it")
		}
	}
	if mechanism == "consul_sd_configs" {
		m.client(one, fields, directory, where)
	}
	return one
}

// client writes how to connect to a server, from the settings of a file.
func (m *migration) client(server mapping, fields map[string]*yaml.Node, directory, where string) {
	// The names in bealerted, where they differ.
	sections := map[string]struct {
		name string
		kept []string
	}{
		"basic_auth": {"basic_auth", []string{"username", "password", "password_file"}},
		"tls_config": {"tls", []string{"ca_file", "cert_file", "key_file", "server_name", "insecure_skip_verify"}},
	}
	for _, field := range clientFields {
		n := fields[field]
		if n == nil || document.IsNull(document.Resolve(n)) {
			continue
		}
		switch field {
		case "bearer_token", "headers":
			m.Secrets = true
			server.set(field, n)
		case "bearer_token_file":
			server.set(field, m.path(directory, n.Value))
		case "authorization":
			if fields["basic_auth"] != nil || fields["bearer_token"] != nil || fields["bearer_token_file"] != nil {
				m.missing(field+where, "a server has one authentication: the other one is used, as in vmalert")
				continue
			}
			auth := document.Children(n)
			if kind := auth["type"]; kind != nil && !strings.EqualFold(kind.Value, "bearer") {
				m.missing(field+where, "only the type Bearer is possible: write it in headers")
				continue
			}
			if token := auth["credentials"]; token != nil {
				m.Secrets = true
				server.set("bearer_token", token)
			}
			if file := auth["credentials_file"]; file != nil {
				server.set("bearer_token_file", m.path(directory, file.Value))
			}
		case "basic_auth", "tls_config":
			section, content, values := sections[field], newMapping(), document.Children(n)
			for _, name := range names(values) {
				value := values[name]
				switch {
				case !slices.Contains(section.kept, name):
					m.missing(name+" of "+field+where, "bealerted does not have it")
				case strings.HasSuffix(name, "_file"):
					content.set(name, m.path(directory, value.Value))
				default:
					m.Secrets = m.Secrets || name == "password"
					content.set(name, value)
				}
			}
			server.set(section.name, content)
		case "oauth2":
			m.missing(field+where, noOAuth)
		default:
			m.missing(field+where, "bealerted does not have it")
		}
	}
}
