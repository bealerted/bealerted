package accounts

import "net/http"

// site is where a program has its page and its API.
type site struct {
	// api is the start of the addresses of the logins, and so of all those that get the cookies:
	// see setCookie.
	api string
	// page is the address of the page, without its final slash.
	page string
}

func siteOf(program string) site {
	if program == "bealerted" {
		// Its page uses the APIs of Prometheus and of Alertmanager too.
		return site{"/api/", "/ba-ui"}
	}
	return site{"/api/" + program + "/v1/", "/" + program}
}

// Session is what a page shows of the person who opened it.
type Session struct {
	// Accounts tells that the person logged in on the page, and can log out.
	Accounts bool   `json:"accounts"`
	CanEdit  bool   `json:"canEdit"`
	User     string `json:"user"`
}

// SessionOf describes who sends a request.
func SessionOf(r *http.Request) Session {
	who := From(r)
	return Session{Accounts: who.Session, CanEdit: who.Editor, User: who.Name}
}

// EditorsOnly refuses what may change something to those who can only read. It must be inside
// Handler.
func EditorsOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !From(r).Editor {
			reply(w, http.StatusForbidden, map[string]any{"error": "your account can only read"})
			return
		}
		next.ServeHTTP(w, r)
	})
}
