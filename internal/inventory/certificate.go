package inventory

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/watch"
)

// defaultWarnBefore is when a certificate expires soon, unless a quarter of its life is shorter:
// a certificate of six days would otherwise always do. The usual programs renew sooner than both.
const defaultWarnBefore = 14 * 24 * time.Hour

// Endpoint is an address with a certificate.
type Endpoint struct {
	// Address is a host and a port.
	Address string
	Timeout time.Duration
	TLS     httpclient.TLS
}

// States of a certificate.
const (
	Valid    = "valid"
	Expiring = "expiring"
	Expired  = "expired"
)

// Certificate is the one of an address.
type Certificate struct {
	Address string `json:"address"`
	// State is valid, expiring, expired or unknown. It only tells about the end.
	State string `json:"state"`
	// ExpiresAt is the end of the last certificate that was read. It is zero if there is none.
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
	Issuer    string    `json:"issuer,omitempty"`
	// Problem tells why ba-inventory would not trust it, besides its end: another name, or an
	// unknown authority.
	Problem string `json:"problem,omitempty"`
	Check   Check  `json:"check"`
}

// endpoint is an address, with what was read.
type endpoint struct {
	Endpoint
	leaf    *x509.Certificate
	problem string
	read    Check
}

// errSeen ends a connection once its certificate is known, before any request.
var errSeen = errors.New("the certificate is read")

// certificateReader connects to an address, through the proxy of the environment if there is one.
type certificateReader struct {
	endpoint Endpoint
	config   *tls.Config
}

func newCertificateReader(e Endpoint) (*certificateReader, error) {
	config, err := e.TLS.Load()
	return &certificateReader{endpoint: e, config: config}, err
}

// get returns the certificate, even if it is not valid, and what is wrong with it besides its end.
func (r *certificateReader) get(ctx context.Context) (leaf *x509.Certificate, problem string, err error) {
	ctx, cancel := context.WithTimeout(ctx, r.endpoint.Timeout)
	defer cancel()
	var seen []*x509.Certificate
	config := r.config.Clone()
	config.VerifyConnection = func(state tls.ConnectionState) error {
		seen = state.PeerCertificates
		return errSeen
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig, transport.DisableKeepAlives = config, true
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, (&url.URL{Scheme: "https", Host: r.endpoint.Address}).String(), nil)
	if err != nil {
		return nil, "", errors.New("invalid address")
	}
	response, err := transport.RoundTrip(request)
	if err == nil { // It cannot happen: the connection always ends before.
		_ = response.Body.Close()
		return nil, "", errors.New("no certificate")
	}
	var refused *tls.CertificateVerificationError
	switch {
	case errors.Is(err, errSeen) && len(seen) > 0:
		return seen[0], "", nil
	case errors.As(err, &refused) && len(refused.UnverifiedCertificates) > 0:
		leaf = refused.UnverifiedCertificates[0]
		if time.Now().After(leaf.NotAfter) { // The end is told in another way.
			return leaf, "", nil
		}
		return leaf, watch.OneLine(refused.Err.Error()), nil
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, "", fmt.Errorf("no response within %s", r.endpoint.Timeout)
	}
	return nil, "", err
}

// status tells what is known. After a failure, a certificate is never told as valid.
func (e *endpoint) status(before time.Duration, now time.Time) Certificate {
	one := Certificate{Address: e.Address, State: Unknown, Check: e.read}
	if e.leaf == nil {
		return one
	}
	one.ExpiresAt, one.Problem = e.leaf.NotAfter.UTC(), e.problem
	one.Issuer = cmp.Or(e.leaf.Issuer.CommonName, strings.Join(e.leaf.Issuer.Organization, ", "))
	if before == 0 {
		before = min(defaultWarnBefore, e.leaf.NotAfter.Sub(e.leaf.NotBefore)/4)
	}
	switch {
	case now.After(e.leaf.NotAfter):
		one.State = Expired
	case now.Add(before).After(e.leaf.NotAfter):
		one.State = Expiring
	case e.read.Error == "":
		one.State = Valid
	}
	return one
}

// ending returns the certificates that are expired or expire soon, the first one first.
func (s *Status) ending() []Certificate {
	var all []Certificate
	for _, one := range s.Certificates {
		if one.State == Expired || one.State == Expiring {
			all = append(all, one)
		}
	}
	slices.SortStableFunc(all, func(a, b Certificate) int { return a.ExpiresAt.Compare(b.ExpiresAt) })
	return all
}

// certificateAlert returns the alert about the certificates of a service, or nil if there is none.
func (s *Status) certificateAlert(service *Service, common map[string]string) (one *watch.Notice, known bool) {
	level, ending := service.Levels[certificate], s.ending()
	if len(ending) == 0 || level == "" {
		return nil, level == "" || !slices.ContainsFunc(s.Certificates, func(c Certificate) bool { return c.State == Unknown })
	}
	first := ending[0]
	verb := "expires"
	if first.State == Expired {
		verb = "expired"
	}
	text := "The exact time is " + first.ExpiresAt.Format("2006-01-02 15:04 MST") + "."
	if first.Issuer != "" {
		text += " Issued by " + first.Issuer + "."
	}
	var others []string
	for _, other := range ending[1:] {
		others = append(others, other.Address)
	}
	if len(others) > 0 {
		text += " Also " + some(others) + "."
	}
	return &watch.Notice{Labels: labels("ServiceCertificateExpiring", level, service, common), Link: service.Link, Annotations: map[string]string{
		"summary": fmt.Sprintf("%s: the certificate of %s %s on %s", s.Title, first.Address, verb, first.ExpiresAt.Format(time.DateOnly)), "description": text,
	}}, true
}

// hostPort reads an address such as ldap.example.com:636 or https://example.com.
func hostPort(text string) (string, bool) {
	if !strings.Contains(text, "://") {
		text = "https://" + text
		if u, err := url.Parse(text); err != nil || u.Port() == "" {
			return "", false
		}
	}
	u, err := url.Parse(text)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	return address(u), true
}

func address(u *url.URL) string {
	return net.JoinHostPort(strings.ToLower(u.Hostname()), cmp.Or(u.Port(), "443"))
}

// endpoints returns the addresses to check: those of the configuration, or else those of the
// service that use HTTPS. The address of the version keeps its own TLS settings.
func (s *Service) endpoints(chosen []string) []Endpoint {
	version := Endpoint{}
	if c := s.Running.Connection; c.URL != nil && c.URL.Scheme == "https" {
		version = Endpoint{Address: address(c.URL), Timeout: c.Timeout, TLS: c.TLS}
	}
	if chosen == nil {
		if u, err := url.Parse(s.Link); err == nil && u.Scheme == "https" {
			chosen = append(chosen, address(u))
		}
		if version.Address != "" {
			chosen = append(chosen, version.Address)
		}
	}
	var all []Endpoint
	for _, one := range chosen {
		switch {
		case slices.ContainsFunc(all, func(e Endpoint) bool { return e.Address == one }):
		case one == version.Address:
			all = append(all, version)
		default:
			all = append(all, Endpoint{Address: one, Timeout: defaultTimeout})
		}
	}
	return all
}
