package incident

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/watch"
)

// The states of an issue are those of a send, with these ones instead of sending and sent.
const (
	issueCreating = "creating"
	issueCreated  = "created"
)

// The kinds of entries about the issues. They are not in the timeline of a review, as the tasks.
const (
	issueKind    = "issue-"
	issueAdded   = issueKind + "created"
	issueUnknown = issueKind + "unknown"
)

// maxListed is how many names of alerts are proposed in an issue.
const maxListed = 20

// Issue is an issue of a tracker about an incident.
type Issue struct {
	ID int64 `json:"id"`
	// Tracker is its name in the configuration at that time.
	Tracker string `json:"tracker"`
	Title   string `json:"title"`
	Text    string `json:"text"`
	// State is creating, created, failed, or unknown if the answer is lost.
	State string `json:"state"`
	Error string `json:"error"`
	// Reference is how the tracker names it, such as example/app#12, and Link its address.
	Reference string    `json:"reference"`
	Link      string    `json:"link"`
	Author    string    `json:"author"`
	At        time.Time `json:"at"`
}

// PageTracker is a tracker, for the page.
type PageTracker struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Project string `json:"project"`
}

// IssueDraft is what is proposed for a new issue. The person reads and changes it before it is sent.
type IssueDraft struct {
	Title string `json:"title"`
	Text  string `json:"text"`
	// Visibility is public, internal, private, or empty if the tracker does not tell.
	Visibility string `json:"visibility"`
	// Link is the list of the issues of the project.
	Link string `json:"link"`
}

var errNoIssue = refusal{http.StatusNotFound, "this issue does not exist"}

// issueJob is an issue to create.
type issueJob struct {
	id, incident int64
	tracker      Tracker
	change       Change
}

func (s *service) pageTrackers() []PageTracker {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := []PageTracker{}
	for _, t := range s.config.Trackers {
		list = append(list, PageTracker{t.Name, t.Type, t.Project})
	}
	return list
}

func (s *service) tracker(name string) (Tracker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.config.Trackers, func(t Tracker) bool { return t.Name == name })
	if i < 0 {
		return Tracker{}, invalid("unknown issue tracker %q", watch.OneLine(name))
	}
	return s.config.Trackers[i], nil
}

// issuesOf returns the issues of an incident, the oldest first.
func (s *store) issuesOf(ctx context.Context, q querier, id int64) (list []Issue, err error) {
	return list, s.each(ctx, q, func(scan func(...any) error) error {
		var one Issue
		var at int64
		if err := scan(&one.ID, &one.Tracker, &one.Title, &one.Text, &one.State, &one.Error, &one.Reference, &one.Link, &one.Author, &at); err != nil {
			return err
		}
		one.At = fromMillis(at)
		if _, lost := s.unsavedIssues.Load(one.ID); one.State == issueCreating && lost {
			one.State, one.Error = unknown, "the database did not save the result"
		} else if _, known := s.startedIssues.Load(one.ID); one.State == issueCreating && !known {
			one.State, one.Error = failed, neverStarted
		}
		list = append(list, one)
		return nil
	}, "SELECT id, tracker, title, content, state, error, reference, link, author, at FROM issues WHERE incident_id = ? ORDER BY id", id)
}

// prepareIssue notes that an issue will be created, or created again if it has an identifier.
func (s *store) prepareIssue(ctx context.Context, incident, issue int64, t Tracker, c *Change) (job issueJob, err error) {
	if c.Title == "" {
		return job, invalid("a title is required")
	}
	job = issueJob{id: issue, incident: incident, tracker: t, change: *c}
	started := false // Otherwise this may be another creation, still in progress.
	err = s.change(ctx, incident, func(q querier, _ Incident, now int64) error {
		issues, err := s.issuesOf(ctx, q, incident)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(issues, func(one Issue) bool { return one.State == issueCreating && one.Tracker == t.Name }) {
			return refusal{http.StatusConflict, "an issue is already being created there"}
		}
		if issue == 0 {
			job.id, err = s.db.insert(ctx, q, "INSERT INTO issues (incident_id, tracker, title, content, state, error, reference, link, author, at) VALUES (?, ?, ?, ?, ?, '', '', '', ?, ?)",
				incident, t.Name, c.Title, c.Text, issueCreating, c.Author, now)
			s.startedIssues.Store(job.id, true)
			started = true
			return err
		}
		i := slices.IndexFunc(issues, func(one Issue) bool { return one.ID == issue })
		switch {
		case i < 0:
			return errNoIssue
		case issues[i].State == issueCreating:
			return refusal{http.StatusConflict, "this issue is already being created"}
		case issues[i].State == issueCreated:
			return refusal{http.StatusConflict, "this issue is already created"}
		}
		s.startedIssues.Store(issue, true)
		started = true
		_, err = q.ExecContext(ctx, s.db.query("UPDATE issues SET tracker = ?, title = ?, content = ?, state = ?, error = '', author = ?, at = ? WHERE id = ?"),
			t.Name, c.Title, c.Text, issueCreating, c.Author, now, issue)
		return err
	})
	if err == nil {
		s.unsavedIssues.Delete(job.id)
	} else if started {
		s.startedIssues.Delete(job.id)
	}
	return job, err
}

// saveIssue notes the result of a creation, in the log too unless nothing was created.
func (s *store) saveIssue(ctx context.Context, job issueJob, state, problem, reference, link string) error {
	return s.change(ctx, job.incident, func(q querier, i Incident, now int64) error {
		if _, err := q.ExecContext(ctx, s.db.query("UPDATE issues SET state = ?, error = ?, reference = ?, link = ?, at = ? WHERE id = ?"), state, problem, reference, link, now, job.id); err != nil || state == failed {
			return err
		}
		e := i.event("issue created")
		e.Details["issue"], e.Details["title"], e.Details["tracker"], e.Details["link"] = reference, job.change.Title, job.tracker.Name, link
		entry := Entry{Author: job.change.Author, Kind: issueAdded, Text: strings.TrimSpace(reference + ": " + job.change.Title + "\n" + link)}
		if state == unknown {
			e.Details["result"] = audit.Lost
			entry.Kind, entry.Text = issueUnknown, job.tracker.Name+": "+job.change.Title
		}
		if err := s.record(ctx, q, &job.change, e); err != nil {
			return err
		}
		return s.addEntry(ctx, q, job.incident, now, entry)
	})
}

// interruptedIssues is for the start of the program, as interrupted.
func (s *store) interruptedIssues(ctx context.Context) error {
	return s.write(ctx, func(q querier) error {
		_, err := q.ExecContext(ctx, s.db.query("UPDATE issues SET state = ?, error = ? WHERE state = ?"), unknown, "ba-incident stopped before the answer", issueCreating)
		return err
	})
}

// createIssue starts the creation of an issue. It does not depend on the browser, nor on a stop of
// the program, which waits for it.
func (s *service) createIssue(ctx context.Context, r *http.Request, id int64, c *Change) error {
	t, err := s.tracker(c.Tracker)
	if err != nil {
		return err
	}
	issue := number(r, "issue")
	if issue == 0 && r.PathValue("issue") != "" {
		return errNoIssue
	}
	job, err := s.store.prepareIssue(ctx, id, issue, t, c)
	if err != nil {
		return err
	}
	s.loop.Go(func() {
		ctx := context.Background()
		log := s.Log.With("incident", id, "issue_tracker", t.Name)
		state, problem := issueCreated, ""
		reference, link, err := t.create(ctx, c.Title, c.Text)
		switch {
		case errors.As(err, new(uncertain)):
			state, problem = unknown, watch.OneLine(err.Error())
			log.Error("the issue may be created", "error", problem)
		case err != nil:
			state, problem = failed, watch.OneLine(err.Error())
			log.Error("the issue is not created", "error", problem)
		default:
			log.Info("issue created", "issue", reference, "link", link)
		}
		for attempt := 1; ; attempt++ {
			err := s.use(ctx, func(ctx context.Context) error { return s.store.saveIssue(ctx, job, state, problem, reference, link) })
			if err == nil {
				return
			}
			if attempt == 5 {
				s.store.unsavedIssues.Store(job.id, true)
				log.Error("the result of an issue is not saved: it will be unknown", "error", watch.OneLine(err.Error()))
				return
			}
			time.Sleep(time.Second)
		}
	})
	return nil
}

// draftIssue answers with what is proposed for an issue, once the tracker told who can read it.
func (s *service) draftIssue(w http.ResponseWriter, r *http.Request) {
	if !accounts.From(r).Editor {
		fail(w, refusal{http.StatusForbidden, "your account can only read"})
		return
	}
	query := r.URL.Query()
	zone, err := time.LoadLocation(cmp.Or(query.Get("zone"), "UTC"))
	if err != nil {
		fail(w, invalid("invalid zone, want a name such as Europe/Paris"))
		return
	}
	t, err := s.tracker(query.Get("tracker"))
	if err != nil {
		fail(w, err)
		return
	}
	var review Review
	if err := s.use(r.Context(), func(ctx context.Context) (err error) {
		review, err = s.store.review(ctx, number(r, "id"))
		return err
	}); err != nil {
		fail(w, err)
		return
	}
	visibility, link, err := t.look(r.Context())
	if err != nil {
		fail(w, refusal{http.StatusBadGateway, t.Name + ": " + watch.OneLine(err.Error())})
		return
	}
	draft := IssueDraft{Visibility: visibility, Link: link}
	s.mu.Lock()
	page := s.config.page(review.Incident.ID)
	s.mu.Unlock()
	if draft.Title, draft.Text = review.issue(t.Type == jira, zone, page); visibility == "public" {
		// Everyone would read it: only what the customers can already know, as for a public message.
		draft.Title, draft.Text = review.Incident.PublicTitle, review.publicIssue(zone)
	}
	reply(w, http.StatusOK, draft)
}

const issueTime = "2006-01-02 15:04 MST"

func (r *Review) publicIssue(zone *time.Location) string {
	i := &r.Incident
	text := "- Started: " + i.CreatedAt.In(zone).Format(issueTime)
	if !i.ResolvedAt.IsZero() {
		text += "\n- Resolved: " + i.ResolvedAt.In(zone).Format(issueTime) + ", after " + lasted(i.ResolvedAt.Sub(i.CreatedAt))
	}
	return text
}

// issue writes the title and the text for people who can know everything, in Markdown or in the
// format of Jira. It has no name of a person.
func (r *Review) issue(forJira bool, zone *time.Location, page string) (string, string) {
	i := &r.Incident
	bold, code, title, item, open := "**%s:** ", "`%s`", "## ", "- ", "- [ ] "
	escape := plain
	if forJira {
		bold, code, title, item, open = "*%s:* ", "{{%s}}", "h2. ", "* ", "* "
		escape = jiraSpecial.Replace
	}
	var b strings.Builder
	fact := func(name, value string) { b.WriteString(item + fmt.Sprintf(bold, name) + value + "\n") }
	if i.Level != "" {
		fact("Level", i.Level)
	}
	fact("Opened", i.CreatedAt.In(zone).Format(issueTime))
	if i.ResolvedAt.IsZero() {
		fact("Resolved", "not yet")
	} else {
		fact("Resolved", i.ResolvedAt.In(zone).Format(issueTime)+", after "+lasted(i.ResolvedAt.Sub(i.CreatedAt)))
	}
	if names := r.alerts; len(names) > 0 {
		var list []string
		for _, name := range names[:min(len(names), maxListed)] {
			list = append(list, fmt.Sprintf(code, strings.NewReplacer("`", "'", "{", "(", "}", ")").Replace(name)))
		}
		text := strings.Join(list, ", ")
		if len(names) > maxListed {
			text += fmt.Sprintf(" and %d more", len(names)-maxListed)
		}
		fact("Alerts", text)
	}
	if page != "" {
		fact("Incident", page)
	}
	add := func(name, text string) {
		if text != "" {
			b.WriteString("\n" + title + name + "\n\n" + text + "\n")
		}
	}
	add("What happened", r.Summary)
	add("Cause", r.Cause)
	next := []string{}
	if r.Next != "" {
		next = append(next, r.Next)
	}
	var tasks []string
	for _, t := range i.Tasks {
		if t.State == taskOpen {
			tasks = append(tasks, open+escape(t.Title))
		}
	}
	if len(tasks) > 0 {
		next = append(next, strings.Join(tasks, "\n"))
	}
	add("What to do next", strings.Join(next, "\n\n"))
	text := []rune(strings.TrimSpace(b.String()))
	return i.Title, string(text[:min(len(text), maxText)])
}

var jiraSpecial = strings.NewReplacer("{", `\{`, "[", `\[`, "!", `\!`, "|", `\|`, "*", `\*`)

// issueLinks writes the issues of a review.
func issueLinks(issues []Issue) string {
	var list []string
	for _, one := range issues {
		if one.State == issueCreated {
			list = append(list, plain(strings.TrimSpace(one.Reference+" "+one.Link)))
		}
	}
	return strings.Join(list, ", ")
}
