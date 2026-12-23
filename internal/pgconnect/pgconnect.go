// Package pgconnect opens PostgreSQL connections from an explicit, complete
// connection URL only. It never uses DATABASE_URL, PG* variables, a password
// file or a service file, requires verified TLS for anything that is not
// loopback, and keeps runtime pools small and silent when idle.
package pgconnect

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ambientVariables could silently redirect or reconfigure a connection.
var ambientVariables = []string{
	"DATABASE_URL", "PGHOST", "PGHOSTADDR", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGPASSFILE",
	"PGSERVICE", "PGSERVICEFILE", "PGSSLMODE", "PGSSLCERT", "PGSSLKEY", "PGSSLROOTCERT", "PGSSLPASSWORD",
	"PGSSLSNI", "PGAPPNAME", "PGCONNECT_TIMEOUT", "PGTARGETSESSIONATTRS", "PGOPTIONS", "PGTZ",
	"PGSSLNEGOTIATION", "PGREQUIRESSL", "PGKRBSRVNAME", "PGGSSENCMODE", "PGCHANNELBINDING",
}

// ScrubAmbientEnvironment removes every ambient PostgreSQL setting from this
// process so that only the explicit connection URL decides where it connects.
func ScrubAmbientEnvironment() {
	for _, name := range ambientVariables {
		_ = os.Unsetenv(name)
	}
	// Point the password and service files at nothing.
	_ = os.Setenv("PGPASSFILE", os.DevNull)
	_ = os.Setenv("PGSERVICEFILE", os.DevNull)
}

// ErrInsecureConnection reports a connection URL that pgengram refuses.
var ErrInsecureConnection = errors.New("connection settings refused")

// Options controls what a connection URL may contain.
type Options struct {
	// AllowLoopbackWithoutTLS permits sslmode=disable for 127.0.0.1, ::1 and
	// localhost only. It is an explicit local-only setting for development
	// and the test harness.
	AllowLoopbackWithoutTLS bool
}

// Target is the redacted description of where a URL points. Safe to log.
type Target struct {
	HostClass string `json:"host_class"` // "loopback" or "remote"
	Port      string `json:"port"`
	TLS       string `json:"tls"`
	User      string `json:"-"`
	Database  string `json:"-"`
}

var allowedParameters = map[string]bool{"sslmode": true, "sslrootcert": true, "connect_timeout": true, "channel_binding": true}

// RequireFullVerification returns the URL with sslmode=verify-full when it
// names a remote host and asks for a weaker TLS check (require, verify-ca,
// prefer, allow) or none at all. Managed services hand out URLs with
// sslmode=require; verify-full is strictly stronger, so the change can only
// make a connection fail, never make it less safe. sslmode=disable and
// loopback hosts are left alone for Inspect to judge. changed reports
// whether the URL was altered. A URL that cannot be parsed is returned as is.
func RequireFullVerification(connectionURL string) (strengthened string, changed bool) {
	trimmedURL := strings.TrimSpace(connectionURL)
	parsed, err := url.Parse(trimmedURL)
	if err != nil || parsed.Hostname() == "" || isLoopbackHost(parsed.Hostname()) {
		return connectionURL, false
	}
	query := parsed.Query()
	switch query.Get("sslmode") {
	case "", "require", "verify-ca", "prefer", "allow":
		query.Set("sslmode", "verify-full")
		parsed.RawQuery = query.Encode()
		return parsed.String(), true
	}
	return connectionURL, false
}

// Inspect validates a connection URL against the policy and returns its
// redacted target. Error messages never include the URL.
func Inspect(connectionURL string, options Options) (Target, error) {
	trimmedURL := strings.TrimSpace(connectionURL)
	// The driver only treats an exactly lower-case scheme as a URL and would
	// read anything else as a keyword string. Accept only what both parsers
	// read the same way: a lower-case scheme and no whitespace or control bytes.
	if !(strings.HasPrefix(trimmedURL, "postgres://") || strings.HasPrefix(trimmedURL, "postgresql://")) ||
		strings.ContainsFunc(trimmedURL, func(character rune) bool { return character <= ' ' || character == 0x7f }) {
		return Target{}, fmt.Errorf("%w: expected a postgres:// URL without spaces", ErrInsecureConnection)
	}
	parsed, err := url.Parse(trimmedURL)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		return Target{}, fmt.Errorf("%w: expected a postgres:// URL", ErrInsecureConnection)
	}
	password, hasPassword := parsed.User.Password()
	databaseName := strings.TrimPrefix(parsed.Path, "/")
	if parsed.User.Username() == "" || !hasPassword || password == "" || parsed.Hostname() == "" || databaseName == "" {
		return Target{}, fmt.Errorf("%w: user, password, host and database must all be explicit", ErrInsecureConnection)
	}
	if strings.Contains(parsed.Host, ",") {
		return Target{}, fmt.Errorf("%w: multiple hosts are not supported", ErrInsecureConnection)
	}
	query := parsed.Query()
	for name := range query {
		if !allowedParameters[name] {
			return Target{}, fmt.Errorf("%w: parameter %q is not allowed", ErrInsecureConnection, name)
		}
	}
	if binding, isSet := query["channel_binding"]; isSet && (len(binding) != 1 || (binding[0] != "require" && binding[0] != "prefer")) {
		return Target{}, fmt.Errorf("%w: channel_binding may only be require or prefer", ErrInsecureConnection)
	}
	sslMode := query.Get("sslmode")
	isLoopback := isLoopbackHost(parsed.Hostname())
	switch {
	case sslMode == "verify-full":
	case isLoopback && options.AllowLoopbackWithoutTLS && sslMode == "disable":
	case isLoopback:
		return Target{}, fmt.Errorf("%w: use sslmode=verify-full, or mark the credential local-only to allow sslmode=disable on loopback", ErrInsecureConnection)
	default:
		return Target{}, fmt.Errorf("%w: a remote database requires sslmode=verify-full (authenticated TLS with host verification)", ErrInsecureConnection)
	}
	port := parsed.Port()
	if port == "" {
		port = "5432"
	}
	hostClass := "remote"
	if isLoopback {
		hostClass = "loopback"
	}
	return Target{HostClass: hostClass, Port: port, TLS: sslMode, User: parsed.User.Username(), Database: databaseName}, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	address := net.ParseIP(host)
	return address != nil && address.IsLoopback()
}

// OpenRuntimePool opens the bounded pool used by a local client: at most two
// connections, none kept when idle, no background pings or polling.
func OpenRuntimePool(ctx context.Context, connectionURL string, options Options) (*pgxpool.Pool, Target, error) {
	target, err := Inspect(connectionURL, options)
	if err != nil {
		return nil, Target{}, err
	}
	poolConfig, err := pgxpool.ParseConfig(strings.TrimSpace(connectionURL))
	if err != nil {
		return nil, Target{}, fmt.Errorf("%w: the URL could not be parsed", ErrInsecureConnection)
	}
	if len(poolConfig.ConnConfig.Fallbacks) > 0 {
		return nil, Target{}, fmt.Errorf("%w: fallback connections are not allowed", ErrInsecureConnection)
	}
	if err := agreesWithDriver(target, poolConfig.ConnConfig); err != nil {
		return nil, Target{}, err
	}
	poolConfig.MaxConns = 2
	poolConfig.MinConns = 0
	poolConfig.MinIdleConns = 0
	poolConfig.MaxConnIdleTime = 20 * time.Second
	// The health check only closes idle connections locally; it sends no SQL.
	poolConfig.HealthCheckPeriod = 10 * time.Second
	if poolConfig.ConnConfig.ConnectTimeout == 0 {
		poolConfig.ConnConfig.ConnectTimeout = 15 * time.Second
	}
	poolConfig.ConnConfig.RuntimeParams["application_name"] = "pgengram"
	// No named prepared statements: a connection pooler in transaction mode
	// may hand the next call a different server connection, where a
	// statement prepared earlier does not exist. Argument and result types
	// are still cached, so a call stays one round trip.
	poolConfig.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheDescribe
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, Target{}, errors.New("could not create the connection pool")
	}
	return pool, target, nil
}

// OpenInstallerConnection opens one administrative connection for install,
// provisioning and revocation. It is never used by an agent runtime.
func OpenInstallerConnection(ctx context.Context, connectionURL string, options Options) (*pgx.Conn, Target, error) {
	target, err := Inspect(connectionURL, options)
	if err != nil {
		return nil, Target{}, err
	}
	connectionConfig, err := pgx.ParseConfig(strings.TrimSpace(connectionURL))
	if err != nil {
		return nil, Target{}, fmt.Errorf("%w: the URL could not be parsed", ErrInsecureConnection)
	}
	if len(connectionConfig.Fallbacks) > 0 {
		return nil, Target{}, fmt.Errorf("%w: fallback connections are not allowed", ErrInsecureConnection)
	}
	if err := agreesWithDriver(target, connectionConfig); err != nil {
		return nil, Target{}, err
	}
	if connectionConfig.ConnectTimeout == 0 {
		connectionConfig.ConnectTimeout = 15 * time.Second
	}
	connectionConfig.RuntimeParams["application_name"] = "pgengram-admin"
	connection, err := pgx.ConnectConfig(ctx, connectionConfig)
	if err != nil {
		return nil, Target{}, errors.New("could not connect to the database (" + classifyConnectError(err) + ")")
	}
	return connection, target, nil
}

// classifyConnectError returns a short reason that never contains the URL,
// the user name or the password.
func classifyConnectError(err error) string {
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "certificate") || strings.Contains(message, "x509") || strings.Contains(message, "tls"):
		return "TLS verification failed"
	case strings.Contains(message, "28p01") || strings.Contains(message, "password authentication") || strings.Contains(message, "28000"):
		return "authentication failed"
	case strings.Contains(message, "timeout") || strings.Contains(message, "deadline"):
		return "timed out"
	case strings.Contains(message, "refused") || strings.Contains(message, "no such host") || strings.Contains(message, "dial"):
		return "server unreachable"
	default:
		return "connection failed"
	}
}

// ClassifyConnectError exposes the redacted reason for callers that log it.
func ClassifyConnectError(err error) string { return classifyConnectError(err) }

// agreesWithDriver is the second lock on the policy: the settings the driver
// will really use must be the ones that were inspected.
func agreesWithDriver(target Target, driverConfig *pgx.ConnConfig) error {
	driverHostClass := "remote"
	if isLoopbackHost(driverConfig.Host) {
		driverHostClass = "loopback"
	}
	tlsEnabled := driverConfig.TLSConfig != nil
	if driverHostClass != target.HostClass || fmt.Sprint(driverConfig.Port) != target.Port ||
		driverConfig.User != target.User || driverConfig.Database != target.Database ||
		tlsEnabled != (target.TLS == "verify-full") || (tlsEnabled && driverConfig.TLSConfig.InsecureSkipVerify) {
		return fmt.Errorf("%w: the URL is read differently by the database driver", ErrInsecureConnection)
	}
	return nil
}
