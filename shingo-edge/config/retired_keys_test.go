package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestLoad_ARetiredKeyStillLoads: the config file is read non-strict, so a
// deployed file that still carries a retired key (loaders_multi_window, gone
// with its plant-wide funnel brake; namespace, line_id and
// messaging.station_id, the identity's leftovers) loads, and the keys around
// it still read.
func TestLoad_ARetiredKeyStillLoads(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "shingoedge.yaml")
	body := "station_uid: stn-0123456789abcdef\nnamespace: plant1\nline_id: line9\n" +
		"messaging:\n  station_id: plant1.line9\n  orders_topic: orders.x\nloaders_multi_window: false\n"
	testutil.MustNoErr(t, os.WriteFile(path, []byte(body), 0o600), "write")
	cfg, err := Load(path)
	testutil.MustNoErr(t, err, "a config carrying retired keys did not load")
	if cfg.StationID() != "stn-0123456789abcdef" || cfg.Messaging.OrdersTopic != "orders.x" {
		t.Errorf("station = %q, orders topic = %q: the keys beside the retired ones did not read",
			cfg.StationID(), cfg.Messaging.OrdersTopic)
	}
}

// TestLoad_TheRetiredStationIDIsNoIdentity: messaging.station_id is read by
// nothing, and nothing copies it into station_uid at load (no shim), nor does
// Defaults give one. A file whose only identity it is loads with none, and the
// boot then mints a new one (main.ensureIdentity), so that box would come up
// as a new station.
//
// Scar: an identity once defaulted, composed from two struct fields into
// `plant-a.line-1`, and every unenrolled edge in the fleet ran under that one
// value nobody chose: two edges with one identity share a Kafka group, and
// one of them hears nothing.
func TestLoad_TheRetiredStationIDIsNoIdentity(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "shingoedge.yaml")
	testutil.MustNoErr(t, os.WriteFile(path, []byte("messaging:\n  station_id: plant1.line9\n"), 0o600), "write")
	cfg, err := Load(path)
	testutil.MustNoErr(t, err, "load")
	if got := cfg.StationID(); got != "" {
		t.Errorf("StationID() = %q, want none: the retired key stood in for station_uid", got)
	}
}

// TestKafkaGroupID_IsDerivedAndNeverSaved: the consumer group is the station
// uid's ("shingo-edge-" + uid) whatever KafkaConfig.GroupID holds, a file's
// group_id does not load, and a save writes none.
//
// Scar: main wrote the derived group into GroupID at boot, the field carried a
// yaml tag, and any save wrote it into the deployed config at both plants.
// KafkaGroupID returned a non-empty GroupID first, so a renamed station kept
// its old group, and two edges in one group on a one-partition topic leave
// one receiving no dispatch traffic, with no error anywhere.
func TestKafkaGroupID_IsDerivedAndNeverSaved(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "shingoedge.yaml")
	body := "station_uid: stn-new\nmessaging:\n  kafka:\n    group_id: shingo-edge-stn-old\n"
	testutil.MustNoErr(t, os.WriteFile(path, []byte(body), 0o600), "write")
	cfg, err := Load(path)
	testutil.MustNoErr(t, err, "load")
	if cfg.Messaging.Kafka.GroupID != "" {
		t.Errorf("GroupID = %q after load: a file's group_id overrode the derivation", cfg.Messaging.Kafka.GroupID)
	}
	cfg.Messaging.Kafka.GroupID = "shingo-edge-stn-old" // as main sets it at boot, from an older uid
	if got := cfg.KafkaGroupID(); got != "shingo-edge-stn-new" {
		t.Errorf("KafkaGroupID() = %q, want shingo-edge-stn-new: the group is the uid's", got)
	}
	testutil.MustNoErr(t, cfg.Save(path), "save")
	data, err := os.ReadFile(path)
	testutil.MustNoErr(t, err, "read back")
	if strings.Contains(string(data), "group_id") {
		t.Errorf("a save wrote group_id:\n%s", data)
	}
}
