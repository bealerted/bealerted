package incident

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/channels"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/watch"
)

// The states of a send.
const (
	sending = "sending"
	sent    = "sent"
	failed  = "failed"
	// unknown is when the answer is lost: the message may be sent.
	unknown = "unknown"
)

const (
	// sendTimeout is longer than what bealerted takes.
	sendTimeout = 40 * time.Second
	// checkInterval is how often the receivers are checked.
	checkInterval = time.Minute
)

// Send is what happened to a public message on a destination.
type Send struct {
	id          int64
	Destination string    `json:"destination"`
	State       string    `json:"state"`
	Error       string    `json:"error"`
	Channels    []Channel `json:"channels"`
	Author      string    `json:"author"`
	At          time.Time `json:"at"`
}

// Channel is a channel of the receiver. If it is sent, the error tells why some recipients do
// not have the message.
type Channel struct {
	Channel string `json:"channel"`
	Sent    bool   `json:"sent"`
	// Unknown tells that the message may be sent despite the error.
	Unknown bool   `json:"unknown,omitempty"`
	Error   string `json:"error"`
}

// job is a message to send.
type job struct {
	send, incident int64
	destination    string
	// title is the one of the incident, for the public, and status the one of that time.
	title, status, text string
	// done are the results of the channels that already have the message, and left the others. If
	// both are empty, the channels are not known.
	done []Channel
	left []string
}

// checkPublic refuses what would not be sent as the person thinks.
func (c *Change) checkPublic() error {
	switch {
	case c.Public && c.Text == "":
		return invalid("a public message needs a text")
	case !c.Public && len(c.Destinations) > 0:
		return invalid("only a public message can be sent")
	}
	return nil
}

// message adds a message to the log, and prepares its sends. The status is the one of the
// incident, and changed is the same if the message changes it.
func (s *store) message(ctx context.Context, q querier, id, now int64, c *Change, status, changed string) ([]job, error) {
	if err := c.checkPublic(); err != nil {
		return nil, err
	}
	if c.Public && c.PublicTitle != "" { // Without any, ba-status does not show the incident.
		if _, err := q.ExecContext(ctx, s.db.query("UPDATE incidents SET public_title = ? WHERE id = ?"), c.PublicTitle, id); err != nil {
			return nil, err
		}
	}
	entry, err := s.insertEntry(ctx, q, id, now, Entry{Author: c.Author, Kind: message, Text: c.Text, Public: c.Public, Status: changed})
	if err != nil {
		return nil, err
	}
	return s.prepare(ctx, q, id, now, c, Entry{ID: entry, Text: c.Text, Status: status}, nil)
}

// prepare notes that an entry will be sent to the destinations of a change. Its status is the one
// that the incident had. Before are its previous sends.
func (s *store) prepare(ctx context.Context, q querier, id, now int64, c *Change, e Entry, before map[string]Send) (jobs []job, err error) {
	if len(c.Destinations) == 0 {
		return nil, nil
	}
	if c.PublicTitle == "" {
		return nil, invalid("a public title is required: the customers do not see the title of the team")
	}
	if _, err := q.ExecContext(ctx, s.db.query("UPDATE incidents SET public_title = ? WHERE id = ?"), c.PublicTitle, id); err != nil {
		return nil, err
	}
	for _, name := range c.Destinations {
		one := job{incident: id, destination: name, title: c.PublicTitle, status: e.Status, text: e.Text}
		if last, exists := before[name]; exists {
			switch last.State {
			case sent:
				return jobs, refusal{http.StatusConflict, fmt.Sprintf("the message is already sent to %s", name)}
			case sending:
				return jobs, refusal{http.StatusConflict, fmt.Sprintf("the message is already being sent to %s", name)}
			}
			for _, channel := range last.Channels {
				if channel.Sent {
					one.done = append(one.done, channel)
				} else {
					one.left = append(one.left, channel.Channel)
				}
			}
			one.send = last.id
			_, err = q.ExecContext(ctx, s.db.query("UPDATE sends SET state = ?, error = '', author = ?, at = ? WHERE id = ?"), sending, c.Author, now, last.id)
		} else {
			one.send, err = s.db.insert(ctx, q, "INSERT INTO sends (entry_id, destination, state, error, channels, author, at) VALUES (?, ?, ?, '', '[]', ?, ?)", e.ID, name, sending, c.Author, now)
		}
		if err != nil {
			return jobs, err
		}
		s.unsaved.Delete(one.send)
		jobs = append(jobs, one)
	}
	return jobs, nil
}

// interrupted is for the start of the program: nobody waits for the previous sends any more.
func (s *store) interrupted(ctx context.Context) error {
	return s.write(ctx, func(q querier) error {
		_, err := q.ExecContext(ctx, s.db.query("UPDATE sends SET state = ?, error = ? WHERE state = ?"), unknown, "ba-incident stopped before the answer", sending)
		return err
	})
}

// sends reads the sends of some entries.
func (s *store) sends(ctx context.Context, q querier, found func(entry int64, one Send), where string, args ...any) error {
	return s.each(ctx, q, func(scan func(...any) error) error {
		var one Send
		var entry, at int64
		var channels string
		if err := scan(&one.id, &entry, &one.Destination, &one.State, &one.Error, &channels, &one.Author, &at); err != nil {
			return err
		}
		one.At = fromMillis(at)
		if _, lost := s.unsaved.Load(one.id); one.State == sending && lost {
			one.State, one.Error = unknown, "the database did not save the result"
		}
		if err := json.Unmarshal([]byte(channels), &one.Channels); err != nil {
			return err
		}
		found(entry, one)
		return nil
	}, "SELECT s.id, s.entry_id, s.destination, s.state, s.error, s.channels, s.author, s.at FROM sends s JOIN entries e ON e.id = s.entry_id WHERE "+where+" ORDER BY s.id", args...)
}

// sendAgain sends a public message that is in the log: to other destinations, or where it failed.
func (s *store) sendAgain(ctx context.Context, id, entry int64, c *Change) (jobs []job, err error) {
	if len(c.Destinations) == 0 {
		return nil, invalid("choose at least one receiver")
	}
	err = s.change(ctx, id, func(q querier, i Incident, now int64) error {
		var found *Entry
		status := ""
		err := s.each(ctx, q, func(scan func(...any) error) error {
			var e Entry
			var public int
			if err := scan(&e.ID, &e.Text, &public, &e.Status); err != nil {
				return err
			}
			if e.Status != "" {
				status = e.Status
			}
			if e.ID == entry && public != 0 {
				e.Status = status
				found = &e
			}
			return nil
		}, "SELECT id, content, public, status FROM entries WHERE incident_id = ? AND id <= ? ORDER BY id", id, entry)
		if err != nil {
			return err
		}
		if found == nil {
			return refusal{http.StatusNotFound, "this public message does not exist"}
		}
		before := map[string]Send{}
		if err := s.sends(ctx, q, func(_ int64, one Send) { before[one.Destination] = one }, "e.id = ?", entry); err != nil {
			return err
		}
		if c.PublicTitle == "" {
			c.PublicTitle = i.PublicTitle
		}
		if jobs, err = s.prepare(ctx, q, id, now, c, *found, before); err != nil {
			return err
		}
		e := i.event("message sent")
		e.Details["sent to"] = strings.Join(c.Destinations, ", ")
		return s.record(ctx, q, c, e)
	})
	return jobs, err
}

// save notes the result of a send.
func (s *store) save(ctx context.Context, one job, state, problem string, channels []Channel) error {
	data, err := json.Marshal(channels)
	if err != nil {
		return err
	}
	return s.write(ctx, func(q querier) error {
		_, err := q.ExecContext(ctx, s.db.query("UPDATE sends SET state = ?, error = ?, channels = ?, at = ? WHERE id = ?"), state, problem, string(data), millis(time.Now()), one.send)
		return err
	})
}

// PublicReceiver is a destination, for the page.
type PublicReceiver struct {
	Name string `json:"name"`
	// Problem is why a message cannot be sent now, or empty.
	Problem string `json:"problem"`
}

func (s *service) destination(name string) (Destination, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.config.Destinations, func(d Destination) bool { return d.Name == name })
	if i < 0 {
		return Destination{}, false
	}
	return s.config.Destinations[i], true
}

// checkDestinations refuses those that the configuration does not have.
func (s *service) checkDestinations(names []string) error {
	for i, name := range names {
		if _, exists := s.destination(name); !exists {
			return invalid("unknown public receiver %q", watch.OneLine(name))
		}
		if slices.Index(names, name) != i {
			return invalid("the public receiver %q is given twice", name)
		}
	}
	return nil
}

// start sends messages in the background. They do not depend on the browser, nor on a stop of the
// program, which waits for them.
func (s *service) start(jobs []job) {
	for _, one := range jobs {
		s.loop.Go(func() {
			ctx := context.Background()
			state, problem, channels := s.send(ctx, one)
			log := s.Log.With("incident", one.incident, "public_receiver", one.destination, "state", state)
			if state == sent {
				log.Info("public message sent")
			} else {
				log.Error("public message not sent", "error", problem)
			}
			for attempt := 1; ; attempt++ {
				err := s.use(ctx, func(ctx context.Context) error { return s.store.save(ctx, one, state, problem, channels) })
				if err == nil {
					break
				}
				if attempt == 5 {
					s.store.unsaved.Store(one.send, true)
					log.Error("the result of a public message is not saved: it will be unknown", "error", watch.OneLine(err.Error()))
					break
				}
				time.Sleep(time.Second)
			}
		})
	}
}

// send asks bealerted to send a message, and returns the new state of the send.
func (s *service) send(ctx context.Context, one job) (state, problem string, results []Channel) {
	keep := func() []Channel { // What is known, to only try again the channels that failed.
		list := append([]Channel{}, one.done...)
		for _, name := range one.left {
			list = append(list, Channel{Channel: name})
		}
		return list
	}
	d, exists := s.destination(one.destination)
	source := s.watcher.Source(d.Server)
	if !exists || source == nil {
		return failed, "it is no longer in the configuration", keep()
	}
	title := one.title
	if name := s.statusName(one.status); name != "" {
		title = name + ": " + title
	}
	body, err := json.Marshal(struct {
		Receiver string   `json:"receiver"`
		Channels []string `json:"channels"`
		channels.Text
	}{d.Receiver, one.left, channels.Text{
		Title: title, Text: one.text,
		Details: map[string]string{"incident": strconv.FormatInt(one.incident, 10), "title": one.title, "status": one.status},
	}})
	if err != nil {
		return failed, err.Error(), keep()
	}
	var answers []Channel
	err = source.Send(ctx, httpclient.Request{Method: http.MethodPost, Path: "/api/bealerted/v1/messages", ContentType: "application/json", Body: body, Once: true, Timeout: sendTimeout}, &answers)
	switch {
	case errors.Is(err, watch.ErrNotFound):
		return failed, cannotSend(d.Server), keep()
	case watch.Lost(err):
		return unknown, d.Server + " did not answer, the message may be sent: " + err.Error(), keep()
	case err != nil:
		return failed, d.Server + ": " + err.Error(), keep()
	}
	results = append(slices.Clone(one.done), answers...)
	var problems []string
	state = failed
	for i := range results {
		if results[i].Error = watch.OneLine(results[i].Error); !results[i].Sent {
			if results[i].Unknown {
				state = unknown
				results[i].Error = "the message may be sent: " + results[i].Error
			}
			problems = append(problems, results[i].Channel+": "+results[i].Error)
		}
	}
	switch {
	case len(answers) == 0:
		return failed, d.Server + " did not send it to any channel", keep()
	case len(problems) > 0:
		return state, strings.Join(problems, "; "), results
	}
	return sent, "", results
}

func (s *service) statusName(status string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.config.Statuses[status]
}

func cannotSend(server string) string {
	return server + " cannot send messages: it needs bealerted 0.10.0 or later, with its feature messages"
}

// check looks for what would prevent a message from being sent, as an incident is a bad time to
// find it.
func (s *service) check(ctx context.Context) {
	s.mu.Lock()
	destinations := slices.Clone(s.config.Destinations)
	s.mu.Unlock()
	type answer struct {
		receivers []struct {
			Name     string
			Channels []string
		}
		err error
	}
	answers, problems := map[string]*answer{}, map[string]string{}
	for _, d := range destinations {
		source := s.watcher.Source(d.Server)
		if source == nil {
			continue
		}
		a := answers[d.Server]
		if a == nil {
			a = &answer{}
			answers[d.Server] = a
			a.err = source.Get(ctx, "/api/bealerted/v1/receivers", &a.receivers)
		}
		if ctx.Err() != nil {
			return
		}
		problem := ""
		if a.err == nil {
			i := slices.IndexFunc(a.receivers, func(r struct {
				Name     string
				Channels []string
			}) bool {
				return r.Name == d.Receiver
			})
			if i < 0 {
				problem = fmt.Sprintf("%s has no receiver %q", d.Server, d.Receiver)
			} else if len(a.receivers[i].Channels) == 0 {
				problem = fmt.Sprintf("the receiver %q of %s has no channel for a message", d.Receiver, d.Server)
			}
		} else if errors.Is(a.err, watch.ErrNotFound) {
			problem = cannotSend(d.Server)
		} else {
			problem = d.Server + " does not answer: " + a.err.Error()
		}
		problems[d.Name] = problem
	}
	s.mu.Lock()
	before := s.problems
	s.problems = problems
	s.mu.Unlock()
	for _, name := range slices.Sorted(maps.Keys(problems)) {
		if problem := problems[name]; problem != before[name] {
			if problem != "" {
				s.Log.Warn("the public messages cannot be sent", "public_receiver", name, "error", problem)
			} else {
				s.Log.Info("the public messages can be sent again", "public_receiver", name)
			}
		}
	}
}

func (s *service) publicReceivers() []PublicReceiver {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := []PublicReceiver{}
	for _, d := range s.config.Destinations {
		list = append(list, PublicReceiver{d.Name, s.problems[d.Name]})
	}
	return list
}
