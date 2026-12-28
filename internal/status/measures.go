package status

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/measure"
)

const (
	maxMeasures = 4
	// By default, a measure changes slowly: customers are many, and do not watch it.
	defaultGraph   = 24 * time.Hour
	defaultMeasure = time.Minute
	// significant is how many digits a number has without decimals.
	significant = 4
)

// MeasureView is a number for the customers, such as the response time. Why it is not known is only in the
// logs.
type MeasureView struct {
	Title    string `json:"title"`
	Unit     string `json:"unit"`
	Decimals *int   `json:"decimals"`
	// Value is null unless the last answer of the data source has it.
	Value *float64 `json:"value"`
	// Graph is null without a graph.
	Graph *MeasureGraph `json:"graph"`
}

// MeasureGraph has the values of the past.
type MeasureGraph struct {
	// From and To are the times of the first point and of the last one. The others are at regular times.
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// Points has a null where nothing is known.
	Points []*float64 `json:"points"`
}

// parseMeasures reads those of a product, whose name they start with.
func parseMeasures(p *document.Parser, n *yaml.Node, product string, sources []datasource.Config, refresh time.Duration) []measure.Measure {
	var all []measure.Measure
	for _, item := range p.Items(n, "measures") {
		m := measure.Measure{Graph: defaultGraph, Interval: max(defaultMeasure, refresh)}
		found := m.Parse(p, item, "measure", sources, refresh, nil)
		if found == nil {
			continue
		}
		p.Required(item, found, "title", m.Title)
		m.Name = product + "/" + m.Title
		if slices.ContainsFunc(all, func(other measure.Measure) bool { return other.Name == m.Name }) {
			p.Errorf(item, "measure %q is defined twice", m.Title)
		}
		all = append(all, m)
	}
	if len(all) > maxMeasures {
		p.Errorf(n, "a product has at most %d measures", maxMeasures)
	}
	return all
}

// measures are those of all the products.
func (c *Config) measures() []measure.Measure {
	var all []measure.Measure
	for i := range c.Products {
		all = append(all, c.Products[i].Measures...)
	}
	return all
}

// show returns what the customers see of the measures of the product.
func (p *Product) show(known map[string]measure.Reading) []MeasureView {
	var all []MeasureView
	for _, m := range p.Measures {
		r := known[m.Name]
		round := func(n *float64) *float64 {
			if n == nil {
				return nil
			}
			number := rounded(*n, m.Decimals)
			return &number
		}
		one := MeasureView{Title: m.Title, Unit: m.Unit, Decimals: m.Decimals, Value: round(r.Number)}
		if r.Points != nil {
			one.Graph = &MeasureGraph{From: r.First, To: r.Last}
			for _, point := range r.Points {
				one.Graph.Points = append(one.Graph.Points, round(point))
			}
		}
		all = append(all, one)
	}
	return all
}

// rounded removes the digits that the page does not show.
func rounded(n float64, decimals *int) float64 {
	text := strconv.FormatFloat(n, 'g', significant, 64)
	if decimals != nil {
		text = strconv.FormatFloat(n, 'f', *decimals, 64)
	}
	number, err := strconv.ParseFloat(text, 64)
	if err != nil { // The largest numbers, rounded up, are too large.
		return n
	}
	return number + 0 // Never -0.
}

// Written is a number of the measure for the browsers without JavaScript. The others write it in the language
// of the page.
func (m MeasureView) Written(n float64) string {
	if m.Decimals != nil {
		return strconv.FormatFloat(n, 'f', *m.Decimals, 64)
	}
	size := math.Abs(n)
	if n != 0 && size < 0.0001 {
		return strconv.FormatFloat(n, 'e', 2, 64)
	}
	unit := ""
	for _, one := range []string{"K", "M", "B", "T"} {
		if size < 1000 {
			break
		}
		n, size, unit = n/1000, size/1000, one
	}
	return strconv.FormatFloat(rounded(n, nil), 'f', -1, 64) + unit
}

// limits returns the lowest value of the graph, and the highest one. The one of now is a part of it.
func (m MeasureView) limits() (low, high float64, known bool) {
	low, high = math.Inf(1), math.Inf(-1)
	for _, n := range append(slices.Clone(m.Graph.Points), m.Value) {
		if n != nil {
			low, high, known = min(low, *n), max(high, *n), true
		}
	}
	return low, high, known
}

// The size of the drawing, and the room for the width of its line.
const (
	graphWidth, graphHeight = 300, 48
	graphEdge               = 3
)

// drawing is a graph in the page. Its texts say what it shows.
type drawing struct {
	Line      string
	From, To  time.Time
	Low, High float64
}

// Drawing returns nil if there is nothing to draw. The line stops where nothing is known.
func (m MeasureView) Drawing() *drawing {
	if m.Graph == nil {
		return nil
	}
	low, high, known := m.limits()
	if !known {
		return nil
	}
	d := &drawing{From: m.Graph.From, To: m.Graph.To, Low: low, High: high}
	if low == high { // In the middle.
		low, high = low-1, high+1
	}
	points := append(slices.Clone(m.Graph.Points), m.Value)
	var line strings.Builder
	draws := false
	for i, n := range points {
		if n == nil {
			draws = false
			continue
		}
		x := graphEdge + (graphWidth-2*graphEdge)*float64(i)/float64(len(points)-1)
		// Half of each one: the difference of two huge numbers may be infinite.
		y := graphEdge + (graphHeight-2*graphEdge)*((high/2-*n/2)/(high/2-low/2))
		if draws {
			fmt.Fprintf(&line, "L%.1f %.1f", x, y)
		} else { // Without a length, a point that is alone would not be there.
			fmt.Fprintf(&line, "M%.1f %.1fh0", x, y)
		}
		draws = true
	}
	d.Line = line.String()
	return d
}
