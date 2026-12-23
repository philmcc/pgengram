package cli

import (
	"net/url"
	"testing"
)

func TestRuntimeURLWithAHostOverrideRequiresFullVerificationExceptOnThisComputer(t *testing.T) {
	const administrativeURL = "postgres://owner:owner-secret@127.0.0.1:5432/memory?sslmode=disable"
	cases := []struct {
		name         string
		hostOverride string
		wantHost     string
		wantSSLMode  string
	}{
		{"no override keeps the administrative address", "", "127.0.0.1:5432", "disable"},
		{"a remote pooler is fully verified", "pooler.example.net:6432", "pooler.example.net:6432", "verify-full"},
		{"a private network address is still fully verified", "10.0.0.5:6432", "10.0.0.5:6432", "verify-full"},
		{"another port on this computer keeps the local settings", "127.0.0.1:6432", "127.0.0.1:6432", "disable"},
		{"localhost counts as this computer", "localhost:6432", "localhost:6432", "disable"},
		{"IPv6 loopback counts as this computer", "[::1]:6432", "[::1]:6432", "disable"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			derived, err := runtimeURL(administrativeURL, "pga_agent", "agent-secret", testCase.hostOverride)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := url.Parse(derived)
			if err != nil {
				t.Fatal(err)
			}
			if parsed.Host != testCase.wantHost || parsed.Query().Get("sslmode") != testCase.wantSSLMode {
				t.Fatalf("got host %q sslmode %q, want %q %q", parsed.Host, parsed.Query().Get("sslmode"), testCase.wantHost, testCase.wantSSLMode)
			}
			if password, _ := parsed.User.Password(); parsed.User.Username() != "pga_agent" || password != "agent-secret" {
				t.Fatal("the derived URL must carry the scoped login and never the administrative secret")
			}
		})
	}
	if _, err := runtimeURL(administrativeURL, "pga_agent", "agent-secret", "no-port"); err == nil {
		t.Fatal("a host override without a port must be refused")
	}
}
