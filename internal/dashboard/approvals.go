package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/approval"
	"github.com/bealerted/bealerted/internal/watch"
)

// Answer is what someone decides about a run of ba-action.
type Answer struct {
	// Server is the name of the ba-action.
	Server  string `json:"server"`
	ID      string `json:"id"`
	Approve bool   `json:"approve"`
}

func (d *dashboard) approve(w http.ResponseWriter, r *http.Request) {
	who := accounts.From(r)
	switch {
	case d.config().ReadOnly:
		reply(w, http.StatusForbidden, "this ba-dashboard is read-only")
		return
	case !who.Editor || who.Name == "": // ba-action must know who it is.
		reply(w, http.StatusForbidden, "your account can only read")
		return
	}
	var answer Answer
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err == nil {
		err = json.Unmarshal(data, &answer)
	}
	if err == nil && answer.ID == "" {
		err = errors.New("id is required")
	}
	if err != nil {
		reply(w, http.StatusBadRequest, "invalid request: "+watch.OneLine(err.Error()))
		return
	}
	// Once it is started, it does not depend on the browser.
	event, one := d.waiting(answer)
	missing, err := d.actions.Answer(context.WithoutCancel(r.Context()), answer.Server, answer.ID, answer.Approve, who.Name)
	d.recordAnswer(r, event, one, answer.Approve, missing, err)
	switch {
	case errors.Is(err, approval.ErrUnknown):
		reply(w, http.StatusBadRequest, err.Error())
	case err != nil:
		d.Log.Warn("the answer is not given", "ba-action", watch.OneLine(answer.Server), "by", watch.OneLine(who.Name), "error", watch.OneLine(err.Error()))
		reply(w, http.StatusBadGateway, err.Error())
	default:
		decision := "refused"
		if answer.Approve {
			decision = "approved"
		}
		d.Log.Info("the answer is given", "ba-action", watch.OneLine(answer.Server), "id", watch.OneLine(answer.ID), "decision", decision, "missing", missing, "by", watch.OneLine(who.Name))
		reply(w, http.StatusOK, map[string]int{"missing": missing})
	}
}
