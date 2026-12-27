package display

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/watch"
)

const (
	defaultTurn  = 30 * time.Second
	minTurn      = 5 * time.Second
	defaultLevel = "critical"
	// noLevel never interrupts a rotation.
	noLevel = "none"
)

// Rotation is a page that shows several screens in turn.
type Rotation struct {
	// Name is a part of the address, and is not the one of a screen.
	Name string
	// AlertLevel is the least serious level that keeps the page on the screens that have such an alert. It is
	// empty if nothing does.
	AlertLevel string
	// Turns are in this order. A screen can have several ones.
	Turns []Turn
}

// Turn is how long a screen stays.
type Turn struct {
	Screen string
	For    time.Duration
}

// RotationView is what the page of a rotation needs to choose a screen by itself, even without an answer.
type RotationView struct {
	Version string     `json:"version"`
	Name    string     `json:"name"`
	Turns   []TurnView `json:"turns"`
	// Screens are those of the turns, once each.
	Screens []TurnScreen `json:"screens"`
}

// TurnView is a turn.
type TurnView struct {
	Screen  string  `json:"screen"`
	Seconds float64 `json:"seconds"`
}

// TurnScreen is a screen of a rotation.
type TurnScreen struct {
	// Serious is how many alerts keep the page on this screen, and SeriousAt when the last one started.
	Serious   int       `json:"serious"`
	SeriousAt time.Time `json:"seriousAt,omitzero"`
	View      View      `json:"view"`
}

// view returns what the page of the rotation shows, with the views of all the screens.
func (r *Rotation) view(screens []Screen, views map[string]View, state watch.State, version string) RotationView {
	v := RotationView{Version: version, Name: r.Name}
	serious := watch.Selection{MinLevel: r.AlertLevel}
	done := map[string]bool{}
	for _, turn := range r.Turns {
		v.Turns = append(v.Turns, TurnView{turn.Screen, turn.For.Seconds()})
		if done[turn.Screen] {
			continue
		}
		done[turn.Screen] = true
		one := TurnScreen{View: views[turn.Screen]}
		s := &screens[slices.IndexFunc(screens, func(s Screen) bool { return s.Name == turn.Screen })]
		for _, a := range state.Alerts {
			if r.AlertLevel == "" || a.State != "firing" || !serious.Has(a) || !s.Has(a) {
				continue
			}
			if one.Serious++; a.StartsAt.After(one.SeriousAt) {
				one.SeriousAt = a.StartsAt
			}
		}
		v.Screens = append(v.Screens, one)
	}
	return v
}

// parseRotations reads the rotations, once the screens are known.
func parseRotations(p *document.Parser, n *yaml.Node, screens []Screen) []Rotation {
	defer func() { p.Context = "" }()
	names := map[string]string{}
	for _, s := range screens {
		names[s.Name] = "screen"
	}
	var all []Rotation
	for _, item := range p.Items(n, "rotations") {
		p.Context = ""
		if name := p.Peek(item, "name"); name != "" {
			p.Context = fmt.Sprintf("rotation %q", name)
		}
		r := Rotation{AlertLevel: defaultLevel}
		var turns *yaml.Node
		found := p.Fields(item, "rotation", map[string]any{"name": &r.Name, "alert_level": &r.AlertLevel, "screens": &turns})
		if m := document.Resolve(item); m == nil || m.Kind != yaml.MappingNode {
			continue
		}
		watch.CheckName(p, item, found, r.Name)
		if other := names[r.Name]; other != "" && r.Name != "" {
			p.Errorf(item, "there is already a %s with this name: both would have the same address", other)
		}
		names[r.Name] = "rotation"
		switch {
		case r.AlertLevel == noLevel:
			r.AlertLevel = ""
		case !slices.Contains(watch.Levels, r.AlertLevel):
			p.Errorf(found["alert_level"], "invalid alert_level, want %s or %s", strings.Join(watch.Levels, ", "), noLevel)
		}
		before := p.Count()
		for _, one := range p.Items(turns, "screens") {
			r.Turns = append(r.Turns, parseTurn(p, one, screens))
		}
		if len(r.Turns) < 2 && p.Count() == before {
			p.Errorf(cmp.Or(turns, item), "screens must have at least two screens")
		}
		all = append(all, r)
	}
	return all
}

func parseTurn(p *document.Parser, n *yaml.Node, screens []Screen) Turn {
	var t Turn
	stay := document.Duration(defaultTurn)
	found := p.Fields(n, "screens", map[string]any{"name": &t.Screen, "for": &stay})
	if m := document.Resolve(n); m == nil || m.Kind != yaml.MappingNode {
		return t
	}
	if p.Required(n, found, "name", t.Screen) && !slices.ContainsFunc(screens, func(s Screen) bool { return s.Name == t.Screen }) {
		p.Errorf(found["name"], "unknown screen %q", t.Screen)
	}
	if t.For = time.Duration(stay); t.For < minTurn {
		p.Errorf(found["for"], "for must be at least %s", minTurn)
	}
	return t
}
