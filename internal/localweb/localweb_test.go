package localweb_test

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/philmcc/pgengram/internal/localweb"
)

const listener = "127.0.0.1:43210"

func TestGuardAdmitsOnlyItsOwnAddressTokenAndMethods(t *testing.T) {
	token, err := localweb.NewSessionToken()
	if err != nil || len(token) != 32 {
		t.Fatalf("token %q: %v", token, err)
	}
	inside := "/s/" + token + "/page"
	cases := []struct {
		name, method, path, host, origin string
		allowPost                        bool
		wantStatus                       int // 0 means admitted
	}{
		{"get", "GET", inside, listener, "", false, 0},
		{"get with own origin", "GET", inside, listener, "http://" + listener, false, 0},
		{"rebound host", "GET", inside, "evil.example:43210", "", true, 403},
		{"localhost by name", "GET", inside, "localhost:43210", "", true, 403},
		{"foreign origin", "GET", inside, listener, "https://evil.example", true, 403},
		{"wrong token", "GET", "/s/" + strings.Repeat("0", 32) + "/page", listener, "", true, 404},
		{"no token", "GET", "/", listener, "", true, 404},
		{"post to a read-only page", "POST", inside, listener, "http://" + listener, false, 405},
		{"post with own origin", "POST", inside, listener, "http://" + listener, true, 0},
		{"post without origin", "POST", inside, listener, "", true, 403},
		{"post with opaque origin", "POST", inside, listener, "null", true, 403},
		{"post from elsewhere", "POST", inside, listener, "https://evil.example", true, 403},
		{"delete", "DELETE", inside, listener, "", true, 405},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			guard, err := localweb.NewGuard(listener, token, testCase.allowPost)
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(testCase.method, testCase.path, nil)
			request.Host = testCase.host
			if testCase.origin != "" {
				request.Header.Set("Origin", testCase.origin)
			}
			recorder := httptest.NewRecorder()
			rest, admitted := guard.Admit(recorder, request)
			if admitted != (testCase.wantStatus == 0) || admitted && rest != "page" || !admitted && recorder.Code != testCase.wantStatus {
				t.Fatalf("admitted=%v rest=%q status=%d", admitted, rest, recorder.Code)
			}
			if policy := recorder.Header().Get("Content-Security-Policy"); !strings.Contains(policy, "default-src 'none'") || recorder.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("protective headers must be set on every answer")
			}
		})
	}
}

func TestNewGuardRefusesOtherListenersAndShortTokens(t *testing.T) {
	long := strings.Repeat("a", 32)
	for _, address := range []string{"0.0.0.0:80", "192.168.1.2:80", "localhost:80", ""} {
		if _, err := localweb.NewGuard(address, long, true); err == nil {
			t.Errorf("accepted listener %q", address)
		}
	}
	if _, err := localweb.NewGuard(listener, "short", true); err == nil {
		t.Error("accepted a short token")
	}
}
