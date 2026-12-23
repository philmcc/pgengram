// Package localweb holds the request rules shared by pgengram's local web
// pages. They protect a server on 127.0.0.1 from other web pages and from
// other programs that do not know its address:
//
//   - every path is under a random session token; anything else is 404;
//   - the Host header must name this listener, which defeats DNS rebinding;
//   - a present Origin header must match, and a POST must carry one;
//   - responses are marked no-store and forbid scripts, frames and remote
//     resources.
package localweb

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
)

// NewSessionToken returns 128 random bits as hex.
func NewSessionToken() (string, error) {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	return hex.EncodeToString(random), nil
}

// Guard admits requests to one local listener.
type Guard struct {
	listenerAddress string
	sessionToken    string
	allowPost       bool
}

// NewGuard returns the guard of a listener on 127.0.0.1. allowPost admits
// same-origin POST requests besides GET and HEAD.
func NewGuard(listenerAddress, sessionToken string, allowPost bool) (*Guard, error) {
	if len(sessionToken) < 32 {
		return nil, errors.New("localweb: a session token of at least 32 characters is required")
	}
	if !strings.HasPrefix(listenerAddress, "127.0.0.1:") {
		return nil, errors.New("localweb: the listener must be 127.0.0.1")
	}
	return &Guard{listenerAddress: listenerAddress, sessionToken: sessionToken, allowPost: allowPost}, nil
}

// Base is the path prefix of every page, without a trailing slash.
func (g *Guard) Base() string { return "/s/" + g.sessionToken }

// Admit sets the protective response headers and checks the request. When
// it returns false the refusal has already been written. rest is the path
// after the session token.
func (g *Guard) Admit(writer http.ResponseWriter, request *http.Request) (rest string, admitted bool) {
	header := writer.Header()
	header.Set("Cache-Control", "no-store")
	header.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("X-Frame-Options", "DENY")
	// The address holds the session token, so it is never sent to another
	// site. A page with forms needs same-origin: under no-referrer a browser
	// sends "Origin: null" with a POST, which could not be told from a
	// forged one.
	header.Set("Referrer-Policy", "no-referrer")
	if g.allowPost {
		header.Set("Referrer-Policy", "same-origin")
	}

	if request.Host != g.listenerAddress {
		http.Error(writer, "refused: this viewer answers only on its own loopback address", http.StatusForbidden)
		return "", false
	}
	origin := request.Header.Get("Origin")
	isPost := request.Method == http.MethodPost
	if (origin != "" || isPost && g.allowPost) && origin != "http://"+g.listenerAddress {
		http.Error(writer, "refused: cross-origin request", http.StatusForbidden)
		return "", false
	}
	if request.Method != http.MethodGet && request.Method != http.MethodHead && !(isPost && g.allowPost) {
		if g.allowPost {
			header.Set("Allow", "GET, HEAD, POST")
			http.Error(writer, "method not allowed", http.StatusMethodNotAllowed)
		} else {
			header.Set("Allow", "GET, HEAD")
			http.Error(writer, "read-only", http.StatusMethodNotAllowed)
		}
		return "", false
	}
	token := ""
	if strings.HasPrefix(request.URL.Path, "/s/") {
		token, rest, _ = strings.Cut(strings.TrimPrefix(request.URL.Path, "/s/"), "/")
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(g.sessionToken)) != 1 {
		http.NotFound(writer, request)
		return "", false
	}
	return rest, true
}
