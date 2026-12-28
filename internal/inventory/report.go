package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/digest"
	"github.com/bealerted/bealerted/internal/storage"
	"github.com/bealerted/bealerted/internal/watch"
)

const (
	reportFile = "report"
	// maxFirstReads is how long a report waits for the first answer of each service, after a start.
	maxFirstReads = 2 * time.Minute
	// A report that is not sent is tried again during reportLife. What changed is then in the next one.
	reportRetry = 5 * time.Minute
	reportLife  = 24 * time.Hour
	// receiverInterval is how often the receiver is checked, receiverRetry the same with a problem, and maxReportSleep limits the effect of
	// a change of the clock.
	receiverInterval = 5 * time.Minute
	receiverRetry    = 30 * time.Second
	maxReportSleep   = time.Minute
)

// Report is a message about all the services, that a bealerted sends at chosen times.
type Report struct {
	Schedule digest.Schedule
	// Server is the name of the one that has the receiver.
	Server, Receiver string
	// URL is the address of the page for the people. It may be empty.
	URL string
}

// States of a report.
const (
	Sending = "sending"
	Sent    = "sent"
	Failed  = "failed"
	// MaybeSent is when the answer is lost. It is never sent again: people may have it.
	MaybeSent = "unknown"
)

// ReportStatus tells when the reports are sent, and how the last one went.
type ReportStatus struct {
	Server   string    `json:"server"`
	Receiver string    `json:"receiver"`
	Next     time.Time `json:"next"`
	// Problem is why the next one cannot be sent, or empty.
	Problem string `json:"problem,omitempty"`
	// Last is nil before the first one, and SentAt is zero until one is sent.
	Last   *SentReport `json:"last,omitempty"`
	SentAt time.Time   `json:"sentAt,omitzero"`
}

// SentReport is what happened to a report.
type SentReport struct {
	// Due is the time of the schedule, and At the one of the last attempt.
	Due      time.Time             `json:"due"`
	At       time.Time             `json:"at"`
	State    string                `json:"state"`
	Error    string                `json:"error,omitempty"`
	Channels []watch.MessageResult `json:"channels,omitempty"`
}

// reportState is what a restart must not forget.
type reportState struct {
	// Schedule is known since Since: the times before are not missed.
	Schedule string    `json:"schedule"`
	Since    time.Time `json:"since"`
	// From is when the versions were noted: the next report tells what changed since. A service whose
	// version was never read is not there.
	From     time.Time           `json:"from"`
	Versions map[string][]string `json:"versions"`
	Last     *attempt            `json:"last,omitempty"`
	SentAt   time.Time           `json:"sentAt,omitzero"`
}

// attempt is the last report, with what is needed to try again.
type attempt struct {
	SentReport
	Receiver string        `json:"receiver"`
	FirstAt  time.Time     `json:"firstAt"`
	Message  ReportMessage `json:"message"`
	// Versions are those of the message. They replace the previous ones once someone may have it.
	Versions map[string][]string `json:"versions"`
}

// reporter has the state of the reports, with the lock of the inventory.
type reporter struct {
	storage *storage.Directory
	path    string
	state   reportState
	// problem is the one of the receiver, and unsaved the one of the disk.
	problem, unsaved string
	// changed tells that the state is not on the disk.
	changed bool
}

// openReport reads the state, for the first configuration with a report.
func (i *inventory) openReport(c *Config) error {
	switch {
	case c.Report == nil:
		return nil
	case i.report.storage != nil:
		if i.report.path != c.StoragePath {
			return errors.New("a restart is needed to change storage_path")
		}
		return nil
	}
	directory, err := storage.Open(c.StoragePath)
	if err != nil {
		return err
	}
	var state reportState
	if _, err := directory.Read(reportFile, &state); err != nil {
		return errors.Join(err, directory.Close())
	}
	now := time.Now()
	for _, at := range []*time.Time{&state.Since, &state.From} { // The clock was wrong: do not wait until then.
		if at.After(now) {
			*at = now
		}
	}
	if last := state.Last; last != nil {
		if last.Due.After(now) {
			last.Due = now
		}
		if last.State == Sending {
			last.State, last.Error = MaybeSent, "ba-inventory stopped before the answer"
			state.commit()
		}
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.report.storage, i.report.path, i.report.state = directory, c.StoragePath, state
	return nil
}

// useReport is called before the configuration changes. The lock must be held.
func (i *inventory) useReport(c *Config) {
	r := &i.report
	if c.Report == nil {
		return
	}
	now := time.Now().Round(0)
	schedule := c.Report.Schedule.String() + " " + c.Report.Schedule.Location().String()
	if r.state.Schedule != schedule || i.config != nil && i.config.Report == nil {
		r.state.Schedule, r.state.Since, r.changed = schedule, now, true
	}
	if r.state.From.IsZero() {
		r.state.From, r.changed = now, true
	}
	if r.state.Versions == nil {
		r.state.Versions = map[string][]string{}
	}
	if i.config != nil && (i.config.Report == nil || i.config.Report.Server != c.Report.Server || i.config.Report.Receiver != c.Report.Receiver) {
		r.problem = ""
	}
}

// commit starts a new period: someone has the last report, or may have it.
func (s *reportState) commit() {
	s.From, s.Versions = s.Last.At, s.Last.Versions
	if s.Versions == nil {
		s.Versions = map[string][]string{}
	}
}

// saveReport writes the state. The lock must be held.
func (i *inventory) saveReport() error {
	err := i.report.storage.Write(reportFile, time.Now(), i.report.state)
	if err != nil {
		if i.report.unsaved == "" {
			i.Log.Error("the state of the report is not saved: no report is sent until then", "error", err)
		}
		i.report.unsaved = "its state cannot be saved, and it must not be sent twice"
		return err
	}
	i.report.changed, i.report.unsaved = false, ""
	return nil
}

// noteVersions keeps the first versions of a new service. The lock must be held.
func (i *inventory) noteVersions() {
	for _, e := range i.entries {
		if _, known := i.report.state.Versions[e.service.Name]; !known && len(e.running) > 0 {
			i.report.state.Versions[e.service.Name], i.report.changed = e.present(), true
		}
	}
}

// present returns the versions that run. Those of the instances that the metrics no longer have only
// count if there is nothing else.
func (e *entry) present() []string {
	var here, all []string
	for _, v := range e.running {
		if all = append(all, v.Version); len(v.Instances) > 0 || len(v.Gone) == 0 {
			here = append(here, v.Version)
		}
	}
	if len(here) == 0 {
		return all
	}
	return here
}

// again tells whether a report that was not sent, or not to everyone, is tried again.
func (s *reportState) again(r *Report, now time.Time) bool {
	last := s.Last
	if last == nil || last.State != Failed || now.Sub(last.FirstAt) >= reportLife || last.Due.Before(s.Since) {
		return false
	}
	return last.nobody() || last.Receiver == r.Receiver // The channels are those of this receiver.
}

// nobody tells whether it is certain that nobody has the report.
func (a *attempt) nobody() bool {
	return !slices.ContainsFunc(a.Channels, func(c watch.MessageResult) bool { return c.Sent || c.Unknown })
}

// due returns the time of a report to send now, and whether it is a new one, or how long to wait.
func (s *reportState) due(r *Report, now time.Time) (at time.Time, fresh bool, wait time.Duration) {
	after := s.Since
	if s.Last != nil && s.Last.Due.After(after) {
		after = s.Last.Due
	}
	if at = r.Schedule.Last(after, now); !at.IsZero() {
		return at, true, 0
	}
	wait = maxReportSleep
	if next := r.Schedule.Next(now); !next.IsZero() {
		wait = min(wait, next.Sub(now))
	}
	if s.again(r, now) {
		left := s.Last.At.Add(reportRetry).Sub(now)
		if left <= 0 || left > reportRetry { // The clock may have changed.
			return s.Last.Due, false, 0
		}
		wait = min(wait, left)
	}
	return time.Time{}, false, wait
}

// sendReports sends each report when it is due, until the end of the context.
func (i *inventory) sendReports(ctx context.Context, r *Report, server *watch.Source) {
	started := time.Now()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
		case <-ctx.Done():
			return
		}
		now := time.Now().Round(0)
		i.mu.Lock()
		i.noteVersions()
		due, fresh, wait := i.report.state.due(r, now)
		reading := i.firstReads()
		if reading {
			wait = time.Second
		}
		switch {
		case !due.IsZero() && (!reading || now.Sub(started) >= maxFirstReads):
			i.mu.Unlock()
			i.sendReport(ctx, r, server, due, fresh, now)
			wait = time.Second
		default:
			if i.report.changed {
				_ = i.saveReport() // It is in the log.
			}
			i.render() // The time of the next one may be another one.
			i.mu.Unlock()
		}
		timer.Reset(max(wait, 10*time.Millisecond))
	}
}

// firstReads tells whether something was not asked yet. The lock must be held.
func (i *inventory) firstReads() bool {
	return slices.ContainsFunc(i.entries, func(e *entry) bool {
		s := &e.service
		return !e.runningRead.done || s.Latest != nil && !e.lastRead.done || s.Vulnerabilities != nil && !e.advisoriesRead.done ||
			s.Support != nil && s.Support.Product != "" && !e.productRead.done ||
			slices.ContainsFunc(e.certificates, func(c *endpoint) bool { return !c.read.done })
	})
}

// sendReport sends a new report, or the last one again. The disk knows it before the server: whatever
// happens then, the same report is not sent twice.
func (i *inventory) sendReport(ctx context.Context, r *Report, server *watch.Source, due time.Time, fresh bool, now time.Time) {
	i.mu.Lock()
	state := &i.report.state
	before := *state
	next := &attempt{SentReport: SentReport{Due: due, At: now, State: Sending}, Receiver: r.Receiver, FirstAt: now}
	message := watch.Message{Receiver: r.Receiver, URL: r.URL, Details: map[string]string{"report": "ba-inventory"}}
	var done []watch.MessageResult
	last := state.Last
	if !fresh {
		next.FirstAt = last.FirstAt
	}
	if !fresh && !last.nobody() {
		next.Message, next.Versions = last.Message, last.Versions
		for _, c := range last.Channels {
			if c.Sent || c.Unknown {
				done = append(done, c)
			} else {
				message.Channels = append(message.Channels, c.Channel)
			}
		}
	} else {
		next.Message, next.Versions = i.writeReport(r, now)
	}
	message.Title, message.Text = next.Message.Title, next.Message.Text
	state.Last = next
	if i.saveReport() != nil {
		*state = before
		i.render()
		i.mu.Unlock()
		select { // Otherwise it would be tried every second.
		case <-time.After(maxReportSleep):
		case <-ctx.Done():
		}
		return
	}
	i.render()
	i.mu.Unlock()

	// A reload does not interrupt it: nobody would know whether it is sent.
	answers, err := server.SendMessage(context.WithoutCancel(ctx), message)
	result := SentReport{Due: due, At: now, Channels: slices.Concat(done, answers)}
	switch {
	case errors.Is(err, watch.ErrNotFound):
		result.State, result.Error = Failed, watch.CannotSend(r.Server)
	case watch.Lost(err):
		result.State, result.Error = MaybeSent, r.Server+" did not answer, the report may be sent: "+err.Error()
	case err != nil:
		result.State, result.Error = Failed, r.Server+": "+err.Error()
	case len(answers) == 0:
		result.State, result.Error = Failed, r.Server+" did not send it to any channel"
	default:
		result.State, result.Error = outcome(result.Channels)
	}
	if err != nil { // What is known, to only try again the channels that failed.
		for _, name := range message.Channels {
			result.Channels = append(result.Channels, watch.MessageResult{Channel: name, Unknown: watch.Lost(err), Error: result.Error})
		}
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	state.Last.SentReport = result
	if result.State == MaybeSent || !state.Last.nobody() {
		if fresh || last.nobody() {
			state.commit()
		}
		if slices.ContainsFunc(answers, func(c watch.MessageResult) bool { return c.Sent }) {
			state.SentAt = now
		}
	}
	i.report.changed = true
	_ = i.saveReport() // Until a restart, the memory has it.
	log := i.Log.With("server", r.Server, "receiver", r.Receiver, "due", due)
	if result.State == Sent {
		log.Info("report sent")
	} else {
		log.Error("report not sent to everyone", "state", result.State, "error", result.Error)
	}
	i.render()
}

// outcome sums up the results of the channels. One that failed is tried again, whatever the others did.
func outcome(all []watch.MessageResult) (state, problem string) {
	state = Sent
	var problems []string
	for _, c := range all {
		switch {
		case c.Sent:
			continue
		case !c.Unknown:
			state = Failed
		case state == Sent:
			state = MaybeSent
		}
		problems = append(problems, c.Channel+": "+c.Error)
	}
	return state, strings.Join(problems, "; ")
}

// checkReceiver looks for what would prevent the next report from being sent: nobody notices a
// message that does not come.
func (i *inventory) checkReceiver(ctx context.Context, r *Report, server *watch.Source) {
	for {
		receivers, err := server.MessageReceivers(ctx)
		if ctx.Err() != nil {
			return
		}
		problem := watch.MessageProblem(r.Server, r.Receiver, receivers, err)
		i.mu.Lock()
		before := i.report.problem
		i.report.problem = problem
		i.render()
		i.mu.Unlock()
		if problem != "" && before == "" {
			i.Log.Warn("the report cannot be sent", "error", problem)
		} else if problem == "" && before != "" {
			i.Log.Info("the report can be sent again")
		}
		wait := receiverInterval
		if problem != "" {
			wait = receiverRetry
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
	}
}

// reportStatus returns nil without a report. The lock must be held.
func (i *inventory) reportStatus(now time.Time) *ReportStatus {
	if i.config == nil || i.config.Report == nil {
		return nil
	}
	r, s := i.config.Report, &i.report.state
	status := &ReportStatus{Server: r.Server, Receiver: r.Receiver, Next: r.Schedule.Next(now), Problem: i.report.problem, SentAt: s.SentAt}
	if i.report.unsaved != "" {
		status.Problem = i.report.unsaved
	}
	if s.Last != nil {
		last := s.Last.SentReport
		status.Last = &last
	}
	return status
}

// ReportPreview is the report as it would be now.
type ReportPreview struct {
	ReportStatus
	// From is the start of the period.
	From time.Time `json:"from"`
	ReportMessage
}

func (i *inventory) serveReport(w http.ResponseWriter, r *http.Request) {
	now := time.Now().Round(0)
	i.mu.Lock()
	status := i.reportStatus(now)
	var preview ReportPreview
	if status != nil {
		preview = ReportPreview{ReportStatus: *status, From: i.report.state.From}
		preview.ReportMessage, _ = i.writeReport(i.config.Report, now)
	}
	i.mu.Unlock()
	if status == nil {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"the configuration has no report"}`))
		return
	}
	content, err := json.Marshal(preview)
	if err != nil {
		http.Error(w, "the report cannot be written", http.StatusInternalServerError)
		return
	}
	send(w, r, content, "")
}

// versionsNow returns the versions for the next period. Those of a service that was never read since a
// restart are the ones of before. The lock must be held.
func (i *inventory) versionsNow() map[string][]string {
	all := map[string][]string{}
	for _, e := range i.entries {
		if name := e.service.Name; len(e.running) > 0 {
			all[name] = e.present()
		} else if before, known := i.report.state.Versions[name]; known {
			all[name] = before
		}
	}
	return all
}
