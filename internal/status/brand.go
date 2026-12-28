package status

import (
	"fmt"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/brand"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/web"
)

// brandStyle has the colors of a page. All the files of a brand start in the same way, and have a dot,
// which the name of a page cannot have.
const (
	brandPrefix = "brand"
	brandStyle  = brandPrefix + ".css"
)

// Brand is what makes a page look like the site of the organization.
type Brand struct {
	// Logo, DarkLogo and Icon are the names of files, or empty.
	Logo, DarkLogo, Icon string
	// Styled tells that there are colors, and Band that the logo and the title are on one of them.
	Styled, Band bool
	files        map[string]web.File
}

// isBrand tells whether the name of a file may be one of a brand.
func isBrand(name string) bool {
	return strings.HasPrefix(name, brandPrefix) && strings.Contains(name, ".")
}

// theme has the colors of a page. The states are never chosen by the configuration: they mean something.
type theme struct {
	dark                                 bool
	background, block, text, second      brand.Color
	border, accent, over, hover, link    brand.Color
	header, onHeader                     *brand.Color
	onState                              brand.Color
	operational, degraded, down, unknown brand.Color
}

// The themes of status.css.
var (
	lightTheme = theme{
		background: brand.MustColor("#f7f8f6"), block: brand.White, text: brand.MustColor("#18211d"), second: brand.MustColor("#55615b"), border: brand.MustColor("#cfd5cf"),
		onState: brand.White, operational: brand.MustColor("#2e7d4f"), degraded: brand.MustColor("#8f6200"), down: brand.MustColor("#b3261e"), unknown: brand.MustColor("#55615b"),
	}
	darkTheme = theme{
		dark:       true,
		background: brand.MustColor("#121815"), block: brand.MustColor("#1b2420"), text: brand.MustColor("#e6ebe7"), second: brand.MustColor("#a0ada6"), border: brand.MustColor("#35413b"),
		onState: brand.MustColor("#121815"), operational: brand.MustColor("#69c28d"), degraded: brand.MustColor("#f0b929"), down: brand.MustColor("#ff8a80"), unknown: brand.MustColor("#a0ada6"),
	}
)

// parseBrand reads the section brand. It returns nil without anything in it.
func parseBrand(p *document.Parser, directory string, n *yaml.Node) *Brand {
	var (
		logo, darkLogo, icon string
		light, dark          *yaml.Node
	)
	found := p.Fields(n, "brand", map[string]any{"logo": &logo, "logo_dark": &darkLogo, "icon": &icon, "light": &light, "dark": &dark})
	b := &Brand{files: map[string]web.File{}}
	image := func(field, path, name string, formats []string) string {
		if path == "" {
			return ""
		}
		one, err := brand.ReadImage(directory, path, brandPrefix+"-"+name, formats)
		if err != nil {
			p.Errorf(found[field], "%s: %w", field, err)
			return ""
		}
		b.files[one.Name] = one.File
		return one.Name
	}
	b.Logo = image("logo", logo, "logo", brand.LogoFormats)
	b.DarkLogo = image("logo_dark", darkLogo, "logo-dark", brand.LogoFormats)
	b.Icon = image("icon", icon, "icon", brand.IconFormats)
	if darkLogo != "" && logo == "" {
		p.Errorf(found["logo_dark"], "logo_dark needs logo, for the light theme")
	}
	var css strings.Builder
	for _, one := range []struct {
		name  string
		node  *yaml.Node
		usual theme
	}{{"light", light, lightTheme}, {"dark", dark, darkTheme}} {
		if t := parseTheme(p, one.node, one.name, one.usual); t != nil {
			fmt.Fprintf(&css, "@media (prefers-color-scheme: %s) {\n  :root {\n%s  }\n}\n", one.name, t.css())
			b.Band = b.Band || t.header != nil
		}
	}
	if css.Len() > 0 {
		b.Styled = true
		b.files[brandStyle] = web.NewFile(".css", []byte(css.String()))
	}
	if len(b.files) == 0 {
		return nil
	}
	return b
}

// parseTheme reads the colors of a theme, and completes them. It returns nil without any.
func parseTheme(p *document.Parser, n *yaml.Node, name string, t theme) *theme {
	c := brand.ParseColors(p, n, name, "background", "block", "text", "accent", "header")
	if c == nil {
		return nil
	}
	t.complete(c)
	t.check(p, c)
	return &t
}

// complete uses the colors of the configuration. The others follow them, so that a few are enough.
func (t *theme) complete(colors *brand.Colors) {
	given, surface := colors.Given, colors.Surface()
	if surface != nil && surface.Dark() != t.dark { // Such as a site that is always dark.
		if *t = lightTheme; surface.Dark() {
			*t = darkTheme
		}
	}
	if c := given["background"]; c != nil {
		t.background, t.block = *c, brand.White
		if t.dark {
			t.block = c.Mix(brand.White, 0.06)
		}
	}
	if c := given["block"]; c != nil {
		t.block = *c
	}
	if c := given["text"]; c != nil {
		t.text = *c
	}
	if surface != nil || given["text"] != nil {
		t.border = t.block.Mix(t.text, 0.2)
		t.second = brand.Secondary(t.text, t.background, t.background, t.block)
	}
	// Without an accent, the buttons have the colors of the text.
	t.accent, t.over, t.hover, t.link = t.text, t.block, t.second, t.second
	if c := given["accent"]; c != nil {
		t.accent, t.over, t.link = *c, c.Over(), *c
		away := brand.Black
		if t.over == brand.Black {
			away = brand.White
		}
		t.hover = c.Mix(away, 0.2)
	}
	if c := given["header"]; c != nil {
		over := c.Over()
		t.header, t.onHeader = c, &over
	}
}

// check warns about what is hard to read. It is not an error: only the organization knows its rules.
func (t *theme) check(p *document.Parser, c *brand.Colors) {
	low := func(a, b brand.Color, want float64) bool { return brand.Contrast(a, b) < want }
	for _, surface := range []struct {
		name, what   string
		color        brand.Color
		accent, sign float64 // What the accent and the states need there.
	}{
		{"background", "the background", t.background, brand.TextContrast, brand.ShapeContrast},
		{"block", "the blocks", t.block, brand.ShapeContrast, brand.TextContrast},
	} {
		if low(t.text, surface.color, brand.TextContrast) {
			c.Warn(p, []string{"text", surface.name}, "the text %s is hard to read on %s %s: %s", t.text, surface.what, surface.color, brand.Explain(t.text, surface.color, brand.TextContrast))
		}
		if c.Given["accent"] != nil && low(t.accent, surface.color, surface.accent) {
			c.Warn(p, []string{"accent"}, "the accent %s is hard to see on %s %s: %s", t.accent, surface.what, surface.color, brand.Explain(t.accent, surface.color, surface.accent))
		}
		var states []string
		worst := brand.Color{}
		for _, state := range []struct {
			name  string
			color brand.Color
		}{{Operational, t.operational}, {Degraded, t.degraded}, {Unavailable, t.down}, {Unknown, t.unknown}} {
			if low(state.color, surface.color, surface.sign) {
				if len(states) == 0 || brand.Contrast(state.color, surface.color) < brand.Contrast(worst, surface.color) {
					worst = state.color
				}
				states = append(states, state.name)
			}
		}
		if len(states) > 0 {
			c.Warn(p, []string{surface.name, "background", "block"}, "the colors of the states are hard to see on %s %s (%s): %s", surface.what, surface.color, strings.Join(states, ", "), brand.Explain(worst, surface.color, surface.sign))
		}
	}
}

// css has the variables of status.css. A color is always written by the program.
func (t *theme) css() string {
	scheme := "light"
	if t.dark {
		scheme = "dark"
	}
	var css strings.Builder
	fmt.Fprintf(&css, "    color-scheme: %s;\n", scheme)
	for _, one := range []struct {
		name  string
		color *brand.Color
	}{
		{"body", &t.background}, {"block", &t.block}, {"text", &t.text}, {"text-2", &t.second}, {"border", &t.border},
		{"on-state", &t.onState}, {"operational", &t.operational}, {"degraded", &t.degraded}, {"unavailable", &t.down}, {"unknown", &t.unknown},
		{"accent", &t.accent}, {"on-accent", &t.over}, {"accent-2", &t.hover}, {"link", &t.link}, {"header", t.header}, {"on-header", t.onHeader},
	} {
		if one.color != nil {
			fmt.Fprintf(&css, "    --%s: %s;\n", one.name, one.color)
		}
	}
	return css.String()
}
