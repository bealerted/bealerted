package status

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/watch"
)

const (
	// maxBody is far more than a correction needs.
	maxBody    = 64 << 10
	maxComment = 1000
	// correctionsFile is the name of the data in the storage.
	correctionsFile = "corrections"
)

// Correction is a state that a member of the team chose, instead of the one of the alerts.
type Correction struct {
	State string `json:"state"`
	// Until is when the alerts decide again. If it is zero, someone must remove the correction.
	Until time.Time `json:"until,omitzero"`
	// From is when it starts, if it also changes the past.
	From time.Time `json:"from,omitzero"`
	// Comment is for the team only, and may be empty.
	Comment string    `json:"comment"`
	By      string    `json:"by"`
	At      time.Time `json:"at"`
	// Since is the start of a correction that replaces another one with the same state. The problem did
	// not start again because someone changed its end.
	Since time.Time `json:"since,omitzero"`
}

// start returns when its state began, for the customers.
func (c Correction) start() time.Time {
	switch {
	case !c.From.IsZero():
		return c.From
	case !c.Since.IsZero():
		return c.Since
	}
	return c.At
}

func (c Correction) over(now time.Time) bool { return !c.Until.IsZero() && !now.Before(c.Until) }

// told is a correction that gives back what the alerts told, only for the past.
const told = "computed"

// past tells whether the correction only changes the past.
func (c Correction) past(now time.Time) bool { return !c.From.IsZero() && c.over(now) }

// check finds what is wrong in the correction that someone sends.
func (c Correction) check(now time.Time) error {
	switch {
	case c.From.After(now) || !c.From.IsZero() && now.Sub(c.From) > maxDays*24*time.Hour:
		return fmt.Errorf("the start must be in the past, %d days ago at most", maxDays)
	case c.past(now) && !c.Until.After(c.From):
		return errors.New("the end must be after the start")
	case !slices.Contains([]string{Operational, Degraded, Unavailable}, c.State) && (c.State != told || !c.past(now)):
		return errors.New("invalid state, want operational, degraded or unavailable")
	case c.over(now) && c.From.IsZero():
		return errors.New("the end must be in the future, or the start in the past")
	case c.State == Operational && c.Until.IsZero():
		// Otherwise a forgotten correction would hide the next problems for ever.
		return errors.New("an operational correction must have an end")
	case utf8.RuneCountInString(c.Comment) > maxComment:
		return fmt.Errorf("the comment must have %d characters at most", maxComment)
	}
	return nil
}

// apply gives the state that the customers see.
func (c Correction) apply(r result) result {
	since := c.start()
	switch c.State {
	case r.state:
		since = r.since
	case Operational:
		since = time.Time{}
	}
	return result{c.State, since, "correction by " + watch.OneLine(c.By)}
}

// TeamView is what the team sees.
type TeamView struct {
	Version  string        `json:"version"`
	Title    string        `json:"title"`
	Products []TeamProduct `json:"products"`
	Pages    []TeamPage    `json:"pages"`
}

// TeamProduct is a product for the team: what the customers see, and what the alerts tell.
type TeamProduct struct {
	ProductView
	// Internal tells that the customers do not see it.
	Internal bool `json:"internal"`
	// Pages are the names of those that show it. The one at the root has none.
	Pages []string `json:"pages"`
	// Computed is the state without the correction, and Cause explains it. It may be empty.
	Computed   string      `json:"computed"`
	Cause      string      `json:"cause"`
	Correction *Correction `json:"correction"`
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) // The client may be gone.
}

// member tells whether the program knows who sends the request. Unlike the pages of the other
// programs, this one is made for the internet: without accounts nor passwords, nobody is of the team.
func (s *status) member(w http.ResponseWriter, r *http.Request) bool {
	if accounts.From(r).Name != "" {
		return true
	}
	reply(w, http.StatusForbidden, "add accounts to the configuration of ba-status to correct the page")
	return false
}

// session tells who opens the page of the team.
func (s *status) session(w http.ResponseWriter, r *http.Request) {
	if s.member(w, r) {
		reply(w, http.StatusOK, struct {
			accounts.Session
			Audit bool `json:"audit"`
		}{accounts.SessionOf(r), s.audited().Enabled()})
	}
}

func (s *status) showTeam(w http.ResponseWriter, r *http.Request) {
	if s.member(w, r) {
		s.mu.Lock()
		team := s.team
		s.mu.Unlock()
		reply(w, http.StatusOK, team)
	}
}

// correct sets the correction of a product, or removes it.
func (s *status) correct(w http.ResponseWriter, r *http.Request) {
	if !s.member(w, r) {
		return
	}
	who := accounts.From(r)
	if !who.Editor {
		reply(w, http.StatusForbidden, "your account can only read")
		return
	}
	var c *Correction
	now := time.Now()
	if r.Method != http.MethodDelete {
		c = &Correction{}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err == nil {
			err = json.Unmarshal(data, c)
		}
		if err == nil {
			c.Comment = strings.TrimSpace(watch.OneLine(strings.ToValidUTF8(c.Comment, "")))
			err = c.check(now)
		}
		if err != nil {
			reply(w, http.StatusBadRequest, "invalid request: "+watch.OneLine(err.Error()))
			return
		}
		c.By, c.At, c.Since = who.Name, now.UTC().Truncate(time.Second), time.Time{}
	}
	past := c != nil && c.past(now)
	var before *Correction
	var known bool
	var err error
	if past {
		known, err = s.correctPast(r.PathValue("product"), c, now)
	} else {
		before, known, err = s.setCorrection(r.PathValue("product"), c, now)
	}
	switch {
	case errors.Is(err, errNoHistory):
		reply(w, http.StatusBadRequest, err.Error())
	case !known:
		reply(w, http.StatusNotFound, "this product is not in the configuration")
	case err != nil:
		s.Log.Error("a correction is not saved, nothing changes", "error", err)
		reply(w, http.StatusServiceUnavailable, "the correction cannot be saved, so nothing changes: see the log of ba-status")
	default:
		product := watch.OneLine(r.PathValue("product"))
		switch {
		case c == nil:
			s.Log.Info("correction removed", "product", product, "by", watch.OneLine(who.Name))
		case past:
			s.Log.Info("the past is corrected", "product", product, "state", watch.OneLine(c.State), "from", c.From.UTC().Format(time.RFC3339), "until", c.Until.UTC().Format(time.RFC3339), "by", watch.OneLine(who.Name), "comment", watch.OneLine(c.Comment))
		default:
			until := "removed"
			if !c.Until.IsZero() {
				until = c.Until.UTC().Format(time.RFC3339)
			}
			s.Log.Info("correction set", "product", product, "state", watch.OneLine(c.State), "until", watch.OneLine(until), "by", watch.OneLine(who.Name), "comment", watch.OneLine(c.Comment))
		}
		s.record(r, before, c, past)
		reply(w, http.StatusOK, map[string]any{})
	}
}

// decision is the last choice of the team about a product.
type decision struct {
	// Correction is nil if the last choice was to remove it.
	Correction *Correction `json:"correction"`
	// ChangedAt decides between the instances of a cluster: the last one wins.
	ChangedAt time.Time `json:"changedAt"`
	// seq is the number of the change, for the other instances.
	seq uint64
}

func (d decision) over(now time.Time) bool { return d.Correction == nil || d.Correction.over(now) }

// after tells whether a decision replaces another one. All the instances agree, even if two
// decisions have the same time.
func (d decision) after(other decision) bool {
	if !d.ChangedAt.Equal(other.ChangedAt) {
		return d.ChangedAt.After(other.ChangedAt)
	}
	ours, _ := json.Marshal(d.Correction)
	theirs, _ := json.Marshal(other.Correction)
	return string(ours) > string(theirs)
}

// setCorrection saves the corrections, then uses them. It removes the one of the product if c is
// nil. It returns the one that applied before, if any, and tells whether the product exists.
func (s *status) setCorrection(product string, c *Correction, now time.Time) (before *Correction, known bool, err error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	s.mu.Lock()
	known = slices.ContainsFunc(s.current.Products, func(p Product) bool { return p.Name == product })
	next := maps.Clone(s.corrections)
	s.mu.Unlock()
	if !known {
		return nil, false, nil
	}
	if next == nil {
		next = map[string]decision{}
	}
	// It is after the one that it replaces, even if the clocks of the instances differ.
	if old := next[product]; !old.over(now) {
		before = old.Correction
	}
	if c != nil && before != nil && c.From.IsZero() && c.State == before.State {
		c.Since = before.start()
	}
	d := decision{Correction: c, ChangedAt: now.UTC()}
	if old := next[product].ChangedAt; !d.ChangedAt.After(old) {
		d.ChangedAt = old.Add(time.Nanosecond)
	}
	next[product] = d
	return before, true, s.useCorrections(next, now, product)
}

var errNoHistory = errors.New("history_days is 0 in the configuration: there is no past to correct")

// correctPast changes the last days only. It tells whether the product exists.
func (s *status) correctPast(product string, c *Correction, now time.Time) (known bool, err error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	s.mu.Lock()
	known = slices.ContainsFunc(s.current.Products, func(p Product) bool { return p.Name == product })
	off := s.current.Page.HistoryDays == 0
	f := fix{Product: product, State: c.State, From: c.From.UTC(), Until: c.Until.UTC(), ChangedAt: now.UTC()}
	if f.State == told {
		f.State = ""
	}
	if !known || off {
		s.mu.Unlock()
		if known {
			err = errNoHistory
		}
		return known, err
	}
	// It is after those that it replaces, even if the clocks of the instances differ.
	for _, other := range s.past.Fixes {
		if other.Product == product && !f.ChangedAt.After(other.ChangedAt) {
			f.ChangedAt = other.ChangedAt.Add(time.Nanosecond)
		}
	}
	s.addFixes(f)
	s.mu.Unlock()
	err = s.writeHistory()
	s.mu.Lock()
	if err != nil {
		delete(s.past.Fixes, f.id())
	}
	s.write()
	s.mu.Unlock()
	s.cluster.Changed()
	return true, err
}

// useCorrections saves the corrections, then uses them. The names are those of the products that
// changed. The lock changing must be held.
func (s *status) useCorrections(next map[string]decision, now time.Time, names ...string) error {
	// An instance that was stopped for less than this time must not bring the old ones back.
	maps.DeleteFunc(next, func(_ string, d decision) bool { return d.over(now) && now.Sub(d.ChangedAt) > memory })
	if err := s.storage.Write(correctionsFile, now, next); err != nil {
		return err
	}
	s.mu.Lock()
	for _, name := range names {
		if d, exists := next[name]; exists {
			s.seq++
			d.seq = s.seq
			next[name] = d
			// This one proves that those of the future come from a clock that was in advance.
			maps.DeleteFunc(s.past.Fixes, func(_ string, f fix) bool { return f.Product == name && f.Live && tooLate(&f, d.ChangedAt) })
			s.addFixes(fixOf(name, d))
		}
	}
	s.corrections = next
	s.write()
	s.mu.Unlock()
	// Without it, the corrections still give the last ones after a restart.
	if err := s.writeHistory(); err != nil {
		s.Log.Error("the history of the products is not saved", "error", err)
	}
	s.cluster.Changed()
	return nil
}
