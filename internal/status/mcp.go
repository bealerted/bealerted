package status

import (
	"net/http"
	"net/url"
	"slices"

	"github.com/bealerted/bealerted/internal/mcp"
)

// pageArgument chooses a page.
type pageArgument struct {
	Page string `json:"page,omitempty" jsonschema:"name of the page, from the pages of list_products; leave it out for the page at the root"`
}

// of returns the address of an answer of the page.
func (a pageArgument) of(name string) string {
	if a.Page == "" {
		return apiPath + name
	}
	return pagesPath + url.PathEscape(a.Page) + "/" + name
}

// Tools implements program.Assisting. None of them changes the page: customers read it.
func (s *status) Tools() (string, []mcp.Tool) {
	return "ba-status shows the state of products to their customers. An assistant can only look: people of the team correct the page.", []mcp.Tool{
		mcp.Read("list_products", "The products for the team: the state that the customers see, the one that the alerts give, its cause, and the correction of someone, if any. Also the pages of the customers, and which products each one shows.", func(api *mcp.API, _ struct{}) (any, error) {
			var team TeamView
			err := api.Get(apiPath+"team", nil, &team)
			return team, err
		}),
		mcp.Read("get_public_page", "What the customers of a page read now: the state of the products, the incidents and the maintenances.", func(api *mcp.API, in pageArgument) (any, error) {
			var page any
			err := api.Get(in.of("status"), nil, &page)
			return page, err
		}),
		mcp.Read("get_availability", "The availability of each product of a page for the last days, and the days that had a problem, with the minutes in each state. The time when nobody knew does not count as available.", func(api *mcp.API, in pageArgument) (any, error) {
			var all Availability
			err := api.Get(in.of("history"), nil, &all)
			for i := range all.Products { // The days without a problem would hide the others.
				p := &all.Products[i]
				p.Days = slices.DeleteFunc(p.Days, func(d Day) bool { return d.Unavailable+d.Degraded+d.Unknown == 0 })
			}
			return all, err
		}),
		mcp.Changes(apiPath+"audit", "who corrected the state of a product"),
	}
}

// Member implements program.Reserved.
func (s *status) Member(w http.ResponseWriter, r *http.Request) bool { return s.member(w, r) }
