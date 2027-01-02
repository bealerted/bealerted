package action

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/bealerted/bealerted/internal/httpclient"
)

const (
	// maxOutput is what is kept of the output of a command: its end.
	maxOutput = 4 << 10
	// maxOutputs is what is kept for all the steps of a run.
	maxOutputs = 4 * maxOutput
	// grace is what a command has to stop by itself, after its timeout.
	grace = 5 * time.Second
)

// Results of a run.
const (
	Running = "running"
	Success = "success"
	Failed  = "failed"
	// Lost is the result of a run that may have worked.
	Lost = "unknown"
	// Trial is the one of an action that only tells what it would run.
	Trial = "trial"
	// Refused is not a run: someone did not want it.
	Refused = "refused"
)

// Results of a step only.
const (
	// Later is a step whose turn has not come.
	Later = "waiting"
	// Skipped is a step that does not run, as one before it did not work.
	Skipped = "skipped"
)

// outcome is how a run ended.
type outcome struct{ result, detail, output string }

// input tells a command, or a server, why it runs.
type input struct {
	Action  string       `json:"action"`
	Time    time.Time    `json:"time"`
	Alerts  []inputAlert `json:"alerts"`
	Queries []inputQuery `json:"queries"`
	// StartedBy is who started the action by hand: there may then be no alert and no series.
	StartedBy string `json:"startedBy,omitempty"`
	// muted are the labels of the alerts that would meet a condition, but are muted, or may be over.
	muted []map[string]string
	// blind tells that a condition is not known, and nothing tells what it may be about.
	blind bool
}

type inputAlert struct {
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    time.Time         `json:"startsAt"`
}

type inputQuery struct {
	Query  string        `json:"query"`
	Series []inputSeries `json:"series"`
}

type inputSeries struct {
	Labels map[string]string `json:"labels"`
	// Value is a text, as in the API of Prometheus: it can be NaN.
	Value string `json:"value"`
}

// find returns the path of a program.
func find(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("the program %q cannot be run: %w", name, errors.Unwrap(err))
	}
	return path, nil
}

// perform runs the steps of an action until one does not work. P is where the run is.
func (a *actions) perform(p *progress, action *Action, clients []*httpclient.Client, in input) outcome {
	body, err := json.Marshal(in)
	if err != nil {
		return outcome{Failed, err.Error(), ""}
	}
	if !action.several() {
		return action.execute(0, clients[0], body)
	}
	for i := range action.Steps {
		end := action.execute(i, clients[i], body)
		if a.passed(p, action, i, end); end.result != Success {
			return outcome{end.result, action.where(i) + end.detail, ""}
		}
	}
	return outcome{Success, fmt.Sprintf("%d of %d steps", len(action.Steps), len(action.Steps)), ""}
}

// passed notes the end of a step, and the start of the next one.
func (a *actions) passed(p *progress, action *Action, i int, end outcome) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	steps := p.History[0].Steps
	one := &steps[i]
	one.Result, one.Detail, one.Output, one.EndedAt = end.result, end.detail, end.output, now
	a.Log.Info("a step ended", "action", action.Name, "step", i+1, "title", one.Title, "result", end.result, "detail", end.detail)
	if end.result != Success {
		skip(steps[i+1:])
	} else if i+1 < len(steps) {
		steps[i+1].Result, steps[i+1].StartedAt = Running, now
		// The run is already counted. To stop in the middle could be worse than a page that is late after a restart.
		a.keep()
	}
	a.render()
}

func skip(steps []StepRecord) {
	for i := range steps {
		steps[i].Result = Skipped
	}
}

// interrupted notes, at the start, that ba-action stopped during the run.
func (r *Record) interrupted(now time.Time) {
	r.Result, r.Detail, r.EndedAt = Lost, "ba-action stopped during this run", now
	for i := range r.Steps {
		if one := &r.Steps[i]; one.Result == Running {
			one.Result, one.Detail, one.EndedAt = Lost, "ba-action stopped during this step", now
			r.Detail = fmt.Sprintf("ba-action stopped during step %d of %d (%s)", i+1, len(r.Steps), one.Title)
			skip(r.Steps[i+1:])
			return
		}
	}
}

// several tells whether the action has steps, with their titles.
func (a *Action) several() bool { return a.Steps[0].Title != "" }

// where tells which step a text is about.
func (a *Action) where(i int) string {
	return fmt.Sprintf("step %d of %d (%s): ", i+1, len(a.Steps), a.Steps[i].Title)
}

// at names a step in the errors of the configuration.
func (a *Action) at(i int) string {
	if a.several() {
		return fmt.Sprintf("action %q, step %d", a.Name, i+1)
	}
	return fmt.Sprintf("action %q", a.Name)
}

// execute runs a step until its end. It never lasts much longer than its timeout.
func (a *Action) execute(i int, client *httpclient.Client, body []byte) outcome {
	if r := a.Steps[i].Request; r != nil {
		return r.send(client, body)
	}
	return a.command(&a.Steps[i], body)
}

func (a *Action) command(s *Step, in []byte) outcome {
	path, err := find(s.Command[0])
	if err != nil {
		return outcome{Failed, err.Error(), ""}
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.Timeout)
	defer cancel()
	output := &tail{limit: min(maxOutput, maxOutputs/len(a.Steps))}
	command := exec.CommandContext(ctx, path, s.Command[1:]...) //nolint:gosec // It is the purpose of the program: only its configuration chooses.
	command.Dir, command.Stdin, command.Stdout, command.Stderr = a.Directory, bytes.NewReader(in), output, output
	// The environment of ba-action may have secrets.
	command.Env = []string{"BA_ACTION=" + a.Name}
	for _, name := range []string{"PATH", "HOME", "USER", "LANG", "TZ"} {
		if value, exists := os.LookupEnv(name); exists {
			command.Env = append(command.Env, name+"="+value)
		}
	}
	// It has its own group, to stop what it started too.
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGTERM) }
	command.WaitDelay = grace
	err = command.Run()
	if err == nil || errors.Is(err, exec.ErrWaitDelay) { // A program that it left behind still has its output.
		return outcome{Success, "exit code 0", output.text()}
	}
	late := ctx.Err() != nil
	if late && command.Process != nil {
		stopGroup(ctx, command.Process.Pid)
	}
	text := output.text()
	if late {
		return outcome{Failed, fmt.Sprintf("stopped after %s: it was not over", s.Timeout), text}
	}
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return outcome{Failed, exit.String(), text}
	}
	return outcome{Failed, err.Error(), text}
}

// stopGroup waits for the programs that received the first signal, then kills those that ignored it.
func stopGroup(ctx context.Context, group int) {
	limit, _ := ctx.Deadline()
	for time.Now().Before(limit.Add(grace)) {
		if syscall.Kill(-group, 0) != nil { // They are all over.
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(-group, syscall.SIGKILL)
}

// tail keeps the end of what it receives.
type tail struct {
	limit int
	kept  []byte
	cut   bool
}

// Write implements io.Writer.
func (t *tail) Write(data []byte) (int, error) {
	t.kept = append(t.kept, data...)
	if more := len(t.kept) - t.limit; more > 0 {
		t.kept, t.cut = append([]byte{}, t.kept[more:]...), true
	}
	return len(data), nil
}

func (t *tail) text() string {
	text := strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(string(t.kept), ""))
	if text = strings.TrimSpace(text); t.cut {
		text = "…" + text
	}
	return text
}

func (r *Request) send(client *httpclient.Client, body []byte) outcome {
	// Once there is a connection, nobody knows what the server received.
	var connected atomic.Bool
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }})
	request := httpclient.Request{Method: r.Method, ContentType: "application/json", Body: body, NoBody: true, Once: true}
	if r.Body != nil {
		request.Body = []byte(*r.Body)
	}
	if r.Method == http.MethodGet {
		request.Body, request.ContentType = nil, ""
	}
	response, err := client.Do(ctx, request)
	switch {
	case err != nil && connected.Load():
		return outcome{Lost, "the server may have received it: " + err.Error(), ""}
	case err != nil:
		return outcome{Failed, err.Error(), ""}
	case response.StatusCode/100 == 2:
		return outcome{Success, "HTTP status " + response.Status, ""}
	case response.StatusCode/100 == 3:
		return outcome{Failed, "it redirects to another address: use the final one", ""}
	case response.StatusCode == http.StatusBadGateway || response.StatusCode == http.StatusGatewayTimeout: // A proxy waited for it.
		return outcome{Lost, "HTTP status " + response.Status, ""}
	}
	// The answer may repeat a secret: only its status is told.
	return outcome{Failed, "HTTP status " + response.Status, ""}
}
