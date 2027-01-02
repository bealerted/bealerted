package dashboard

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/mcp"
	"github.com/bealerted/bealerted/internal/watch"
)

// The changes that an assistant can do if the configuration allows them.
const (
	createSilence = "create_silence"
	endSilence    = "end_silence"
)

const dashboardAPI = "/api/ba-dashboard/v1/"

// Tools implements program.Assisting.
func (d *dashboard) Tools() (string, []mcp.Tool) {
	return "ba-dashboard gathers the alerts and the silences of several servers. If an answer has problems, a server does not answer: its alerts may be old or missing.", []mcp.Tool{
		mcp.Read("list_alerts", "The alerts that fire now on all the servers, each one once, with what mutes them and the servers that have them. An outdated alert comes from a server that no longer answers.", listAlerts),
		mcp.Read("list_views", "The views of the configuration, such as one for each team, with what chooses their alerts and how many they have. list_alerts can give the alerts of one. If the answer has problems, the numbers may be wrong.", func(api *mcp.API, _ struct{}) (any, error) {
			page, err := readPage(api)
			if err != nil {
				return nil, err
			}
			views := make([]viewSummary, len(page.Views))
			for i, v := range page.Views {
				views[i] = viewSummary{v.Name, v.Title, v.Matchers, v.MinLevel, v.Servers, len(v.Alerts)}
			}
			return mcp.List[viewSummary]{Total: len(views), Items: views, Problems: watch.Problems(page.Servers)}, nil
		}),
		mcp.Read("list_silences", "The silences of all the servers, with who created them and why. The targets are their identifiers on each server.", listSilences),
		mcp.Read("alert_history", "The alerts that fired during the last hours on all the servers, the last start first, each one once: when it started, when it ended on all of them, and who was notified. If the answer has problems, some alerts are missing.", alertHistory),
		mcp.Read("list_servers", "The servers, whether they answer, and whether they can have silences.", func(api *mcp.API, _ struct{}) (any, error) {
			page, err := readPage(api)
			return page.Servers, err
		}),
		mcp.Changes(dashboardAPI+"audit", "who created or ended a silence"),
		mcp.Change(createSilence, "Mutes the alerts that match all the matchers on some servers, for 24 hours at most: nobody is notified of them. Only do it if the person asks for it, and tell them which alerts it mutes. The answer has a result for each server: only try again with those that have an error.", createSilenceOn),
		mcp.Change(endSilence, "Ends a silence on some servers now: its alerts notify people again. Only do it if the person asks for it.", endSilenceOn),
	}
}

func readPage(api *mcp.API) (page Page, err error) {
	return page, api.Get(dashboardAPI+"alerts", nil, &page)
}

type viewSummary struct {
	Name     string   `json:"name"`
	Title    string   `json:"title"`
	Matchers string   `json:"matchers,omitempty"`
	MinLevel string   `json:"minLevel,omitempty"`
	Servers  []string `json:"servers,omitempty"`
	Alerts   int      `json:"alerts"`
}

type listAlertsInput struct {
	View    string   `json:"view,omitempty" jsonschema:"only the alerts of this view, by its name: see list_views"`
	Filters []string `json:"filters,omitempty" jsonschema:"matchers that the labels must all match, such as severity=\"critical\""`
	Server  string   `json:"server,omitempty" jsonschema:"only the alerts of this server"`
	State   string   `json:"state,omitempty" jsonschema:"firing or muted; both by default"`
	Limit   int      `json:"limit,omitempty" jsonschema:"number of alerts, 50 by default and 200 at most"`
}

func listAlerts(api *mcp.API, in listAlertsInput) (any, error) {
	filter, err := mcp.Filter(in.Filters)
	if err != nil {
		return nil, err
	}
	if in.State != "" && in.State != "firing" && in.State != "muted" {
		return nil, errors.New("invalid state, want firing or muted")
	}
	page, err := readPage(api)
	if err != nil {
		return nil, err
	}
	if err := checkServer(page, in.Server); err != nil {
		return nil, err
	}
	alerts := page.Alerts
	if in.View != "" {
		i := slices.IndexFunc(page.Views, func(v ViewStatus) bool { return v.Name == in.View })
		if i < 0 {
			return nil, errors.New("unknown view: see list_views")
		}
		alerts = nil
		for _, place := range page.Views[i].Alerts {
			alerts = append(alerts, page.Alerts[place])
		}
	}
	alerts = slices.DeleteFunc(alerts, func(a *watch.Alert) bool {
		return !filter.MatchesLabels(a.Labels) || in.State != "" && (a.State == "firing") != (in.State == "firing") ||
			in.Server != "" && !slices.ContainsFunc(a.Servers, func(s watch.AlertServer) bool { return s.Name == in.Server })
	})
	if err := filter.Err(); err != nil {
		return nil, err
	}
	return mcp.NewList(alerts, in.Limit, watch.Problems(page.Servers)...)
}

type historyInput struct {
	Hours   int      `json:"hours,omitempty" jsonschema:"24, 72 or 168; 24 by default"`
	View    string   `json:"view,omitempty" jsonschema:"only the alerts of this view, by its name: see list_views"`
	Filters []string `json:"filters,omitempty" jsonschema:"matchers that the labels must all match, such as severity=\"critical\""`
	Server  string   `json:"server,omitempty" jsonschema:"only the alerts of this server"`
	Limit   int      `json:"limit,omitempty" jsonschema:"number of alerts, 50 by default and 200 at most"`
}

func alertHistory(api *mcp.API, in historyInput) (any, error) {
	filter, err := mcp.Filter(in.Filters)
	if err != nil {
		return nil, err
	}
	query := map[string]string{}
	if in.Hours != 0 {
		query["hours"] = strconv.Itoa(in.Hours)
	}
	var h History
	if err := api.Get(dashboardAPI+"history", mcp.Query(query, nil), &h); err != nil {
		return nil, err
	}
	if in.Server != "" && !slices.ContainsFunc(h.Servers, func(s watch.PastServer) bool { return s.Name == in.Server }) {
		return nil, errors.New("unknown server: see list_servers")
	}
	alerts := h.Alerts
	if in.View != "" {
		i := slices.IndexFunc(h.Views, func(v PastView) bool { return v.Name == in.View })
		if i < 0 {
			return nil, errors.New("unknown view: see list_views")
		}
		alerts = nil
		for _, place := range h.Views[i].Alerts {
			alerts = append(alerts, h.Alerts[place])
		}
	}
	var problems []string
	for _, s := range h.Servers {
		if problem := s.Problem(); problem != "" && (in.Server == "" || in.Server == s.Name) {
			problems = append(problems, problem)
		}
	}
	alerts = slices.DeleteFunc(alerts, func(a *watch.PastAlert) bool {
		return !filter.MatchesLabels(a.Labels) || in.Server != "" && !slices.ContainsFunc(a.Servers, func(s watch.PastOnServer) bool { return s.Name == in.Server })
	})
	if err := filter.Err(); err != nil {
		return nil, err
	}
	return mcp.NewList(alerts, in.Limit, problems...)
}

// checkServer refuses a wrong name, which would look like a server without alerts.
func checkServer(page Page, name string) error {
	if name != "" && !slices.ContainsFunc(page.Servers, func(s watch.ServerStatus) bool { return s.Name == name }) {
		return errors.New("unknown server: see list_servers")
	}
	return nil
}

type listSilencesInput struct {
	Server string `json:"server,omitempty" jsonschema:"only the silences of this server"`
	Limit  int    `json:"limit,omitempty" jsonschema:"number of silences, 50 by default and 200 at most"`
}

func listSilences(api *mcp.API, in listSilencesInput) (any, error) {
	page, err := readPage(api)
	if err != nil {
		return nil, err
	}
	if err := checkServer(page, in.Server); err != nil {
		return nil, err
	}
	return mcp.NewList(slices.DeleteFunc(page.Silences, func(s *watch.MergedSilence) bool {
		return in.Server != "" && !slices.ContainsFunc(s.Targets, func(t watch.Target) bool { return t.Server == in.Server })
	}), in.Limit, watch.Problems(page.Servers)...)
}

type createSilenceInput struct {
	mcp.Silence
	Servers []string `json:"servers" jsonschema:"names of the servers, from list_servers"`
}

func createSilenceOn(api *mcp.API, in createSilenceInput) (any, error) {
	list, start, end, err := in.Read()
	if err != nil {
		return nil, err
	}
	// With an account, the author is its name: only the comment can tell that an assistant did it.
	change := Change{StartsAt: start, EndsAt: end, CreatedBy: api.Author(), Comment: strings.TrimSpace(in.Comment) + " (through an assistant)"}
	for _, m := range list {
		change.Matchers = append(change.Matchers, watch.NewMatcher(m))
	}
	for _, name := range in.Servers {
		change.Targets = append(change.Targets, watch.Target{Server: name})
	}
	return changeSilence(api, "silences", change, end)
}

type endSilenceInput struct {
	Targets []watch.Target `json:"targets" jsonschema:"the targets of the silence, from list_silences"`
}

func endSilenceOn(api *mcp.API, in endSilenceInput) (any, error) {
	return changeSilence(api, "silences/end", Change{Targets: in.Targets, CreatedBy: api.Author()}, time.Now().UTC())
}

func changeSilence(api *mcp.API, path string, change Change, end time.Time) (any, error) {
	var results []ChangeResult
	if err := api.Send(http.MethodPost, dashboardAPI+path, change, &results); err != nil {
		return nil, err
	}
	return map[string]any{"results": results, "endsAt": end}, nil
}
