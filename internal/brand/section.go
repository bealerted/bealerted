package brand

import (
	"fmt"
	"math"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
)

// Colors are those of a theme in a configuration, by name.
type Colors struct {
	Given map[string]*Color
	// theme is the name of the section, and nodes are where the colors are.
	theme string
	node  *yaml.Node
	nodes map[string]*yaml.Node
}

// ParseColors reads a section whose fields are colors. It returns nil without any, or if one is not valid.
func ParseColors(p *document.Parser, n *yaml.Node, theme string, names ...string) *Colors {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	texts, targets := make([]string, len(names)), map[string]any{}
	for i, name := range names {
		targets[name] = &texts[i]
	}
	before := p.Count()
	c := &Colors{map[string]*Color{}, theme, n, p.Fields(n, theme, targets)}
	for i, name := range names {
		at := c.nodes[name]
		if at == nil {
			continue
		}
		color, ok := ParseColor(texts[i])
		switch {
		case document.IsNull(document.Resolve(at)):
			p.Errorf(at, `%s.%s needs a color between quotes, such as "#1a2b3c": without them, YAML reads a comment`, theme, name)
		case !ok:
			p.Errorf(at, `%s.%s: invalid color %q, want one such as "#1a2b3c"`, theme, name, texts[i])
		default:
			c.Given[name] = &color
		}
	}
	if len(c.Given) == 0 || p.Count() > before {
		return nil
	}
	return c
}

// Surface is the color that decides whether a theme is dark, or nil.
func (c *Colors) Surface() *Color {
	if background := c.Given["background"]; background != nil {
		return background
	}
	return c.Given["block"]
}

// Warn reports a problem at the first of these colors that the configuration has.
func (c *Colors) Warn(p *document.Parser, names []string, format string, args ...any) {
	at := c.node
	for _, name := range names {
		if c.nodes[name] != nil {
			at = c.nodes[name]
			break
		}
	}
	p.Warnf(at, "%s: %s", c.theme, fmt.Sprintf(format, args...))
}

// Explain tells how far a contrast is from the one that is needed. It is rounded down: 4.49 is not 4.5.
func Explain(a, b Color, want float64) string {
	return fmt.Sprintf("the contrast is %.1f, and %.1f or more is needed", math.Floor(Contrast(a, b)*10)/10, want)
}

// Secondary is a color for the less important texts: the lightest one that can still be read on all of these
// ones, or the text itself.
func Secondary(text, background Color, on ...Color) Color {
	for share := 0.35; share > 0; share -= 0.05 {
		c := text.Mix(background, share)
		if Lowest(c, on...) >= TextContrast {
			return c
		}
	}
	return text
}

// Lowest is the lowest contrast of a color with others.
func Lowest(c Color, on ...Color) float64 {
	lowest := math.Inf(1)
	for _, one := range on {
		lowest = min(lowest, Contrast(c, one))
	}
	return lowest
}
