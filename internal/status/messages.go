package status

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/mailer"
	"github.com/bealerted/bealerted/internal/webpush"
)

const (
	defaultMax = 1000
	limitMax   = 10000
	// pushLife is how long a push service waits for a browser that is closed.
	pushLife = 24 * time.Hour
)

// Subscriptions tell the customers who asked for it that a product works again.
type Subscriptions struct {
	// URL is the public address of the page at the root. The others have their own.
	URL string
	// Email is nil without emails.
	Email *Email
	// Browser offers the notifications of the browser.
	Browser bool
	// Max limits who can wait for a product.
	Max int
}

// Email is the server that sends the emails.
type Email struct {
	Server mailer.Server
	From   *mail.Address
	// tls is for the check.
	tls httpclient.TLS
}

func parseSubscriptions(p *document.Parser, directory string, n *yaml.Node) *Subscriptions {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	c := &Subscriptions{Max: defaultMax}
	var email *yaml.Node
	found := p.Fields(n, "subscriptions", map[string]any{"url": &c.URL, "email": &email, "browser": &c.Browser, "max": &c.Max})
	if document.Resolve(n).Kind != yaml.MappingNode {
		return c
	}
	if found["url"] != nil { // It may be missing: see checkAddresses.
		c.checkBrowser(p, found["url"], httpclient.ParseAddress(p, n, found, "url", c.URL))
	}
	if c.Max < 1 || c.Max > limitMax {
		p.Errorf(found["max"], "max must be from 1 to %d", limitMax)
	}
	c.Email = parseEmail(p, directory, email)
	if c.Email == nil && !c.Browser {
		p.Errorf(n, "email or browser is required: without them, nobody can be told")
	}
	return c
}

// checkBrowser refuses the address of a page where the notifications would not work.
func (c *Subscriptions) checkBrowser(p *document.Parser, n *yaml.Node, u *url.URL) {
	if u != nil && c.Browser && u.Scheme != "https" && !local(u) {
		p.Errorf(n, "browser needs a page with https: browsers refuse the notifications of the others")
	}
}

// local tells whether browsers trust an address without https.
func local(u *url.URL) bool {
	host := u.Hostname()
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

func parseEmail(p *document.Parser, directory string, n *yaml.Node) *Email {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	c := &Email{}
	var (
		from, password, passwordFile string
		certificates                 *yaml.Node
	)
	c.Server.StartTLS = true
	found := p.Fields(n, "email", map[string]any{
		"smarthost": &c.Server.Address, "hello": &c.Server.Hello, "from": &from, "username": &c.Server.Username, "password": &password,
		"password_file": &passwordFile, "require_tls": &c.Server.StartTLS, "tls": &certificates,
	})
	if document.Resolve(n).Kind != yaml.MappingNode {
		return c
	}
	if p.Required(n, found, "smarthost", c.Server.Address) {
		host, port, err := net.SplitHostPort(c.Server.Address)
		if err != nil || host == "" || port == "" {
			p.Errorf(found["smarthost"], "invalid smarthost, want host:port")
		}
		c.Server.ImplicitTLS = port == "465"
	}
	c.Server.Hello = cmp.Or(c.Server.Hello, "localhost")
	if p.Required(n, found, "from", from) {
		address, err := mail.ParseAddress(from)
		if err != nil {
			p.Errorf(found["from"], "invalid from, want status@example.com or Example <status@example.com>")
		}
		c.From = address
	}
	p.Exclusive(found, "password", "password_file")
	if (c.Server.Username == "") != (password == "" && passwordFile == "") {
		p.Errorf(n, "username needs password or password_file, and the opposite")
	}
	c.tls = httpclient.ParseTLS(p, certificates)
	for _, file := range []*string{&passwordFile, &c.tls.CAFile, &c.tls.CertFile, &c.tls.KeyFile} {
		if *file != "" && !filepath.IsAbs(*file) {
			*file = filepath.Join(directory, *file)
		}
	}
	c.Server.TLS = func() (*tls.Config, error) { return c.tls.Load() }
	c.Server.Password = func() (string, error) {
		if passwordFile == "" {
			return password, nil
		}
		content, err := os.ReadFile(passwordFile)
		return strings.TrimSpace(string(content)), err
	}
	return c
}

// check finds the files that cannot be read.
func (c *Subscriptions) check() error {
	if c == nil || c.Email == nil {
		return nil
	}
	_, err := c.Email.Server.TLS()
	_, other := c.Email.Server.Password()
	if err = errors.Join(err, other); err != nil {
		return fmt.Errorf("subscriptions: %w", err)
	}
	return nil
}

// offers tells whether the configuration has what the subscriber needs.
func (c *Subscriptions) offers(one subscriber) bool {
	return c != nil && (one.Push == nil || c.Browser) && (one.Email == "" || c.Email != nil)
}

// canTell tells whether the subscriber may still be told one day.
func (c *Config) canTell(one subscriber) bool {
	page, _ := c.awaited(one.Product)
	return page != nil && c.Subscriptions.offers(one)
}

// channel is what may not work for all those who use it.
func (s subscriber) channel() string {
	if s.Push == nil {
		return "email"
	}
	u, _ := url.Parse(s.Push.Endpoint) // It was checked.
	return u.Host
}

func (c *Subscriptions) send(ctx context.Context, all *Config, page *Page, p *Product, one subscriber, key webpush.Key, log *slog.Logger) error {
	title, address := strings.ReplaceAll(page.Texts.WorksAgain, productMark, p.Title), all.address(page)
	if one.Push != nil {
		content, err := json.Marshal(map[string]string{"title": title, "body": page.Title, "url": address})
		if err != nil {
			return err
		}
		return key.Send(ctx, *one.Push, address, content, pushLife)
	}
	to := &mail.Address{Address: one.Email}
	err := c.Email.Server.Send(ctx, c.Email.From.Address, []*mail.Address{to}, c.Email.write(to, title, title+"\n"+address+"\n\n"+page.Texts.Message+"\n"), log)
	if err != nil && !errors.As(err, new(*mailer.Error)) && !errors.As(err, new(*textproto.Error)) { // The latter is a refusal.
		return &unanswered{err}
	}
	return err
}

func (c *Email) write(to *mail.Address, subject, text string) []byte {
	var b bytes.Buffer
	_, domain, _ := strings.Cut(c.From.Address, "@")
	for _, header := range [][2]string{
		{"From", c.From.String()},
		{"To", to.String()},
		{"Subject", mailer.Header("Subject", subject)},
		{"Date", time.Now().Format(time.RFC1123Z)},
		{"Message-Id", "<" + rand.Text() + "@" + domain + ">"},
		{"Auto-Submitted", "auto-generated"}, // No answer of the people who are away.
		{"MIME-Version", "1.0"},
		{"Content-Type", "text/plain; charset=UTF-8"},
		{"Content-Transfer-Encoding", "quoted-printable"},
	} {
		_, _ = fmt.Fprintf(&b, "%s: %s\r\n", header[0], header[1])
	}
	b.WriteString("\r\n")
	encoder := quotedprintable.NewWriter(&b)
	_, _ = encoder.Write([]byte(text)) // A buffer never fails.
	_ = encoder.Close()
	return b.Bytes()
}

// uncertain tells that an email may have arrived: the server had all of it, but its answer is lost.
// It is not sent again, as nobody wants the same one for a day. A browser replaces a notification
// with the same one, so this is only for the emails.
func uncertain(err error) bool {
	var lost *unanswered
	return errors.As(err, &lost)
}

// unanswered is the error of an email that may have arrived.
type unanswered struct{ error }

func (u *unanswered) Unwrap() error { return u.error }

// final tells that no other attempt can work.
func final(err error) bool {
	var (
		failed  *mailer.Error
		refused *textproto.Error
	)
	// 5.1 is for a wrong address. The other codes may come from the settings of the server.
	return errors.Is(err, webpush.ErrGone) ||
		errors.As(err, &failed) && failed.Recipient && errors.As(err, &refused) && refused.Code >= 500 && strings.HasPrefix(refused.Msg, "5.1.")
}

// broken tells that the error is not about one subscriber: the next message would fail too.
func broken(err error) bool {
	var failed *mailer.Error
	return errors.As(err, &failed) && !failed.Recipient || errors.As(err, new(*webpush.Unreachable))
}

var anyAddress = regexp.MustCompile(`[^\s<>"]+@[^\s<>"]+`)

// hide removes the addresses of the customers from an error, for the log.
func hide(err error) string { return anyAddress.ReplaceAllString(err.Error(), "(address)") }
