package audit

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	defaultPage = 100
	maxPage     = 1000
)

// ServeHTTP answers with a page of the journal. All the programs have the same parameters.
func (j *Journal) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	status, answer := http.StatusOK, any("the audit log is disabled")
	if !j.Enabled() {
		status = http.StatusNotFound
	} else if page, err := j.answer(r.URL.Query()); err != nil {
		status, answer = http.StatusBadRequest, err.Error()
	} else {
		answer = page
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(answer) // The client may be gone.
}

// NewQuery reads the parameters of a request.
func NewQuery(values url.Values) (Query, error) {
	q := Query{User: values.Get("user"), Action: values.Get("action"), Words: values["word"], Cursor: values.Get("cursor"), Limit: defaultPage}
	var err error
	for name, at := range map[string]*time.Time{"from": &q.From, "to": &q.To} {
		if text := values.Get(name); text != "" {
			if *at, err = time.Parse(time.RFC3339, text); err != nil {
				return q, errors.New("invalid " + name + ", want a date such as 2026-01-31T08:00:00Z")
			}
		}
	}
	if text := values.Get("limit"); text != "" {
		if q.Limit, err = strconv.Atoi(text); err != nil || q.Limit < 1 || q.Limit > maxPage {
			return q, errors.New("invalid limit, want a number from 1 to " + strconv.Itoa(maxPage))
		}
	}
	return q, nil
}

func (j *Journal) answer(parameters url.Values) (Page, error) {
	q, err := NewQuery(parameters)
	if err != nil {
		return Page{}, err
	}
	return j.List(q)
}
