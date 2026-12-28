package rules

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/query"
)

// Objective is a service level objective: the share of the events that must be good over a period.
//
// It is written in the format of Sloth, and becomes ordinary rules with the names that Sloth gives to
// their series, so that its dashboards work and nothing is lost when one replaces the other.
type Objective struct {
	// ID is unique: it is the service, then the name.
	ID, Service, Name, Description string
	// Target is a percentage, such as 99.9.
	Target float64
	Period time.Duration
	// Labels are those of all its series, except the ones that start with sloth_.
	Labels map[string]string
}

const objectiveVersion = "prometheus/v1"

// ErrObjectivePlugin tells that an objective needs Sloth itself.
var ErrObjectivePlugin = errors.New("the plugins of Sloth are not supported: write the queries in sli.events or sli.raw, or generate the rules with Sloth")

// The series of the objectives.
const (
	// ObjectiveErrors has the share of the errors, followed by the length of its window.
	ObjectiveErrors = "slo:sli_error:ratio_rate"
	// ObjectiveShortest is the shortest window. The share over the period is computed from it.
	ObjectiveShortest  = 5 * time.Minute
	ObjectiveRemaining = "slo:period_error_budget_remaining:ratio"
	ObjectiveBurnRate  = "slo:current_burn_rate:ratio"
	// ObjectiveID identifies the objective, and ObjectiveSeverity the kind of its alert.
	ObjectiveID       = "sloth_id"
	ObjectiveSeverity = "sloth_severity"

	objectiveLabels  = "sloth_"
	objectiveWindow  = "sloth_window"
	periodBurnRate   = "slo:period_burn_rate:ratio"
	defaultObjective = 30 * 24 * time.Hour
)

// burn is a condition of an alert: this share of the budget was used during the long window, and it still
// goes on during the short one. See https://sre.google/workbook/alerting-on-slos/.
type burn struct {
	percent     float64
	short, long time.Duration
}

func (b burn) factor(period time.Duration) float64 {
	return b.percent / 100 * float64(period) / float64(b.long)
}

// objectiveAlerts are the two alerts of an objective. Each one has a condition for a quick problem, then one
// for a slow problem.
var objectiveAlerts = []struct {
	severity, field string
	burns           [2]burn
}{
	{"page", "page_alert", [2]burn{{2, 5 * time.Minute, time.Hour}, {5, 30 * time.Minute, 6 * time.Hour}}},
	{"ticket", "ticket_alert", [2]burn{{10, 2 * time.Hour, 24 * time.Hour}, {10, 6 * time.Hour, 3 * 24 * time.Hour}}},
}

// objectiveWindows are the windows of all the conditions.
func objectiveWindows() []time.Duration {
	var all []time.Duration
	for _, alert := range objectiveAlerts {
		for _, b := range alert.burns {
			all = append(all, b.short, b.long)
		}
	}
	slices.Sort(all)
	return slices.Compact(all)
}

// hasObjectives tells whether a document has objectives instead of groups.
func hasObjectives(root *yaml.Node) bool {
	fields := document.Children(root)
	return fields["groups"] == nil && (fields["slos"] != nil || fields["version"] != nil)
}

var objectiveName = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`)

// plugins reports a field of Sloth that has no equivalent.
func (p *parser) plugins(nodes ...*yaml.Node) {
	for _, n := range nodes {
		if !document.IsNull(n) {
			p.Errorf(n, "%w", ErrObjectivePlugin)
		}
	}
}

// objectiveFile has what the objectives of a document share.
type objectiveFile struct {
	service, datasource string
	interval, period    document.Duration
	labels              map[string]string
	language            query.Language
}

// objectives reads a document of Sloth. The fields datasource, interval and period are the only ones that
// Sloth does not have: it ignores them.
func (p *parser) objectives(root *yaml.Node) {
	f := objectiveFile{period: document.Duration(defaultObjective)}
	var (
		version              string
		labels, plugins, all *yaml.Node
	)
	defer func() { p.Context = "" }()
	found := p.Fields(root, "objectives", map[string]any{
		"version": &version, "service": &f.service, "labels": &labels, "slo_plugins": &plugins, "slos": &all,
		"datasource": &f.datasource, "interval": &f.interval, "period": &f.period,
	})
	if p.Required(root, found, "version", version) && version != objectiveVersion {
		p.Errorf(found["version"], "unsupported version %q of the objectives, want %s", version, objectiveVersion)
		return
	}
	p.checkObjectiveName(root, found["service"], "service", f.service)
	p.NotNegative(found["interval"], "interval", f.interval < 0)
	if period := time.Duration(f.period); period != defaultObjective && period != 28*24*time.Hour {
		p.Errorf(found["period"], "period must be 30d or 28d")
	}
	p.plugins(plugins)
	f.labels = p.objectiveLabels(labels, nil)
	var err error
	if f.datasource, f.language, err = p.resolve(f.datasource, TypeMetrics); err != nil {
		at := found["datasource"]
		if at == nil {
			at = root
		}
		p.Errorf(at, "%w", err)
	}
	list := p.Items(all, "slos")
	if len(list) == 0 && p.Count() == 0 {
		p.Errorf(root, "slos must have at least one objective")
	}
	for _, n := range list {
		p.objective(n, &f)
	}
}

func (p *parser) checkObjectiveName(parent, n *yaml.Node, field, value string) {
	if n == nil || value == "" {
		if n == nil {
			n = parent
		}
		p.Errorf(n, "%s is required", field)
	} else if !objectiveName.MatchString(value) {
		p.Errorf(n, "invalid %s %q: it must start and end with a letter or a digit, and only have letters, digits, dots, hyphens and underscores", field, value)
	}
}

// objectiveLabels reads labels. Those that identify the objective cannot be replaced.
func (p *parser) objectiveLabels(n *yaml.Node, check func(string) error) map[string]string {
	labels := p.Names(n, "label", check)
	for _, name := range slices.Sorted(maps.Keys(labels)) {
		if strings.HasPrefix(name, objectiveLabels) {
			p.Errorf(n, "the label %q is reserved: those that start with %s identify the objective", name, objectiveLabels)
		}
	}
	return labels
}

func (p *parser) objective(n *yaml.Node, f *objectiveFile) {
	p.Context = ""
	if name := p.Peek(n, "name"); name != "" {
		p.Context = fmt.Sprintf("objective %q", name)
	}
	before := p.Count()
	o := Objective{Service: f.service, Period: time.Duration(f.period)}
	var labels, plugins, sli, alerting *yaml.Node
	found := p.Fields(n, "objective", map[string]any{
		"name": &o.Name, "description": &o.Description, "objective": &o.Target,
		"labels": &labels, "plugins": &plugins, "sli": &sli, "alerting": &alerting,
	})
	if n = document.Resolve(n); n == nil || n.Kind != yaml.MappingNode {
		return
	}
	p.checkObjectiveName(n, found["name"], "name", o.Name)
	switch {
	case found["objective"] == nil:
		p.Errorf(n, "objective is required, such as 99.9")
	case math.IsNaN(o.Target) || o.Target <= 0 || o.Target >= 100:
		p.Errorf(found["objective"], "objective must be a percentage above 0 and below 100: at 100, there is no error budget")
	}
	p.plugins(plugins)
	o.ID = o.Service + "-" + o.Name
	o.Labels = merged(f.labels, p.objectiveLabels(labels, nil))
	expr := p.objectiveQuery(n, sli, f.language)
	alerts := p.objectiveAlerts(n, alerting, &o)
	if p.Count() > before {
		return
	}
	groups := o.groups(expr, alerts)
	for i := range groups {
		g := &groups[i]
		g.Datasource, g.Interval, g.Templates = f.datasource, time.Duration(f.interval), p.templates
		if p.seen[g.Name] {
			p.Errorf(n, "the objective %q is defined twice in the file", o.ID)
			return
		}
		for _, r := range g.Rules {
			// The parts are already checked: only the way that they are put together can be wrong.
			if err := f.language.Check(r.Expr); f.language != "" && err != nil {
				p.Errorf(sli, "the queries cannot be used together: %w", err)
				return
			}
		}
	}
	for _, g := range groups {
		p.seen[g.Name] = true
		p.groups = append(p.groups, g)
	}
}

func merged(all ...map[string]string) map[string]string {
	result := map[string]string{}
	for _, labels := range all {
		maps.Copy(result, labels)
	}
	return result
}

// objectiveQuery returns the function that gives the share of the errors during a window.
func (p *parser) objectiveQuery(parent, n *yaml.Node, language query.Language) func(window string) string {
	if document.IsNull(n) {
		p.Errorf(parent, "sli is required, with events or raw")
		return nil
	}
	var events, raw, plugin *yaml.Node
	p.Fields(n, "sli", map[string]any{"events": &events, "raw": &raw, "plugin": &plugin})
	if p.plugins(plugin); !document.IsNull(plugin) {
		return nil
	}
	if document.IsNull(events) == document.IsNull(raw) {
		p.Errorf(n, "sli must have either events or raw")
		return nil
	}
	if !document.IsNull(raw) {
		var text string
		found := p.Fields(raw, "raw", map[string]any{"error_ratio_query": &text})
		ratio := p.windowed(raw, found, "error_ratio_query", text, language)
		if ratio == nil {
			return nil
		}
		// Without traffic, it may be 0/0. Once written, a single one would hide the whole period.
		return func(window string) string { return "(" + ratio(window) + ") > -Inf" }
	}
	var failed, total string
	found := p.Fields(events, "events", map[string]any{"error_query": &failed, "total_query": &total})
	bad, all := p.windowed(events, found, "error_query", failed, language), p.windowed(events, found, "total_query", total, language)
	if bad == nil || all == nil {
		return nil
	}
	if bad("5m") == all("5m") {
		p.Errorf(found["error_query"], "error_query and total_query are the same")
	}
	return func(window string) string { return "(" + bad(window) + ")\n/\n((" + all(window) + ") > 0)" }
}

// windowed reads a query that has {{.window}}, and checks it. It returns nil if it is invalid.
func (p *parser) windowed(parent *yaml.Node, found map[string]*yaml.Node, field, text string, language query.Language) func(window string) string {
	if !p.Required(parent, found, field, strings.TrimSpace(text)) {
		return nil
	}
	n := found[field]
	parsed, err := template.New(field).Option("missingkey=error").Parse(strings.TrimSpace(text))
	if err != nil {
		p.Errorf(n, "invalid %s: %w", field, err)
		return nil
	}
	var failure error
	render := func(window string) string {
		var b bytes.Buffer
		if err := parsed.Execute(&b, map[string]string{"window": window}); err != nil {
			failure = err
		}
		return b.String()
	}
	one, other := render("5m"), render("1h")
	switch {
	case failure != nil:
		p.Errorf(n, "invalid %s, only {{.window}} is known: %w", field, failure)
		return nil
	case one == other:
		p.Errorf(n, "%s must have {{.window}} where the length of the range is, such as rate(requests_total[{{.window}}])", field)
		return nil
	case language != "":
		if err := language.Check(one); err != nil {
			p.Errorf(n, "invalid %s: %w", field, err)
			return nil
		}
	}
	return render
}

// objectiveAlerts returns the alerting rules of an objective, in the order of the constants.
func (p *parser) objectiveAlerts(parent, n *yaml.Node, o *Objective) []Rule {
	type fields struct {
		disable             bool
		labels, annotations *yaml.Node
	}
	var (
		name                string
		labels, annotations *yaml.Node
		nodes               = make([]*yaml.Node, len(objectiveAlerts))
		found               map[string]*yaml.Node
	)
	if !document.IsNull(n) {
		targets := map[string]any{"name": &name, "labels": &labels, "annotations": &annotations}
		for i, alert := range objectiveAlerts {
			targets[alert.field] = &nodes[i]
		}
		found = p.Fields(n, "alerting", targets)
		parent = n
	}
	common, texts := p.objectiveLabels(labels, p.checkLabel), p.Names(annotations, "annotation", p.checkAnnotation)
	var list []Rule
	for i, alert := range objectiveAlerts {
		var own fields
		at := parent
		if !document.IsNull(nodes[i]) {
			at = nodes[i]
			p.Fields(at, alert.field, map[string]any{"disable": &own.disable, "labels": &own.labels, "annotations": &own.annotations})
		}
		ownLabels, ownTexts := p.objectiveLabels(own.labels, p.checkLabel), p.Names(own.annotations, "annotation", p.checkAnnotation)
		if own.disable {
			continue
		}
		if lowest := min(alert.burns[0].factor(o.Period), alert.burns[1].factor(o.Period)) * o.budget(); o.Target > 0 && lowest >= 1 {
			p.Errorf(at, "with an objective of %s, %s can never fire: even if everything fails, the budget is not used fast enough. Set disable: true", number(o.Target), alert.field)
			continue
		}
		title := "{{$labels.sloth_service}} {{$labels.sloth_slo}} SLO error budget burn rate is "
		list = append(list, Rule{
			Alert:  name,
			Expr:   o.burning(alert.burns),
			Labels: merged(common, ownLabels, map[string]string{ObjectiveSeverity: alert.severity}),
			Annotations: merged(map[string]string{
				"title":   "(" + alert.severity + ") " + title + "too fast.",
				"summary": title + "over expected.",
			}, texts, ownTexts),
		})
	}
	if name == "" && len(list) > 0 {
		at := found["name"]
		if at == nil {
			at = parent
		}
		p.Errorf(at, "alerting.name is required: it is the name of the alerts. Without alerts, set disable: true in page_alert and ticket_alert")
	}
	return list
}

// budget is the share of the events that may fail.
func (o *Objective) budget() float64 { return (100 - o.Target) / 100 }

// number writes a number without the errors of the binary fractions, such as 0.0009999999999999432.
func number(f float64) string {
	f, _ = strconv.ParseFloat(strconv.FormatFloat(f, 'g', 12, 64), 64)
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// ErrorSeries returns the series with the share of the errors during a window.
func (o *Objective) ErrorSeries(window time.Duration) string {
	return ObjectiveErrors + model.Duration(window).String() + o.selector()
}

func (o *Objective) selector() string {
	return fmt.Sprintf(`{%s=%q, sloth_service=%q, sloth_slo=%q}`, ObjectiveID, o.ID, o.Service, o.Name)
}

// burning is the expression of an alert.
func (o *Objective) burning(burns [2]burn) string {
	var parts []string
	for _, b := range burns {
		above := func(window time.Duration) string {
			return fmt.Sprintf("    max(%s > (%s * %s)) without (%s)", o.ErrorSeries(window), number(b.factor(o.Period)), number(o.budget()), objectiveWindow)
		}
		parts = append(parts, "(\n"+above(b.short)+"\n    and\n"+above(b.long)+"\n)")
	}
	return strings.Join(parts, "\nor\n")
}

// groups returns the rules of an objective, in groups with the names that Sloth gives.
//
// Unlike those of Sloth, they give the ratio of the errors only when there is something to count, and the
// budget is a number in the expressions: the series of two instances with their own external labels
// could not be joined.
func (o *Objective) groups(errorRatio func(window string) string, alerts []Rule) []Group {
	labels := merged(map[string]string{ObjectiveID: o.ID, "sloth_service": o.Service, "sloth_slo": o.Name}, o.Labels)
	record := func(name, expr string, more map[string]string) Rule {
		return Rule{Record: name, Expr: expr, Labels: merged(labels, more)}
	}
	ratio := func(window time.Duration, expr string) Rule {
		length := model.Duration(window).String()
		return record(ObjectiveErrors+length, expr, map[string]string{objectiveWindow: length})
	}
	var ratios []Rule
	for _, window := range objectiveWindows() {
		ratios = append(ratios, ratio(window, errorRatio(model.Duration(window).String())))
	}
	ratios = append(ratios, ratio(o.Period, fmt.Sprintf("avg without (%s) (avg_over_time(%s[%s]))", objectiveWindow, o.ErrorSeries(ObjectiveShortest), model.Duration(o.Period))))

	budget := number(o.budget())
	groups := []Group{
		{Name: "sloth-slo-sli-recordings-" + o.ID, Rules: ratios},
		{Name: "sloth-slo-meta-recordings-" + o.ID, Rules: []Rule{
			record("slo:objective:ratio", "vector("+number(o.Target/100)+")", nil),
			record("slo:error_budget:ratio", "vector("+budget+")", nil),
			record("slo:time_period:days", "vector("+number(o.Period.Hours()/24)+")", nil),
			record(ObjectiveBurnRate, o.ErrorSeries(ObjectiveShortest)+" / "+budget, nil),
			record(periodBurnRate, o.ErrorSeries(o.Period)+" / "+budget, nil),
			record(ObjectiveRemaining, "1 - "+periodBurnRate+o.selector(), nil),
			record("sloth_slo_info", "vector(1)", map[string]string{"sloth_mode": "bealerted", "sloth_spec": objectiveVersion, "sloth_objective": number(o.Target)}),
		}},
	}
	if len(alerts) > 0 {
		groups = append(groups, Group{Name: "sloth-slo-alerts-" + o.ID, Rules: alerts})
	}
	for i := range groups {
		groups[i].Objective = o
	}
	return groups
}
