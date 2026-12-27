package display

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/program"
	"github.com/bealerted/bealerted/internal/watch"
	"github.com/bealerted/bealerted/internal/webconfig"
)

const defaultListen = "localhost:8882"

// Config is the configuration of ba-display. Nothing else than what it declares can be reached.
type Config struct {
	watch.Config
	Screens []Screen
	Widgets []Widget
	Images  []Image
	Web     webconfig.Section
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
}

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

// Summary implements program.Config.
func (c *Config) Summary() string {
	return fmt.Sprintf("servers: %d, screens: %d, widgets: %d, images: %d", len(c.Servers), len(c.Screens), len(c.Widgets), len(c.Images))
}

// Load reads a configuration file.
func Load(path string) (*Config, error) {
	c := &Config{}
	return c, program.ReadFile(path, func(p *document.Parser, directory string, root *yaml.Node) {
		var screens, widgets, images, section *yaml.Node
		watched := watch.NewSettings()
		fields := map[string]any{"screens": &screens, "widgets": &widgets, "images": &images, "web": &section}
		maps.Copy(fields, watched.Fields())
		before := p.Count()
		found := p.Fields(root, "configuration", fields)
		c.Web = program.WebSection(p, directory, section, defaultListen)
		c.Screens = watch.ParseList(p, screens, "screen", parseScreen)
		c.Widgets = watch.ParseList(p, widgets, "widget", parseWidget)
		c.Images = watch.ParseList(p, images, "image", parseImage)
		if found["screens"] != nil && len(c.Screens) == 0 {
			p.Errorf(screens, "screens must have at least one screen, or be left out")
		}
		if found["screens"] == nil && found["widgets"] == nil && found["images"] == nil {
			// Not with the others: whoever declares a public image does not expect a screen with all the alerts.
			c.Screens = []Screen{{Selection: watch.Selection{Name: "main"}, Title: "Alerts", GroupBy: []string{"alertname"}, Theme: "dark"}}
		}
		c.Config = watched.Read(p, directory, root, found, before)
	})
}

func parseScreen(p *document.Parser, n *yaml.Node) Screen {
	s := Screen{Title: "Alerts", Theme: "dark"}
	var turn document.Duration
	found := s.parse(p, n, "screen", map[string]any{"turn_pages": &turn})
	if s.TurnPages = time.Duration(turn); s.TurnPages != 0 && s.TurnPages < 5*time.Second {
		p.Errorf(found["turn_pages"], "turn_pages must be at least 5s, or 0 to not turn")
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
