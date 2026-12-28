package dashboard

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/watch"
)

const (
	// defaultPast is in hours.
	defaultPast = 24
	// pastLife is how long an answer serves everyone: the servers read their disk for each one.
	pastLife = 15 * time.Second
)

// pasts are the periods, in hours: a night, a weekend and a week. The last answer of each one stays in
// memory.
var pasts = []int{defaultPast, 3 * 24, 7 * 24}

// History is what happened during the last hours. Its alerts have the last start first.
type History struct {
	From time.Time `json:"from"`
	// ReadAt is the end of the period.
	ReadAt  time.Time          `json:"readAt"`
	Servers []watch.PastServer `json:"servers"`
	Alerts  []*watch.PastAlert `json:"alerts"`
	Views   []PastView         `json:"views"`
}

// PastView has the alerts of a view, which are places in the list.
type PastView struct {
	Name   string `json:"name"`
	Alerts []int  `json:"alerts"`
}

// past keeps the last answer for each number of hours.
type past struct {
	mu      sync.Mutex
	answers map[int]*pastAnswer
}

type pastAnswer struct {
	mu sync.Mutex // Held during the read, so that several people ask the servers once.
	// config is the one that chose the servers and the views.
	config  *Config
	readAt  time.Time
	content []byte
}

func (d *dashboard) history(w http.ResponseWriter, r *http.Request) {
	hours := defaultPast
	if text := r.URL.Query().Get("hours"); text != "" {
		var err error
		if hours, err = strconv.Atoi(text); err != nil || !slices.Contains(pasts, hours) {
			reply(w, http.StatusBadRequest, "invalid hours, want 24, 72 or 168")
			return
		}
	}
	d.past.mu.Lock()
	if d.past.answers == nil {
		d.past.answers = map[int]*pastAnswer{}
	}
	a := d.past.answers[hours]
	if a == nil {
		a = &pastAnswer{}
		d.past.answers[hours] = a
	}
	d.past.mu.Unlock()

	a.mu.Lock()
	c := d.config()
	if a.config != c || time.Since(a.readAt) > pastLife {
		// The others wait for this answer, even if this person leaves.
		h := d.readHistory(context.WithoutCancel(r.Context()), c, time.Duration(hours)*time.Hour)
		content, err := json.Marshal(h)
		if err != nil {
			a.mu.Unlock()
			d.Log.Error("the history cannot be written", "error", err)
			reply(w, http.StatusInternalServerError, "the history cannot be written")
			return
		}
		a.config, a.readAt, a.content = c, time.Now(), content
	}
	content := a.content
	a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(content)
}

func (d *dashboard) readHistory(ctx context.Context, c *Config, period time.Duration) History {
	now := time.Now().UTC()
	h := History{From: now.Add(-period), ReadAt: now, Views: make([]PastView, len(c.Views))}
	h.Alerts, h.Servers = d.watcher.Past(ctx, h.From)
	for i, v := range c.Views {
		h.Views[i] = PastView{v.Name, []int{}}
		for j, a := range h.Alerts {
			if v.had(a) {
				h.Views[i].Alerts = append(h.Views[i].Alerts, j)
			}
		}
	}
	return h
}

// had is has for an alert of the past.
func (v View) had(a *watch.PastAlert) bool {
	return v.Has(&watch.Alert{Labels: a.Labels, Level: a.Level}) &&
		(len(v.Servers) == 0 || slices.ContainsFunc(a.Servers, func(s watch.PastOnServer) bool { return slices.Contains(v.Servers, s.Name) }))
}
