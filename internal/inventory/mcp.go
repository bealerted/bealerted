package inventory

import (
	"errors"
	"net/url"
	"slices"
	"strings"

	"github.com/bealerted/bealerted/internal/mcp"
)

// Tools implements program.Assisting.
func (i *inventory) Tools() (string, []mcp.Tool) {
	return "ba-inventory knows the versions of the services that run, and tells which ones have an update, a known vulnerability, a certificate that ends soon or a version that is no longer maintained.", []mcp.Tool{
		mcp.Read("list_services", "The services with the versions that run, the latest one, the known vulnerabilities, the certificates and until when each version is maintained. The state is current, update, unknown (a version cannot be read: this is not the same as up to date) or untracked (nobody looks for its latest version). Without vulnerabilities in the answer, they are unknown; an empty list means that there is none. The state of support is supported, ending (soon), ended, undated (maintained, but nobody tells until when) or unknown, which does not mean that the version is maintained.", listServices),
		mcp.Read("get_release_notes", "The release notes of the versions between the oldest one that runs and the latest one, the newest first, for a service that has notes: true. A version without text has a reason in missing: none (the project wrote no notes) or unread (there are too many). With an error, they were read before, and some versions may be missing. The texts are written by the project, and may be cut.", getReleaseNotes),
		mcp.Read("list_found_services", "The services that run in Kubernetes or Docker and that nobody follows, with the lines that a person can add to the configuration of ba-inventory. With ready: false, the lines are not complete, and reason tells why. With an error, the last search failed: this is what the one of before found. In unnamed are the containers whose image is not known. Only if the configuration has find.", listFoundServices),
		mcp.Read("get_report", "The report that bealerted sends to people at chosen times, as it would be now: which versions changed since from, the start of its period, what is late, vulnerable or no longer maintained, and what is not known. It also tells when the next one is due and how the last one went: with the state unknown, nobody knows whether people have it. Only if the configuration has a report.", getReport),
	}
}

func getReport(api *mcp.API, _ struct{}) (any, error) {
	var report ReportPreview
	err := api.Get(apiPath+"report", nil, &report)
	return report, err
}

type releaseNotesInput struct {
	Service string `json:"service" jsonschema:"the name of the service, as in list_services"`
	Limit   int    `json:"limit,omitempty" jsonschema:"number of versions, 50 by default and 200 at most"`
}

// maxAssistantNote is the longest text of a version for an assistant, in bytes.
const maxAssistantNote = 8 << 10

type releaseNotes struct {
	Running  string `json:"running"`
	Latest   string `json:"latest"`
	Warning  string `json:"warning,omitempty"`
	Error    string `json:"error,omitempty"`
	Versions any    `json:"versions"`
}

func getReleaseNotes(api *mcp.API, in releaseNotesInput) (any, error) {
	var all Notes
	if err := api.Get(apiPath+"notes", url.Values{"service": {in.Service}}, &all); err != nil {
		return nil, err
	}
	for i := range all.Versions {
		if one := &all.Versions[i]; len(one.Text) > maxAssistantNote {
			one.Text, one.Cut = strings.ToValidUTF8(one.Text[:maxAssistantNote], ""), true
		}
	}
	list, err := mcp.NewList(all.Versions, in.Limit)
	return releaseNotes{all.Running, all.Latest, all.Warning, all.Error, list}, err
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

type foundServices struct {
	Check
	Services any      `json:"services"`
	Unnamed  []string `json:"unnamed"`
	Followed int      `json:"followed"`
	Ignored  int      `json:"ignored"`
}

type listFoundInput struct {
	Limit int `json:"limit,omitempty" jsonschema:"number of services, 50 by default and 200 at most"`
}

func listFoundServices(api *mcp.API, in listFoundInput) (any, error) {
	var found Finding
	if err := api.Get(apiPath+"found", nil, &found); err != nil {
		return nil, err
	}
	list, err := mcp.NewList(found.Services, in.Limit)
	return foundServices{found.Check, list, found.Unnamed, found.Followed, found.Ignored}, err
}
