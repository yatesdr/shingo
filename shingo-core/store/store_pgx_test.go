package store

import (
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/config"
)

// TestPgxConnConfig_PinsUTCTimeZone pins that every connection sets the
// session TimeZone to UTC, so a zoneless timestamp literal is not re-localized
// to the DB server's OS zone (the bins.ConfirmManifest / PurgeOldOutbox class).
func TestPgxConnConfig_PinsUTCTimeZone(t *testing.T) {
	cc, err := pgxConnConfig(&config.PostgresConfig{
		Host:     "localhost",
		Port:     5432,
		Database: "shingo",
		User:     "u",
		Password: "p",
		SSLMode:  "disable",
	})
	testutil.MustNoErr(t, err, "pgxConnConfig")
	if got := cc.RuntimeParams["timezone"]; got != "UTC" {
		t.Errorf("RuntimeParams[timezone] = %q, want %q", got, "UTC")
	}
	// Sanity: the DSN was actually parsed (not silently empty).
	if cc.Host != "localhost" {
		t.Errorf("Host = %q, want localhost — DSN not parsed", cc.Host)
	}
}

// TestPgxConnConfig_ConfiguredWordsSurviveDSNParsing: a password reaches the
// server as it is configured, whatever it is made of, and neither it nor a
// database name can set a key of the connection's. The backslash is the one a
// plant can have had working: pgx kept it in a bare value before v5.11.
func TestPgxConnConfig_ConfiguredWordsSurviveDSNParsing(t *testing.T) {
	t.Parallel()
	for _, word := range []string{`plain`, `back\slash`, `trailing\`, `two words`, `it's`, `'quoted'`,
		`a sslmode=require`, `Größe`, ``} {
		cc, err := pgxConnConfig(&config.PostgresConfig{
			Host: "localhost", Port: 5432, Database: "db" + word,
			User: "u", Password: word, SSLMode: "disable",
		})
		if err != nil {
			t.Errorf("password %q: %v", word, err)
			continue
		}
		if cc.Password != word {
			t.Errorf("password %q reached pgx as %q", word, cc.Password)
		}
		if want := "db" + word; cc.Database != want {
			t.Errorf("database %q reached pgx as %q", want, cc.Database)
		}
		if cc.TLSConfig != nil {
			t.Errorf("password %q turned TLS on over sslmode=disable", word)
		}
	}
}

// TestPgxConnConfig_TimeoutsSurviveDSNParsing is the untagged half of
// session_timeouts_docker_test.go: it pins that statement_timeout, lock_timeout
// and idle_in_transaction_session_timeout land in RuntimeParams
// (pgconn.ParseConfig sends every setting outside notRuntimeParams as a session
// default), so the parse step drops none, and it fails in the dev gate rather than the docker suite. The
// docker test proves the server enforces them.
func TestPgxConnConfig_TimeoutsSurviveDSNParsing(t *testing.T) {
	cc, err := pgxConnConfig(&config.PostgresConfig{
		Host: "localhost", Port: 5432, Database: "shingo",
		User: "u", Password: "p", SSLMode: "disable",
	})
	testutil.MustNoErr(t, err, "pgxConnConfig")
	for _, tc := range []struct{ param, want string }{
		{"lock_timeout", "3000"},
		{"statement_timeout", "30000"},
		{"idle_in_transaction_session_timeout", "10000"},
	} {
		if got := cc.RuntimeParams[tc.param]; got != tc.want {
			t.Errorf("RuntimeParams[%s] = %q, want %q — the DSN sets it but the parse dropped it",
				tc.param, got, tc.want)
		}
	}
	// connect_timeout is the counterexample that makes the assertion above
	// meaningful: it IS in notRuntimeParams, so it becomes a field and must NOT
	// appear alongside those that do.
	if got := cc.RuntimeParams["connect_timeout"]; got != "" {
		t.Errorf("RuntimeParams[connect_timeout] = %q, want absent (it is a config field)", got)
	}
	if cc.ConnectTimeout != connectTimeoutSeconds*time.Second {
		t.Errorf("ConnectTimeout = %s, want %s", cc.ConnectTimeout, connectTimeoutSeconds*time.Second)
	}
}
