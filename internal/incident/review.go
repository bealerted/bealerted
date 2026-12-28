package incident

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The kinds of steps that are not entries of the log.
const (
	alertsStarted = "alerts-started"
	alertsOver    = "alerts-over"
)

// Review is what a team learns from an incident: the facts that ba-incident knows, and what
// people write. It is only for the team.
type Review struct {
	Incident Incident `json:"incident"`
	// Version changes each time that someone writes. It is 0 until then.
	Version int64 `json:"version"`
	// Summary is what happened, Cause why, and Next what to do so that it does not happen again.
	Summary   string    `json:"summary"`
	Cause     string    `json:"cause"`
	Next      string    `json:"next"`
	CreatedAt time.Time `json:"createdAt,omitzero"`
	CreatedBy string    `json:"createdBy"`
	UpdatedAt time.Time `json:"updatedAt,omitzero"`
	UpdatedBy string    `json:"updatedBy"`
	// FirstAlertAt is the start of the first alert, or zero without any alert.
	FirstAlertAt time.Time `json:"firstAlertAt,omitzero"`
	// IdentifiedAt is when the team first told that it knew the cause, or zero.
	IdentifiedAt time.Time `json:"identifiedAt,omitzero"`
	// People are those who did something, in the order of their first action.
	People []string `json:"people"`
	// Timeline has the oldest step first.
	Timeline []Step `json:"timeline"`
	// alerts are the names of its alerts, each one once.
	alerts []string
}

// Step is something that happened during an incident.
type Step struct {
	At time.Time `json:"at"`
	// Kind is the one of an entry, or alerts-started or alerts-over.
	Kind string `json:"kind"`
	// Author is empty for the alerts.
	Author string `json:"author"`
	Text   string `json:"text"`
	Public bool   `json:"public"`
	Status string `json:"status"`
}

// review returns the review of an incident, even if nobody wrote it yet.
func (s *store) review(ctx context.Context, id int64) (r Review, err error) {
	err = s.db.transaction(ctx, func(q querier) (err error) {
		r, err = s.readReview(ctx, q, id)
		return err
	})
	return r, err
}

func (s *store) readReview(ctx context.Context, q querier, id int64) (Review, error) {
	var r Review
	var err error
	if r.Incident, err = s.read(ctx, q, id); err != nil {
		return r, err
	}
	var createdAt, updatedAt int64
	err = q.QueryRowContext(ctx, s.db.query("SELECT version, summary, cause, next_steps, created_at, created_by, updated_at, updated_by FROM reviews WHERE incident_id = ?"), id).
		Scan(&r.Version, &r.Summary, &r.Cause, &r.Next, &createdAt, &r.CreatedBy, &updatedAt, &r.UpdatedBy)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return r, err
	}
	r.CreatedAt, r.UpdatedAt = fromMillis(createdAt), fromMillis(updatedAt)
	r.facts()
	// They are in the timeline.
	r.Incident.Alerts, r.Incident.Entries = nil, nil
	return r, nil
}

// saveReview writes the texts of a review. The version is the one that the person changes: the text
// of someone else is never lost without a word.
func (s *store) saveReview(ctx context.Context, id int64, c *Change) (r Review, err error) {
	err = s.change(ctx, id, func(q querier, i Incident, now int64) error {
		if r, err = s.readReview(ctx, q, id); err != nil {
			return err
		}
		e := i.event("review changed")
		if r.Version == 0 {
			e.Action = "review written"
		}
		for name, texts := range map[string][2]string{"summary": {r.Summary, c.Summary}, "cause": {r.Cause, c.Cause}, "next steps": {r.Next, c.Next}} {
			if texts[0] != texts[1] { // The previous texts are nowhere else.
				e.Details[name], e.Details["previous "+name] = texts[1], texts[0]
			}
		}
		switch {
		case r.Version != c.Version:
			return refusal{409, fmt.Sprintf("%s changed this review since you read it", cmp.Or(r.UpdatedBy, "someone"))}
		case r.Version == 0 && i.Status != resolved:
			return refusal{409, "this incident is not resolved: its review comes after"}
		case r.Version == 0 && c.Summary+c.Cause+c.Next == "":
			return invalid("write at least one text")
		case r.Version == 0:
			if _, err := s.db.insert(ctx, q, "INSERT INTO reviews (incident_id, version, summary, cause, next_steps, created_at, created_by, updated_at, updated_by) VALUES (?, 1, ?, ?, ?, ?, ?, ?, ?)",
				id, c.Summary, c.Cause, c.Next, now, c.Author, now, c.Author); err != nil {
				return err
			}
			if err := s.addEntry(ctx, q, id, now, Entry{Author: c.Author, Kind: reviewed}); err != nil {
				return err
			}
		default:
			if _, err := q.ExecContext(ctx, s.db.query("UPDATE reviews SET version = version + 1, summary = ?, cause = ?, next_steps = ?, updated_at = ?, updated_by = ? WHERE incident_id = ?"),
				c.Summary, c.Cause, c.Next, now, c.Author, id); err != nil {
				return err
			}
		}
		if err := s.record(ctx, q, c, e); err != nil {
			return err
		}
		r, err = s.readReview(ctx, q, id)
		return err
	})
	return r, err
}

// facts fills what the log and the alerts tell.
func (r *Review) facts() {
	r.People = []string{}
	var starts, ends []Step
	for _, a := range r.Incident.Alerts {
		if !slices.Contains(r.alerts, a.Name) {
			r.alerts = append(r.alerts, a.Name)
		}
		starts = append(starts, Step{At: a.StartsAt, Kind: alertsStarted, Text: a.Name})
		if !a.EndsAt.IsZero() {
			ends = append(ends, Step{At: a.EndsAt, Kind: alertsOver, Text: a.Name})
		}
	}
	r.Timeline = append(byMinute(starts), byMinute(ends)...)
	if len(r.Timeline) > 0 {
		r.FirstAlertAt = r.Timeline[0].At
	}
	for _, e := range r.Incident.Entries {
		if e.Kind == reviewed || strings.HasPrefix(e.Kind, taskKind) || strings.HasPrefix(e.Kind, issueKind) {
			continue
		}
		if !slices.Contains(r.People, e.Author) {
			r.People = append(r.People, e.Author)
		}
		if e.Status == identified && r.IdentifiedAt.IsZero() {
			r.IdentifiedAt = e.At
		}
		r.Timeline = append(r.Timeline, Step{At: e.At, Kind: e.Kind, Author: e.Author, Text: e.Text, Public: e.Public, Status: e.Status})
	}
	slices.SortStableFunc(r.Timeline, func(a, b Step) int { return a.At.Compare(b.At) })
}

// byMinute makes one step of the alerts that follow the first one by less than a minute: a storm of
// alerts must not hide the rest. The step has the time of the first one.
func byMinute(alerts []Step) []Step {
	slices.SortFunc(alerts, func(a, b Step) int { return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.Text, b.Text)) })
	steps := []Step{}
	for i := 0; i < len(alerts); {
		step := alerts[i]
		var names []string
		for ; i < len(alerts) && alerts[i].At.Sub(step.At) < time.Minute; i++ {
			names = append(names, alerts[i].Text)
		}
		step.Text = summary(names)
		steps = append(steps, step)
	}
	return steps
}

// exportReview answers with the review as a Markdown file.
func (s *service) exportReview(w http.ResponseWriter, r *http.Request) {
	zone, err := time.LoadLocation(cmp.Or(r.URL.Query().Get("zone"), "UTC"))
	if err != nil {
		fail(w, invalid("invalid zone, want a name such as Europe/Paris"))
		return
	}
	var review Review
	err = s.use(r.Context(), func(ctx context.Context) (err error) {
		review, err = s.store.review(ctx, number(r, "id"))
		return err
	})
	if err != nil {
		fail(w, err)
		return
	}
	for name, value := range map[string]string{
		"Content-Type": "text/markdown; charset=utf-8", "Content-Disposition": fmt.Sprintf(`attachment; filename="incident-%d.md"`, review.Incident.ID),
		"Cache-Control": "no-store", "X-Content-Type-Options": "nosniff",
	} {
		w.Header().Set(name, value)
	}
	_, _ = io.WriteString(w, review.markdown(zone))
}

// events tell what a person did, for each kind of entry.
var events = map[string]string{
	created: "opened the incident", changed: "changed the incident", alertAdded: "added alerts", alertRemoved: "removed an alert",
	actionApproved: "approved an action", actionRefused: "refused an action", actionUnknown: "answered an action, which maybe did not receive it",
}

// markdown writes a review. What people wrote in it may be Markdown, and stays as it is. The rest is
// text: an alert or a message must not change the document.
func (r *Review) markdown(zone *time.Location) string {
	const minute = "2006-01-02 15:04"
	i := &r.Incident
	at := func(t time.Time) string { return t.In(zone).Format(minute) }
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	line("# Review of the incident #%d: %s\n", i.ID, plain(i.Title))
	fact := func(name, value string) { line("- **%s:** %s", name, value) }
	if i.Level != "" {
		fact("Level", i.Level)
	}
	if !r.FirstAlertAt.IsZero() {
		fact("First alert", at(r.FirstAlertAt))
	}
	fact("Opened", at(i.CreatedAt)+" by "+plain(i.CreatedBy))
	if !r.IdentifiedAt.IsZero() {
		fact("Cause identified", fmt.Sprintf("%s, after %s", at(r.IdentifiedAt), lasted(r.IdentifiedAt.Sub(i.CreatedAt))))
	}
	if i.ResolvedAt.IsZero() {
		fact("Resolved", "not yet")
	} else {
		fact("Resolved", at(i.ResolvedAt))
		fact("Duration", lasted(i.ResolvedAt.Sub(i.CreatedAt)))
	}
	people := make([]string, len(r.People))
	for n, name := range r.People {
		people[n] = plain(name)
	}
	fact("People", strings.Join(people, ", "))
	if links := issueLinks(i.Issues); links != "" {
		fact("Issues", links)
	}
	fact("Time zone", zone.String())
	for _, part := range []struct{ title, text string }{{"What happened", r.Summary}, {"Cause", r.Cause}, {"What to do next", r.Next}} {
		line("\n## %s\n\n%s", part.title, cmp.Or(part.text, "_Not written yet._"))
	}
	if len(i.Tasks) > 0 { // They are part of what to do next.
		line("\n%s", strings.TrimSuffix(checklist(i.Tasks), "\n"))
	}
	line("\n## Timeline\n")
	for _, step := range r.Timeline {
		text := ""
		switch step.Kind {
		case alertsStarted:
			text = "Alerts started: " + plain(step.Text)
		case alertsOver:
			text = "Alerts over: " + plain(step.Text)
		case message:
			text = plain(step.Author)
			if step.Public {
				text += " (public)"
			}
			if step.Status != "" {
				text += ", status " + step.Status
			}
			if step.Text != "" {
				text += ": " + plain(step.Text)
			}
		default:
			text = plain(step.Author) + " " + cmp.Or(events[step.Kind], plain(step.Kind))
			if step.Text != "" {
				text += ": " + plain(step.Text)
			}
		}
		line("- **%s** %s", at(step.At), text)
	}
	return b.String()
}

var (
	address = regexp.MustCompile(`https?://[^\s<>"\\` + "`" + `]+`)
	special = regexp.MustCompile("[\\\\`*_{}\\[\\]<>#|~&]")
	// opening is what starts a list, a title or a line at the start of a line.
	opening = regexp.MustCompile(`(?m)^(\s*)([-+=]|\d+[.)])`)
)

// plain writes a text so that Markdown shows it as it is. Its addresses are links, and its lines
// stay in the same element of a list.
func plain(text string) string {
	var b strings.Builder
	escape := func(part string) { b.WriteString(special.ReplaceAllString(part, `\$0`)) }
	from := 0
	for _, place := range address.FindAllStringIndex(text, -1) {
		escape(text[from:place[0]])
		b.WriteString("<" + text[place[0]:place[1]] + ">")
		from = place[1]
	}
	escape(text[from:])
	lines := strings.Split(b.String(), "\n")
	for n, one := range lines {
		one = strings.TrimSpace(one)
		if n > 0 {
			one = opening.ReplaceAllStringFunc(one, func(start string) string { return start[:len(start)-1] + `\` + start[len(start)-1:] })
		}
		lines[n] = one
	}
	lines = slices.DeleteFunc(lines, func(one string) bool { return one == "" })
	return strings.Join(lines, "\\\n  ")
}

// lasted writes a duration with its two largest units, as the page does.
func lasted(d time.Duration) string {
	rest := d.Round(time.Second)
	var parts []string
	for _, unit := range []struct {
		name string
		size time.Duration
	}{{"d", 24 * time.Hour}, {"h", time.Hour}, {"m", time.Minute}, {"s", time.Second}} {
		if rest >= unit.size && len(parts) < 2 {
			parts = append(parts, fmt.Sprint(int64(rest/unit.size), unit.name))
		}
		rest %= unit.size
	}
	return cmp.Or(strings.Join(parts, " "), "0s")
}

// writeReview answers with the review instead of the incident.
func (s *service) writeReview() http.HandlerFunc {
	return s.change("review changed", func(ctx context.Context, r *http.Request, c *Change) (any, int64, error) {
		review, err := s.store.saveReview(ctx, number(r, "id"), c)
		return review, review.Incident.ID, err
	})
}

// cleanText removes what a database or a page could not show.
func cleanText(text string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < ' ' && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, strings.ToValidUTF8(text, "")))
}
