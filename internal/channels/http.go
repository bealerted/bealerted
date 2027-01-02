package channels

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	commoncfg "github.com/prometheus/common/config"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/delivery"
	"github.com/bealerted/bealerted/internal/httpclient"
)

// maxReply limits the memory used by an answer.
const maxReply = 1 << 20

const maxRedirects = 10

// secretHeaders are those that the client of Go would send to any other server, unlike
// Authorization.
var secretHeaders = []string{"X-Gotify-Key", "X-Auth-Token"}

var errAddress = errors.New("invalid address of the server") // The address may hold a secret.

// poster sends requests with the HTTP settings of a channel.
type poster struct {
	client  *http.Client
	agent   string
	timeout time.Duration
}

func withClient(config *commoncfg.HTTPClientConfig, agent string, timeout time.Duration, build func(p poster) sender) (sender, error) {
	client, err := commoncfg.NewClientFromConfig(*config, "notification")
	if err != nil {
		return nil, err
	}
	if client.CheckRedirect == nil { // Otherwise, the redirects are disabled.
		client.CheckRedirect = checkRedirect()
	}
	return build(poster{client, agent, cmp.Or(timeout, attemptTimeout)}), nil
}

// checkRedirect follows the redirects that keep the content of the request. After the others,
// it becomes a GET without content: the message would be lost, and an ordinary page would look
// like a success. These are only followed for the given statuses.
func checkRedirect(followed ...int) func(r *http.Request, via []*http.Request) error {
	return func(r *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return errors.New("too many redirects")
		}
		first := via[0]
		if (r.URL.Hostname() != first.URL.Hostname() || first.URL.Scheme == "https" && r.URL.Scheme != "https") &&
			slices.ContainsFunc(secretHeaders, func(name string) bool { return first.Header.Get(name) != "" }) {
			return permanent(errors.New("the server redirects to another one, which must not receive the token: use the final address"))
		}
		if status := r.Response.StatusCode; r.Method != first.Method && !slices.Contains(followed, status) {
			return permanent(fmt.Errorf("the server redirects to another address (status %d), which would not receive the message: use the final address, for example with https", status))
		}
		return nil
	}
}

type reply struct {
	status int
	// text is the status with its name.
	text   string
	header http.Header
	body   []byte
}

// request is a message ready to be sent.
type request struct {
	// method is POST by default.
	method  string
	address string
	headers map[string]string
	// body is sent as JSON, except url.Values, sent as a form. It may be nil.
	body any
	// plain writes <, > and & in JSON as they are, for a service that limits the size: by default, each takes six
	// bytes.
	plain bool
	// accept checks an answer with a successful status. It may be nil.
	accept func(r reply) error
	// done tells that a successful status is enough: accept only reads details, which may be lost.
	done bool
	// refused explains an answer with another status, if it can. It returns errAlreadySent
	// if there is nothing to send anymore. It may be nil.
	refused func(r reply) error
}

// request returns a function that sends the request once.
func (p poster) request(r request) (attempt, error) {
	var (
		content     []byte
		contentType string
	)
	switch body := r.body.(type) {
	case nil:
	case url.Values:
		content, contentType = []byte(body.Encode()), "application/x-www-form-urlencoded"
	default:
		var text bytes.Buffer
		encoder := json.NewEncoder(&text)
		encoder.SetEscapeHTML(!r.plain)
		if err := encoder.Encode(body); err != nil {
			return nil, fmt.Errorf("invalid content: %w", err)
		}
		content = bytes.TrimSuffix(text.Bytes(), []byte{'\n'})
		contentType = "application/json"
	}
	if u, err := url.Parse(r.address); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return nil, errAddress
	}
	return func(ctx context.Context) error { return p.send(ctx, r, content, contentType) }, nil
}

// now sends a request at once, for a content that depends on the time or on another answer.
func (p poster) now(ctx context.Context, r request) error {
	send, err := p.request(r)
	if err != nil {
		return permanent(err)
	}
	return send(ctx)
}

// basic returns the header of a user name and a password.
func basic(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

func (p poster) send(ctx context.Context, r request, body []byte, contentType string) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	httpRequest, err := http.NewRequestWithContext(ctx, cmp.Or(r.method, http.MethodPost), r.address, bytes.NewReader(body))
	if err != nil {
		return permanent(errAddress)
	}
	httpRequest.Header.Set("User-Agent", p.agent)
	if contentType != "" {
		httpRequest.Header.Set("Content-Type", contentType)
	}
	for name, value := range r.headers {
		httpRequest.Header.Set(name, value)
	}
	var connected atomic.Bool
	httpRequest = httpRequest.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}))
	response, err := p.client.Do(httpRequest)
	if err != nil {
		if err = p.explain(ctx, err); !connected.Load() {
			return &unsent{err}
		}
		return err
	}
	defer func() { _ = response.Body.Close() }()
	content, err := io.ReadAll(io.LimitReader(response.Body, maxReply))
	// Accepted, even if the answer cannot be read: another attempt would send it twice.
	if response.StatusCode/100 == 2 && (r.accept == nil || err != nil && r.done) {
		return nil
	}
	if err != nil {
		return p.explain(ctx, err)
	}
	answer := reply{response.StatusCode, response.Status, response.Header, content}
	if response.StatusCode/100 == 2 {
		return r.accept(answer)
	}
	if r.refused != nil {
		if err := r.refused(answer); errors.Is(err, errAlreadySent) {
			return nil
		} else if err != nil {
			return err
		}
	}
	return refusal(answer)
}

// explain makes a network error clear, without the address, which may hold a secret.
func (p poster) explain(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("no response within %s: %w", p.timeout, context.DeadlineExceeded)
	}
	for {
		var urlError *url.Error
		if !errors.As(err, &urlError) {
			return err
		}
		err = urlError.Err
	}
}

// refusal returns the error of an answer whose status is not a success.
func refusal(r reply) *failure {
	err := (&httpclient.Response{Status: r.text, Body: r.body}).Error()
	return &failure{
		error: err, permanent: !delivery.Temporary(r.status), after: retryAfter(r.header),
		uncertain: brokenDuring(r.status),
	}
}

// brokenDuring tells whether an error may come from a proxy, or from a server that fails after it has
// done its work.
func brokenDuring(status int) bool {
	return status/100 == 5 && status != http.StatusServiceUnavailable
}

// inOrder does several requests. After a failure, it goes on with the one that failed.
func inOrder(steps ...attempt) attempt {
	done := 0
	return func(ctx context.Context) error {
		for ; done < len(steps); done++ {
			if err := steps[done](ctx); err != nil {
				return err
			}
		}
		return nil
	}
}

// under returns the address of something below another one.
func under(base *alertmanager.URL, path string) *url.URL {
	u := *base.URL
	u.Path = strings.TrimSuffix(u.Path, "/") + "/" + path
	return &u
}

// retryAfter reads how long the server asks to wait.
func retryAfter(header http.Header) time.Duration {
	text := header.Get("Retry-After")
	if n, err := strconv.ParseFloat(text, 64); err == nil {
		return seconds(n)
	}
	date, err := http.ParseTime(text)
	if err != nil {
		return 0
	}
	now := time.Now()
	if server, err := http.ParseTime(header.Get("Date")); err == nil {
		now = server // Both clocks may differ.
	}
	return max(0, date.Sub(now))
}

// address returns the address of a webhook, from the configuration or a file.
func address(value *alertmanager.URL, file string) (string, error) {
	if value != nil {
		return value.String(), nil
	}
	return readFile(file)
}

// secret returns a value of the configuration or of a file.
func secret(value commoncfg.Secret, file string) (string, error) {
	if file == "" {
		return string(value), nil
	}
	return readFile(file)
}

func readFile(name string) (string, error) {
	data, err := os.ReadFile(name)
	return strings.TrimSpace(string(data)), err
}

// seconds reads a duration given by a server.
func seconds(n float64) time.Duration {
	const day = 86400
	return time.Duration(min(max(n, 0), day) * float64(time.Second))
}
