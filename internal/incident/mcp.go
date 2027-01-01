package incident

import (
	"cmp"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/bealerted/bealerted/internal/mcp"
	"github.com/bealerted/bealerted/internal/watch"
)

// The changes that an assistant can do if the configuration allows them.
const (
	createIncident = "create_incident"
	addMessage     = "add_message"
)

// byAssistant is written with the changes, next to the name of the account.
const byAssistant = "an assistant"

// Tools implements program.Assisting. None of them writes to the customers or changes the status of
// an incident, which the status page follows.
func (s *service) Tools() (string, []mcp.Tool) {
	return "ba-incident keeps the log of the incidents: their alerts, what people wrote, and how the previous ones ended. The status of an incident is investigating, identified, monitoring or resolved. Its level is critical, high, medium or low. Only people write to the customers, and close an incident.", []mcp.Tool{
		mcp.Read("list_alerts", "The alerts that fire now, with their id, their level and the number of the open incident that has them, or 0.", listAlerts),
		mcp.Read("list_incidents", "The open incidents, or the resolved ones, the most recent first. To continue after a list that has more, give the number of its last incident as before.", listIncidents),
		mcp.Read("get_incident", "An incident with its alerts and its log: who wrote what, and when.", byNumber("")),
		mcp.Read("similar_incidents", "The incidents of the past, or still open, that look like this one, with the reasons and the last message of each: often how it was fixed.", byNumber("/similar")),
		mcp.Read("get_review", "The review of an incident: what happened and when, who took part, the cause and the next steps.", byNumber("/review")),
		mcp.Read("list_tasks", "What is still to do after all the incidents, the most urgent first, or what is done or dropped: the person, the last day, and whether it is late.", listTasks),
		mcp.Read("list_maintenances", "The maintenances that are planned or in progress, or the past ones, with the alerts that they mute.", listMaintenances),
		mcp.Read("get_statistics", "How many incidents were opened during a period, how long they lasted, in seconds, and which alerts are in the most incidents. It tells nothing about people.", readStatistics),
		mcp.Changes(apiPath+"audit", "who opened an incident"),
		mcp.Change(createIncident, "Opens an incident for the team, with its first alerts. Look at the open incidents before. Only do it if the person asks for it.", openIncident),
		mcp.Change(addMessage, "Writes a message in the log of an incident, for the team only. Only do it if the person asks for it.", writeMessage),
	}
}

type listAlertsInput struct {
	Filters []string `json:"filters,omitempty" jsonschema:"matchers that the labels must all match, such as severity=\"critical\""`
	Limit   int      `json:"limit,omitempty" jsonschema:"number of alerts, 50 by default and 200 at most"`
}

func listAlerts(api *mcp.API, in listAlertsInput) (any, error) {
	filter, err := mcp.Filter(in.Filters)
	if err != nil {
		return nil, err
	}
	var page Page
	if err := api.Get(apiPath+"alerts", nil, &page); err != nil {
		return nil, err
	}
	alerts := slices.DeleteFunc(page.Alerts, func(a PageAlert) bool { return !filter.MatchesLabels(a.Labels) })
	if err := filter.Err(); err != nil {
		return nil, err
	}
	return mcp.NewList(alerts, in.Limit, watch.Problems(page.Servers)...)
}

type listIncidentsInput struct {
	Resolved bool   `json:"resolved,omitempty" jsonschema:"the resolved incidents instead of the open ones"`
	Search   string `json:"search,omitempty" jsonschema:"only the incidents that have this text"`
	Before   int64  `json:"before,omitempty" jsonschema:"only the incidents before this number"`
}

func listIncidents(api *mcp.API, in listIncidentsInput) (any, error) {
	var list List
	err := api.Get(apiPath+"incidents", mcp.Query(map[string]string{"resolved": strconv.FormatBool(in.Resolved), "search": in.Search, "before": strconv.FormatInt(in.Before, 10)}, nil), &list)
	return list, err
}

type numberInput struct {
	ID int64 `json:"id" jsonschema:"number of the incident"`
}

func byNumber(path string) func(*mcp.API, numberInput) (any, error) {
	return func(api *mcp.API, in numberInput) (any, error) {
		var answer any
		err := api.Get(apiPath+"incidents/"+strconv.FormatInt(in.ID, 10)+path, nil, &answer)
		return answer, err
	}
}

type listMaintenancesInput struct {
	Past   bool  `json:"past,omitempty" jsonschema:"the maintenances that are over instead of the others"`
	Before int64 `json:"before,omitempty" jsonschema:"only the maintenances before this number"`
}

func listMaintenances(api *mcp.API, in listMaintenancesInput) (any, error) {
	var list Maintenances
	err := api.Get(apiPath+"maintenances", mcp.Query(map[string]string{"past": strconv.FormatBool(in.Past), "before": strconv.FormatInt(in.Before, 10)}, nil), &list)
	return list, err
}

type listTasksInput struct {
	Closed bool   `json:"closed,omitempty" jsonschema:"what is done or dropped instead of what is still to do"`
	Person string `json:"person,omitempty" jsonschema:"only the tasks of this person, with the exact name"`
	Before int64  `json:"before,omitempty" jsonschema:"only the closed tasks before this number"`
}

func listTasks(api *mcp.API, in listTasksInput) (any, error) {
	state := taskOpen
	if in.Closed {
		state = "closed"
	}
	var list Tasks
	err := api.Get(apiPath+"tasks", mcp.Query(map[string]string{"state": state, "person": in.Person, "before": strconv.FormatInt(in.Before, 10)}, nil), &list)
	return list, err
}

type statisticsInput struct {
	From string `json:"from,omitempty" jsonschema:"first day, such as 2027-01-01, 30 days in all by default"`
	To   string `json:"to,omitempty" jsonschema:"last day, today by default"`
	Zone string `json:"zone,omitempty" jsonschema:"time zone of the days, such as Europe/Paris, or UTC by default"`
}

func readStatistics(api *mcp.API, in statisticsInput) (any, error) {
	var stats Statistics
	err := api.Get(apiPath+"statistics", mcp.Query(map[string]string{"from": in.From, "to": in.To, "zone": in.Zone}, nil), &stats)
	return stats, err
}

type openIncidentInput struct {
	Title  string   `json:"title" jsonschema:"title for the team"`
	Level  string   `json:"level,omitempty" jsonschema:"critical, high, medium or low"`
	Text   string   `json:"text,omitempty" jsonschema:"first message of the log"`
	Alerts []string `json:"alerts,omitempty" jsonschema:"id of its alerts, from list_alerts"`
}

func openIncident(api *mcp.API, in openIncidentInput) (any, error) {
	return write(api, "incidents", Change{Title: in.Title, Level: in.Level, Text: in.Text, Alerts: in.Alerts})
}

type writeMessageInput struct {
	ID   int64  `json:"id" jsonschema:"number of the incident"`
	Text string `json:"text" jsonschema:"the message"`
}

func writeMessage(api *mcp.API, in writeMessageInput) (any, error) {
	if strings.TrimSpace(in.Text) == "" {
		return nil, errors.New("the message is empty")
	}
	return write(api, "incidents/"+strconv.FormatInt(in.ID, 10)+"/messages", Change{Text: in.Text})
}

func write(api *mcp.API, path string, c Change) (any, error) {
	c.OnBehalfOf = byAssistant
	var i Incident
	if err := api.Send(http.MethodPost, apiPath+path, c, &i); err != nil {
		return nil, err
	}
	return map[string]any{"id": i.ID, "title": i.Title, "status": cmp.Or(i.Status, investigating)}, nil
}
