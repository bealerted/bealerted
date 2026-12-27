package inventory

import (
	"errors"
	"slices"
	"strings"

	"github.com/bealerted/bealerted/internal/mcp"
)

// Tools implements program.Assisting.
func (i *inventory) Tools() (string, []mcp.Tool) {
	return "ba-inventory knows the versions of the services that run, and tells which ones have an update, a known vulnerability, a certificate that ends soon or a version that is no longer maintained.", []mcp.Tool{
		mcp.Read("list_services", "The services with the versions that run, the latest one, the known vulnerabilities, the certificates and until when each version is maintained. The state is current, update, unknown (a version cannot be read: this is not the same as up to date) or untracked (nobody looks for its latest version). Without vulnerabilities in the answer, they are unknown; an empty list means that there is none. The state of support is supported, ending (soon), ended, undated (maintained, but nobody tells until when) or unknown, which does not mean that the version is maintained.", listServices),
	}
}

type listServicesInput struct {
	Name       string `json:"name,omitempty" jsonschema:"only the services whose name or title contains this text"`
	State      string `json:"state,omitempty" jsonschema:"current, update, unknown or untracked; all by default"`
	Vulnerable bool   `json:"vulnerable,omitempty" jsonschema:"only the services with known vulnerabilities"`
	Support    string `json:"support,omitempty" jsonschema:"only the services with a version whose support is supported, ending, ended, undated or unknown"`
	Limit      int    `json:"limit,omitempty" jsonschema:"number of services, 50 by default and 200 at most"`
}

func listServices(api *mcp.API, in listServicesInput) (any, error) {
	if in.State != "" && !slices.Contains([]string{Current, Update, Unknown, Untracked}, in.State) {
		return nil, errors.New("invalid state, want current, update, unknown or untracked")
	}
	if in.Support != "" && !slices.Contains([]string{Supported, Ending, Ended, Undated, Unknown}, in.Support) {
		return nil, errors.New("invalid support, want supported, ending, ended, undated or unknown")
	}
	var view View
	if err := api.Get(apiPath+"services", nil, &view); err != nil {
		return nil, err
	}
	name := strings.ToLower(in.Name)
	return mcp.NewList(slices.DeleteFunc(view.Services, func(s Status) bool {
		return !strings.Contains(strings.ToLower(s.Name+"\n"+s.Title), name) || in.State != "" && s.State != in.State || in.Vulnerable && len(s.Vulnerabilities) == 0 ||
			in.Support != "" && !slices.ContainsFunc(s.Support, func(v VersionSupport) bool { return v.State == in.Support })
	}), in.Limit)
}
