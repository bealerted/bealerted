package action

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/alertmanager/timeinterval"
	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/program"
	"github.com/bealerted/bealerted/internal/watch"
	"github.com/bealerted/bealerted/internal/webconfig"
)

const (
	defaultListen  = "localhost:8886"
	defaultStorage = "ba-action-data"
	defaultTimeout = 30 * time.Second
	// By default, an action runs once, until its conditions have not been met for a while.
	defaultRuns  = 1
	defaultWait  = 5 * time.Minute
	defaultReset = time.Hour
	defaultCheck = 5 * time.Minute
	defaultLevel = "high"
	noAlert      = "none"
	maxTimeout   = time.Hour
	// maxApprovals is more people than anyone can gather during a problem.
	maxApprovals = 10
	// maxSteps limits what the page and the disk have of each run. More belongs in a script.
	maxSteps = 10
)

// Config is the configuration of ba-action. The actions are only there, never in the page.
type Config struct {
	// Config has the servers whose alerts are read. They also receive those of ba-action.
	watch.Config
	Datasources []datasource.Config
	Actions     []Action
	// Limits are common to several actions.
	Limits []Limit
	// Incidents is the ba-incident whose maintenances hold the actions. It is nil without one.
	Incidents *httpclient.Config
	// Level is the one of the alert about an action that did not work, or an empty text without
	// alert. Labels are added to it.
	Level  string
	Labels map[string]string
	// Link is the address of the page for the people. It may be empty.
	Link string
	// StoragePath is the directory that remembers the runs.
	StoragePath string
	// AuditRetention is how long the answers of people are kept in the audit log. Zero records nothing.
	AuditRetention time.Duration
	// Users can log in. It is nil without accounts.
	Users *accounts.Config
	// OnBehalfOf has the accounts of the programs, such as ba-dashboard, that give the answers of people.
	// If it is nil, any account can, but only for the actions that need a single approval.
	OnBehalfOf []string
	// MCP is for the AI assistants.
	MCP program.Assistants
	Web webconfig.Section
}

// Action is something to do when all its conditions are met.
type Action struct {
	// Name is unique.
	Name, Title string
	When        []Condition
	// For is how long the conditions must be met before a run.
	For time.Duration
	// Steps run in this order, until one does not work. There is at least one.
	Steps []Step
	// Directory is where the commands start.
	Directory string
	// Runs is how many times the action runs at most, until the conditions have not been met for
	// ResetAfter. Wait is the time between two runs.
	Runs             int
	Wait, ResetAfter time.Duration
	// Check looks at the effect of a run. It is nil without one.
	Check *Check
	// Follows is the action that names this one in its check: it runs after it, and has its conditions.
	Follows string
	// first is the first one of those that follow each other, or is empty.
	first string
	// firstFor is how long its conditions must be met.
	firstFor time.Duration
	// Approvals is how many people must agree before each run, or 0 to run without anyone.
	Approvals int
	// ByHand lets a user start the action, even if its conditions are not met.
	ByHand bool
	// Hours are when the action can run. Without any, it always can.
	Hours []timeinterval.TimeInterval
	// Limits are the names of those that the action shares with others.
	Limits []string
	// DuringMaintenance lets the action run during the maintenances of ba-incident.
	DuringMaintenance bool
	// DryRun only tells what would run.
	DryRun bool
}

// Step is a command or a request.
type Step struct {
	// Title is empty for an action that has a command or a request instead of steps.
	Title string
	// Command and its arguments run without a shell. It is empty for a request.
	Command []string
	// Timeout is the one of the command.
	Timeout time.Duration
	Request *Request
}

// Limit is common to the actions that have its name.
type Limit struct {
	// Name is unique.
	Name string
	// AtOnce is how many of the actions can run at the same time, or 0 without limit.
	AtOnce int
	// Runs is how many times they run together at most in Per, or 0 without limit.
	Runs int
	Per  time.Duration
}

// Condition is an alert that fires, or a query that finds something.
type Condition struct {
	Matchers labels.Matchers
	// Muted also takes the alerts that are silenced, inhibited or muted by a time interval.
	Muted bool
	// Query and Datasource are empty for an alert.
	Query, Datasource string
}

// Request is an HTTP request.
type Request struct {
	Connection httpclient.Config
	Method     string
	// Body replaces the description of the run, if it is not nil.
	Body *string
}

// Section implements program.Config.
func (c *Config) Section() webconfig.Section { return c.Web }

// Assistants implements program.Assisted.
func (c *Config) Assistants() program.Assistants { return c.MCP }

// Accounts implements program.Config.
func (c *Config) Accounts() *accounts.Config { return c.Users }

// Summary implements program.Config.
func (c *Config) Summary() string {
	trials := 0
	for _, a := range c.Actions {
		if a.DryRun {
			trials++
		}
	}
	return fmt.Sprintf("actions: %d, only tried: %d", len(c.Actions), trials)
}

type parser struct {
	*document.Parser
	directory string
	config    *Config
	dryRun    bool
}

// Load reads a configuration file.
func Load(path string) (*Config, error) {
	c := &Config{Level: defaultLevel}
	return c, program.ReadFile(path, func(d *document.Parser, directory string, root *yaml.Node) {
		// The commands start there, and one of them can be there.
		if full, err := filepath.Abs(directory); err == nil {
			directory = full
		}
		p := &parser{Parser: d, directory: directory, config: c}
		var actions, datasources, limits, incidents, alerts, users, behalf, section, assistants *yaml.Node
		var external string
		var retention *document.Duration
		watched := watch.NewSettings()
		fields := map[string]any{
			"actions": &actions, "datasources": &datasources, "limits": &limits, "incidents": &incidents, "alerts": &alerts, "dry_run": &p.dryRun, "external_url": &external, "storage_path": &c.StoragePath, "audit_retention": &retention, "accounts": &users, "on_behalf_of": &behalf, "web": &section, "mcp": &assistants,
		}
		maps.Copy(fields, watched.Fields())
		before := p.Count()
		found := p.Fields(root, "configuration", fields)
		c.Web = program.WebSection(d, directory, section, defaultListen)
		c.Users = accounts.Parse(d, directory, "ba-action", users)
		p.behalf(behalf)
		c.MCP = program.ParseAssistants(d, assistants)
		c.Config = watched.Read(d, directory, root, found, before)
		c.Datasources = datasource.Section(d, directory, datasources)
		p.limits(limits)
		p.incidents(incidents)
		p.alerts(alerts)
		if external != "" {
			if u := httpclient.ParseAddress(d, root, found, "external_url", external); u != nil {
				c.Link = u.JoinPath(Path).String()
			}
		}
		c.AuditRetention = program.AuditRetention(d, root, retention)
		if c.StoragePath == "" {
			c.StoragePath = defaultStorage
			if state, service := program.StateDirectory("ba-action", directory); service {
				c.StoragePath = state
			}
		}
		if !filepath.IsAbs(c.StoragePath) {
			c.StoragePath = filepath.Join(directory, c.StoragePath)
		}
		items := p.Items(actions, "actions")
		if len(items) == 0 && p.Count() == before {
			p.Errorf(root, "actions must have at least one action")
		}
		names := map[string]bool{}
		for _, item := range items {
			one := p.action(item)
			if one.Name != "" && names[one.Name] {
				p.Errorf(item, "action %q is defined twice", one.Name)
			}
			names[one.Name] = true
			c.Actions = append(c.Actions, one)
		}
		p.link(items)
	})
}

// ownLabels are those that ba-action gives to its alerts.
var ownLabels = []string{"alertname", "action", "level"}

func (p *parser) alerts(n *yaml.Node) {
	if document.IsNull(document.Resolve(n)) {
		return
	}
	var names *yaml.Node
	c := p.config
	found := p.Fields(n, "alerts", map[string]any{"level": &c.Level, "labels": &names})
	switch {
	case c.Level == noAlert:
		c.Level = ""
	case !slices.Contains(watch.Levels, c.Level):
		p.Errorf(found["level"], "invalid level, want %s or %s", strings.Join(watch.Levels, ", "), noAlert)
	}
	c.Labels = p.Names(names, "label", nil)
	for _, name := range ownLabels {
		if _, exists := c.Labels[name]; exists {
			p.Errorf(names, "the label %s is the one of ba-action: choose another name", name)
		}
	}
}

func (p *parser) limits(n *yaml.Node) {
	defer func() { p.Context = "" }()
	for _, item := range p.Items(n, "limits") {
		p.Context = ""
		if name := p.Peek(item, "name"); name != "" {
			p.Context = fmt.Sprintf("limit %q", name)
		}
		var l Limit
		var per document.Duration
		found := p.Fields(item, "limit", map[string]any{"name": &l.Name, "at_once": &l.AtOnce, "runs": &l.Runs, "per": &per})
		if m := document.Resolve(item); m == nil || m.Kind != yaml.MappingNode {
			continue
		}
		l.Per = time.Duration(per)
		if p.Required(item, found, "name", l.Name) && slices.ContainsFunc(p.config.Limits, func(other Limit) bool { return other.Name == l.Name }) {
			p.Errorf(item, "limit %q is defined twice", l.Name)
		}
		switch {
		case found["at_once"] == nil && found["runs"] == nil:
			p.Errorf(item, "a limit needs at_once, or runs and per")
		case (found["runs"] == nil) != (found["per"] == nil):
			p.Errorf(item, "runs and per go together")
		}
		for name, value := range map[string]int{"at_once": l.AtOnce, "runs": l.Runs} {
			if found[name] != nil && value < 1 {
				p.Errorf(found[name], "%s must be at least 1", name)
			}
		}
		if found["per"] != nil && l.Per < time.Second {
			p.Errorf(found["per"], "per must be at least 1s")
		}
		p.config.Limits = append(p.config.Limits, l)
	}
}

func (p *parser) incidents(n *yaml.Node) {
	if document.IsNull(document.Resolve(n)) {
		return
	}
	c := &httpclient.Config{}
	p.config.Incidents = c
	if found := httpclient.Read(p.Parser, p.directory, n, "incidents", c, maintenanceTimeout, "", nil); document.Resolve(n).Kind == yaml.MappingNode && found["url"] == nil {
		p.Errorf(n, "url is required")
	}
}

func (p *parser) action(n *yaml.Node) Action {
	if name := p.Peek(n, "name"); name != "" {
		p.Context = fmt.Sprintf("action %q", name)
	}
	defer func() { p.Context = "" }()
	a := Action{Runs: defaultRuns, DryRun: p.dryRun, Directory: p.directory}
	var when, steps, approval, hours, limits, check *yaml.Node
	wait, reset, pending := document.Duration(defaultWait), document.Duration(defaultReset), document.Duration(0)
	only := newStep()
	trial := false
	fields := map[string]any{
		"name": &a.Name, "title": &a.Title, "when": &when, "for": &pending, "steps": &steps,
		"runs": &a.Runs, "wait": &wait, "reset_after": &reset, "approval": &approval, "by_hand": &a.ByHand, "hours": &hours, "limits": &limits, "during_maintenance": &a.DuringMaintenance, "dry_run": &trial, "check": &check,
	}
	maps.Copy(fields, only.fields())
	found := p.Fields(n, "action", fields)
	if m := document.Resolve(n); m == nil || m.Kind != yaml.MappingNode {
		return a
	}
	p.Required(n, found, "name", a.Name)
	if a.Title == "" {
		a.Title = a.Name
	}
	// Dry_run at the top is a protection: an action cannot turn it off.
	a.DryRun = a.DryRun || trial
	a.For, a.Wait, a.ResetAfter = time.Duration(pending), time.Duration(wait), time.Duration(reset)
	if a.For < 0 {
		p.Errorf(found["for"], "for must not be negative")
	}
	if a.Runs < 1 {
		p.Errorf(found["runs"], "runs must be at least 1")
	}
	for name, value := range map[string]time.Duration{"wait": a.Wait, "reset_after": a.ResetAfter} {
		if value < time.Second {
			p.Errorf(found[name], "%s must be at least 1s", name)
		}
	}
	if a.Approvals = p.approvals(approval); a.ByHand && a.Approvals > 1 {
		p.Errorf(found["by_hand"], "by_hand is not for an action that needs the approval of several people: a single one would start it")
	}
	a.Check = p.check(check, a.ResetAfter)
	if a.Hours = alertmanager.TimeIntervals(p.Parser, hours, "hours"); found["hours"] != nil && len(a.Hours) == 0 {
		p.Errorf(found["hours"], "hours must have at least one time interval")
	}
	for _, item := range p.Items(limits, "limits") {
		var name string
		if err := item.Decode(&name); err != nil {
			p.FieldError(item, "limits", err)
			continue
		}
		switch {
		case !slices.ContainsFunc(p.config.Limits, func(l Limit) bool { return l.Name == name }):
			p.Errorf(item, "unknown limit %q", name)
		case slices.Contains(a.Limits, name):
			p.Errorf(item, "the limit %q is given twice", name)
		default:
			a.Limits = append(a.Limits, name)
		}
	}
	if a.DuringMaintenance && p.config.Incidents == nil {
		p.Errorf(found["during_maintenance"], "during_maintenance needs incidents: without a ba-incident, there is no maintenance")
	}
	items := p.Items(when, "when")
	if found["when"] != nil && len(items) == 0 {
		p.Errorf(n, "when must have at least one condition")
	}
	for _, item := range items {
		a.When = append(a.When, p.condition(item))
	}
	if found["steps"] == nil {
		a.Steps = []Step{p.step(n, "an action", found, only)}
		return a
	}
	for _, name := range []string{"command", "request", "timeout"} {
		if found[name] != nil {
			p.Errorf(found[name], "%s is not for an action with steps: write it in a step", name)
		}
	}
	a.Steps = p.steps(steps)
	return a
}

// written is a step as it is in the configuration.
type written struct {
	command, request *yaml.Node
	timeout          document.Duration
}

func newStep() *written { return &written{timeout: document.Duration(defaultTimeout)} }

func (w *written) fields() map[string]any {
	return map[string]any{"command": &w.command, "request": &w.request, "timeout": &w.timeout}
}

// step reads what an action, or one of its steps, runs. What is its name in the errors.
func (p *parser) step(n *yaml.Node, what string, found map[string]*yaml.Node, w *written) Step {
	s := Step{Timeout: time.Duration(w.timeout)}
	if s.Timeout <= 0 || s.Timeout > maxTimeout {
		p.Errorf(found["timeout"], "timeout must be positive, and 1h at most")
	}
	hasCommand, hasRequest := !document.IsNull(document.Resolve(w.command)), !document.IsNull(document.Resolve(w.request))
	switch {
	case hasCommand == hasRequest:
		p.Errorf(n, "%s needs command or request, and not both", what)
	case hasCommand:
		s.Command = p.command(w.command)
	default:
		if found["timeout"] != nil {
			p.Errorf(found["timeout"], "timeout is for a command: write the one of the request in request")
		}
		s.Request = p.request(w.request)
	}
	return s
}

func (p *parser) steps(n *yaml.Node) []Step {
	action := p.Context
	defer func() { p.Context = action }()
	items := p.Items(n, "steps")
	if len(items) == 0 || len(items) > maxSteps {
		p.Errorf(n, "steps must have from 1 to %d steps", maxSteps)
	}
	var all []Step
	for i, item := range items {
		p.Context = fmt.Sprintf("%s, step %d", action, i+1)
		w, title := newStep(), ""
		fields := w.fields()
		fields["title"] = &title
		found := p.Fields(item, "step", fields)
		if m := document.Resolve(item); m == nil || m.Kind != yaml.MappingNode {
			continue
		}
		s := p.step(item, "a step", found, w)
		if s.Title = title; title == "" && (s.Request != nil && s.Request.Connection.URL != nil || len(s.Command) > 0) {
			s.Title = s.does()
		}
		all = append(all, s)
	}
	return all
}

// approvals reads true for one person, or how many of them.
func (p *parser) approvals(n *yaml.Node) int {
	if document.IsNull(document.Resolve(n)) {
		return 0
	}
	var one bool
	if n.Decode(&one) == nil {
		if one {
			return 1
		}
		return 0
	}
	var people int
	if n.Decode(&people) != nil || people < 1 || people > maxApprovals {
		p.Errorf(n, "invalid approval, want true for one person, or the number of people, %d at most", maxApprovals)
		return 0
	}
	return people
}

// behalf reads the accounts of the programs that answer for people.
func (p *parser) behalf(n *yaml.Node) {
	c := p.config
	for _, item := range p.Items(n, "on_behalf_of") {
		var name string
		if err := item.Decode(&name); err != nil {
			p.FieldError(item, "on_behalf_of", err)
			continue
		}
		switch {
		case name == "" || c.Users != nil && !c.Users.External() && !slices.ContainsFunc(c.Users.Users, func(u accounts.User) bool { return u.Name == name && u.Editor }):
			p.Errorf(item, "on_behalf_of: %q is not a user with the role editor", name)
		case slices.Contains(c.OnBehalfOf, name):
			p.Errorf(item, "on_behalf_of has %q twice", name)
		}
		c.OnBehalfOf = append(c.OnBehalfOf, name)
	}
}

func (p *parser) condition(n *yaml.Node) Condition {
	var c Condition
	var matchers *yaml.Node
	found := p.Fields(n, "condition", map[string]any{"matchers": &matchers, "muted": &c.Muted, "query": &c.Query, "datasource": &c.Datasource})
	if m := document.Resolve(n); m == nil || m.Kind != yaml.MappingNode {
		return c
	}
	switch {
	case (found["matchers"] == nil) == (found["query"] == nil):
		p.Errorf(n, "a condition needs matchers or query, and not both: write two conditions")
	case found["query"] != nil:
		p.Exclusive(found, "query", "muted")
		if p.Required(n, found, "query", c.Query) {
			datasource.Choose(p.Parser, p.config.Datasources, n, found["datasource"], &c.Datasource)
		}
	default:
		p.Exclusive(found, "matchers", "datasource")
		before := p.Count()
		if c.Matchers = watch.Matchers(p.Parser, matchers); p.Count() == before && c.Matchers.Matches(model.LabelSet{}) {
			p.Errorf(matchers, "matchers must need a label: any alert could match")
		}
	}
	return c
}

func (p *parser) command(n *yaml.Node) []string {
	var words []string
	for _, item := range p.Items(n, "command") {
		var word string
		if err := item.Decode(&word); err != nil {
			p.FieldError(item, "command", err)
			continue
		}
		words = append(words, word)
	}
	if len(words) == 0 || words[0] == "" {
		p.Errorf(n, "command must be a list with a program, then its arguments: there is no shell")
		return nil
	}
	if strings.Contains(words[0], "/") && !filepath.IsAbs(words[0]) {
		words[0] = filepath.Join(p.directory, words[0])
	}
	return words
}

var methods = []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodGet}

func (p *parser) request(n *yaml.Node) *Request {
	r := &Request{Method: http.MethodPost}
	var body string
	found := httpclient.Read(p.Parser, p.directory, n, "request", &r.Connection, defaultTimeout, "", map[string]any{"method": &r.Method, "body": &body})
	if m := document.Resolve(n); m.Kind != yaml.MappingNode {
		return r
	}
	if found["url"] == nil {
		p.Errorf(n, "url is required")
	}
	if !slices.Contains(methods, r.Method) {
		p.Errorf(found["method"], "invalid method, want %s", strings.Join(methods, ", "))
	}
	if found["body"] != nil {
		if r.Body = &body; r.Method == http.MethodGet {
			p.Errorf(found["body"], "body needs another method than GET")
		}
	}
	return r
}

// NeedsUsers implements program.Guarded: otherwise, anyone who can open the page could approve or start an action.
func (c *Config) NeedsUsers() error {
	for _, a := range c.Actions {
		if a.Approvals > 0 {
			return fmt.Errorf("action %q: approval needs accounts, or basic_auth_users in web: otherwise anyone could approve", a.Name)
		}
		if a.ByHand {
			return fmt.Errorf("action %q: by_hand needs accounts, or basic_auth_users in web: otherwise anyone could start it", a.Name)
		}
	}
	return nil
}

// enough refuses an action that could never run, as too few people can approve it. Nobody knows how many
// come through a provider or another program.
func (c *Config) enough(a *Action) error {
	if a.Approvals < 2 || c.Users == nil || c.Users.External() || len(c.OnBehalfOf) > 0 {
		return nil
	}
	editors := map[string]bool{}
	for _, u := range c.Users.Users {
		if u.Editor {
			editors[samePerson(u.Name)] = true
		}
	}
	if len(editors) >= a.Approvals {
		return nil
	}
	return fmt.Errorf("action %q: it needs the approval of %d people, but only %d can give it: add users with the role editor, or on_behalf_of", a.Name, a.Approvals, len(editors))
}

// Check implements program.Config: it finds the programs and the files that are missing.
func (c *Config) Check() error {
	errs := []error{c.Config.Check()}
	for _, a := range c.Actions {
		errs = append(errs, c.enough(&a))
		for i, s := range a.Steps {
			if len(s.Command) > 0 {
				if _, err := find(s.Command[0]); err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", a.at(i), err))
				}
			}
		}
	}
	_, err := c.clients()
	return errors.Join(append(errs, err)...)
}
