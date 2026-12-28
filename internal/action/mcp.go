package action

import (
	"slices"
	"strings"

	"github.com/bealerted/bealerted/internal/mcp"
	"github.com/bealerted/bealerted/internal/watch"
)

// Tools implements program.Assisting. None of them answers an approval: this is for a person.
func (a *actions) Tools() (string, []mcp.Tool) {
	return "ba-action runs the actions of its configuration when alerts and metrics meet their conditions. An assistant can only look: it neither starts an action nor approves one.", []mcp.Tool{
		mcp.Read("list_actions", "The actions, with their conditions, whether these are met, why an action does not run, the approval that it waits for, the one that runs if it is not enough, and its last runs with their output, their effect and the result of each step.", listActions),
		mcp.Changes(apiPath+"audit", "who approved, refused or started a run"),
	}
}

type listActionsInput struct {
	Name  string `json:"name,omitempty" jsonschema:"only the actions whose name or title contains this text"`
	State string `json:"state,omitempty" jsonschema:"met, unmet, unknown, waiting, held, standby, approval, running, checking or stopped; all by default"`
	Limit int    `json:"limit,omitempty" jsonschema:"number of actions, 50 by default and 200 at most"`
}

func listActions(api *mcp.API, in listActionsInput) (any, error) {
	var view View
	if err := api.Get(apiPath+"actions", nil, &view); err != nil {
		return nil, err
	}
	name := strings.ToLower(in.Name)
	return mcp.NewList(slices.DeleteFunc(view.Actions, func(s Status) bool {
		return !strings.Contains(strings.ToLower(s.Name+"\n"+s.Title), name) || in.State != "" && s.State != in.State
	}), in.Limit, watch.Problems(view.Servers)...)
}
