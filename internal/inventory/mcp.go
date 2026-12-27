package inventory

import (
	"errors"
	"slices"
	"strings"

	"github.com/bealerted/bealerted/internal/mcp"
)

// Tools implements program.Assisting.
func (i *inventory) Tools() (string, []mcp.Tool) {
	return "ba-inventory knows the versions of the services that run, and tells which ones have an update, a known vulnerability or a certificate that ends soon.", []mcp.Tool{
		mcp.Read("list_services", "The services with the versions that run, the latest one, the known vulnerabilities and the certificates. The state is current, update, unknown (a version cannot be read: this is not the same as up to date) or untracked (nobody looks for its latest version). Without vulnerabilities in the answer, they are unknown; an empty list means that there is none.", listServices),
	}
}

type listServicesInput struct {
	Name       string `json:"name,omitempty" jsonschema:"only the services whose name or title contains this text"`
	State      string `json:"state,omitempty" jsonschema:"current, update, unknown or untracked; all by default"`
	Vulnerable bool   `json:"vulnerable,omitempty" jsonschema:"only the services with known vulnerabilities"`
	Limit      int    `json:"limit,omitempty" jsonschema:"number of services, 50 by default and 200 at most"`
}

func listServices(api *mcp.API, in listServicesInput) (any, error) {
	if in.State != "" && !slices.Contains([]string{Current, Update, Unknown, Untracked}, in.State) {
		return nil, errors.New("invalid state, want current, update, unknown or untracked")
	}
	var view View
	if err := api.Get(apiPath+"services", nil, &view); err != nil {
		return nil, err
	}
	name := strings.ToLower(in.Name)
	return mcp.NewList(slices.DeleteFunc(view.Services, func(s Status) bool {
		return !strings.Contains(strings.ToLower(s.Name+"\n"+s.Title), name) || in.State != "" && s.State != in.State || in.Vulnerable && len(s.Vulnerabilities) == 0
	}), in.Limit)
}
