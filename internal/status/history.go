package status

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/calendar"
)

const (
	// maxDays is how many days the page can show.
	maxDays = 90
	// keptDays is a little more, for the time zones.
	keptDays = maxDays + 2
	// historyFile is the name of the data in the storage.
	historyFile   = "history"
	minutesPerDay = 24 * 60
	// historyInterval is how often the past is written, and given to the other instances.
	historyInterval = time.Minute
)

// The value of a minute is the worst state that was known during it. It never becomes lower: so the
// instances of a cluster agree, in whatever order they learn. The corrections are apart.
const (
	nobodyKnows = iota
	wasOperational
	wasDegraded
	wasUnavailable
)

// minuteStates are the states of the values, and minuteCodes how they are written.
var minuteStates = []string{Unknown, Operational, Degraded, Unavailable}

const minuteCodes = "-odu"

func minute(t time.Time) int64 { return t.Unix() / 60 }

// day has the minutes of a day in UTC.
type day struct {
	minutes [minutesPerDay]byte
	// dirty tells that the other instances do not know its last changes, and seq is their number.
	dirty bool
	seq   uint64
}

// MarshalText writes the same minutes in a row once, such as 600o12u828-.
func (d *day) MarshalText() ([]byte, error) {
	var text []byte
	for i := 0; i < len(d.minutes); {
		n := 1
		for i+n < len(d.minutes) && d.minutes[i+n] == d.minutes[i] {
			n++
		}
		text = append(strconv.AppendInt(text, int64(n), 10), minuteCodes[d.minutes[i]])
		i += n
	}
	return text, nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *day) UnmarshalText(text []byte) error {
	at, n := 0, 0
	for _, c := range text {
		if c >= '0' && c <= '9' {
			if n = n*10 + int(c-'0'); n > minutesPerDay {
				break
			}
			continue
		}
		value := strings.IndexByte(minuteCodes, c)
		if value < 0 || at+n > len(d.minutes) {
			break
		}
		for ; n > 0; n-- {
			d.minutes[at] = byte(value)
			at++
		}
	}
	if at != len(d.minutes) || n != 0 {
		return errors.New("invalid minutes of a day")
	}
	return nil
}

// past is what is known of a product.
type past struct {
	// Since is the first minute that was ever known: before, there is no data.
	Since int64 `json:"since,omitempty"`
	// Before is what Since was when something was noted more than a day earlier: the clock is late, or was in
	// advance. It is zero otherwise.
	Before int64 `json:"before,omitempty"`
	// Days are found by their number since 1970.
	Days map[int64]*day `json:"days"`
	// Broken tells that the page said that the state is unknown after the last known minute.
	Broken bool `json:"broken,omitempty"`
}

func (p *past) at(m int64) byte {
	if d := p.Days[m/minutesPerDay]; d != nil {
		return d.minutes[m%minutesPerDay]
	}
	return nobodyKnows
}

// raise makes a minute worse, or known.
func (p *past) raise(m int64, value byte) {
	if p.at(m) >= value {
		return
	}
	d := p.Days[m/minutesPerDay]
	if d == nil {
		d = &day{}
		p.Days[m/minutesPerDay] = d
	}
	d.minutes[m%minutesPerDay], d.dirty = value, true
	if p.Since == 0 || m < p.Since {
		p.Since = m
	}
}

// note adds what is seen now. Unsure tells that a server does not answer, although this is too recent
// for the page. Patience is how long that can last.
func (p *past) note(r result, unsure bool, now time.Time, patience, refresh time.Duration) {
	last := minute(now)
	if p.Before == 0 && p.Since > last+minutesPerDay {
		p.Before = p.Since
	}
	value := byte(slices.Index(minuteStates, r.state)) //nolint:gosec // There are four of them.
	switch {
	case value == nobodyKnows:
		// Before the first answer of the servers, a restart may still be short.
		p.Broken = p.Broken || !r.since.IsZero()
		return
	case value == wasOperational && unsure:
		return
	}
	// A short time without news changes nothing, as on the page.
	short := int64((patience + 2*refresh) / time.Minute)
	if !p.Broken {
		for m := last - 1; m >= last-short-1; m-- {
			if before := p.at(m); before != nobodyKnows {
				for m++; m < last; m++ {
					p.raise(m, before)
				}
				break
			}
		}
	}
	p.Broken = false
	if value != wasOperational {
		// The problem started before the page showed it. A change of the configuration must not rewrite
		// what was known long ago, but the time when nobody knew has now its explanation.
		recent := last - 2*short - 2
		from := max(minute(r.since), last-maxDays*minutesPerDay)
		if p.Since == 0 {
			from = max(from, recent)
		} else {
			from = max(from, min(p.Since, recent))
		}
		for m := from; m < last; m++ {
			if m >= recent || p.at(m) == nobodyKnows {
				p.raise(m, value)
			}
		}
	}
	p.raise(last, value)
}

// fix is a correction of the past: the one of the page while it lasted, or one that someone made later.
type fix struct {
	Product string `json:"product"`
	// State is empty when someone removed the correction of the page, or gives back what the alerts told.
	State string    `json:"state,omitempty"`
	From  time.Time `json:"from"`
	// Until is zero for a correction that has no end yet.
	Until     time.Time `json:"until,omitzero"`
	ChangedAt time.Time `json:"changedAt"`
	// Live is one of the page: it ends the previous one.
	Live bool `json:"live,omitempty"`
	seq  uint64
}

// fixOf returns the trace of a decision, always the same one.
func fixOf(product string, d decision) fix {
	f := fix{Product: product, From: d.ChangedAt, ChangedAt: d.ChangedAt, Live: true}
	if c := d.Correction; c != nil {
		f.State, f.Until = c.State, c.Until
		if !c.From.IsZero() {
			f.From = c.From
		}
	}
	return f
}

func (f *fix) id() string { return f.Product + " " + strconv.FormatInt(f.ChangedAt.UnixNano(), 10) }

// history is the past of the products.
type history struct {
	Products map[string]*past `json:"products"`
	Fixes    map[string]fix   `json:"fixes"`
}

func newHistory() history { return history{map[string]*past{}, map[string]fix{}} }

func (h *history) of(product string) *past {
	p := h.Products[product]
	if p == nil {
		p = &past{Days: map[int64]*day{}}
		h.Products[product] = p
	}
	return p
}

// fixes returns those of a product, in the order in which they apply.
func (h *history) fixes(product string) []fix {
	var all []fix
	for _, f := range h.Fixes {
		if f.Product == product {
			all = append(all, f)
		}
	}
	slices.SortFunc(all, func(a, b fix) int { return cmp.Or(a.ChangedAt.Compare(b.ChangedAt), cmp.Compare(a.State, b.State)) })
	var next time.Time
	for i := len(all) - 1; i >= 0; i-- {
		if f := &all[i]; f.Live {
			if !next.IsZero() && (f.Until.IsZero() || f.Until.After(next)) {
				f.Until = next
			}
			next = f.ChangedAt
		}
	}
	return all
}

// forgetLateStart removes what was noted while the clock was late, once it reaches the time when the past really
// starts. If it is this past that came from a clock in advance, the days until then are known, and stay.
func (p *past) forgetLateStart(now int64) {
	if p.Before == 0 || now < p.Before {
		return
	}
	start := p.Before
	p.Before = 0
	first := start / minutesPerDay
	early := slices.DeleteFunc(slices.Collect(maps.Keys(p.Days)), func(d int64) bool { return d >= first })
	if len(early) > 2 || slices.ContainsFunc(early, func(d int64) bool { return d >= first-2 }) {
		return
	}
	for _, d := range early {
		delete(p.Days, d)
	}
	p.Since = start
}

// forget removes what is too old to be shown.
func (h *history) forget(now time.Time) {
	oldest := now.Add(-keptDays * 24 * time.Hour)
	names := map[string]bool{}
	for name, p := range h.Products {
		maps.DeleteFunc(p.Days, func(d int64, _ *day) bool { return d < minute(oldest)/minutesPerDay })
		if len(p.Days) == 0 {
			delete(h.Products, name)
			continue
		}
		p.forgetLateStart(minute(now))
	}
	for _, f := range h.Fixes {
		names[f.Product] = true
	}
	for name := range names {
		all := h.fixes(name)
		for i, f := range all {
			// The last one of the page ends the previous ones.
			if !f.Until.IsZero() && f.Until.Before(oldest) || f.Live && f.State == "" && i == 0 {
				delete(h.Fixes, f.id())
			}
		}
	}
}

// merge adds what another instance knows. It must not be older than what is kept, nor in the future.
func (h *history) merge(other history, now time.Time) { h.add(other, now, minute(now)/minutesPerDay+1) }

// add does the same until a day.
func (h *history) add(other history, now time.Time, newest int64) {
	oldest := minute(now)/minutesPerDay - keptDays
	for name, theirs := range other.Products {
		if theirs == nil {
			continue
		}
		p := h.of(name)
		since := p.Since
		for number, d := range theirs.Days {
			if d == nil || number < oldest || number > newest {
				continue
			}
			for i, value := range d.minutes {
				p.raise(number*minutesPerDay+int64(i), value)
			}
		}
		if theirs.Since > 0 && (p.Since == 0 || theirs.Since < p.Since) {
			p.Since = theirs.Since
		}
		if theirs.Before > 0 && p.Before == 0 {
			if since == 0 {
				since = theirs.Before
			}
			if since > p.Since+minutesPerDay {
				p.Before = since
			}
		}
	}
}

// Availability is the past of the products, for the customers.
type Availability struct {
	// TimeZone is the one of the days.
	TimeZone string                `json:"timeZone"`
	Products []ProductAvailability `json:"products"`
}

// ProductAvailability is the past of a product.
type ProductAvailability struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	// Percent is the part of the known time when the product was not unavailable, rounded down. It is
	// null if nothing is known.
	Percent *float64 `json:"percent"`
	// Days has the oldest first, and today last.
	Days []Day `json:"days"`
}

// Day is a day of a product, with its minutes in each state.
type Day struct {
	Date string `json:"date"`
	// State is the worst one of the day: unavailable, degraded, unknown, operational, or none without
	// any data.
	State       string `json:"state"`
	Operational int    `json:"operational"`
	Degraded    int    `json:"degraded"`
	Unavailable int    `json:"unavailable"`
	Unknown     int    `json:"unknown"`
}

// noData is the state of a day before the first known minute.
const noData = "none"

// availability gives the last days of a product. Patience is how long the page waits before it says that
// the state is unknown.
func (h *history) availability(product *Product, days int, zone *time.Location, now time.Time, patience, refresh time.Duration) ProductAvailability {
	one := ProductAvailability{Name: product.Name, Title: product.Title, Days: make([]Day, days)}
	y, m, d := now.In(zone).Date()
	starts := make([]int64, days+1)
	for i := range starts {
		starts[i] = minute(calendar.Start(y, m, d-days+1+i, zone))
	}
	first, last := starts[0], minute(now)
	values := make([]byte, last-first+1)
	p := h.Products[product.Name]
	since := int64(math.MaxInt64)
	if p != nil {
		// Copy one UTC day at a time. Local midnight can fall inside a stored day.
		for at := first; at <= last; {
			offset := at % minutesPerDay
			n := min(minutesPerDay-offset, last-at+1)
			if d := p.Days[at/minutesPerDay]; d != nil {
				copy(values[at-first:], d.minutes[offset:offset+n])
			}
			at += n
		}
		if p.Since > 0 {
			since = p.Since
		}
	}
	if fixes := h.fixes(product.Name); len(fixes) > 0 {
		told := slices.Clone(values)
		for _, f := range fixes {
			if f.State == "" && f.Live {
				continue
			}
			from, to := max(minute(f.From), first), last
			if !f.Until.IsZero() {
				until := f.Until
				if !f.Live {
					until = until.Add(-1) // Until 11:00, the minute 11:00 is not in it.
				}
				to = min(to, minute(until))
			}
			for m := from; m <= to; m++ {
				if values[m-first] = told[m-first]; f.State != "" {
					values[m-first] = byte(slices.Index(minuteStates, f.State)) //nolint:gosec // It was checked.
				}
			}
			if f.State != "" && from <= to {
				since = min(since, from)
			}
		}
	}
	// The last minutes may soon be known.
	if p == nil || !p.Broken {
		end := last
		for end > first && last-end <= int64((patience+2*refresh)/time.Minute)+1 && values[end-first] == nobodyKnows {
			end--
		}
		if values[end-first] != nobodyKnows {
			last = end
		}
	}
	known, up := 0, 0
	for i := range one.Days {
		day := &one.Days[i]
		*day = Day{Date: time.Date(y, m, d-days+1+i, 12, 0, 0, 0, zone).Format(time.DateOnly), State: noData}
		counts := [4]int{}
		for at := max(starts[i], since); at < starts[i+1] && at <= last; at++ {
			counts[values[at-first]]++
		}
		day.Unknown, day.Operational, day.Degraded, day.Unavailable = counts[nobodyKnows], counts[wasOperational], counts[wasDegraded], counts[wasUnavailable]
		for _, state := range worst {
			if counts[slices.Index(minuteStates, state)] > 0 {
				day.State = state
				break
			}
		}
		up += day.Operational + day.Degraded
		known += day.Operational + day.Degraded + day.Unavailable
	}
	if known > 0 {
		// With integers: a short problem never becomes 100%.
		percent := float64(int64(up)*10000/int64(known)) / 100
		one.Percent = &percent
	}
	return one
}

// remember adds the states of now to the past. The lock must be held.
func (s *status) remember(c *Config, members []member, now time.Time) {
	if c.Page.HistoryDays == 0 {
		return
	}
	for i := range c.Products {
		s.past.of(c.Products[i].Name).note(members[i].computed, members[i].unsure, now, c.patience[i], c.Refresh)
	}
}

// availability prepares the last days for the pages, and those of the metrics. The lock must be held.
func (s *status) availability(c *Config, now time.Time) *availabilities {
	all := &availabilities{s, c, now, map[string]ProductAvailability{}}
	s.percents = map[string]float64{}
	if c.Page.HistoryDays == 0 {
		return all
	}
	for i := range c.Products {
		p := &c.Products[i]
		if p.Internal {
			continue
		}
		if one := all.of(p.Name, c.Page.Zone); one.Percent != nil {
			s.percents[p.Name] = *one.Percent
		}
	}
	return all
}

// addFixes keeps corrections for the past, if there is one. The lock must be held.
func (s *status) addFixes(fixes ...fix) {
	if s.current == nil || s.current.Page.HistoryDays > 0 {
		s.keepFixes(fixes...)
	}
}

func (s *status) keepFixes(fixes ...fix) {
	for _, f := range fixes {
		if _, known := s.past.Fixes[f.id()]; !known {
			s.seq++
			f.seq = s.seq
			s.past.Fixes[f.id()] = f
		}
	}
}

// keepHistory writes the past from time to time, until the end of the context.
func (s *status) keepHistory(ctx context.Context) {
	ticker := time.NewTicker(historyInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.saveHistory()
		case <-ctx.Done():
			return
		}
	}
}

// saveHistory writes the past, and gives it to the other instances.
func (s *status) saveHistory() {
	s.changing.Lock()
	defer s.changing.Unlock()
	if err := s.writeHistory(); err != nil {
		s.Log.Error("the history of the products is not saved", "error", err)
	}
	s.cluster.Changed()
}

// writeHistory must be called with the lock changing.
func (s *status) writeHistory() error {
	s.mu.Lock()
	now := time.Now()
	s.past.forget(now)
	changed := false
	for _, p := range s.past.Products {
		for _, d := range p.Days {
			if d.dirty {
				if !changed {
					s.seq++
					changed = true
				}
				d.dirty, d.seq = false, s.seq
			}
		}
	}
	copied := s.past.since(0)
	for name, p := range copied.Products {
		p.Broken = s.past.Products[name].Broken
	}
	s.mu.Unlock()
	if s.storage == nil {
		return nil
	}
	return s.storage.Write(historyFile, now, copied)
}

// since copies what changed after a number.
func (h *history) since(seq uint64) history {
	c := newHistory()
	for name, p := range h.Products {
		for number, d := range p.Days {
			if seq > 0 && d.seq <= seq {
				continue
			}
			theirs := c.of(name)
			copied := *d
			theirs.Since, theirs.Before, theirs.Days[number] = p.Since, p.Before, &copied
		}
	}
	for id, f := range h.Fixes {
		if seq == 0 || f.seq > seq {
			c.Fixes[id] = f
		}
	}
	return c
}

// validFixes removes what no instance would send. Own is for the file of this one: as for the days, what seems to be
// in the future is true if the clock is late at the start.
func validFixes(fixes map[string]fix, now time.Time, own bool) []fix {
	var all []fix
	for id, f := range fixes {
		if id == f.id() && (f.State == "" || slices.Contains(minuteStates[1:], f.State)) && (own || !tooLate(&f, now)) {
			all = append(all, f)
		}
	}
	return all
}

// tooLate tells that a correction comes from a clock that is in advance, or that this one is late.
func tooLate(f *fix, now time.Time) bool { return f.ChangedAt.After(now.Add(24 * time.Hour)) }

// openHistory reads the past. A page without it is better than none.
func (s *status) openHistory(read func(name string, data any) (time.Time, error)) {
	kept := newHistory()
	if _, err := read(historyFile, &kept); err != nil {
		s.Log.Error("the history of the products cannot be read, it starts again", "error", err)
		kept = newHistory()
	}
	now := time.Now()
	// The days that seem to be in the future are true: the clock is late at the start of some machines, before it
	// is corrected. They are not shown until then.
	s.past.add(kept, now, math.MaxInt64)
	for name, p := range kept.Products {
		if p != nil {
			one := s.past.of(name)
			one.Broken = p.Broken
			one.forgetLateStart(minute(now))
		}
	}
	// Not addFixes: after a reload, the configuration that is still there may have no history.
	s.keepFixes(validFixes(kept.Fixes, now, true)...)
	// Those of a version before 0.16.0, or that the disk did not keep.
	for name, d := range s.corrections {
		s.keepFixes(fixOf(name, d))
	}
}

// bar is a part of the drawing of the days, which needs no color: a lower bar is a worse day.
type bar struct{ State, Path, Title string }

// shapes draw a day, at its place from the left.
var shapes = map[string]string{
	Operational: "M%d 0h7v40h-7z", Degraded: "M%d 14h7v26h-7z", Unavailable: "M%d 28h7v12h-7z",
	Unknown: "M%d 0h7v8h-7zm0 16h7v8h-7zm0 16h7v8h-7z", noData: "M%d 38h7v2h-7z",
}

func drawDay(i int, state string) string { return fmt.Sprintf(shapes[state], i*10) }

// Bars draws the days. Those without a problem are drawn together.
func (p ProductAvailability) Bars(names map[string]string) []bar {
	together := map[string]*strings.Builder{Operational: {}, noData: {}}
	var bars []bar
	for i, d := range p.Days {
		if all := together[d.State]; all != nil {
			all.WriteString(drawDay(i, d.State))
			continue
		}
		bars = append(bars, bar{d.State, drawDay(i, d.State), d.Date + ": " + strings.Join(d.texts(names), ", ")})
	}
	for _, state := range []string{noData, Operational} {
		if path := together[state].String(); path != "" {
			bars = append(bars, bar{state, path, names[state]})
		}
	}
	return bars
}

// legend explains the drawings.
func legend(names map[string]string) []bar {
	var all []bar
	for _, state := range []string{Operational, Degraded, Unavailable, Unknown, noData} {
		all = append(all, bar{state, drawDay(0, state), names[state]})
	}
	return all
}

// Width is the one of the drawing.
func (p ProductAvailability) Width() int { return len(p.Days)*10 - 3 }

// First and Last are the dates of the ends.
func (p ProductAvailability) First() string { return p.Days[0].Date }

// Last is today.
func (p ProductAvailability) Last() string { return p.Days[len(p.Days)-1].Date }

// problemDay is a day for people who read the texts.
type problemDay struct {
	Date  string
	Parts []problemPart
}

type problemPart struct{ State, Text string }

// Problems are the days that had one, the last one first.
func (p ProductAvailability) Problems(names map[string]string) []problemDay {
	var all []problemDay
	for _, d := range slices.Backward(p.Days) {
		if one := (problemDay{d.Date, d.parts(names)}); len(one.Parts) > 0 {
			all = append(all, one)
		}
	}
	return all
}

func (d Day) parts(names map[string]string) []problemPart {
	var all []problemPart
	for _, one := range []struct {
		state   string
		minutes int
	}{{Unavailable, d.Unavailable}, {Degraded, d.Degraded}, {Unknown, d.Unknown}} {
		if one.minutes > 0 {
			all = append(all, problemPart{one.state, names[one.state] + " " + duration(one.minutes)})
		}
	}
	return all
}

func (d Day) texts(names map[string]string) []string {
	parts := d.parts(names)
	texts := make([]string, len(parts))
	for i, one := range parts {
		texts[i] = one.Text
	}
	return texts
}

// duration has units that most languages share.
func duration(minutes int) string {
	switch hours := minutes / 60; {
	case hours == 0:
		return fmt.Sprintf("%d min", minutes)
	case minutes%60 == 0:
		return fmt.Sprintf("%d h", hours)
	default:
		return fmt.Sprintf("%d h %02d min", hours, minutes%60)
	}
}
