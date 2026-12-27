package status

import (
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
)

// Dependency is another product that a product needs.
type Dependency struct {
	// Product is the name of the other one.
	Product string
	// IfUnavailable and IfDegraded are the states that a problem of the other one gives to this
	// one. The latter may be Operational: the problem then changes nothing.
	IfUnavailable, IfDegraded string
}

// outlook is all that points to a problem of a product. The products that depend on it need more
// than its state: a problem that does not count for them must not hide a doubt that does.
type outlook struct {
	// problem is unavailable or degraded, and doubt unknown. Without any, their state is empty.
	problem, doubt result
}

// result gives the state: what is known counts more than a doubt.
func (o outlook) result() result {
	switch {
	case o.problem.state != "":
		return o.problem
	case o.doubt.state != "":
		return o.doubt
	}
	return result{state: Operational}
}

func (o outlook) calm() bool { return o == outlook{} }

// follow adds what the other products do to this one. A state that the team corrected is followed
// too, and the delay is only the one of the other product.
func (p *Product) follow(o outlook, others map[string]outlook) outlook {
	for _, d := range p.DependsOn {
		other := others[d.Product]
		why := "product " + d.Product + ": "
		effect := map[string]string{Unavailable: d.IfUnavailable, Degraded: d.IfDegraded}[other.problem.state]
		if effect != "" && effect != Operational {
			o.problem = worse(o.problem, result{effect, other.problem.since, why + other.problem.cause})
		}
		if other.doubt.state != "" {
			o.doubt = worse(o.doubt, result{Unknown, other.doubt.since, why + other.doubt.cause})
		}
	}
	return o
}

// worse returns the worst of two results, or the oldest one if they have the same state.
func worse(a, b result) result {
	if a.state == "" {
		return b
	}
	if x, y := slices.Index(worst, a.state), slices.Index(worst, b.state); y < x || y == x && b.since.Before(a.since) {
		return b
	}
	return a
}

// patience gives the longest delay of each product and of those that it depends on.
func patience(products []Product, order []int) []time.Duration {
	all, longest := make([]time.Duration, len(products)), map[string]time.Duration{}
	for _, i := range order {
		all[i] = products[i].Delay
		for _, d := range products[i].DependsOn {
			all[i] = max(all[i], longest[d.Product])
		}
		longest[products[i].Name] = all[i]
	}
	return all
}

func parseDependencies(p *document.Parser, n *yaml.Node) []Dependency {
	var all []Dependency
	for _, item := range p.Items(n, "depends_on") {
		one := Dependency{IfUnavailable: Unavailable, IfDegraded: Degraded}
		found := p.Fields(item, "depends_on", map[string]any{"product": &one.Product, "if_unavailable": &one.IfUnavailable, "if_degraded": &one.IfDegraded})
		if m := document.Resolve(item); m == nil || m.Kind != yaml.MappingNode {
			continue
		}
		p.Required(item, found, "product", one.Product)
		switch {
		case !slices.Contains([]string{Unavailable, Degraded}, one.IfUnavailable):
			p.Errorf(found["if_unavailable"], "invalid if_unavailable, want unavailable or degraded")
		case !slices.Contains([]string{Unavailable, Degraded, Operational}, one.IfDegraded):
			p.Errorf(found["if_degraded"], "invalid if_degraded, want unavailable, degraded or operational")
		case one.IfUnavailable == Degraded && one.IfDegraded == Unavailable:
			p.Errorf(item, "if_degraded must not be worse than if_unavailable")
		case slices.ContainsFunc(all, func(d Dependency) bool { return d.Product == one.Product }):
			p.Errorf(item, "product %q is in depends_on twice", one.Product)
		}
		all = append(all, one)
	}
	return all
}

// sortProducts gives the indexes of the products, each one after those that it depends on. The
// nodes are those of the products, for the errors.
func sortProducts(p *document.Parser, products []Product, nodes []*yaml.Node) []int {
	indexes := map[string]int{}
	for i := range products {
		if _, exists := indexes[products[i].Name]; !exists {
			indexes[products[i].Name] = i
		}
	}
	const visiting, done = 1, 2
	var (
		order []int
		path  []string
		state = make([]int, len(products))
		visit func(i int)
	)
	visit = func(i int) {
		state[i] = visiting
		path = append(path, products[i].Name)
		for _, d := range products[i].DependsOn {
			if d.Product == "" {
				continue // It is already an error.
			}
			switch j, exists := indexes[d.Product]; {
			case !exists:
				p.Errorf(nodes[i], "product %q depends on %q, which is not in products", products[i].Name, d.Product)
			case state[j] == visiting:
				loop := append(slices.Clone(path[slices.Index(path, d.Product):]), d.Product)
				p.Errorf(nodes[i], "products must not depend on each other in a loop: %s", strings.Join(loop, " → "))
			case state[j] != done:
				visit(j)
			}
		}
		path = path[:len(path)-1]
		state[i] = done
		order = append(order, i)
	}
	for i := range products {
		if state[i] == 0 {
			visit(i)
		}
	}
	return order
}
