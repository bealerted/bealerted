package display

import (
	"cmp"
	"fmt"
	"html"
	"slices"
	"strings"

	"github.com/bealerted/bealerted/internal/watch"
)

// colors have enough contrast with a white text.
var colors = map[string]string{
	"ok": "#2e7d4f", "unknown": "#55615b", "critical": "#b3261e", "high": "#ae4a17", "medium": "#8a5f00", "low": "#1f66b8", "": "#a3372c",
}

// state returns the text on the right of an image and its color. What is not sure is unknown: an
// image must not say that all is well during an outage.
func (i *Image) state(state watch.State) (text, color string) {
	firing := 0
	level := ""
	for _, a := range state.Alerts { // The most serious first.
		if a.State != "firing" || a.Outdated || !i.Has(a) {
			continue
		}
		if firing++; firing == 1 {
			level = a.Level
		}
	}
	switch {
	case firing == 1:
		return cmp.Or(i.FiringText, "1 alert"), colors[level]
	case firing > 1:
		return cmp.Or(i.FiringText, fmt.Sprintf("%d alerts", firing)), colors[level]
	case slices.ContainsFunc(state.Servers, func(s watch.ServerStatus) bool { return s.State != "up" }):
		return "unknown", colors["unknown"]
	}
	return i.OKText, colors["ok"]
}

// draw writes the image in SVG, which has no script, no style and no other file: the sites that
// show images refuse them.
func (i *Image) draw(state watch.State) []byte {
	const height, margin = 20, 6
	label := watch.OneLine(i.Label)
	text, color := i.state(state)
	text = watch.OneLine(text)
	left, right := width(label), width(text)
	middle, total := left+2*margin, left+right+4*margin
	var b strings.Builder
	name := html.EscapeString(label + ": " + text)
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" role="img" aria-label="%s"><title>%s</title>`, total, height, name, name)
	fmt.Fprintf(&b, `<clipPath id="r"><rect width="%d" height="%d" rx="3"/></clipPath><g clip-path="url(#r)">`, total, height)
	fmt.Fprintf(&b, `<rect width="%d" height="%d" fill="#3a4540"/><rect x="%d" width="%d" height="%d" fill="%s"/></g>`, middle, height, middle, total-middle, height, color)
	b.WriteString(`<g fill="#fff" font-family="Verdana,Geneva,'DejaVu Sans',sans-serif" font-size="11">`)
	for _, part := range []struct {
		x, width int
		text     string
	}{{margin, left, label}, {middle + margin, right, text}} {
		// The length is imposed, as nobody knows the fonts of the reader.
		fmt.Fprintf(&b, `<text x="%d" y="14" textLength="%d" lengthAdjust="spacingAndGlyphs">%s</text>`, part.x, part.width, html.EscapeString(part.text))
	}
	b.WriteString("</g></svg>\n")
	return []byte(b.String())
}

// width is about the one of a text in Verdana, at the size 11.
func width(text string) int {
	sum := 0.0
	for _, r := range text {
		switch {
		case strings.ContainsRune("fijlrtI.,:;|!'()[] ", r):
			sum += 4.3
		case strings.ContainsRune("mwMW@%", r):
			sum += 10.5
		case r >= 0x1100: // Chinese, Japanese, Korean and emojis.
			sum += 11
		case r >= 'A' && r <= 'Z':
			sum += 7.7
		default:
			sum += 6.8
		}
	}
	return max(1, int(sum+0.5))
}
