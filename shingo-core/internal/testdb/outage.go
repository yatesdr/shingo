//go:build docker

package testdb

import (
	"context"
	"testing"

	"shingo/protocol/testutil"

	"shingocore/config"
)

// Outage takes the database cfg names away from everyone, as a stopped Postgres
// does: every session on it ends, and none may begin, until over is called. t's
// end calls it too. The database should be t's own (OpenWithConfig).
func Outage(t *testing.T, cfg *config.DatabaseConfig) (over func()) {
	t.Helper()
	admin, err := adminConn()
	testutil.MustNoErr(t, err, "the server's own database")
	ctx := context.Background()
	conn, err := admin.Conn(ctx)
	testutil.MustNoErr(t, err, "connect to the server's own database")
	may := func(connect string) {
		_, err := conn.ExecContext(ctx, `ALTER DATABASE `+cfg.Postgres.Database+` WITH ALLOW_CONNECTIONS = `+connect)
		testutil.MustNoErr(t, err, "whether the database takes connections: "+connect)
	}
	away := true
	over = func() {
		if away {
			away = false
			may("true")
			conn.Close()
		}
	}
	t.Cleanup(over)
	may("false")
	testutil.MustNoErr(t, terminateBackends(ctx, conn, cfg.Postgres.Database), "end its sessions")
	return over
}
