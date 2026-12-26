// Package web is what the programs with an HTTP server have in common: their addresses, their
// protection, and the files of their interface.
package web

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/webconfig"
)

// Serve answers on the listeners in the background, until the context is done. The group tells
// when it has stopped. The protection may be nil, and accounts is how many users the handler has
// itself. External tells that another server knows more of them.
func Serve(ctx context.Context, wg *sync.WaitGroup, handler http.Handler, protection *webconfig.Web, accounts int, external bool, log *slog.Logger, listeners ...net.Listener) {
	if len(listeners) == 0 {
		return
	}
	server := &http.Server{
		Handler:           handler,
		TLSConfig:         protection.TLSConfig(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	serve := server.Serve
	if server.TLSConfig != nil {
		serve = func(l net.Listener) error { return server.ServeTLS(l, "", "") }
	}
	for _, listener := range listeners {
		wg.Go(func() {
			if err := serve(listener); !errors.Is(err, http.ErrServerClosed) {
				log.Error("the HTTP server stopped", "address", listener.Addr().String(), "error", err)
			}
		})
		logListening(listener.Addr(), protection, accounts, external, log)
	}
	wg.Go(func() {
		<-ctx.Done()
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(stopCtx)
	})
}

// logListening warns if anyone on the network can use the API or read the passwords.
func logListening(address net.Addr, protection *webconfig.Web, accounts int, external bool, log *slog.Logger) {
	users := protection.Users() + accounts
	log.Info("listening", "address", address.String(), "https", protection.TLS(), "users", users)
	tcp, ok := address.(*net.TCPAddr)
	switch {
	case !ok || tcp.IP.IsLoopback():
	case users == 0 && !external && !protection.ClientCertificates():
		log.Warn("anyone who can connect to this address can use the API: set basic_auth_users in the section web of the configuration, or limit who can connect")
	case !protection.TLS():
		log.Warn("the passwords are sent in clear: set tls_server_config in the section web of the configuration, or only accept connections from a proxy that uses HTTPS")
	}
}

// KnownHost tells whether a request may use this host. Without any allowed one, all of them are
// accepted. The other addresses, which may be nil, are those of the program itself. A page of
// another site can make a browser use its own name for the address of the program.
func KnownHost(address string, allowed []string, others ...*url.URL) bool {
	if len(allowed) == 0 {
		return true
	}
	// The name is not used to connect: only its text matters.
	host := (&url.URL{Host: address}).Hostname()
	if net.ParseIP(host) != nil {
		return true // A page only has the name of its own site.
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == "localhost" || slices.Contains(allowed, host) ||
		slices.ContainsFunc(others, func(u *url.URL) bool { return u != nil && strings.EqualFold(u.Hostname(), host) })
}

// RefuseHost answers to a request whose host is not known.
func RefuseHost(w http.ResponseWriter) {
	http.Error(w, "this host name is not in allowed_hosts, in the section web of the configuration", http.StatusForbidden)
}
