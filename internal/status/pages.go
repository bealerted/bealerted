package status

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/web"
)

// pagesPath has the answers for programs of each page that has a name.
const pagesPath = apiPath + "pages/"

// reservedNames are the addresses next to those of the pages. The other files have a dot, which a name
// cannot have.
var reservedNames = []string{"team", "subscriptions"}

// path is the address of the page. The one without a name is at the root.
func (p *Page) path() string {
	if p.Name == "" {
		return Path
	}
	return Path + p.Name + "/"
}

// shows tells whether the customers of the page know a product. For the others, it does not exist.
func (p *Page) shows(product string) bool { return slices.Contains(p.Shows, product) }

// waitsFor is how a subscriber of the page names a product. A name has no slash: an older instance of the
// cluster does not know this product, instead of telling the customer about the wrong page.
func (p *Page) waitsFor(product string) string {
	if p.Name == "" {
		return product
	}
	return p.Name + "/" + product
}

// page returns the one with a name, or nil. The page at the root has none, and exists if it shows something.
func (c *Config) page(name string) *Page {
	if name == "" {
		if len(c.Page.Shows) == 0 {
			return nil
		}
		return &c.Page
	}
	if i := slices.IndexFunc(c.Pages, func(p Page) bool { return p.Name == name }); i >= 0 {
		return &c.Pages[i]
	}
	return nil
}

// all returns the pages, first the one at the root.
func (c *Config) all() []*Page {
	var all []*Page
	if p := c.page(""); p != nil {
		all = append(all, p)
	}
	for i := range c.Pages {
		all = append(all, &c.Pages[i])
	}
	return all
}

// awaited returns the page and the product that a subscriber waits for, or nil if the page no longer has
// it.
func (c *Config) awaited(key string) (*Page, *Product) {
	name, product, found := strings.Cut(key, "/")
	if !found {
		name, product = "", key
	}
	page := c.page(name)
	if page == nil || !page.shows(product) {
		return nil, nil
	}
	return page, c.product(product)
}

func (c *Config) product(name string) *Product {
	if i := slices.IndexFunc(c.Products, func(p Product) bool { return p.Name == name }); i >= 0 {
		return &c.Products[i]
	}
	return nil
}

// open tells whether an address needs no password. If one page needs it, so do those that do not exist:
// otherwise the answers would tell which names do.
func (c *Config) open(path string) bool {
	named := func(name string) bool {
		if p := c.page(name); p != nil {
			return p.Public
		}
		return c.Page.Public && !slices.ContainsFunc(c.Pages, func(p Page) bool { return !p.Public })
	}
	if rest, found := strings.CutPrefix(path, pagesPath); found {
		name, _, _ := strings.Cut(rest, "/")
		return name != "" && named(name)
	}
	if slices.Contains([]string{"/", strings.TrimSuffix(Path, "/"), viewPath, historyPath}, path) {
		return c.Page.Public
	}
	rest, found := strings.CutPrefix(path, Path)
	if !found || path == teamPath {
		return false
	}
	if name, _, inside := strings.Cut(rest, "/"); name != "" && (inside || isName(name)) {
		return named(name)
	}
	return c.Page.Public
}

// isName tells whether an address right under the root may be the one of a page.
func isName(name string) bool {
	return validName.MatchString(name) && !slices.Contains(reservedNames, name)
}

// hasContent tells whether an address says something about the products, unlike the files of a page.
func hasContent(path string) bool {
	rest, found := strings.CutPrefix(path, Path)
	if !found {
		return false
	}
	if name, after, inside := strings.Cut(rest, "/"); inside {
		rest = after
	} else if isName(name) {
		return true
	}
	return slices.Contains([]string{"", subscriptionsName, feedName, calendarName}, rest) || isBrand(rest)
}

// answers are what a page gives. Each one is written once for everyone, when someone asks for it: with many
// pages, most of them change more often than they are read.
type answers struct {
	// page and view are for people and for programs, and days are the last ones.
	page, view, days func() (web.File, error)
	// shown is what the page has, and feeds what the readers of the customers received since the last
	// change, by extension and address.
	shown *View
	feeds map[string]web.File
}

// find returns the page of a request with its answers, or nil. The lock must be held.
func (s *status) find(r *http.Request) (*Page, *answers) {
	name := r.PathValue("page")
	p, a := s.current.page(name), s.answers[name]
	if p == nil || a == nil {
		return nil, nil
	}
	return p, a
}

// both adds an address for the page at the root and for the others.
func both(mux *http.ServeMux, method, root, others, name string, handler http.HandlerFunc) {
	mux.HandleFunc(method+" "+root+name, handler)
	mux.HandleFunc(method+" "+others+"{page}/"+name, handler)
}

// noPassword is an error for the new pages only: the one at the root is open in this case since the start.
const noPassword = "public is false, but nothing asks for a password: add accounts"

// parsePages reads the section pages. Each one starts with the settings of the page at the root, except
// those that would tell something about it.
func parsePages(p *document.Parser, n *yaml.Node, root *Page, use uses) []Page {
	var all []Page
	for _, item := range p.Items(n, "pages") {
		if name := p.Peek(item, "name"); name != "" {
			p.Context = fmt.Sprintf("page %q", name)
		}
		one := parsePage(p, item, root, use)
		switch m := document.Resolve(item); {
		case m == nil || m.Kind != yaml.MappingNode:
		case one.Name != "" && !validName.MatchString(one.Name):
			p.Errorf(item, "invalid name, want lowercase letters, digits, - and _: it is in the address of the page")
		case slices.Contains(reservedNames, one.Name):
			p.Errorf(item, "the name %q is reserved: choose another one", one.Name)
		case one.Name != "" && slices.ContainsFunc(all, func(other Page) bool { return other.Name == one.Name }):
			p.Errorf(item, "page %q is defined twice", one.Name)
		case !one.Public && !use.passwords:
			p.Errorf(item, noPassword)
		}
		p.Context = ""
		all = append(all, one)
	}
	return all
}

// parseShows reads the products of a page.
func parseShows(p *document.Parser, n *yaml.Node, products []Product) []string {
	shows := []string{}
	for _, item := range p.Items(n, "products") {
		var name string
		if err := item.Decode(&name); err != nil {
			p.FieldError(item, "products", err)
			continue
		}
		i := slices.IndexFunc(products, func(one Product) bool { return one.Name == name })
		switch {
		case i < 0:
			p.Errorf(item, "unknown product %q", name)
		case products[i].Internal:
			p.Errorf(item, "product %q is internal: no page can show it", name)
		case slices.Contains(shows, name):
			p.Errorf(item, "product %q is in products twice", name)
		default:
			shows = append(shows, name)
		}
	}
	return shows
}

// checkAddresses finds the pages whose address the messages to the subscribers need.
func (c *Config) checkAddresses(p *document.Parser, subscriptions *yaml.Node) {
	if c.Subscriptions == nil || document.Resolve(subscriptions).Kind != yaml.MappingNode {
		return
	}
	if c.Subscriptions.URL == "" && len(c.Page.Shows) > 0 {
		p.Errorf(subscriptions, "url is required")
	}
	for _, page := range c.Pages {
		if page.URL == "" {
			p.Errorf(subscriptions, "url is required in the page %q: the messages to its subscribers have it", page.Name)
		} else if u, err := url.Parse(page.URL); err == nil {
			c.Subscriptions.checkBrowser(p, subscriptions, u)
		}
	}
}

// TeamPage is a page of the customers, for the team.
type TeamPage struct {
	// Name is empty for the page at the root.
	Name  string `json:"name"`
	Title string `json:"title"`
	// Path is its address, from the one of the root.
	Path   string `json:"path"`
	Public bool   `json:"public"`
	// State is the worst one of its products.
	State string `json:"state"`
}

// availabilities computes the last days once for all the pages that show a product, unless their days are
// not the same.
type availabilities struct {
	s     *status
	c     *Config
	now   time.Time
	known map[string]ProductAvailability
}

func (a *availabilities) of(product string, zone *time.Location) ProductAvailability {
	key := zone.String() + " " + product
	one, exists := a.known[key]
	if !exists {
		i := slices.IndexFunc(a.c.Products, func(p Product) bool { return p.Name == product })
		one = a.s.past.availability(&a.c.Products[i], a.c.Page.HistoryDays, zone, a.now, a.c.patience[i], a.c.Refresh)
		a.known[key] = one
	}
	return one
}

// address is the public one, for the messages.
func (c *Config) address(p *Page) string {
	if p.Name == "" {
		return c.Subscriptions.URL
	}
	return p.URL
}
