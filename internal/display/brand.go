package display

import (
	"path"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/brand"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/web"
)

// Look is how a screen looks in a theme.
type Look struct {
	// Theme has the other colors: a screen whose light theme has a dark background needs those of the dark one.
	Theme string `json:"theme"`
	// Logo is the name of a file, or empty.
	Logo string `json:"logo"`
	// Colors are variables of the style, without those of Theme that remain.
	Colors map[string]string `json:"colors"`
}

// Brand has the looks of a screen by theme, light and dark, and its images by name.
type Brand struct {
	looks map[string]Look
	files map[string]web.File
}

// theme has the colors around the alerts. Those of the levels are never chosen by the configuration.
type theme struct {
	name                     string
	background, block, text  brand.Color
	bad                      brand.Color
	critical, high, mid, low brand.Color
	other                    brand.Color
}

// The themes of style.css.
var themes = map[bool]theme{
	false: {
		"light", brand.MustColor("#f7f8f6"), brand.White, brand.MustColor("#18211d"), brand.MustColor("#fbe4e2"),
		brand.MustColor("#dc3c3d"), brand.MustColor("#f18a59"), brand.MustColor("#fbb315"), brand.MustColor("#257de0"), brand.MustColor("#8b9690"),
	},
	true: {
		"dark", brand.MustColor("#121815"), brand.MustColor("#1b2420"), brand.MustColor("#e6ebe7"), brand.MustColor("#45211e"),
		brand.MustColor("#dc3c3d"), brand.MustColor("#f18a59"), brand.MustColor("#fbb315"), brand.MustColor("#338ced"), brand.MustColor("#77857e"),
	},
}

const (
	// tint is how much of its level the color of a card has, at most, in display.css.
	tint = 0.2
	// levelDistance is how different a level must look from what is behind it. In the themes above, the
	// closest one is at 23.
	levelDistance = 20
)

// parseBrand reads a section brand. It returns nil without anything in it.
func parseBrand(p *document.Parser, directory string, n *yaml.Node) *Brand {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	var (
		logo, darkLogo string
		light, dark    *yaml.Node
	)
	found := p.Fields(n, "brand", map[string]any{"logo": &logo, "logo_dark": &darkLogo, "light": &light, "dark": &dark})
	b := &Brand{map[string]Look{}, map[string]web.File{}}
	image := func(field, file string) string {
		if file == "" {
			return ""
		}
		one, err := brand.ReadImage(directory, file, "", brand.LogoFormats)
		if err != nil {
			p.Errorf(found[field], "%s: %w", field, err)
			return ""
		}
		// Each content has its address: a page that is never loaded again sees a new logo. No screen has a
		// dot in its name.
		name := "brand-" + one.File.Hash() + path.Ext(one.Name)
		b.files[name] = one.File
		return name
	}
	lightName, darkName := image("logo", logo), image("logo_dark", darkLogo)
	if darkLogo != "" && logo == "" {
		p.Errorf(found["logo_dark"], "logo_dark needs logo, for the light theme")
	}
	if darkName == "" {
		darkName = lightName
	}
	lightLook, darkLook := parseLook(p, light, themes[false]), parseLook(p, dark, themes[true])
	lightLook.Logo, darkLook.Logo = lightName, darkName
	if len(b.files)+len(lightLook.Colors)+len(darkLook.Colors) == 0 {
		return nil
	}
	b.looks["light"], b.looks["dark"] = lightLook, darkLook
	return b
}

// parseLook reads the colors of a theme, and completes them.
func parseLook(p *document.Parser, n *yaml.Node, t theme) Look {
	look := Look{Theme: t.name, Colors: map[string]string{}}
	c := brand.ParseColors(p, n, t.name, "background", "block", "text", "header")
	if c == nil {
		return look
	}
	if surface := c.Surface(); surface != nil {
		t = themes[surface.Dark()]
		look.Theme = t.name
	}
	if background := c.Given["background"]; background != nil {
		t.background, t.block = *background, brand.White
		if t.name == "dark" {
			t.block = background.Mix(brand.White, 0.06)
		}
	}
	if block := c.Given["block"]; block != nil {
		t.block = *block
	}
	if text := c.Given["text"]; text != nil {
		t.text = *text
	}
	set := func(name string, color brand.Color) { look.Colors["--"+name] = color.String() }
	if c.Surface() != nil || c.Given["text"] != nil {
		set("body", t.background)
		set("block", t.block)
		set("text", t.text)
		set("text-2", brand.Secondary(t.text, t.background, append(t.cards(), t.background)...))
		set("border", t.block.Mix(t.text, 0.2))
	}
	if header := c.Given["header"]; header != nil {
		set("header", *header)
		set("on-header", header.Over())
	}
	t.check(p, c)
	return look
}

type level struct {
	name  string
	color brand.Color
}

func (t *theme) levels() []level {
	return []level{{"critical", t.critical}, {"high", t.high}, {"medium", t.mid}, {"low", t.low}, {"without level", t.other}}
}

// cards are the colors that a text can be on, besides the background.
func (t *theme) cards() []brand.Color {
	all := []brand.Color{t.block}
	for _, one := range t.levels() {
		all = append(all, t.block.Mix(one.color, tint))
	}
	return all
}

// check warns about what is hard to read from the other side of a room.
func (t *theme) check(p *document.Parser, c *brand.Colors) {
	if brand.Contrast(t.text, t.background) < brand.TextContrast {
		c.Warn(p, []string{"text", "background", "block"}, "the text %s is hard to read on the background %s: %s", t.text, t.background, brand.Explain(t.text, t.background, brand.TextContrast))
	}
	worst := t.block
	for _, one := range t.cards() {
		if brand.Contrast(t.text, one) < brand.Contrast(t.text, worst) {
			worst = one
		}
	}
	if brand.Contrast(t.text, worst) < brand.TextContrast {
		c.Warn(p, []string{"text", "block", "background"}, "the text %s is hard to read on the cards %s, with the color of their level: %s", t.text, t.block, brand.Explain(t.text, worst, brand.TextContrast))
	}
	if brand.Contrast(t.text, t.bad) < brand.TextContrast {
		c.Warn(p, []string{"text", "background", "block"}, "the text %s is hard to read on the message of an outage %s: %s", t.text, t.bad, brand.Explain(t.text, t.bad, brand.TextContrast))
	}
	for _, surface := range []struct {
		name, what string
		color      brand.Color
	}{{"background", "background", t.background}, {"block", "cards", t.block}, {"header", "header", t.background}} {
		if surface.name == "header" {
			if c.Given["header"] == nil {
				continue
			}
			surface.color = *c.Given["header"]
		}
		var similar []string
		for _, one := range t.levels() {
			if brand.Distance(one.color, surface.color) < levelDistance {
				similar = append(similar, one.name)
			}
		}
		if len(similar) > 0 {
			c.Warn(p, []string{surface.name, "background", "block"}, "the %s %s looks like the color of a level, which is then hard to see: %s", surface.what, surface.color, strings.Join(similar, ", "))
		}
	}
}

// all returns the looks by theme, or nil.
func (b *Brand) all() map[string]Look {
	if b == nil {
		return nil
	}
	return b.looks
}
