package display

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/measure"
	"github.com/bealerted/bealerted/internal/program"
	"github.com/bealerted/bealerted/internal/watch"
	"github.com/bealerted/bealerted/internal/webconfig"
)

const defaultListen = "localhost:8882"

// Config is the configuration of ba-display. Nothing else than what it declares can be reached.
type Config struct {
	watch.Config
	Screens   []Screen
	Rotations []Rotation
	Widgets   []Widget
	Images    []Image
	// Datasources are those of the values.
	Datasources []datasource.Config
	Values      []Value
	// Incidents is a ba-incident, and Status a ba-status. They are nil without them.
	Incidents, Status *httpclient.Config
	Web               webconfig.Section
	// warnings are about the colors.
	warnings error
}

// Screen is a page that shows alerts without any action of a person.
type Screen struct {
	watch.Selection
	Title string
	// GroupBy has the labels that make a card.
	GroupBy []string
	// TurnPages is how long each page stays if there are too many cards. If it is zero, only the
	// most serious ones are there.
	TurnPages time.Duration
	// Theme is dark, light or system.
	Theme string
	// Show has the parts of the other programs that are around the alerts.
	Show []string
	// Values are the names of those above the alerts, in this order.
	Values []string
	// InternalDetails shows the incidents and the maintenances as the team sees them, and not as the
	// customers do.
	InternalDetails bool
	// Map is nil without a picture. The cards are then beside it.
	Map *Map
	// Brand is nil without a logo or colors.
	Brand *Brand
}

// The parts that a screen can show.
const (
	showIncidents    = "incidents"
	showMaintenances = "maintenances"
	showProducts     = "products"
)

func (s *Screen) shows(part string) bool { return slices.Contains(s.Show, part) }

// Widget is a small page to show inside another one, in an iframe.
type Widget struct {
	Screen
	// Public removes the password.
	Public bool
	// Sites can show the widget. If there is none, all of them can.
	Sites []string
}

// Image is a small image that tells whether alerts fire, for example in a README.
type Image struct {
	watch.Selection
	// Label is on its left.
	Label string
	// OKText and FiringText are on its right. The latter is empty for the number of alerts.
	OKText, FiringText string
	// Public removes the password.
	Public bool
}

// Section implements program.Config.
func (c *Config) Section() webconfig.Section { return c.Web }

// Accounts implements program.Config: nobody can log in on a screen.
func (c *Config) Accounts() *accounts.Config { return nil }

// NoNavigation implements program.Barred: a screen has no link, and people who pass by can read it.
func (c *Config) NoNavigation() {}

// Summary implements program.Config.
func (c *Config) Summary() string {
	text := fmt.Sprintf("servers: %d, screens: %d, widgets: %d, images: %d", len(c.Servers), len(c.Screens), len(c.Widgets), len(c.Images))
	if len(c.Rotations) > 0 {
		text += fmt.Sprintf(", rotations: %d", len(c.Rotations))
	}
	if len(c.Values) > 0 {
		text += fmt.Sprintf(", values: %d", len(c.Values))
	}
	return text
}

// Warnings implements program.Warned.
func (c *Config) Warnings() error { return c.warnings }

// Check implements program.Config.
func (c *Config) Check() error {
	_, incidents := newClient("incidents", c.Incidents)
	_, status := newClient("status", c.Status)
	sources := measure.Check(c.Datasources)
	return errors.Join(c.Config.Check(), incidents, status, sources)
}

// needs tells whether a screen shows one of these parts.
func (c *Config) needs(parts ...string) bool {
	return slices.ContainsFunc(c.Screens, func(s Screen) bool { return slices.ContainsFunc(parts, s.shows) })
}

// Load reads a configuration file.
func Load(path string) (*Config, error) {
	c := &Config{}
	return c, program.ReadFile(path, func(p *document.Parser, directory string, root *yaml.Node) {
		var screens, rotations, widgets, images, incidents, status, datasources, values, look, section *yaml.Node
		watched := watch.NewSettings()
		fields := map[string]any{"screens": &screens, "rotations": &rotations, "widgets": &widgets, "images": &images, "incidents": &incidents, "status": &status, "datasources": &datasources, "values": &values, "brand": &look, "web": &section}
		maps.Copy(fields, watched.Fields())
		before := p.Count()
		found := p.Fields(root, "configuration", fields)
		c.Web = program.WebSection(p, directory, section, defaultListen)
		c.Incidents = parseProgram(p, directory, incidents, "incidents")
		c.Status = parseProgram(p, directory, status, "status")
		// All that is known, unless a screen chooses.
		var parts []string
		if c.Incidents != nil {
			parts = append(parts, showIncidents, showMaintenances)
		}
		if c.Status != nil {
			parts = append(parts, showProducts)
		}
		c.Config = watched.Read(p, directory, root, found, before)
		c.Datasources = datasource.Section(p, directory, datasources)
		c.Values = parseValues(p, values, c.Datasources, c.Refresh)
		usual := parseBrand(p, directory, look)
		c.Screens = watch.ParseList(p, screens, "screen", func(p *document.Parser, n *yaml.Node) Screen {
			var own, plan *yaml.Node
			s := parseScreen(p, n, parts, c.Values, &own, &plan)
			s.Map = parseMap(p, directory, plan)
			if s.Brand = usual; !document.IsNull(document.Resolve(own)) { // It replaces all of the other one.
				s.Brand = parseBrand(p, directory, own)
			}
			return s
		})
		c.Widgets = watch.ParseList(p, widgets, "widget", parseWidget)
		c.Images = watch.ParseList(p, images, "image", parseImage)
		if found["screens"] != nil && len(c.Screens) == 0 {
			p.Errorf(screens, "screens must have at least one screen, or be left out")
		}
		if found["screens"] == nil && found["widgets"] == nil && found["images"] == nil {
			// Not with the others: whoever declares a public image does not expect a screen with all the alerts.
			c.Screens = []Screen{{Selection: watch.Selection{Name: "main"}, Title: "Alerts", GroupBy: []string{"alertname"}, Theme: "dark", Show: parts, Brand: usual, Values: parseShownValues(p, root, nil, false, c.Values)}}
		}
		c.Rotations = parseRotations(p, rotations, c.Screens)
		c.warnings = p.Warnings()
	})
}

// parseProgram reads how to connect to another program.
func parseProgram(p *document.Parser, directory string, n *yaml.Node, what string) *httpclient.Config {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	c := &httpclient.Config{}
	found := httpclient.Read(p, directory, n, what, c, programTimeout, "", nil)
	if document.Resolve(n).Kind == yaml.MappingNode && found["url"] == nil {
		p.Errorf(n, "url is required")
	}
	return c
}

func parseScreen(p *document.Parser, n *yaml.Node, parts []string, values []Value, look, plan **yaml.Node) Screen {
	s := Screen{Title: "Alerts", Theme: "dark", Show: parts}
	var turn document.Duration
	var show, shown *yaml.Node
	found := s.parse(p, n, "screen", map[string]any{"turn_pages": &turn, "show": &show, "values": &shown, "internal_details": &s.InternalDetails, "brand": look, "map": plan})
	if s.TurnPages = time.Duration(turn); s.TurnPages != 0 && s.TurnPages < 5*time.Second {
		p.Errorf(found["turn_pages"], "turn_pages must be at least 5s, or 0 to not turn")
	}
	s.Values = parseShownValues(p, n, shown, found["values"] != nil, values)
	if found["show"] == nil {
		return s
	}
	s.Show = nil
	for _, item := range p.Items(show, "show") {
		var part string
		if err := item.Decode(&part); err != nil {
			p.FieldError(item, "show", err)
			continue
		}
		program := "incidents"
		if part == showProducts {
			program = "status"
		}
		switch {
		case !slices.Contains([]string{showIncidents, showMaintenances, showProducts}, part):
			p.Errorf(item, "invalid show, want incidents, maintenances or products")
		case !slices.Contains(parts, part):
			p.Errorf(item, "show has %s, but the configuration has no %s", part, program)
		case s.shows(part):
			p.Errorf(item, "show has %s twice", part)
		}
		s.Show = append(s.Show, part)
	}
	return s
}

// parse reads what a screen and a widget have in common, and the other fields.
func (s *Screen) parse(p *document.Parser, n *yaml.Node, what string, others map[string]any) map[string]*yaml.Node {
	var groupBy *yaml.Node
	fields := map[string]any{"title": &s.Title, "group_by": &groupBy, "theme": &s.Theme}
	maps.Copy(fields, others)
	found := s.Parse(p, n, what, fields)
	s.GroupBy = watch.GroupBy(p, groupBy)
	if !slices.Contains([]string{"dark", "light", "system"}, s.Theme) {
		p.Errorf(found["theme"], "invalid theme, want dark, light or system")
	}
	return found
}

func parseWidget(p *document.Parser, n *yaml.Node) Widget {
	w := Widget{Screen: Screen{Title: "Alerts", Theme: "light"}}
	var sites *yaml.Node
	w.parse(p, n, "widget", map[string]any{"public": &w.Public, "sites": &sites})
	for _, item := range p.Items(sites, "sites") {
		var text string
		if err := item.Decode(&text); err != nil {
			p.FieldError(item, "sites", err)
			continue
		}
		// It goes into a header, where a space or a semicolon would change its meaning.
		if !validSite.MatchString(text) {
			p.Errorf(item, "invalid site %q, want an address without path, such as https://wiki.example.com or https://*.example.com", text)
			continue
		}
		w.Sites = append(w.Sites, text)
	}
	return w
}

var validSite = regexp.MustCompile(`^https?://(\*\.)?[a-zA-Z0-9]([a-zA-Z0-9.-]*[a-zA-Z0-9])?(:[0-9]{1,5})?$`)

func parseImage(p *document.Parser, n *yaml.Node) Image {
	i := Image{OKText: "ok"}
	i.Parse(p, n, "image", map[string]any{"label": &i.Label, "ok_text": &i.OKText, "firing_text": &i.FiringText, "public": &i.Public})
	if i.Label == "" {
		i.Label = i.Name
	}
	return i
}
