package main

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// The sign-in page's front (spec v16, "The page's TLS"; the sign-in
// contract, section 2). Google requires HTTPS for the single sign-on
// profile's sign-in page, https://localhost:8443/bot_sso/google_meet_sign_in,
// and Attendee's web app serves it over plain HTTP on 127.0.0.1:8000. With
// GHOST_WISPR_SIGNIN_FRONT=1 the bridge serves that address over TLS with
// its localhost certificate, bound to the instance's loopback alone, so only
// the bot's own Chrome reaches it.
const (
	signinFrontAddr = "127.0.0.1:8443"
	// signinFrontPrefix is where Attendee mounts its sign-in pages
	// (attendee/urls.py:64, bots/bot_sso_urls.py at v1.100.6): the cookie
	// page, the sign-in page and the sign-out page.
	signinFrontPrefix = "/bot_sso/"
)

// signinFront forwards each request whose path is under /bot_sso/ to
// Attendee's web app at upstream, with its query, its cookies and the Host
// the bot's Chrome named, and gives back the web app's answer, its cookies
// too. Attendee's sign-in views read only the request's query and its
// google_meet_sign_in_session_id cookie (bots/bot_sso_views.py,
// GoogleMeetSetCookieView and GoogleMeetSignInView), and Django checks the
// Host against ALLOWED_HOSTS without its port (Django 5.2, which Attendee
// pins, django/http/request.py, HttpRequest.get_host), so localhost:8443
// passes the pools' "localhost,127.0.0.1". Every other path gets 404, and so
// does a path under /bot_sso/ that is not already clean, such as
// /bot_sso/../admin/, which would leave it. Each line names the page and the
// answer's status alone: a query holds the SAML request and a cookie the
// sign-in session.
func signinFront(upstream *url.URL, log *slog.Logger) http.Handler {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(upstream)
			r.Out.Host = r.In.Host
			r.SetXForwarded()
		},
		ModifyResponse: func(resp *http.Response) error {
			log.Info("SIGNIN-FRONT page=" + signinPage(resp.Request.URL.Path) + " status=" + strconv.Itoa(resp.StatusCode))
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Warn("SIGNIN-FRONT-FAILED page="+signinPage(r.URL.Path), "error", errorClass(err))
			w.WriteHeader(http.StatusBadGateway)
		},
		ErrorLog: serverErrorLog(log, "signin_front"),
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if !strings.HasPrefix(p, signinFrontPrefix) || path.Clean(p) != p || r.URL.RawPath != "" {
			log.Warn("SIGNIN-FRONT-REFUSED")
			http.NotFound(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

// signinPage names the page of a forwarded path for a log line: its name
// under /bot_sso/ when that is an id, else "invalid".
func signinPage(p string) string {
	return logID(strings.TrimPrefix(p, signinFrontPrefix))
}

// serveSigninFront serves the front over TLS with cert, the bridge's
// localhost certificate, on ln until ctx ends.
func serveSigninFront(ctx context.Context, ln net.Listener, cert *tls.Certificate, upstream *url.URL, log *slog.Logger) error {
	srv := newServer(ctx, "signin_front", signinFront(upstream, log), log)
	srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*cert}}
	return serveUntil(ctx, srv, func() error { return srv.ServeTLS(ln, "", "") }, log, "signin_front")
}
