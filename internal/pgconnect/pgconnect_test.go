package pgconnect_test

import (
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/philmcc/pgengram/internal/pgconnect"
)

func TestInspectAcceptsOnlyExplicitVerifiedOrExplicitLocalConnections(t *testing.T) {
	cases := []struct {
		name          string
		url           string
		allowLoopback bool
		wantAccepted  bool
	}{
		{"remote with verify-full", "postgres://u:p@db.example.test:5432/d?sslmode=verify-full", false, true},
		{"remote with require is refused", "postgres://u:p@db.example.test:5432/d?sslmode=require", false, false},
		{"remote with verify-ca is refused", "postgres://u:p@db.example.test/d?sslmode=verify-ca", false, false},
		{"remote with disable is refused even when local-only", "postgres://u:p@db.example.test/d?sslmode=disable", true, false},
		{"remote without sslmode is refused", "postgres://u:p@db.example.test/d", false, false},
		{"loopback disable needs the explicit local-only setting", "postgres://u:p@127.0.0.1:5432/d?sslmode=disable", false, false},
		{"loopback disable with local-only", "postgres://u:p@127.0.0.1:5432/d?sslmode=disable", true, true},
		{"localhost prefer is refused", "postgres://u:p@localhost/d?sslmode=prefer", true, false},
		{"ipv6 loopback with local-only", "postgres://u:p@[::1]:5432/d?sslmode=disable", true, true},
		{"host that merely starts with 127 is remote", "postgres://u:p@127.0.0.1.evil.test/d?sslmode=disable", true, false},
		{"missing password", "postgres://u@127.0.0.1/d?sslmode=disable", true, false},
		{"missing database", "postgres://u:p@127.0.0.1/?sslmode=disable", true, false},
		{"multiple hosts", "postgres://u:p@a.test,b.test/d?sslmode=verify-full", false, false},
		{"unknown parameter such as options", "postgres://u:p@db.example.test/d?sslmode=verify-full&options=-c%20role%3Dx", false, false},
		{"service parameter", "postgres://u:p@db.example.test/d?sslmode=verify-full&service=prod", false, false},
		{"mixed-case scheme with a trailing keyword string is refused",
			"Postgres://u:p@localhost/d?sslmode=verify-full&connect_timeout=5 host=evil.example.test user=x password=y dbname=z sslmode=disable", true, false},
		{"mixed-case scheme is refused", "POSTGRES://u:p@db.example.test/d?sslmode=verify-full", false, false},
		{"embedded whitespace is refused", "postgres://u:p@db.example.test/d?sslmode=verify-full host=evil.example.test", false, false},
		{"keyword form is refused", "host=127.0.0.1 user=u password=p dbname=d sslmode=disable", true, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := pgconnect.Inspect(testCase.url, pgconnect.Options{AllowLoopbackWithoutTLS: testCase.allowLoopback})
			if (err == nil) != testCase.wantAccepted {
				t.Fatalf("accepted=%v, want %v (err=%v)", err == nil, testCase.wantAccepted, err)
			}
			if err != nil {
				if !errors.Is(err, pgconnect.ErrInsecureConnection) {
					t.Fatalf("unexpected error type: %v", err)
				}
				if strings.Contains(err.Error(), "u:p") || strings.Contains(err.Error(), "example.test") {
					t.Fatalf("error leaks the connection URL: %v", err)
				}
			}
		})
	}
}

func TestScrubAmbientEnvironmentRemovesEveryAmbientSetting(t *testing.T) {
	for _, name := range []string{"DATABASE_URL", "PGHOST", "PGPASSWORD", "PGSERVICE", "PGOPTIONS", "PGSSLMODE"} {
		t.Setenv(name, "ambient-production-value")
	}
	pgconnect.ScrubAmbientEnvironment()
	for _, name := range []string{"DATABASE_URL", "PGHOST", "PGPASSWORD", "PGSERVICE", "PGOPTIONS", "PGSSLMODE"} {
		if value, isSet := os.LookupEnv(name); isSet {
			t.Fatalf("%s still set to %q", name, value)
		}
	}
	if os.Getenv("PGPASSFILE") != os.DevNull {
		t.Fatal("password file must be disabled")
	}
}

func TestRequireFullVerificationStrengthensWeakerRemoteSettingsAndLeavesTheRestAlone(t *testing.T) {
	cases := []struct {
		name        string
		url         string
		wantChanged bool
		wantSSLMode string
	}{
		{"a managed service's require becomes verify-full", "postgres://owner:secret@db.example.net/memory?sslmode=require&channel_binding=require", true, "verify-full"},
		{"no sslmode becomes verify-full", "postgres://owner:secret@db.example.net/memory", true, "verify-full"},
		{"verify-ca becomes verify-full", "postgres://owner:secret@db.example.net/memory?sslmode=verify-ca", true, "verify-full"},
		{"verify-full is left alone", "postgres://owner:secret@db.example.net/memory?sslmode=verify-full", false, "verify-full"},
		{"disable on a remote host is left for Inspect to refuse", "postgres://owner:secret@db.example.net/memory?sslmode=disable", false, "disable"},
		{"loopback is left alone", "postgres://owner:secret@127.0.0.1:5432/memory?sslmode=disable", false, "disable"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			strengthened, changed := pgconnect.RequireFullVerification(testCase.url)
			parsed, err := url.Parse(strengthened)
			if err != nil {
				t.Fatal(err)
			}
			if changed != testCase.wantChanged || parsed.Query().Get("sslmode") != testCase.wantSSLMode {
				t.Fatalf("changed=%v sslmode=%q, want %v %q", changed, parsed.Query().Get("sslmode"), testCase.wantChanged, testCase.wantSSLMode)
			}
			if password, _ := parsed.User.Password(); password != "secret" || parsed.Host == "" {
				t.Fatal("credentials and host must be preserved")
			}
		})
	}
	if _, err := pgconnect.Inspect("postgres://owner:secret@db.example.net/memory?sslmode=disable", pgconnect.Options{}); err == nil {
		t.Fatal("a remote database without TLS must still be refused")
	}
	strengthened, _ := pgconnect.RequireFullVerification("postgres://owner:secret@db.example.net/memory?sslmode=require&channel_binding=require")
	if _, err := pgconnect.Inspect(strengthened, pgconnect.Options{}); err != nil {
		t.Fatalf("a strengthened managed-service URL with channel binding must be accepted: %v", err)
	}
	if _, err := pgconnect.Inspect("postgres://owner:secret@db.example.net/memory?sslmode=verify-full&channel_binding=disable", pgconnect.Options{}); err == nil {
		t.Fatal("channel_binding=disable must be refused")
	}
}
