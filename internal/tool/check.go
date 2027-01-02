package tool

import (
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/channels"
	"github.com/bealerted/bealerted/internal/command"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
	"github.com/bealerted/bealerted/internal/webconfig"
)

// checker reports what is valid on stdout, and the problems on stderr.
type checker struct {
	stdout, stderr io.Writer
	failed         bool
	// report receives the problems instead of stderr, unless it is nil.
	report func(err error)
}

func (c *checker) valid(format string, args ...any) {
	if _, err := fmt.Fprintf(c.stdout, format+"\n", args...); err != nil {
		c.failed = true
	}
}

func (c *checker) problem(err error) {
	c.failed = true
	if c.report != nil {
		c.report(err)
		return
	}
	_, _ = fmt.Fprintln(c.stderr, err)
}

// checkCommand returns false if the command line is wrong.
func checkCommand(args []string, stdout, stderr io.Writer) (int, bool) {
	flags := flag.NewFlagSet("check", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configFile := flags.String("config", "", "")
	alertmanagerFile := flags.String("alertmanager-config", "", "")
	webFile := flags.String("web-config-file", "", "")
	templates := command.Repeated(flags, "templates")
	if err := flags.Parse(args); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 0, false
	}
	if *configFile == "" && *alertmanagerFile == "" && *webFile == "" && len(*templates)+flags.NArg() == 0 {
		return 0, false
	}
	c := &checker{stdout: stdout, stderr: stderr}
	c.all(*configFile, *alertmanagerFile, *webFile, *templates, flags.Args())
	if c.failed {
		return 1, true
	}
	return 0, true
}

// all checks the files that are given.
func (c *checker) all(configFile, alertmanagerFile, webFile string, templates, patterns []string) {
	var (
		configuration *config.Config // It is nil without a file.
		configErr     error
		sections      *alertmanager.Sections
	)
	if configFile != "" {
		if configuration, configErr = config.Load(configFile); configuration != nil {
			sections = configuration.Sections
		}
	}
	users := c.web(configFile, webFile, configuration, configErr)
	var routing *alertmanager.Config
	if sections != nil || alertmanagerFile != "" {
		routing = c.routing(sections, configFile, alertmanagerFile)
	}
	before := c.failed
	c.failed = false
	if configuration != nil && configErr == nil {
		c.cluster(configuration.Settings)
		c.connections(configFile, configuration)
	}
	if routing != nil {
		// It reads the certificates of the channels.
		if _, err := channels.New(routing, channels.Options{ExternalURL: &url.URL{Scheme: "http", Host: "localhost"}, Log: slog.New(slog.DiscardHandler)}, nil); err != nil {
			c.problem(err)
		}
	}
	opened := !c.failed // All that run opens at its start.
	c.failed = c.failed || before
	if configErr != nil {
		c.problem(configErr) // Rules cannot be checked without their data sources.
	} else {
		if configuration != nil && opened {
			c.valid("%s: valid, data sources: %d, Alertmanagers: %d", configFile, len(configuration.Datasources), len(configuration.Alertmanagers))
			c.alone(configFile, configuration, routing != nil, users, patterns)
		}
		c.rules(configuration, templates, patterns)
		if routing != nil || sections == nil && alertmanagerFile == "" { // Otherwise the problem is already told.
			c.digests(configFile, configuration, routing)
		}
	}
}

// web checks the protection of the API: the file of the command line, or the one that run
// would use. It tells whether there are passwords.
func (c *checker) web(configFile, webFile string, configuration *config.Config, configErr error) bool {
	var settings config.Settings
	if webFile != "" {
		settings.WebFile = webFile
	} else if configuration != nil && configErr == nil {
		settings = configuration.Settings
	}
	web, err := webconfig.LoadFor(configFile, settings.WebFile, settings.WebInline, slog.New(slog.DiscardHandler))
	switch {
	case err != nil:
		c.problem(err)
	case web != nil || configuration.Users() != nil:
		if configErr == nil {
			if err := configuration.CheckAccounts(configFile, web); err != nil {
				c.problem(err)
				return false
			}
		}
		file := settings.WebFile
		if file == "" {
			file = configFile
		}
		users := configuration.Users()
		c.valid("%s: valid, HTTPS: %t, users: %d%s", file, web.TLS(), web.Users()+users.Count(), users.Summary())
	}
	return err == nil && web.Users() > 0
}

// cluster checks what the command line of run cannot complete.
func (c *checker) cluster(s config.Settings) {
	if len(s.Cluster.Peers) > 0 && s.LogNotifications {
		c.problem(config.ErrLoggingCluster)
	}
	if _, err := s.Cluster.TLS.Load(); err != nil {
		c.problem(err)
	}
	if _, err := s.Cluster.PeerToken(); err != nil {
		c.problem(err)
	}
}

// alone tells what run needs on its command line, as it does not start with these files only.
func (c *checker) alone(configFile string, configuration *config.Config, notifies, users bool, patterns []string) {
	s := configuration.Settings
	const routes = "route and receivers, or --alertmanager-config"
	closed := s.Listen != nil && *s.Listen == "" && s.Socket == ""
	evaluates := configuration.HasRules(patterns)
	for _, one := range []struct {
		missing    bool
		what, need string
	}{
		{!evaluates && !notifies && len(configuration.Datasources) == 0 && !s.LogNotifications && len(s.Cluster.Peers) == 0, "nothing to do", "rule_files or kubernetes_rules to evaluate rules, or route and receivers to notify alerts"},
		{!evaluates && len(configuration.Datasources) > 0, "data sources", "rule_files, kubernetes_rules, or the rule files on its command line"},
		{!notifies && s.LogNotifications, "log_notifications", routes},
		{!notifies && len(s.Cluster.Peers) > 0, "a cluster", routes},
		{closed && len(s.Cluster.Peers) > 0, "a cluster", "listen in the section web, or --listen"},
		{notifies && len(s.Cluster.Peers) > 0 && s.Cluster.TokenFile == "" && (users || configuration.Users() != nil), "a cluster with accounts or passwords", "token_file in the section cluster, or --cluster-token-file"},
		{closed && configuration.Users() != nil, "accounts", "listen or socket in the section web, or --listen or --socket"},
		{closed && !evaluates && notifies, "a route without rules", "listen or socket in the section web, or --listen or --socket"},
	} {
		if one.missing {
			c.valid("%s: bealerted run does not start with this file alone: %s: it needs %s", configFile, one.what, one.need)
		}
	}
}

// connections reads the certificates of the servers, which run needs at its start.
func (c *checker) connections(configFile string, configuration *config.Config) {
	check := func(what, name string, settings httpclient.Config) {
		if _, err := httpclient.New(settings); err != nil {
			c.problem(fmt.Errorf("%s: %s %q: %w", configFile, what, name, err))
		}
	}
	for _, d := range configuration.Datasources {
		check("data source", d.Name, d.Config)
	}
	for _, a := range configuration.Alertmanagers {
		check("Alertmanager", a.Name, a.Config)
	}
	for _, w := range configuration.RemoteWrite {
		check("remote write", w.Name, w.Config)
	}
}

func (c *checker) routing(sections *alertmanager.Sections, configFile, alertmanagerFile string) *alertmanager.Config {
	routing, err := alertmanager.Merge(sections, alertmanagerFile)
	if err != nil {
		c.problem(err)
		return nil
	}
	name := alertmanagerFile
	switch {
	case name == "":
		name = configFile
	case sections != nil:
		name = configFile + " with " + alertmanagerFile
	}
	c.valid("%s: valid, routes: %d, receivers: %d, inhibition rules: %d", name, routing.Route.Count(), len(routing.Receivers), len(routing.InhibitRules))
	for _, replaced := range routing.Replaced {
		c.valid("%s: %s is not used, %s replaces it", alertmanagerFile, replaced, configFile)
	}
	return routing
}

func (c *checker) digests(configFile string, configuration *config.Config, routing *alertmanager.Config) {
	if configuration == nil || len(configuration.Digests) == 0 {
		return
	}
	retention := config.DefaultHistoryRetention
	if set := configuration.Settings.HistoryRetention; set != nil {
		retention = *set
	}
	if err := configuration.CheckDigests(routing, retention); err != nil {
		c.problem(err)
		return
	}
	c.valid("%s: valid, digests: %d", configFile, len(configuration.Digests))
}

func (c *checker) rules(configuration *config.Config, templatePatterns, patterns []string) {
	templates, err := template.Load(configuration.TemplatePatterns(templatePatterns)...)
	if err != nil {
		c.problem(err) // Without them, valid rules would have errors.
		return
	}
	if templates != nil {
		for _, file := range templates.Files {
			c.valid("%s: valid", file)
		}
	}
	var resolve rules.Resolver
	if configuration != nil {
		resolve = configuration.Resolve
	}
	if configuration != nil && len(configuration.KubernetesRules) > 0 {
		c.valid("kubernetes_rules: valid, the objects of Kubernetes are not read by this command")
	}
	files, err := rules.Load(resolve, templates, configuration.RulePatterns(patterns)...)
	if err != nil {
		c.problem(err)
	}
	if configuration != nil {
		if err := evaluation.Check(configuration, files); err != nil {
			c.problem(err)
		}
	}
	for _, file := range files {
		count := 0
		for _, group := range file.Groups {
			count += len(group.Rules)
		}
		c.valid("%s: valid, groups: %d, rules: %d", file.Path, len(file.Groups), count)
	}
}
