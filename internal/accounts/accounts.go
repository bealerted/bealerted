package accounts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/webconfig"
)

// maxBody is far more than a name and a password need, and maxSessions than the browsers of a
// person: beyond it, the oldest session ends.
const (
	maxBody     = 16 << 10
	maxSessions = 50
	maxLogText  = 1000
	maxPagePath = 1000
)

// pagePath is the path of a page, as a browser writes it.
var pagePath = regexp.MustCompile(`^/[A-Za-z0-9._~%!$&'()*+,=:@/-]*$`)

// Identity is who sends a request, and what this person may do.
type Identity struct {
	// Name is empty if the program knows nobody.
	Name   string
	Editor bool
	// Session tells that the person logged in on the page, and can log out.
	Session bool
}

type identityKey struct{}

// With adds an identity to a request.
func With(r *http.Request, who Identity) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), identityKey{}, who))
}

// From returns the identity of a request. Without any, nothing may be changed.
func From(r *http.Request) Identity {
	who, _ := r.Context().Value(identityKey{}).(Identity)
	return who
}

// Accounts knows the users and who is logged in. The sessions are only in memory: they end with
// the program.
type Accounts struct {
	program string
	log     *slog.Logger

	mu        sync.Mutex
	users     map[string]User
	passwords *webconfig.Passwords
	duration  time.Duration
	// sessions are found by the hash of their token.
	sessions map[[sha256.Size]byte]session
	// provider is nil without any.
	provider provider
	// private is what the page keeps for those who log in. It does not change.
	private Private
}

// Private is the part of the page that asks for a login, although its files are open.
type Private struct {
	// Closed tells whether an address is in it. It is nil if there is none.
	Closed func(*http.Request) bool
	// Login is the address that shows the form, from the one of the page.
	Login string
}

type session struct {
	user string
	// hash is the one of the password at the login: a new password ends the session.
	hash           string
	started, until time.Time
	// external tells that the provider knows the person, who had these groups at the login.
	external bool
	groups   []string
}

// New returns the accounts of a program, such as ba-dashboard.
func New(program string, c *Config, log *slog.Logger) (*Accounts, error) {
	a := &Accounts{program: program, log: log, sessions: map[[sha256.Size]byte]session{}}
	return a, a.Update(c)
}

// Update uses a new configuration. The users that remain, with the same password, stay logged in,
// and so do those of the same provider if one of their groups still allows it. If it fails, nothing
// changes.
func (a *Accounts) Update(c *Config) error {
	apply, err := a.Prepare(c)
	if err == nil {
		apply()
	}
	return err
}

// Prepare is an Update that only changes something once the function is called, as something else
// may fail first.
func (a *Accounts) Prepare(c *Config) (apply func(), err error) {
	external, err := newProvider(c)
	if err != nil {
		return nil, err
	}
	return func() { a.use(c, external) }, nil
}

func (a *Accounts) use(c *Config, external provider) {
	users, hashes := map[string]User{}, map[string]string{}
	for _, user := range c.Users {
		users[user.Name], hashes[user.Name] = user, user.PasswordHash
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.provider != nil && (external == nil || !external.same(a.provider)) {
		maps.DeleteFunc(a.sessions, func(_ [sha256.Size]byte, s session) bool { return s.external })
	}
	a.provider = external
	a.users, a.passwords, a.duration = users, webconfig.NewPasswords(hashes), c.SessionDuration
	a.clean()
}

// clean removes the sessions that are over. The lock must be held.
func (a *Accounts) clean() {
	for key, s := range a.sessions {
		if _, ok := a.valid(s); !ok {
			delete(a.sessions, key)
		}
	}
}

// valid tells whether a session is not over, and what its user may do now. The lock must be held.
func (a *Accounts) valid(s session) (editor, ok bool) {
	if !time.Now().Before(s.until) {
		return false, false
	}
	if s.external {
		if a.provider == nil {
			return false, false
		}
		return a.provider.access().role(s.groups)
	}
	user, exists := a.users[s.user]
	return user.Editor, exists && user.PasswordHash == s.hash
}

// Handler asks for a login, except for the files of the page, which are the same for everyone, and
// for what is open. What is private asks for one even among these files. It also answers to the
// logins. It must be called only once.
func (a *Accounts) Handler(next http.Handler, open func(*http.Request) bool, private Private) http.Handler {
	api, page := siteOf(a.program).api, siteOf(a.program).page
	a.private = private
	closed := func(r *http.Request) bool { return private.Closed != nil && private.Closed(r) }
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == api+"login" && r.Method == http.MethodPost:
			a.login(w, r)
			return
		case path == api+"login" && r.Method == http.MethodGet:
			a.options(w, r)
			return
		case path == api+"provider-login" && r.Method == http.MethodGet:
			a.leave(w, r)
			return
		case path == api+oidcCallback && r.Method == http.MethodGet, path == api+samlCallback && r.Method == http.MethodGet:
			a.comeBack(w, r)
			return
		case path == Callback(a.program) && r.Method == http.MethodPost:
			a.receive(w, r)
			return
		case path == api+samlMetadata && r.Method == http.MethodGet:
			a.describe(w)
			return
		case path == api+"logout" && r.Method == http.MethodPost:
			a.logout(w, r)
			return
		case open(r) || !closed(r) && (path == "/" || path == page || strings.HasPrefix(path, page+"/")):
			next.ServeHTTP(w, r)
			return
		}
		who, ok := a.identify(r)
		if !ok {
			if a.external() != nil && closed(r) && r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") {
				// Many of these people have no password. A proxy may add a prefix: only a relative address is right.
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Location", strings.Repeat("../", strings.Count(path, "/")-1)+page[1:]+"/"+private.Login)
				w.WriteHeader(http.StatusSeeOther)
				return
			}
			if !strings.HasPrefix(path, "/api/") {
				// The page has its own form, which a window of the browser would hide.
				w.Header().Set("WWW-Authenticate", `Basic realm="`+a.program+`", charset="UTF-8"`)
			}
			askLogin(w, "log in first")
			return
		}
		next.ServeHTTP(w, With(r, who))
	})
}

// identify accepts a session, or a name and a password in each request, for the programs.
func (a *Accounts) identify(r *http.Request) (Identity, bool) {
	// The session first: a proxy may send its own name and password with each request.
	if who, ok := a.session(r); ok {
		return who, true
	}
	if name, password, ok := r.BasicAuth(); ok {
		user, ok := a.check(r.Context(), name, password)
		return Identity{Name: user.Name, Editor: user.Editor}, ok
	}
	return Identity{}, false
}

func (a *Accounts) session(r *http.Request) (Identity, bool) {
	cookie, err := r.Cookie(a.cookie())
	if err != nil {
		return Identity{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s, exists := a.sessions[sha256.Sum256([]byte(cookie.Value))]
	if !exists {
		return Identity{}, false
	}
	editor, ok := a.valid(s)
	if !ok {
		return Identity{}, false
	}
	return Identity{Name: s.user, Editor: editor, Session: true}, true
}

// check returns the user that has this name and this password.
func (a *Accounts) check(ctx context.Context, name, password string) (User, bool) {
	a.mu.Lock()
	user, passwords := a.users[name], a.passwords
	a.mu.Unlock()
	return user, passwords.Valid(ctx, name, password)
}

func (a *Accounts) cookie() string { return a.program + "-session" }

func (a *Accounts) attemptCookie() string { return a.program + "-login" }

func (a *Accounts) login(w http.ResponseWriter, r *http.Request) {
	var sent struct{ User, Password, Page string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&sent); err != nil {
		reply(w, http.StatusBadRequest, map[string]any{"error": "invalid request"})
		return
	}
	user, ok := a.check(r.Context(), sent.User, sent.Password)
	if !ok {
		// Not the name, which may be a password typed in the wrong field.
		a.log.Warn("login refused", "address", r.RemoteAddr)
		askLogin(w, "wrong name or password")
		return
	}
	a.mu.Lock()
	duration := a.duration
	a.mu.Unlock()
	a.open(w, r, session{user: user.Name, hash: user.PasswordHash}, duration, sent.Page)
	reply(w, http.StatusOK, map[string]any{"user": user.Name})
}

// open starts a session. The page is its address for the browser, which only knows the prefix of a proxy.
func (a *Accounts) open(w http.ResponseWriter, r *http.Request, s session, duration time.Duration, page string) {
	token := make([]byte, 32)
	_, _ = rand.Read(token) // It never fails.
	value := base64.RawURLEncoding.EncodeToString(token)
	s.started = time.Now()
	s.until = s.started.Add(duration)
	a.mu.Lock()
	a.clean()
	a.limit(s)
	a.sessions[sha256.Sum256([]byte(value))] = s
	a.mu.Unlock()
	a.log.Info("logged in", "user", s.user, "provider", s.external, "address", r.RemoteAddr)
	a.setCookie(w, r, a.cookie(), value, int(duration/time.Second))
	// The cookie of the API does not go with the requests of the page. A second one does, and only there.
	if a.private.Closed != nil && len(page) <= maxPagePath && pagePath.MatchString(page) && strings.HasSuffix(page, siteOf(a.program).page+"/") {
		cookie := a.newCookie(r, a.cookie(), value, int(duration/time.Second))
		cookie.Path = page
		http.SetCookie(w, cookie)
	}
}

// options tells the page how to log in, and who already is.
func (a *Accounts) options(w http.ResponseWriter, r *http.Request) {
	who, _ := a.session(r)
	a.mu.Lock()
	answer := map[string]any{"password": len(a.users) > 0, "user": who.Name}
	if a.provider != nil {
		answer["provider"] = a.provider.access().Name
	}
	a.mu.Unlock()
	reply(w, http.StatusOK, answer)
}

func (a *Accounts) external() provider {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.provider
}

// leave sends the browser to the provider.
func (a *Accounts) leave(w http.ResponseWriter, r *http.Request) {
	p, asked := a.external(), r.URL.Query()
	page := asked.Get("page")
	if p == nil || !pages.MatchString(page) {
		reply(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	// The provider sends the browser back to a single name of the program: the cookie must be there.
	if redirect := p.callback(); !strings.EqualFold(r.Host, redirect.Host) && !asked.Has("moved") { // Once: a proxy may change the name.
		asked.Set("moved", "1")
		away(w, r, rootOf(p.callback())+siteOf(a.program).api[1:]+"provider-login?"+asked.Encode())
		return
	}
	t, address, err := p.start(page, asked.Has("other"))
	if err != nil {
		a.log.Error("nobody can log in with the provider", "error", err)
		away(w, r, rootOf(p.callback())+page+"?login=unavailable")
		return
	}
	a.setCookie(w, r, a.attemptCookie(), t.String(), int(loginTime/time.Second))
	away(w, r, address)
}

// comeBack receives the browser from the provider. Whatever happens, it shows the page again.
func (a *Accounts) comeBack(w http.ResponseWriter, r *http.Request) {
	p := a.external()
	if p == nil || !strings.HasSuffix(p.callback().Path, r.URL.Path) {
		reply(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	t := attempt{page: siteOf(a.program).page[1:] + "/"}
	cookie, err := r.Cookie(a.attemptCookie())
	if err == nil {
		if started, ok := parseAttempt(cookie.Value); ok {
			t = started
		} else {
			err = http.ErrNoCookie
		}
	}
	var who *person
	if err != nil {
		err = errors.New("this browser did not start this login, or too long ago")
	} else if reason := r.URL.Query().Get(refusedField); reason == refusedLogin || reason == failedLogin { // See receive.
		a.setCookie(w, r, a.attemptCookie(), "", -1)
		away(w, r, rootOf(p.callback())+t.page+"?login="+reason)
		return
	} else {
		a.setCookie(w, r, a.attemptCookie(), "", -1)
		who, err = p.finish(r.Context(), t, r.URL.Query())
	}
	if err != nil {
		away(w, r, rootOf(p.callback())+t.page+"?login="+a.reason(r, err))
		return
	}
	duration := p.access().SessionDuration
	if left := time.Until(who.until); !who.until.IsZero() && left < duration {
		duration = max(left, time.Second)
	}
	a.open(w, r, session{user: who.name, groups: who.groups, external: true}, duration, rootPath(p.callback())+siteOf(a.program).page[1:]+"/")
	away(w, r, rootOf(p.callback())+t.page)
}

// The reasons that the page knows: see login.js. The log has the details.
const (
	refusedField = "problem"
	refusedLogin = "refused"
	failedLogin  = "failed"
)

func (a *Accounts) reason(r *http.Request, err error) string {
	a.log.Warn("login refused", "provider", true, "address", r.RemoteAddr, "error", oneLine(err))
	if errors.Is(err, errRefused) {
		return refusedLogin
	}
	return failedLogin
}

// Callback is the address that a page of another site may send a form to: the one of a SAML provider.
func Callback(program string) string { return siteOf(program).api + samlCallback }

// receive gets the form that a provider makes the browser send.
func (a *Accounts) receive(w http.ResponseWriter, r *http.Request) {
	p := a.external()
	from, ok := p.(receiver)
	if !ok {
		reply(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	next, err := from.receive(w, r)
	if err != nil {
		// Only the cookie, which the browser did not send here, knows the page to show again.
		next = p.callback().String() + "?" + refusedField + "=" + a.reason(r, err)
	}
	away(w, r, next)
}

func (a *Accounts) describe(w http.ResponseWriter) {
	if from, ok := a.external().(receiver); ok {
		from.describe(w)
		return
	}
	reply(w, http.StatusNotFound, map[string]any{"error": "not found"})
}

func away(w http.ResponseWriter, r *http.Request, address string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, address, http.StatusSeeOther)
}

// limit ends the oldest session of the user of a new one, if there are too many. The lock must be
// held.
func (a *Accounts) limit(next session) {
	n := 0
	var oldest [sha256.Size]byte
	var started time.Time
	for key, s := range a.sessions {
		if s.user != next.user || s.external != next.external {
			continue
		}
		if n++; n == 1 || s.started.Before(started) {
			oldest, started = key, s.started
		}
	}
	if n >= maxSessions {
		delete(a.sessions, oldest)
	}
}

func (a *Accounts) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(a.cookie()); err == nil {
		a.mu.Lock()
		delete(a.sessions, sha256.Sum256([]byte(cookie.Value)))
		a.mu.Unlock()
	}
	a.setCookie(w, r, a.cookie(), "", -1)
	reply(w, http.StatusOK, map[string]any{})
}

// setCookie gives no path, as a proxy may add a prefix: the browser takes the directory of the
// request, so the one of the API.
func (a *Accounts) setCookie(w http.ResponseWriter, r *http.Request, name, value string, age int) {
	http.SetCookie(w, a.newCookie(r, name, value, age))
}

func (a *Accounts) newCookie(r *http.Request, name, value string, age int) *http.Cookie {
	return &http.Cookie{
		Name: name, Value: value, MaxAge: age, HttpOnly: true, SameSite: http.SameSiteLaxMode,
		// A client that lies about the proxy only makes its own cookie stricter.
		Secure: r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
	}
}

// oneLine is the text of an error for the log. A part of it may come from the browser.
func oneLine(err error) string {
	text := strings.ReplaceAll(strings.ReplaceAll(err.Error(), "\r", ""), "\n", "; ")
	if len(text) > maxLogText {
		text = strings.ToValidUTF8(text[:maxLogText], "") + "..."
	}
	return text
}

// askLogin tells the page to ask for a login.
func askLogin(w http.ResponseWriter, message string) {
	reply(w, http.StatusUnauthorized, map[string]any{"error": message, "login": true})
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) // The client may be gone.
}
