// Package measure reads numbers and their small graphs from VictoriaMetrics or Prometheus, for the pages of
// several programs. A number only exists if the last answer has it: an old one never looks like a current one.
package measure

import (
	"slices"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/document"
)

const (
	maxDecimals = 6
	maxUnit     = 20
	// graphPoints is how many times the line of a graph has, besides the value of now.
	graphPoints        = 60
	minGraph, maxGraph = 10 * time.Minute, 31 * 24 * time.Hour
)

// Measure is a number from a query, and how to write it.
type Measure struct {
	// Name identifies it, also in the logs.
	Name, Title string
	// Datasource is the name of the data source of the query, which gives a single series.
	Datasource, Query string
	Unit              string
	// Decimals is nil for a short number, such as 12.3K.
	Decimals *int
	// Graph is how far the line goes back. Without it, there is only the number.
	Graph time.Duration
	// Interval is how often the query is sent.
	Interval time.Duration
}

// step is the time between two points of the graph, in whole seconds as Prometheus rounds the others.
func (m *Measure) step() time.Duration {
	return (m.Graph/graphPoints + time.Second - 1).Truncate(time.Second)
}

// Parse reads the fields of a measure, and the others, once the data sources are known. Graph and Interval
// have their default values. It returns nil if the node is not a mapping.
func (m *Measure) Parse(p *document.Parser, n *yaml.Node, what string, sources []datasource.Config, refresh time.Duration, others map[string]any) map[string]*yaml.Node {
	graph, interval := document.Duration(m.Graph), document.Duration(m.Interval)
	fields := map[string]any{
		"title": &m.Title, "datasource": &m.Datasource, "query": &m.Query, "unit": &m.Unit, "decimals": &m.Decimals, "graph": &graph, "interval": &interval,
	}
	for name, target := range others {
		fields[name] = target
	}
	found := p.Fields(n, what, fields)
	if resolved := document.Resolve(n); resolved == nil || resolved.Kind != yaml.MappingNode {
		return nil
	}
	before := p.Count()
	datasource.Choose(p, sources, n, found["datasource"], &m.Datasource)
	if p.Required(n, found, "query", m.Query) && p.Count() == before {
		source := sources[slices.IndexFunc(sources, func(d datasource.Config) bool { return d.Name == m.Datasource })]
		if language := source.Type.Language(); language != "" { // Another type has its own error.
			if err := language.Check(m.Query); err != nil {
				p.Errorf(found["query"], "invalid query: %v", err)
			}
		}
	}
	if len([]rune(m.Unit)) > maxUnit {
		p.Errorf(found["unit"], "unit must have at most %d characters", maxUnit)
	}
	if m.Decimals != nil && (*m.Decimals < 0 || *m.Decimals > maxDecimals) {
		p.Errorf(found["decimals"], "decimals must be between 0 and %d", maxDecimals)
	}
	if m.Graph = time.Duration(graph); m.Graph != 0 && (m.Graph < minGraph || m.Graph > maxGraph) {
		p.Errorf(found["graph"], "graph must be between 10m and 31d, or 0 without a graph")
	}
	if m.Interval = time.Duration(interval); m.Interval < refresh {
		p.Errorf(found["interval"], "interval must be at least refresh_interval")
	}
	return found
}

// Check tells whether the clients of the data sources can be made, without connecting to them.
func Check(sources []datasource.Config) error {
	_, err := clients(sources)
	return err
}
