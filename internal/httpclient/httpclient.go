// Package httpclient sends requests to the servers of the configuration, with
// their authentication and TLS settings.
package httpclient

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/document"
)

// Config describes how to reach a server.
type Config struct {
	// URL is the address of the server, with a path if it is behind a prefix. For a Unix
	// socket, it is unix:// and its path.
	URL *url.URL
	// Timeout is the maximum duration of a request.
	Timeout time.Duration
	// Headers are added to every request.
	Headers []document.Header

	// Username enables basic authentication. The password comes from Password or
	// PasswordFile.
	Username     string
	Password     string
	PasswordFile string
	// BearerToken or BearerTokenFile enables bearer authentication.
	BearerToken     string
	BearerTokenFile string

	TLS TLS
	// Follow goes where the server redirects, for pages without any body to send. What identifies
	// this program never goes to another server.
	Follow bool
}

// TLS holds the TLS settings. The zero value uses the system certificates.
type TLS struct {
	CAFile string
	// CertFile and KeyFile are the client certificate.
	CertFile           string
	KeyFile            string
	ServerName         string
	InsecureSkipVerify bool
}

const maxRedirects = 5

// Client sends requests to a server. It can be used concurrently.
type Client struct {
	config Config
	http   *http.Client
}

// New returns a client. It fails if the certificates cannot be read. The
// password, token and client certificate files are read again when they are
// needed, so that they can be renewed.
func New(config Config) (*Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 16
	tlsConfig, err := config.TLS.Load()
	if err != nil {
		return nil, err
	}
	transport.TLSClientConfig = tlsConfig
	if config.URL != nil && config.URL.Scheme == "unix" {
		socket := config.URL.Path
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}
		transport.Proxy = nil
		config.URL = &url.URL{Scheme: "http", Host: "localhost"}
	}
	return &Client{config: config, http: &http.Client{
		Transport:     transport,
		CheckRedirect: config.redirect,
	}}, nil
}

// redirect refuses the redirections by default: they would drop the body, and could send secret
// headers to another server.
func (c *Config) redirect(next *http.Request, before []*http.Request) error {
	// The address may have a secret, and net/http would tell it to the next server.
	next.Header.Del("Referer")
	from := before[len(before)-1].URL
	if !c.Follow || len(before) > maxRedirects || from.Scheme == "https" && next.URL.Scheme != "https" ||
		next.URL.Host != from.Host && (len(c.Headers) > 0 || c.Username != "" || c.BearerToken != "" || c.BearerTokenFile != "" || c.TLS.CertFile != "") {
		return http.ErrUseLastResponse
	}
	return nil
}

// Load reads the certificates. The one of the client is read again at each connection, so
// that it can be renewed.
func (t TLS) Load() (*tls.Config, error) {
	config := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         t.ServerName,
		InsecureSkipVerify: t.InsecureSkipVerify, //nolint:gosec // Explicit choice of the user.
	}
	if t.CAFile != "" {
		pem, err := os.ReadFile(t.CAFile)
		if err != nil {
			return nil, err
		}
		config.RootCAs = x509.NewCertPool()
		if !config.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s: no certificate found", t.CAFile)
		}
	}
	if t.CertFile != "" {
		load := func() (*tls.Certificate, error) {
			cert, err := tls.LoadX509KeyPair(t.CertFile, t.KeyFile)
			return &cert, err
		}
		if _, err := load(); err != nil {
			return nil, err
		}
		config.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return load() }
	}
	return config, nil
}

// Request is a request that can safely be sent twice.
type Request struct {
	// Method is POST if it is empty.
	Method string
	// Path is added to the one of the server.
	Path string
	// Query is added to the parameters of the server.
	Query       url.Values
	ContentType string
	Body        []byte
	// Headers are added to those of the server, and replace the ones with the
	// same name.
	Headers []document.Header
	// MaxResponse limits the memory used by the response, in bytes.
	MaxResponse int64
	// NoBody reads the response until its end, but does not keep it: its size does not matter.
	NoBody bool
	// Once is for a request that must not be sent twice, even when the connection is cut
	// before the answer.
	Once bool
	// Timeout replaces the one of the settings, if it is not zero.
	Timeout time.Duration
}

// Response is the answer of a server, whatever its status.
type Response struct {
	StatusCode int
	Status     string
	Header     http.Header
	Body       []byte
}

// Error describes an unexpected status, with the beginning of the response.
func (r *Response) Error() error {
	const limit = 300
	text := strings.Join(strings.Fields(strings.ToValidUTF8(string(r.Body[:min(len(r.Body), limit)]), "")), " ")
	if text == "" {
		return fmt.Errorf("HTTP status %s", r.Status)
	}
	return fmt.Errorf("HTTP status %s: %s", r.Status, text)
}

// Post sends a POST request, see Do.
func (c *Client) Post(ctx context.Context, r Request) (*Response, error) {
	r.Method = http.MethodPost
	return c.Do(ctx, r)
}

// Do sends a request. Errors never show secrets.
func (c *Client) Do(ctx context.Context, r Request) (*Response, error) {
	timeout := cmp.Or(r.Timeout, c.config.Timeout)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := c.request(ctx, r)
	if err != nil {
		return nil, err
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, c.explain(ctx, err, timeout)
	}
	defer func() { _ = response.Body.Close() }()
	if r.NoBody {
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			return nil, c.explain(ctx, err, timeout)
		}
		return &Response{StatusCode: response.StatusCode, Status: response.Status, Header: response.Header}, nil
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, r.MaxResponse+1))
	if err != nil {
		return nil, c.explain(ctx, err, timeout)
	}
	if int64(len(body)) > r.MaxResponse {
		return nil, fmt.Errorf("the response is larger than %d MiB", r.MaxResponse>>20)
	}
	return &Response{StatusCode: response.StatusCode, Status: response.Status, Header: response.Header, Body: body}, nil
}

// Stream sends a request whose answer comes little by little, until the server ends it or the
// context is done. The timeout is only for its beginning. The caller closes the body, which is nil if
// the status is not 200: the response then has the beginning of the answer.
func (c *Client) Stream(ctx context.Context, r Request) (io.ReadCloser, *Response, error) {
	timeout := cmp.Or(r.Timeout, c.config.Timeout)
	ctx, cancel := context.WithCancel(ctx)
	request, err := c.request(ctx, r)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	timer := time.AfterFunc(timeout, cancel)
	response, err := c.http.Do(request)
	if late := !timer.Stop(); late || err != nil {
		cancel()
		if err == nil {
			_ = response.Body.Close()
		}
		if late {
			return nil, nil, fmt.Errorf("no response within %s: %w", timeout, context.DeadlineExceeded)
		}
		return nil, nil, c.explain(ctx, err, timeout)
	}
	answer := &Response{StatusCode: response.StatusCode, Status: response.Status, Header: response.Header}
	if response.StatusCode == http.StatusOK {
		return &stream{response.Body, cancel}, answer, nil
	}
	defer cancel()
	defer func() { _ = response.Body.Close() }()
	defer time.AfterFunc(timeout, cancel).Stop()
	answer.Body, _ = io.ReadAll(io.LimitReader(response.Body, r.MaxResponse))
	return nil, answer, nil
}

type stream struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (s *stream) Close() error {
	defer s.cancel()
	return s.ReadCloser.Close()
}

// explain makes a network error clear. It drops the URL, which may hold a token.
func (c *Client) explain(ctx context.Context, err error, timeout time.Duration) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("no response within %s: %w", timeout, context.DeadlineExceeded)
	}
	var urlError *url.Error
	if errors.As(err, &urlError) {
		return urlError.Err
	}
	return err
}

func (c *Client) request(ctx context.Context, r Request) (*http.Request, error) {
	address := new(url.URL)
	*address = *c.config.URL
	if r.Path != "" { // Otherwise the address remains as it was written: its last slash may matter.
		address = address.JoinPath(r.Path)
	}
	if len(r.Query) > 0 {
		query := address.Query()
		maps.Copy(query, r.Query)
		address.RawQuery = query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, r.Method, address.String(), bytes.NewReader(r.Body))
	if err != nil {
		return nil, err
	}
	if r.ContentType != "" {
		request.Header.Set("Content-Type", r.ContentType)
	}
	if r.Once {
		// Otherwise net/http sends a GET again when a connection that it uses again is cut.
		request.Close = true
	} else {
		// Not sent, but tells net/http that the request can be sent again when the
		// server has closed an idle connection.
		request.Header["Idempotency-Key"] = []string{}
	}
	if err := c.authenticate(request); err != nil {
		return nil, err
	}
	for _, headers := range [][]document.Header{c.config.Headers, r.Headers} {
		for _, header := range headers {
			setHeader(request, header.Name, header.Value)
		}
	}
	return request, nil
}

func setHeader(request *http.Request, name, value string) {
	if strings.EqualFold(name, "Host") {
		request.Host = value
		return
	}
	request.Header.Set(name, value)
}

func (c *Client) authenticate(request *http.Request) error {
	switch {
	case c.config.Username != "":
		password, err := secret(c.config.Password, c.config.PasswordFile)
		if err != nil {
			return err
		}
		request.SetBasicAuth(c.config.Username, password)
	case c.config.BearerToken != "" || c.config.BearerTokenFile != "":
		token, err := secret(c.config.BearerToken, c.config.BearerTokenFile)
		if err != nil {
			return err
		}
		request.Header.Set("Authorization", "Bearer "+token)
	}
	return nil
}

func secret(value, file string) (string, error) {
	if file == "" {
		return value, nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}
