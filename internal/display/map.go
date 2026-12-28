package display

import (
	"cmp"
	"encoding/xml"
	"io"
	"path"
	"strings"

	"github.com/prometheus/alertmanager/pkg/labels"
	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/brand"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/watch"
	"github.com/bealerted/bealerted/internal/web"
)

const (
	// maxPicture is far more than a plan needs. A screen only downloads it once.
	maxPicture = 5 << 20
	// maxPlaces is more than what anyone can read.
	maxPlaces = 200
)

// Map is a picture with places, whose alerts are told by their labels.
type Map struct {
	// pictures are the names of the files by theme.
	pictures map[string]string
	files    map[string]web.File
	Places   []Place
}

// Place is a point of the picture. X and Y are percentages, from the left and from the top.
type Place struct {
	Name     string
	X, Y     float64
	Matchers labels.Matchers
}

// MapView is what the page shows.
type MapView struct {
	Pictures map[string]string `json:"pictures"`
	Places   []PlaceView       `json:"places"`
	// Elsewhere counts the alerts that no place has.
	Elsewhere Count `json:"elsewhere"`
}

// PlaceView is a place with its alerts.
type PlaceView struct {
	Name string  `json:"name"`
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	Count
}

// Count has the number of alerts that fire, with the highest level, or none.
type Count struct {
	Alerts int    `json:"alerts"`
	Level  string `json:"level,omitempty"`
	// Outdated tells that one of them comes from servers that no longer answer.
	Outdated bool `json:"outdated,omitempty"`
}

func (c *Count) add(a *watch.Alert) {
	if c.Alerts++; c.Alerts == 1 { // The most serious first.
		c.Level = cmp.Or(a.Level, "none")
	}
	c.Outdated = c.Outdated || a.Outdated
}

// view returns the places without any alert, or nil.
func (m *Map) view() *MapView {
	if m == nil {
		return nil
	}
	v := &MapView{Pictures: m.pictures, Places: make([]PlaceView, len(m.Places))}
	for i, p := range m.Places {
		v.Places[i] = PlaceView{Name: p.Name, X: p.X, Y: p.Y}
	}
	return v
}

// add counts an alert at all its places, and returns their indexes.
func (m *Map) add(v *MapView, a *watch.Alert) []int {
	if m == nil {
		return nil
	}
	var at []int
	for i, p := range m.Places {
		if a.Matches(p.Matchers) {
			v.Places[i].add(a)
			at = append(at, i)
		}
	}
	if len(at) == 0 {
		v.Elsewhere.add(a)
	}
	return at
}

// parseMap returns nil without any map.
func parseMap(p *document.Parser, directory string, n *yaml.Node) *Map {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	m := &Map{pictures: map[string]string{}, files: map[string]web.File{}}
	var light, dark string
	var places *yaml.Node
	found := p.Fields(n, "map", map[string]any{"image": &light, "image_dark": &dark, "places": &places})
	if document.Resolve(n).Kind != yaml.MappingNode {
		return m
	}
	picture := func(field, file string) string {
		one, err := brand.ReadPicture(directory, file, "", brand.LogoFormats, maxPicture)
		switch {
		case err != nil:
			p.Errorf(found[field], "%s: %w", field, err)
			return ""
		case path.Ext(one.Name) == ".svg" && !hasSize(one.File):
			p.Errorf(found[field], "%s: %s has no size, so the places cannot be on it: its element svg needs viewBox, or width and height", field, file)
		}
		// Each content has its address, as for a logo.
		name := "map-" + one.File.Hash() + path.Ext(one.Name)
		m.files[name] = one.File
		return name
	}
	if p.Required(n, found, "image", light) {
		m.pictures["light"] = picture("image", light)
		m.pictures["dark"] = m.pictures["light"]
	}
	if dark != "" {
		m.pictures["dark"] = picture("image_dark", dark)
	}
	names := map[string]bool{}
	items := p.Items(places, "places")
	for _, item := range items {
		one := parsePlace(p, item)
		if one.Name != "" && names[one.Name] {
			p.Errorf(item, "place %q is defined twice", one.Name)
		}
		names[one.Name] = true
		m.Places = append(m.Places, one)
	}
	switch {
	case len(items) == 0:
		p.Errorf(n, "map must have at least one place in places")
	case len(items) > maxPlaces:
		p.Errorf(places, "places must have %d places at most", maxPlaces)
	}
	return m
}

func parsePlace(p *document.Parser, n *yaml.Node) Place {
	var one Place
	var matchers *yaml.Node
	found := p.Fields(n, "place", map[string]any{"name": &one.Name, "x": &one.X, "y": &one.Y, "matchers": &matchers})
	if m := document.Resolve(n); m == nil || m.Kind != yaml.MappingNode {
		return one
	}
	p.Required(n, found, "name", one.Name)
	for name, value := range map[string]float64{"x": one.X, "y": one.Y} {
		switch {
		case found[name] == nil:
			p.Errorf(n, "%s is required: a percentage of the picture, from the left for x and from the top for y", name)
		case !(value >= 0 && value <= 100): // Also what is not a number.
			p.Errorf(found[name], "%s must be from 0 to 100, a percentage of the picture", name)
		}
	}
	if one.Matchers = watch.Matchers(p, matchers); len(one.Matchers) == 0 && (matchers == nil || len(document.Resolve(matchers).Content) == 0) {
		p.Errorf(n, "matchers is required: it tells which alerts are at this place")
	}
	return one
}

// hasSize tells whether an SVG has proportions.
func hasSize(f web.File) bool {
	reader := xml.NewDecoder(strings.NewReader(string(f.Content())))
	reader.Strict = false
	reader.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	for {
		token, err := reader.RawToken()
		if err != nil {
			return false
		}
		root, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		given := map[string]bool{}
		for _, a := range root.Attr {
			value := strings.TrimSpace(a.Value)
			given[a.Name.Local] = value != "" && !strings.HasSuffix(value, "%")
		}
		return given["viewBox"] || given["width"] && given["height"]
	}
}
