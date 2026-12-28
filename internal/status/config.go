package status

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"
	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/cluster"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/measure"
	"github.com/bealerted/bealerted/internal/program"
	"github.com/bealerted/bealerted/internal/watch"
	"github.com/bealerted/bealerted/internal/webconfig"
)

const (
	defaultListen = "localhost:8884"
	// defaultDelay is how long an alert lasts before the customers see it.
	defaultDelay = 5 * time.Minute
	// defaultStorage is next to the configuration, except for the service.
	defaultStorage = "ba-status-data"
)

// Config is the configuration of ba-status.
type Config struct {
	watch.Config
	// Products has at least one element. Names are unique.
	Products []Product
	// Datasources are those of the measures.
	Datasources []datasource.Config
	// Page is the one at the root, which may show nothing if there are Pages. It has the settings that
	// they have in common.
	Page  Page
	Pages []Page
	// warnings are about the colors.
	warnings error
	// order has the indexes of the products, each one after those that it depends on.
	order []int
	// patience tells how long a server can be silent before the page tells it, for each product: the
	// longest delay of those that it depends on.
	patience []time.Duration
	// Users can log in to correct the page. It is nil without accounts.
	Users *accounts.Config
	// StoragePath is a directory for the corrections and the subscriptions.
	StoragePath string
	// AuditRetention is how long the corrections of the team are kept in the audit log. Zero records
	// nothing.
	AuditRetention time.Duration
	// Incidents is nil without a ba-incident.
	Incidents *Incidents
	// Subscriptions is nil if the customers cannot ask to be told.
	Subscriptions *Subscriptions
	// Cluster has the other instances of ba-status, if any.
	Cluster cluster.Config
	// MCP is for the AI assistants.
	MCP program.Assistants
	Web webconfig.Section
}

// Product is something that the customers use.
type Product struct {
	// Name is for the API and the logs.
	Name string
	// Title and Description are for the customers. The latter may be empty.
	Title, Description string
	// Unavailable and Degraded choose the alerts that change its state: one that all the matchers
	// of one element match is enough.
	Unavailable, Degraded []labels.Matchers
	// Delay is how long an alert must last to change the state, or a server must be down for the
	// state to be unknown.
	Delay time.Duration
	// Servers are the names of those that know the product. If there is none, all of them do.
	Servers []string
	// DependsOn are the products that this one needs.
	DependsOn []Dependency
	// Internal hides the product from the customers. Those that depend on it still follow it.
	Internal bool
	// Measures are numbers for the customers. They never change the state.
	Measures []measure.Measure
}

// Page is what the products have in common for the customers.
type Page struct {
	// Name is in the address. The page at the root has none.
	Name  string
	Title string
	// Shows are the names of its products, in order.
	Shows []string
	// Messages shows the incidents and the maintenances of ba-incident.
	Messages bool
	// Language is that of the texts, such as fr or pt-BR. Dates follow it too.
	Language string
	Texts    Texts
	// Public removes the password.
	Public bool
	// HistoryDays is how many days the page shows, or 0 to remember nothing: it is the same for all of
	// them. Zone tells when they start.
	HistoryDays int
	Zone        *time.Location
	// URL is the public address of the page. It may be empty.
	URL string
	// Feeds offers the incidents and the maintenances to the programs of the customers.
	Feeds bool
	// Brand is nil without a logo or colors.
	Brand *Brand
	// untranslated counts the texts that stay in English in another language.
	untranslated int
}

// Texts are those of the page, and of what the subscribers receive. Since and Outdated have {time},
// where the time goes.
type Texts struct {
	Operational     string
	Degraded        string
	Unavailable     string
	Unknown         string
	AllOperational  string
	SomeDegraded    string
	SomeUnavailable string
	SomeUnknown     string
	Since           string
	Outdated        string

	// These ones are only used with the last days. Availability has {percent}.
	Availability, ProblemDays, NoData string

	// These ones are only used with measures, as NoData.
	Lowest, Highest string

	// The others are only used with ba-incident.
	Incidents, Maintenances, History                string
	Investigating, Identified, Monitoring, Resolved string
	InProgress, IncidentsUnknown                    string
	Feed, Calendar                                  string

	// These ones are only used with subscriptions. WorksAgain and Subscribed have {product}.
	Subscribe, SubscribeEmail, SubscribeSend, SubscribeBrowser, SubscribePrivacy string
	Subscribed, SubscribeFailed, SubscribeRefused, Close                         string
	WorksAgain, Message                                                          string
}

// historyTexts are the names of those that are only used with the last days.
var historyTexts = []string{"availability", "problem_days", "no_data"}

// measureTexts are the names of those that are only used with measures.
var measureTexts = []string{"lowest", "highest"}

// incidentTexts are the names of those that are only used with ba-incident.
var incidentTexts = []string{"incidents", "maintenances", "history", "investigating", "identified", "monitoring", "resolved", "in_progress", "incidents_unknown"}

// feedTexts are the names of those that are only used with the feeds.
var feedTexts = []string{"feed", "calendar"}

// subscriptionTexts are the names of those that are only used with subscriptions.
var subscriptionTexts = []string{
	"subscribe", "subscribe_email", "subscribe_send", "subscribe_browser", "subscribe_privacy", "subscribed", "subscribe_failed", "subscribe_refused", "close",
	"works_again", "message",
}

// marks are what some texts must have once, and the others never.
var marks = map[string]string{"since": timeMark, "outdated": timeMark, "subscribed": productMark, "works_again": productMark, "availability": percentMark}

func defaultTexts() Texts {
	return Texts{
		Operational: "Operational", Degraded: "Degraded", Unavailable: "Unavailable", Unknown: "Unknown",
		AllOperational:  "All products are operational",
		SomeDegraded:    "Some products are degraded",
		SomeUnavailable: "Some products are unavailable",
		SomeUnknown:     "The state of some products is unknown",
		Since:           "since {time}",
		Outdated:        "This page is not up to date since {time}.",

		Availability: "Availability: {percent}", ProblemDays: "Days with a problem", NoData: "No data",

		Lowest: "Lowest", Highest: "Highest",

		Incidents: "Incidents", Maintenances: "Planned maintenances", History: "Resolved incidents",
		Investigating: "Investigating", Identified: "Identified", Monitoring: "Monitoring", Resolved: "Resolved",
		InProgress: "In progress", IncidentsUnknown: "The incidents and the maintenances cannot be shown now.",
		Feed: "RSS feed", Calendar: "Calendar of the maintenances",

		Subscribe: "Tell me when it works again", SubscribeEmail: "Email address", SubscribeSend: "Send me an email", SubscribeBrowser: "Notify me in this browser",
		SubscribePrivacy: "You receive one message, then we forget you.",
		Subscribed:       "You will know when {product} works again.",
		SubscribeFailed:  "This does not work now, try again later.",
		SubscribeRefused: "Your browser refuses the notifications of this site.",
		Close:            "Close",
		WorksAgain:       "{product} works again",
		Message:          "You asked for this message on our status page. Your address is now deleted.",
	}
}

// timeMark is where a time goes in a text.
const timeMark = "{time}"

// productMark is where the title of a product goes.
const productMark = "{product}"

// percentMark is where the availability of a product goes.
const percentMark = "{percent}"

func (t *Texts) fields() map[string]*string {
	return map[string]*string{
		"operational": &t.Operational, "degraded": &t.Degraded, "unavailable": &t.Unavailable, "unknown": &t.Unknown,
		"all_operational": &t.AllOperational, "some_degraded": &t.SomeDegraded, "some_unavailable": &t.SomeUnavailable, "some_unknown": &t.SomeUnknown,
		"since": &t.Since, "outdated": &t.Outdated,
		"availability": &t.Availability, "problem_days": &t.ProblemDays, "no_data": &t.NoData,
		"lowest": &t.Lowest, "highest": &t.Highest,
		"incidents": &t.Incidents, "maintenances": &t.Maintenances, "history": &t.History,
		"investigating": &t.Investigating, "identified": &t.Identified, "monitoring": &t.Monitoring, "resolved": &t.Resolved,
		"in_progress": &t.InProgress, "incidents_unknown": &t.IncidentsUnknown,
		"feed": &t.Feed, "calendar": &t.Calendar,
		"subscribe": &t.Subscribe, "subscribe_email": &t.SubscribeEmail, "subscribe_send": &t.SubscribeSend, "subscribe_browser": &t.SubscribeBrowser,
		"subscribe_privacy": &t.SubscribePrivacy, "subscribed": &t.Subscribed, "subscribe_failed": &t.SubscribeFailed, "subscribe_refused": &t.SubscribeRefused,
		"close": &t.Close, "works_again": &t.WorksAgain, "message": &t.Message,
	}
}

// Section implements program.Config.
func (c *Config) Section() webconfig.Section { return c.Web }

// Assistants implements program.Assisted.
func (c *Config) Assistants() program.Assistants { return c.MCP }

// Accounts implements program.Config. They are for the team: the customers do not log in.
func (c *Config) Accounts() *accounts.Config { return c.Users }

// Check implements program.Config.
func (c *Config) Check() error {
	_, err := c.Incidents.client()
	_, clusterErr := c.clusterOptions()
	return errors.Join(c.Config.Check(), err, c.Subscriptions.check(), clusterErr, measure.Check(c.Datasources))
}

// Warnings implements program.Warned.
func (c *Config) Warnings() error { return c.warnings }

// Summary implements program.Config.
func (c *Config) Summary() string {
	text := fmt.Sprintf("servers: %d, products: %d", len(c.Servers), len(c.Products))
	if len(c.Pages) > 0 {
		text += fmt.Sprintf(", pages: %d", len(c.all()))
	}
	untranslated := 0
	for _, p := range c.all() {
		untranslated += p.untranslated
	}
	if untranslated > 0 {
		text += fmt.Sprintf(", texts still in English: %d", untranslated)
	}
	return text
}

// Load reads a configuration file.
func Load(path string) (*Config, error) {
	c := &Config{}
	return c, program.ReadFile(path, func(p *document.Parser, directory string, root *yaml.Node) {
		var products, datasources, page, pages, users, incidents, subscriptions, others, section, assistants *yaml.Node
		var retention *document.Duration
		watched := watch.NewSettings()
		fields := map[string]any{"products": &products, "datasources": &datasources, "page": &page, "pages": &pages, "accounts": &users, "incidents": &incidents, "subscriptions": &subscriptions, "cluster": &others, "storage_path": &c.StoragePath, "audit_retention": &retention, "web": &section, "mcp": &assistants}
		maps.Copy(fields, watched.Fields())
		before := p.Count()
		found := p.Fields(root, "configuration", fields)
		c.Web = program.WebSection(p, directory, section, defaultListen)
		c.Incidents = parseIncidents(p, directory, incidents)
		c.Subscriptions = parseSubscriptions(p, directory, subscriptions)
		c.Cluster = parseCluster(p, directory, others)
		c.Users = accounts.Parse(p, directory, "ba-status", users)
		c.MCP = program.ParseAssistants(p, assistants)
		c.AuditRetention = program.AuditRetention(p, root, retention)
		if c.StoragePath == "" {
			c.StoragePath = defaultStorage
			if state, service := program.StateDirectory("ba-status", directory); service {
				c.StoragePath = state
			}
		}
		if !filepath.IsAbs(c.StoragePath) {
			c.StoragePath = filepath.Join(directory, c.StoragePath)
		}
		c.Config = watched.Read(p, directory, root, found, before)
		var servers []string
		for _, s := range c.Servers {
			servers = append(servers, s.Name)
		}
		c.Datasources = datasource.Section(p, directory, datasources)
		items := p.Items(products, "products")
		if len(items) == 0 && p.Count() == before {
			p.Errorf(root, "products must have at least one product")
		}
		names := map[string]bool{}
		for _, item := range items {
			if name := p.Peek(item, "name"); name != "" {
				p.Context = fmt.Sprintf("product %q", name)
			}
			one := parseProduct(p, item, servers, c.Datasources, c.Refresh)
			p.Context = ""
			if one.Name != "" && names[one.Name] {
				p.Errorf(item, "product %q is defined twice", one.Name)
			}
			names[one.Name] = true
			c.Products = append(c.Products, one)
		}
		c.order = sortProducts(p, c.Products, items)
		c.patience = patience(c.Products, c.order)
		if len(items) > 0 && !slices.ContainsFunc(c.Products, func(p Product) bool { return !p.Internal }) {
			p.Errorf(root, "all the products are internal: the page would be empty")
		}
		use := uses{directory: directory, products: c.Products, passwords: users != nil || c.Web.WebInline || c.Web.WebFile != "", incidents: c.Incidents != nil, subscriptions: c.Subscriptions != nil, measures: len(c.measures()) > 0, several: !document.IsNull(document.Resolve(pages))}
		c.Page = parsePage(p, page, nil, use)
		if use.several && document.IsNull(document.Resolve(page)) {
			p.Errorf(root, needsProducts)
		}
		c.Pages = parsePages(p, pages, &c.Page, use)
		c.checkAddresses(p, subscriptions)
		if c.Page.URL == "" && c.Subscriptions != nil {
			c.Page.URL = c.Subscriptions.URL
		}
		c.warnings = p.Warnings()
	})
}

var (
	validName     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	validLanguage = regexp.MustCompile(`^[a-zA-Z]{2,3}(-[a-zA-Z0-9]{2,8})*$`)
)

func parseProduct(p *document.Parser, n *yaml.Node, known []string, sources []datasource.Config, refresh time.Duration) Product {
	var (
		one                                                 Product
		unavailable, degraded, servers, dependsOn, measures *yaml.Node
	)
	delay := document.Duration(defaultDelay)
	found := p.Fields(n, "product", map[string]any{
		"name": &one.Name, "title": &one.Title, "description": &one.Description, "delay": &delay,
		"unavailable": &unavailable, "degraded": &degraded, "servers": &servers,
		"depends_on": &dependsOn, "internal": &one.Internal, "measures": &measures,
	})
	if m := document.Resolve(n); m == nil || m.Kind != yaml.MappingNode {
		return one
	}
	if p.Required(n, found, "name", one.Name) && !validName.MatchString(one.Name) {
		p.Errorf(found["name"], "invalid name, want lowercase letters, digits, - and _: title is the name for the customers")
	}
	if one.Title == "" {
		one.Title = one.Name
	}
	one.Delay = time.Duration(delay)
	p.NotNegative(found["delay"], "delay", delay < 0)
	before := p.Count()
	one.Unavailable = parseConditions(p, unavailable, "unavailable")
	one.Degraded = parseConditions(p, degraded, "degraded")
	one.DependsOn = parseDependencies(p, dependsOn)
	if len(one.Unavailable)+len(one.Degraded)+len(one.DependsOn) == 0 && p.Count() == before {
		p.Errorf(n, "unavailable, degraded or depends_on is required: without them, nothing changes the state of the product")
	}
	one.Measures = parseMeasures(p, measures, one.Name, sources, refresh)
	if one.Internal && len(one.Measures) > 0 {
		p.Errorf(found["measures"], "an internal product has no measures: no page would show them")
	}
	for _, item := range p.Items(servers, "servers") {
		var name string
		if err := item.Decode(&name); err != nil {
			p.FieldError(item, "servers", err)
			continue
		}
		if !slices.Contains(known, name) {
			p.Errorf(item, "unknown server %q", name)
			continue
		}
		one.Servers = append(one.Servers, name)
	}
	if list := document.Resolve(servers); !document.IsNull(list) && list.Kind == yaml.SequenceNode && len(list.Content) == 0 {
		p.Errorf(list, "servers must have at least one name, or be left out for all of them")
	}
	return one
}

func parseConditions(p *document.Parser, n *yaml.Node, what string) []labels.Matchers {
	var all []labels.Matchers
	for _, item := range p.Items(n, what) {
		var matchers *yaml.Node
		before := p.Count()
		p.Fields(item, what, map[string]any{"matchers": &matchers})
		list := watch.Matchers(p, matchers)
		if len(list) == 0 && p.Count() == before {
			p.Errorf(item, "matchers must have at least one matcher: without any, all the alerts would match")
		}
		all = append(all, list)
	}
	return all
}

// uses is what the rest of the configuration has for the pages.
type uses struct {
	// directory is where the paths start.
	directory                string
	products                 []Product
	incidents, subscriptions bool
	// measures tells that a product has some.
	measures bool
	// several tells that the page at the root is not alone.
	several bool
	// passwords tells that something may ask for one.
	passwords bool
}

const needsProducts = "products is required in page when there are other pages: the ones that " + Path + " shows, or [] without any page there"

// parsePage reads the page at the root, or another one which starts with the settings of the root.
func parsePage(p *document.Parser, n *yaml.Node, root *Page, use uses) Page {
	page := Page{Title: "Status", Language: "en", Texts: defaultTexts(), Messages: use.incidents, Public: true, HistoryDays: maxDays, Zone: time.UTC, Feeds: true}
	if root != nil {
		// The title and the address are those of other customers, and so may be the incidents.
		page = *root
		page.Title, page.URL, page.Shows, page.Messages, page.untranslated = "", "", nil, false, 0
	} else {
		for _, one := range use.products {
			if !one.Internal {
				page.Shows = append(page.Shows, one.Name)
			}
		}
	}
	if document.IsNull(document.Resolve(n)) && root == nil {
		return page
	}
	var texts, shows, look *yaml.Node
	var zone string
	what := "page"
	fields := map[string]any{"title": &page.Title, "products": &shows, "incidents": &page.Messages, "language": &page.Language, "texts": &texts, "public": &page.Public, "time_zone": &zone, "url": &page.URL, "feeds": &page.Feeds, "brand": &look}
	if root == nil {
		fields["history_days"] = &page.HistoryDays
	} else {
		what = "pages"
		fields["name"] = &page.Name
	}
	found := p.Fields(n, what, fields)
	if m := document.Resolve(n); m == nil || m.Kind != yaml.MappingNode {
		return page
	}
	given := !document.IsNull(document.Resolve(found["products"]))
	if given {
		page.Shows = parseShows(p, shows, use.products)
	}
	empty := given && len(document.Resolve(shows).Content) == 0
	switch {
	case root != nil:
		p.Required(n, found, "name", page.Name)
		p.Required(n, found, "title", page.Title)
		if !given || empty {
			p.Errorf(n, "products must have at least one product")
		}
	case use.several && !given:
		p.Errorf(n, needsProducts)
	case !use.several && empty:
		p.Errorf(n, "products must have at least one product: the page would be empty")
	}
	if page.Messages && !use.incidents {
		p.Errorf(found["incidents"], "incidents needs the section incidents, with the address of ba-incident")
	}
	if !document.IsNull(document.Resolve(look)) { // Never a part of the one of the root: a logo of one, and the colors of the other.
		page.Brand = parseBrand(p, use.directory, look)
	}
	own := found["language"] != nil && root != nil && page.Language != root.Language
	if own { // The texts of the root are in another language.
		page.Texts = defaultTexts()
	}
	if found["url"] != nil {
		httpclient.ParseAddress(p, n, found, "url", page.URL)
	}
	if page.HistoryDays < 0 || page.HistoryDays > maxDays {
		p.Errorf(found["history_days"], "history_days must be from 0 to %d", maxDays)
	}
	if zone != "" {
		var err error
		if page.Zone, err = time.LoadLocation(zone); err != nil || zone == "Local" {
			p.Errorf(found["time_zone"], "unknown time_zone %q, want a name such as Europe/Paris", zone)
		}
	}
	if !validLanguage.MatchString(page.Language) {
		p.Errorf(found["language"], "invalid language, want a code such as fr or pt-BR")
	}
	targets := map[string]any{}
	all := page.Texts.fields()
	for name, text := range all {
		targets[name] = text
	}
	written := map[string]*yaml.Node{}
	if !document.IsNull(document.Resolve(texts)) {
		written = p.Fields(texts, "texts", targets)
	}
	for _, name := range slices.Sorted(maps.Keys(written)) {
		if all[name] == nil {
			continue // It is already an error.
		}
		text := *all[name]
		if strings.TrimSpace(text) == "" {
			p.Errorf(written[name], "%s must not be empty", name)
		}
		for _, mark := range []string{timeMark, productMark, percentMark} {
			switch count := strings.Count(text, mark); {
			case marks[name] == mark && count != 1:
				p.Errorf(written[name], "%s must have %s once, where the %s goes", name, mark, strings.Trim(mark, "{}"))
			case marks[name] != mark && count > 0:
				p.Errorf(written[name], "%s has no %s: %s must not be in it", name, strings.Trim(mark, "{}"), mark)
			}
		}
	}
	if base, _, _ := strings.Cut(strings.ToLower(page.Language), "-"); base != "en" && (root == nil || own) { // Otherwise, those of the root are already counted.
		for name := range all {
			if written[name] == nil && (page.HistoryDays > 0 || use.measures && name == "no_data" || !slices.Contains(historyTexts, name)) && (use.measures || !slices.Contains(measureTexts, name)) && (use.incidents || !slices.Contains(incidentTexts, name)) && (use.incidents && page.Feeds || !slices.Contains(feedTexts, name)) && (use.subscriptions || !slices.Contains(subscriptionTexts, name)) {
				page.untranslated++
			}
		}
	}
	return page
}
