// Package brand has what makes a page look like the organization that shows it: a logo and colors. Nothing
// else, as free HTML or CSS could hide a problem, or break the security policy of the pages.
package brand

import (
	"fmt"
	"math"
	"strings"
)

// Color is an opaque color.
type Color struct{ R, G, B uint8 }

// White and Black are the ends.
var (
	White = Color{255, 255, 255}
	Black = Color{}
)

// The contrasts that WCAG 2 asks for, at the level AA: for a text, and for what is not one.
const (
	TextContrast  = 4.5
	ShapeContrast = 3.0
)

// ParseColor reads a color such as #1a2b3c or #fff.
func ParseColor(text string) (Color, bool) {
	digits, found := strings.CutPrefix(text, "#")
	if len(digits) == 3 {
		digits = string([]byte{digits[0], digits[0], digits[1], digits[1], digits[2], digits[2]})
	}
	if !found || len(digits) != 6 || strings.Trim(strings.ToLower(digits), "0123456789abcdef") != "" {
		return Color{}, false
	}
	var c Color
	_, err := fmt.Sscanf(digits, "%02x%02x%02x", &c.R, &c.G, &c.B)
	return c, err == nil
}

// MustColor is ParseColor for the colors of the program.
func MustColor(text string) Color {
	c, ok := ParseColor(text)
	if !ok {
		panic("invalid color " + text)
	}
	return c
}

func (c Color) String() string { return fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B) }

// linear removes the gamma of a part of a color.
func linear(v uint8) float64 {
	s := float64(v) / 255
	if s <= 0.04045 {
		return s / 12.92
	}
	return math.Pow((s+0.055)/1.055, 2.4)
}

// luminance is the one of WCAG 2.
func (c Color) luminance() float64 {
	return 0.2126*linear(c.R) + 0.7152*linear(c.G) + 0.0722*linear(c.B)
}

// Contrast goes from 1, for the same color, to 21.
func Contrast(a, b Color) float64 {
	one, other := a.luminance(), b.luminance()
	return (max(one, other) + 0.05) / (min(one, other) + 0.05)
}

// Dark tells whether a white text is easier to read on the color than a black one.
func (c Color) Dark() bool { return Contrast(c, White) > Contrast(c, Black) }

// Over is a color for a text on this one: white if it can be read, black otherwise. One of them always can.
func (c Color) Over() Color {
	if Contrast(c, White) >= TextContrast {
		return White
	}
	return Black
}

// Mix goes from the color to another one: a share of 0 changes nothing, and 1 gives the other.
func (c Color) Mix(other Color, share float64) Color {
	one := func(a, b uint8) uint8 { return uint8(math.Round(float64(a) + (float64(b)-float64(a))*share)) }
	return Color{one(c.R, other.R), one(c.G, other.G), one(c.B, other.B)}
}

// Distance tells how different two colors look, whatever their contrast: from 0 to about 100. It is the one of
// the space OKLab.
func Distance(a, b Color) float64 {
	one, other := a.lab(), b.lab()
	return 100 * math.Hypot(math.Hypot(one[0]-other[0], one[1]-other[1]), one[2]-other[2])
}

func (c Color) lab() [3]float64 {
	r, g, b := linear(c.R), linear(c.G), linear(c.B)
	l := math.Cbrt(0.4122214708*r + 0.5363325363*g + 0.0514459929*b)
	m := math.Cbrt(0.2119034982*r + 0.6806995451*g + 0.1073969566*b)
	s := math.Cbrt(0.0883024619*r + 0.2817188376*g + 0.6299787005*b)
	return [3]float64{
		0.2104542553*l + 0.7936177850*m - 0.0040720468*s,
		1.9779984951*l - 2.4285922050*m + 0.4505937099*s,
		0.0259040371*l + 0.7827717662*m - 0.8086757660*s,
	}
}
