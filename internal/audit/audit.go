// Package audit records what people change: who did it, what and when. It has the changes that were
// made, not the requests that were refused, and never a secret.
package audit

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/bealerted/bealerted/internal/storage"
)

const (
	// DefaultRetention is how long the events are kept.
	DefaultRetention = 365 * 24 * time.Hour
	// MaxEvents limits the memory and the file: beyond it, the oldest events are forgotten.
	MaxEvents = 20000
	// maxText limits each text, as some come from requests.
	maxText = 1000
	// version is the format of the file.
	version = 1
)

// Lost is the detail "result" of a change whose answer was lost: nobody knows whether it was made.
const Lost = "unknown, the answer was lost"

// Event is a change that someone made.
type Event struct {
	// ID is the same on all the instances of a cluster.
	ID string    `json:"id"`
	At time.Time `json:"at"`
	// User is the account that sent the change. It is empty if the program knows nobody.
	User string `json:"user"`
	// Author is the name written in the change, that nobody checked. It is empty if there is none,
	// or if it is the one of the account.
	Author string `json:"author"`
	// Action is what was done, such as "silence created".
	Action string `json:"action"`
	// Target tells on what, such as the matchers of a silence, and TargetID is its identifier.
	Target   string `json:"target"`
	TargetID string `json:"targetId"`
	// Details are what else is worth knowing.
	Details map[string]string `json:"details"`
}

// Options are those of a journal.
type Options struct {
	// Path is the file, or is empty to keep the events in memory only.
	Path string
	// Retention is how long the events are kept. With zero, nothing is recorded, and the file is emptied.
	Retention time.Duration
	Log       *slog.Logger
	// Saved receives the result of each write, instead of the log. It may be nil.
	Saved func(error)
}

// Journal has the events, the oldest first. A nil journal records nothing.
type Journal struct {
	options Options

	mu   sync.Mutex
	list []*entry
	// last is the time of the last event of this instance.
	last time.Time
	// known has the identifiers of the list.
	known map[string]bool
	// changes numbers the events, in the order that this instance learned them.
	changes uint64
	// lines is how many events the file has. After a failure, the whole file must be written.
	lines  int
	failed bool
}

type entry struct {
	Event
	change uint64
}

// Open reads the file of a journal, which may not exist yet.
func Open(options Options) (*Journal, error) {
	j := &Journal{options: options, known: map[string]bool{}}
	if options.Path == "" {
		return j, nil
	}
	events, damaged, cut, err := read(options.Path)
	if err != nil {
		return nil, fmt.Errorf("audit log: %w", err)
	}
	if damaged > 0 {
		options.Log.Warn("some lines of the audit log cannot be read, they are forgotten", "file", options.Path, "count", damaged)
	}
	j.lines, j.failed = len(events)+damaged, cut // What is added after a cut would be on the same line.
	j.insert(events, time.Now())
	j.Clean()
	return j, nil
}

// read returns the events of a file. Cut tells that its last line does not end.
func read(path string) (events []Event, damaged int, cut bool, err error) {
	content, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) || err == nil && len(content) == 0 {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	reader := bufio.NewReader(bytes.NewReader(content))
	first := true
	for {
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if first {
				var header struct{ Version int }
				if json.Unmarshal(line, &header) != nil || header.Version != version {
					return nil, 0, false, fmt.Errorf("%s has another format than %d, the only one that this version reads: move it to start without its content", path, version)
				}
				first = false
			} else {
				var one Event
				// A crash can cut the last line.
				if json.Unmarshal(line, &one) != nil || one.ID == "" || one.At.IsZero() {
					damaged++
				} else {
					events = append(events, one)
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return events, damaged, len(line) > 0, nil
		}
	}
}

// Add records a change that was just made. A failure of the disk does not undo the change: the event
// stays in memory, and is written later.
func (j *Journal) Add(e Event) {
	if j == nil {
		return
	}
	id, err := uuid.NewRandom()
	if err != nil {
		j.options.Log.Error("a change is not in the audit log", "error", err)
		return
	}
	e.ID = id.String()
	e = e.Clean()
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.options.Retention <= 0 {
		return
	}
	now := time.Now().Round(0).UTC()
	if ahead := j.last.Sub(now); ahead >= 0 && ahead < time.Millisecond {
		now = j.last.Add(time.Nanosecond) // The clock is not precise everywhere: the order remains.
	}
	e.At, j.last = now, now
	j.append(j.insert([]Event{e}, now))
}

// Clean limits the texts of an event, and removes what tells nothing.
func (e Event) Clean() Event {
	if e.Author == e.User {
		e.Author = ""
	}
	for _, text := range []*string{&e.User, &e.Author, &e.Target, &e.TargetID} {
		*text = shortened(*text)
	}
	details := map[string]string{}
	for name, value := range e.Details {
		if value != "" {
			details[name] = shortened(value)
		}
	}
	e.Details = details
	return e
}

func shortened(text string) string {
	if len(text) > maxText {
		return strings.ToValidUTF8(text[:maxText], "") + "…"
	}
	return text
}

// insert adds the events that are new and not too old, and returns them. The lock must be held.
func (j *Journal) insert(events []Event, now time.Time) []Event {
	limit := now.Add(-j.options.Retention)
	var added []Event
	for _, e := range events {
		if e.ID == "" || j.known[e.ID] || !e.At.After(limit) {
			continue
		}
		if len(j.list) >= MaxEvents && !order(e, j.list[0].Event) {
			continue // It would be the first one to forget.
		}
		j.known[e.ID] = true
		j.changes++
		// Almost always the last one.
		i := len(j.list)
		for i > 0 && !order(e, j.list[i-1].Event) {
			i--
		}
		j.list = slices.Insert(j.list, i, &entry{e, j.changes})
		added = append(added, e)
		if len(j.list) > MaxEvents {
			j.forget(1)
		}
	}
	return added
}

// order tells whether an event is after another one. The identifier decides if they are of the same
// time, so that all the instances have the same order.
func order(a, b Event) bool { return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.ID, b.ID)) > 0 }

// forget removes the oldest events. The lock must be held.
func (j *Journal) forget(count int) {
	for _, one := range j.list[:count] {
		delete(j.known, one.ID)
	}
	j.list = slices.Delete(j.list, 0, count)
}

// append adds events to the file. The lock must be held.
func (j *Journal) append(events []Event) {
	if j.options.Path == "" || len(events) == 0 {
		return
	}
	if j.failed || j.lines == 0 || j.lines+len(events) > 2*MaxEvents {
		j.write()
		return
	}
	var lines bytes.Buffer
	encoder := json.NewEncoder(&lines)
	for _, e := range events {
		_ = encoder.Encode(e) // Texts have no error.
	}
	f, err := os.OpenFile(j.options.Path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = f.Write(lines.Bytes())
		err = errors.Join(err, f.Sync(), f.Close())
	}
	j.lines += len(events)
	j.saved(err)
}

// write replaces the file with the current events. The lock must be held.
func (j *Journal) write() {
	var lines bytes.Buffer
	encoder := json.NewEncoder(&lines)
	_ = encoder.Encode(map[string]int{"version": version})
	for _, one := range j.list {
		_ = encoder.Encode(one.Event)
	}
	err := storage.Replace(j.options.Path, lines.Bytes())
	if err == nil {
		j.lines = len(j.list)
	}
	j.saved(err)
}

func (j *Journal) saved(err error) {
	switch {
	case j.options.Saved != nil:
		j.options.Saved(err)
	case err != nil && !j.failed: // It is likely to last.
		j.options.Log.Error("the audit log is not saved, a restart would lose its last events", "error", err)
	case err == nil && j.failed:
		j.options.Log.Info("the audit log is saved again")
	}
	j.failed = err != nil
}

// Failed tells whether the disk refused the last write.
func (j *Journal) Failed() bool {
	if j == nil {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.failed
}

// Keep changes how long the events are kept, such as after a reload.
func (j *Journal) Keep(retention time.Duration) {
	if j == nil {
		return
	}
	j.mu.Lock()
	j.options.Retention = retention
	j.mu.Unlock()
	j.Clean()
}

// Enabled tells whether something is recorded.
func (j *Journal) Enabled() bool { return j != nil && j.Retention() > 0 }

// ChangedFrom adds to an event what was different before the change.
func (e Event) ChangedFrom(before Event) Event {
	e.Details = maps.Clone(e.Details)
	for name, value := range before.Details {
		if value != e.Details[name] {
			e.Details["previous "+name] = value
		}
	}
	if before.Target != e.Target {
		e.Details["previous target"] = before.Target
	}
	if before.TargetID != e.TargetID {
		e.Details["previous id"] = before.TargetID
	}
	return e
}

// Clean forgets the events that are too old, also in the file, and writes again after a failure. It
// must be called regularly.
func (j *Journal) Clean() {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	limit, old := time.Now().Add(-j.options.Retention), 0
	for old < len(j.list) && !j.list[old].At.After(limit) {
		old++
	}
	j.forget(old)
	if j.options.Path != "" && (j.failed || j.lines != len(j.list)) {
		j.write()
	}
}

// Since returns the events that this instance learned after a number of changes, and the current
// number.
func (j *Journal) Since(changes uint64) ([]Event, uint64) {
	if j == nil {
		return nil, 0
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if changes == j.changes {
		return nil, changes
	}
	var list []Event
	for _, one := range j.list {
		if one.change > changes {
			list = append(list, one.Event)
		}
	}
	return list, j.changes
}

// Merge takes the events of another instance. It tells whether some are new.
func (j *Journal) Merge(events []Event) bool {
	if j == nil || len(events) == 0 {
		return false // Also without retention: all of them are too old.
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	added := j.insert(events, time.Now())
	j.append(added)
	return len(added) > 0
}

// Stored tells whether a restart keeps the events.
func (j *Journal) Stored() bool { return j.options.Path != "" }

// Retention tells how long the events are kept.
func (j *Journal) Retention() time.Duration {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.options.Retention
}

// Query chooses events.
type Query struct {
	// From and To may be zero.
	From, To time.Time
	// User is an account or an author, and Action an exact action. Both may be empty.
	User, Action string
	// Words must all be somewhere in the event, whatever the case.
	Words []string
	// Cursor is the one of the previous page, or is empty.
	Cursor string
	Limit  int
}

// Page is a part of the events, the most recent first.
type Page struct {
	Events []Event `json:"events"`
	// Next is the cursor of the next page. It is empty after the last one.
	Next string `json:"next"`
	// Actions are all those of the journal.
	Actions []string `json:"actions"`
	// Oldest is the date of the first event of the journal.
	Oldest time.Time `json:"oldest,omitzero"`
	// Retention is in seconds. Stored tells whether a restart keeps the events.
	Retention float64 `json:"retention"`
	Stored    bool    `json:"stored"`
}

// ErrCursor is the error of a cursor that no page gave.
var ErrCursor = errors.New("invalid cursor")

// List returns a page.
func (j *Journal) List(q Query) (Page, error) {
	var last Event
	if q.Cursor != "" {
		at, id, ok := strings.Cut(q.Cursor, "_")
		var err error
		if last.At, err = time.Parse(time.RFC3339Nano, at); err != nil || !ok {
			return Page{}, ErrCursor
		}
		last.ID = id
	}
	words := make([]string, len(q.Words))
	for i, word := range q.Words {
		words[i] = strings.ToLower(word)
	}
	page, actions := Page{Events: []Event{}, Actions: []string{}, Retention: j.Retention().Seconds(), Stored: j.Stored()}, map[string]bool{}
	// The events never change: only the list needs the lock.
	j.mu.Lock()
	list := slices.Clone(j.list)
	j.mu.Unlock()
	if len(list) > 0 {
		page.Oldest = list[0].At
	}
	for _, one := range list {
		actions[one.Action] = true
	}
	page.Actions = append(page.Actions, slices.Sorted(maps.Keys(actions))...)
	for _, one := range slices.Backward(list) {
		if q.Cursor != "" && !order(last, one.Event) || !q.matches(one.Event, words) {
			continue
		}
		if len(page.Events) == q.Limit {
			previous := page.Events[q.Limit-1]
			page.Next = previous.At.Format(time.RFC3339Nano) + "_" + previous.ID
			break
		}
		page.Events = append(page.Events, one.Event)
	}
	return page, nil
}

func (q *Query) matches(e Event, words []string) bool {
	if !q.From.IsZero() && e.At.Before(q.From) || !q.To.IsZero() && e.At.After(q.To) ||
		q.User != "" && q.User != e.User && q.User != e.Author || q.Action != "" && q.Action != e.Action {
		return false
	}
	if len(words) == 0 {
		return true
	}
	all := e.Words()
	return !slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(all, word) })
}

// Words are all the texts of an event in lower case, for a search.
func (e Event) Words() string {
	texts := []string{e.User, e.Author, e.Action, e.Target, e.TargetID}
	for _, name := range slices.Sorted(maps.Keys(e.Details)) {
		texts = append(texts, e.Details[name])
	}
	return strings.ToLower(strings.Join(texts, "\n"))
}
