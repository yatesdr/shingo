//go:build docker

package store_test

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
)

func TestRecordInboundMessage(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	first, err := db.RecordInboundMessage("msg-1", "order.redirect")
	testutil.MustNoErr(t, err, "record first message")
	if !first {
		t.Fatalf("expected first record to be new")
	}

	second, err := db.RecordInboundMessage("msg-1", "order.redirect")
	testutil.MustNoErr(t, err, "record duplicate message")
	if second {
		t.Fatalf("expected duplicate record to report already seen")
	}
}
