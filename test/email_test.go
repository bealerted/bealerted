package test

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"encoding/pem"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http/httptest"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// mailServer is a small SMTP server.
type mailServer struct {
	t       *testing.T
	address string
	tls     *tls.Config
	// caFile has the certificate of the server.
	caFile string
	// extensions are announced after EHLO.
	extensions []string
	// answers replace the ones of some commands, once if they end with "once".
	answers map[string]string
	// silent makes the server not answer to DATA.
	silent bool
	// cut makes the server close the connection once it has a message, without any answer.
	cut bool
	// slow, if any, is what the server waits for before it answers to a message.
	slow chan struct{}

	mu            sync.Mutex
	commands      []string
	messages      []string
	firstReceived time.Time
}

func newMailServer(t *testing.T, implicitTLS bool, extensions ...string) *mailServer {
	t.Helper()
	https := httptest.NewUnstartedServer(nil)
	https.StartTLS() // Only for its certificate, valid for example.com and 127.0.0.1.
	t.Cleanup(https.Close)
	s := &mailServer{t: t, tls: &tls.Config{Certificates: https.TLS.Certificates, MinVersion: tls.VersionTLS12}, extensions: extensions, answers: map[string]string{}}
	s.caFile = filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(s.caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: https.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.address = listener.Addr().String()
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			if implicitTLS {
				conn = tls.Server(conn, s.tls)
			}
			wg.Go(func() { s.serve(conn) })
		}
	})
	t.Cleanup(func() { _ = listener.Close(); wg.Wait() })
	return s
}

func (s *mailServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	say := func(text string) { _, _ = io.WriteString(conn, text+"\r\n") }
	read := func() string {
		line, err := reader.ReadString('\n')
		if err != nil {
			return "END"
		}
		return strings.TrimRight(line, "\r\n")
	}
	extensions := s.extensions
	say("220 ready")
	for {
		line := read()
		verb, _, _ := strings.Cut(line, " ")
		s.mu.Lock()
		s.commands = append(s.commands, line)
		special := s.answers[verb]
		if rest, once := strings.CutSuffix(special, " once"); once {
			special = rest
			delete(s.answers, verb)
		}
		s.mu.Unlock()
		if special != "" {
			say(special)
			continue
		}
		switch verb {
		case "END":
			return
		case "EHLO":
			say("250-hello")
			for _, extension := range extensions {
				say("250-" + extension)
			}
			say("250 OK")
		case "STARTTLS":
			say("220 go")
			conn = tls.Server(conn, s.tls)
			reader = bufio.NewReader(conn)
			extensions = []string{"AUTH LOGIN PLAIN"}
		case "AUTH":
			if strings.HasPrefix(line, "AUTH LOGIN") {
				for _, question := range []string{"Username:", "Password:"} {
					say("334 " + base64.StdEncoding.EncodeToString([]byte(question)))
					text, _ := base64.StdEncoding.DecodeString(read())
					s.mu.Lock()
					s.commands = append(s.commands, "= "+string(text))
					s.mu.Unlock()
				}
			}
			if strings.HasPrefix(line, "AUTH CRAM") {
				say("334 " + base64.StdEncoding.EncodeToString([]byte("<1@a>")))
				read()
			}
			say("235 OK")
		case "DATA":
			if s.silent {
				continue
			}
			say("354 go")
			var message strings.Builder
			for text := read(); text != "." && text != "END"; text = read() {
				message.WriteString(strings.TrimPrefix(text, ".") + "\r\n")
			}
			s.mu.Lock()
			if len(s.messages) == 0 {
				s.firstReceived = time.Now()
			}
			s.messages = append(s.messages, message.String())
			cut := s.cut
			s.mu.Unlock()
			if s.slow != nil {
				<-s.slow
			}
			if cut {
				return
			}
			say("250 OK")
		case "QUIT":
			say("221 bye")
			return
		default:
			say("250 OK")
		}
	}
}

func (s *mailServer) all() (string, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.commands, "\n"), s.messages
}

// readMail returns the headers of a message, and its texts by type.
func readMail(t *testing.T, text string) (mail.Header, map[string]string) {
	t.Helper()
	message, err := mail.ReadMessage(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	kind, params, err := mime.ParseMediaType(message.Header.Get("Content-Type"))
	if err != nil || kind != "multipart/alternative" {
		t.Fatalf("%s, %v", kind, err)
	}
	parts := map[string]string{}
	reader := multipart.NewReader(message.Body, params["boundary"])
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			return message.Header, parts
		}
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(quotedprintable.NewReader(part))
		if err != nil {
			t.Fatal(err)
		}
		parts[part.Header.Get("Content-Type")] = string(content)
	}
}

func TestEmail(t *testing.T) {
	s := newMailServer(t, false, "STARTTLS")
	n := newChatNotifier(t, `email_configs:
  - to: 'Équipe <a@example.com>, b@example.com'
    from: bealerted@example.com
    smarthost: `+s.address+`
    hello: me
    auth_username: user
    auth_password: secret
    tls_config: {ca_file: `+s.caFile+`, server_name: example.com}
    html: '<p>{{ .CommonAnnotations.summary }}</p>'
    text: "{{ .CommonAnnotations.summary }}\n.\nend"
    headers: {subject: "é {{ .GroupLabels.team }}\nBcc: x@example.com", X-Status: '{{ .Status }}'}
    threading: {enabled: true, thread_by_date: none}`)
	if err := n.send(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	commands, messages := s.all()
	want := "EHLO me\nSTARTTLS\nEHLO me\nAUTH LOGIN\n= user\n= secret\nMAIL FROM:<bealerted@example.com>\nRCPT TO:<a@example.com>\nRCPT TO:<b@example.com>\nDATA\nQUIT"
	if commands != want {
		t.Errorf("commands:\n%s\nwant:\n%s", commands, want)
	}
	header, parts := readMail(t, messages[0])
	subject, err := (&mime.WordDecoder{}).DecodeHeader(header.Get("Subject"))
	if err != nil || subject != "é db\nBcc: x@example.com" || header.Get("Bcc") != "" {
		t.Errorf("subject = %q, %v, header = %v", subject, err, header)
	}
	to, err := header.AddressList("To")
	if err != nil || len(to) != 2 || to[0].Name != "Équipe" || to[0].Address != "a@example.com" {
		t.Errorf("to = %v, %v", to, err)
	}
	if header.Get("From") != "bealerted@example.com" || header.Get("X-Status") != "firing" || header.Get("Message-Id") == "" {
		t.Errorf("header = %v", header)
	}
	if date, err := header.Date(); err != nil || time.Since(date) > time.Minute {
		t.Errorf("date = %s, %v", date, err)
	}
	if thread := header.Get("References"); !strings.HasPrefix(thread, "<alert-") || !strings.HasSuffix(thread, "-@alertmanager>") || header.Get("In-Reply-To") != thread {
		t.Errorf("thread = %q", thread)
	}
	if len(parts) != 2 || parts["text/html; charset=UTF-8"] != "<p>a &lt;b&gt; &amp; é</p>" || strings.ReplaceAll(parts["text/plain; charset=UTF-8"], "\r\n", "\n") != "a <b> & é\n.\nend" {
		t.Errorf("parts = %q", parts)
	}
}

func TestEmailConnections(t *testing.T) {
	for name, tt := range map[string]struct {
		implicitTLS bool
		extensions  string
		settings    string
		answers     map[string]string
		silent      bool
		commands    string
		err         string
		// attempts is the exact number if it is 1, otherwise the minimum.
		attempts uint64
	}{
		"default texts":   {settings: "require_tls: false", commands: "EHLO localhost\nMAIL FROM"},
		"implicit TLS":    {implicitTLS: true, extensions: "AUTH PLAIN", settings: "force_implicit_tls: true, auth_username: u, auth_password: secret, tls_config: {ca_file: CA}", commands: "EHLO localhost\nAUTH PLAIN AHUAc2VjcmV0\nMAIL FROM"},
		"CRAM-MD5":        {extensions: "AUTH PLAIN CRAM-MD5", settings: "require_tls: false, auth_username: u, auth_secret: secret", commands: "AUTH CRAM-MD5"},
		"no STARTTLS":     {settings: "hello: a", err: "does not support STARTTLS", attempts: 1},
		"unknown CA":      {extensions: "STARTTLS", settings: "hello: a", err: "STARTTLS failed", attempts: 2},
		"no password":     {extensions: "AUTH PLAIN", settings: "require_tls: false, auth_username: u", err: "no usable authentication, the server has: PLAIN", attempts: 1},
		"wrong password":  {extensions: "AUTH LOGIN", settings: "require_tls: false, auth_username: u, auth_password: secret", answers: map[string]string{"AUTH": "535 no"}, err: "authentication failed: 535 \"no\"", attempts: 1},
		"bad recipient":   {settings: "require_tls: false", answers: map[string]string{"RCPT": "550 unknown"}, err: "recipient a@example.com refused: 550 \"unknown\"", attempts: 1},
		"try again later": {settings: "require_tls: false", answers: map[string]string{"RCPT": "451 later once"}, commands: "RCPT TO:<a@example.com>\nEND\nEHLO localhost"},
		"no answer":       {settings: "require_tls: false", silent: true, err: "message refused", attempts: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var extensions []string
			if tt.extensions != "" {
				extensions = []string{tt.extensions}
			}
			s := newMailServer(t, tt.implicitTLS, extensions...)
			s.silent = tt.silent
			if tt.answers != nil {
				s.answers = tt.answers
			}
			n := newChatNotifier(t, "email_configs: [{to: a@example.com, from: b@example.com, smarthost: '"+s.address+"', "+strings.ReplaceAll(tt.settings, "CA", s.caFile)+"}]")
			timeout := 1200 * time.Millisecond
			if tt.attempts > 1 {
				timeout = 3 * time.Second // Enough for a new attempt on a slow machine.
			}
			err := n.send(timeout)
			commands, messages := s.all()
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) || strings.Contains(strings.ReplaceAll(err.Error()+n.logs.String(), "auth_secret", ""), "secret") {
					t.Errorf("error = %v, want %q", err, tt.err)
				}
				if got := n.set.Status()[0].FailedRequests; got < tt.attempts || tt.attempts == 1 && got > 1 {
					t.Errorf("%d attempts, want %d", got, tt.attempts)
				}
				return
			}
			if err != nil || len(messages) != 1 || !strings.Contains(commands, tt.commands) {
				t.Fatalf("error = %v, %d messages, commands:\n%s", err, len(messages), commands)
			}
			header, parts := readMail(t, messages[0])
			if header.Get("Subject") != "[FIRING:1] db " && header.Get("Subject") != "[FIRING:1] db" || !strings.Contains(parts["text/html; charset=UTF-8"], "http://bealerted") {
				t.Errorf("header = %v, parts = %.300q", header, parts)
			}
		})
	}
	for settings, want := range map[string]string{
		"to: '{{ .Status }}', from: a@example.com":                              "invalid addresses in to",
		"to: a@example.com, from: 'a@example.com, b@example.com'":               "from must be one valid address",
		"to: a@example.com, from: '{{ index .Alerts 9 }}'":                      "invalid template",
		"to: a@example.com, from: a@example.com, text: '{{ index .Alerts 9 }}'": "invalid template",
	} {
		n := newChatNotifier(t, "email_configs: [{smarthost: '127.0.0.1:1', "+settings+"}]")
		if err := n.send(time.Second); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v", settings, err)
		}
	}
}
