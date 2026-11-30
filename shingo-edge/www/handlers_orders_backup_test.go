package www

import (
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

// ═══════════════════════════════════════════════════════════════════════
// Test router — handlers_backup.go's routes and PUT /api/config, where the
// backup settings save as the "backups" section. Every backup endpoint
// guards on `h.backup == nil` and returns 501, and the harness's h.backup is
// nil, so the five early exits are covered. The settings save validates
// first (a bad body is a 400 even with no service), and only enabling with
// changed storage needs the service (501 here). A disabled save runs end to
// end: cfg.Save lands on disk, and h.requestBackup is a safe no-op.
// ═══════════════════════════════════════════════════════════════════════

func newOrdersBackupRouter(t *testing.T) (*Handlers, *chi.Mux) {
	t.Helper()
	h, r := newTestHandlers(t)

	r.Route("/api", func(r chi.Router) {
		r.Get("/backups", h.apiListBackups)
		r.Get("/backups/status", h.apiBackupStatus)
		// The backup settings save through the Configuration page's one door,
		// as the "backups" section.
		r.Put("/config", h.apiSaveConfig)
		r.Post("/backups/test", h.apiTestBackupConfig)
		r.Post("/backups/run", h.apiRunBackup)
		r.Post("/backups/restore", h.apiStageBackupRestore)
	})
	return h, r
}

// ═══════════════════════════════════════════════════════════════════════
// Nil-backup early exits — 5 endpoints, same 501 branch.
// ═══════════════════════════════════════════════════════════════════════

func TestApiBackup_NilService_ReturnsNotImplemented(t *testing.T) {
	t.Parallel()
	_, router := newOrdersBackupRouter(t)

	cases := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"status", "GET", "/api/backups/status", nil},
		{"list", "GET", "/api/backups", nil},
		{"test", "POST", "/api/backups/test", map[string]string{"endpoint": "x"}},
		{"run", "POST", "/api/backups/run", nil},
		{"stage_restore", "POST", "/api/backups/restore", map[string]string{"key": "some/key"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := doRequest(t, router, tc.method, tc.path, tc.body, nil)
			assertStatus(t, resp, http.StatusNotImplemented)
			assertJSONPath(t, resp, "error", "backup service unavailable")
		})
	}
}

// ═══════════════════════════════════════════════════════════════════════
// The "backups" section of PUT /api/config (the tests keep the name of the
// door it replaced, apiUpdateBackupConfig).
// ═══════════════════════════════════════════════════════════════════════

func TestApiUpdateBackupConfig_DisabledDefaults(t *testing.T) {
	t.Parallel()
	h, router := newOrdersBackupRouter(t)

	// Disabled path skips the required-fields validation; interval can still
	// be supplied for schedule bookkeeping.
	body := map[string]any{
		"enabled":           false,
		"schedule_interval": "2h",
		"keep_hourly":       4,
		"keep_daily":        7,
		"keep_weekly":       4,
		"keep_monthly":      12,
		"endpoint":          "  ",
		"bucket":            "",
	}
	resp := doRequest(t, router, "PUT", "/api/config", map[string]any{"backups": body}, nil)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "status", "ok")

	cfg := h.engine.AppConfig()
	cfg.Lock()
	defer cfg.Unlock()
	if cfg.Backup.Enabled {
		t.Errorf("Backup.Enabled: got true, want false")
	}
	if cfg.Backup.ScheduleInterval != 2*time.Hour {
		t.Errorf("ScheduleInterval: got %v, want 2h", cfg.Backup.ScheduleInterval)
	}
	if cfg.Backup.KeepHourly != 4 || cfg.Backup.KeepDaily != 7 ||
		cfg.Backup.KeepWeekly != 4 || cfg.Backup.KeepMonthly != 12 {
		t.Errorf("retention fields: got H=%d D=%d W=%d M=%d",
			cfg.Backup.KeepHourly, cfg.Backup.KeepDaily,
			cfg.Backup.KeepWeekly, cfg.Backup.KeepMonthly)
	}
}

// Enabling with changed storage settings runs the storage check first, so
// with no service (h.backup == nil, as in this router) the save answers 501
// and writes nothing. The same body saved disabled (no service needed) is
// trimmed and applied.
func TestApiUpdateBackupConfig_EnabledTrimsAndPersists(t *testing.T) {
	t.Parallel()
	h, router := newOrdersBackupRouter(t)

	body := map[string]any{
		"enabled":                  true,
		"schedule_interval":        "30m",
		"keep_hourly":              1,
		"endpoint":                 "  https://s3.example.com  ",
		"bucket":                   "  my-bucket  ",
		"region":                   "  us-east-1  ",
		"access_key":               "  AKIA...  ",
		"secret_key":               "  SECRET  ",
		"use_path_style":           true,
		"insecure_skip_tls_verify": false,
	}
	resp := doRequest(t, router, "PUT", "/api/config", map[string]any{"backups": body}, nil)
	assertStatus(t, resp, http.StatusNotImplemented)
	assertJSONPath(t, resp, "error", "backup service unavailable")

	cfg := h.engine.AppConfig()
	cfg.Lock()
	if cfg.Backup.Enabled || cfg.Backup.S3.Endpoint != "" || cfg.Backup.S3.SecretKey != "" {
		t.Errorf("501 applied something: enabled=%v endpoint=%q secret=%q",
			cfg.Backup.Enabled, cfg.Backup.S3.Endpoint, cfg.Backup.S3.SecretKey)
	}
	cfg.Unlock()
	if _, err := os.Stat(h.engine.ConfigPath()); !os.IsNotExist(err) {
		t.Errorf("501 wrote the config file (stat err %v)", err)
	}

	// The same body saved disabled: every string trimmed, the rest applied.
	body["enabled"] = false
	resp = doRequest(t, router, "PUT", "/api/config", map[string]any{"backups": body}, nil)
	assertStatus(t, resp, http.StatusOK)

	cfg.Lock()
	defer cfg.Unlock()
	if cfg.Backup.Enabled {
		t.Error("Backup.Enabled: got true, want false")
	}
	if cfg.Backup.ScheduleInterval != 30*time.Minute {
		t.Errorf("ScheduleInterval: got %v, want 30m", cfg.Backup.ScheduleInterval)
	}
	// All string fields should be trimmed.
	if cfg.Backup.S3.Endpoint != "https://s3.example.com" {
		t.Errorf("Endpoint: got %q", cfg.Backup.S3.Endpoint)
	}
	if cfg.Backup.S3.Bucket != "my-bucket" {
		t.Errorf("Bucket: got %q", cfg.Backup.S3.Bucket)
	}
	if cfg.Backup.S3.Region != "us-east-1" {
		t.Errorf("Region: got %q", cfg.Backup.S3.Region)
	}
	if cfg.Backup.S3.AccessKey != "AKIA..." {
		t.Errorf("AccessKey: got %q", cfg.Backup.S3.AccessKey)
	}
	if cfg.Backup.S3.SecretKey != "SECRET" {
		t.Errorf("SecretKey: got %q", cfg.Backup.S3.SecretKey)
	}
	if !cfg.Backup.S3.UsePathStyle {
		t.Error("UsePathStyle: got false, want true")
	}
}

func TestApiUpdateBackupConfig_EnabledRequiresEndpoint(t *testing.T) {
	t.Parallel()
	_, router := newOrdersBackupRouter(t)

	body := map[string]any{
		"enabled":           true,
		"schedule_interval": "1h",
		"endpoint":          "", // missing required field
		"bucket":            "b",
		"access_key":        "k",
		"secret_key":        "s",
	}
	resp := doRequest(t, router, "PUT", "/api/config", map[string]any{"backups": body}, nil)
	assertStatus(t, resp, http.StatusBadRequest)
}

func TestApiUpdateBackupConfig_EnabledRequiresBucket(t *testing.T) {
	t.Parallel()
	_, router := newOrdersBackupRouter(t)

	body := map[string]any{
		"enabled":           true,
		"schedule_interval": "1h",
		"endpoint":          "https://example.com",
		"bucket":            "  ", // whitespace = empty after trim
		"access_key":        "k",
		"secret_key":        "s",
	}
	resp := doRequest(t, router, "PUT", "/api/config", map[string]any{"backups": body}, nil)
	assertStatus(t, resp, http.StatusBadRequest)
}

func TestApiUpdateBackupConfig_EnabledRequiresAccessAndSecret(t *testing.T) {
	t.Parallel()
	_, router := newOrdersBackupRouter(t)

	cases := []struct {
		name string
		body map[string]any
	}{
		{"missing access_key", map[string]any{
			"enabled":           true,
			"schedule_interval": "1h",
			"endpoint":          "e",
			"bucket":            "b",
			"access_key":        "",
			"secret_key":        "s",
		}},
		{"missing secret_key", map[string]any{
			"enabled":           true,
			"schedule_interval": "1h",
			"endpoint":          "e",
			"bucket":            "b",
			"access_key":        "k",
			"secret_key":        "",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := doRequest(t, router, "PUT", "/api/config", map[string]any{"backups": tc.body}, nil)
			assertStatus(t, resp, http.StatusBadRequest)
		})
	}
}

func TestApiUpdateBackupConfig_InvalidScheduleInterval(t *testing.T) {
	t.Parallel()
	_, router := newOrdersBackupRouter(t)

	body := map[string]any{
		"enabled":           false,
		"schedule_interval": "not-a-duration",
	}
	resp := doRequest(t, router, "PUT", "/api/config", map[string]any{"backups": body}, nil)
	assertStatus(t, resp, http.StatusBadRequest)
}

func TestApiUpdateBackupConfig_EnabledZeroInterval(t *testing.T) {
	t.Parallel()
	_, router := newOrdersBackupRouter(t)

	// When ScheduleInterval string is empty, the handler defaults to 1h —
	// so to hit the "interval <= 0" branch we must pass "0s" explicitly.
	body := map[string]any{
		"enabled":           true,
		"schedule_interval": "0s",
		"endpoint":          "e",
		"bucket":            "b",
		"access_key":        "k",
		"secret_key":        "s",
	}
	resp := doRequest(t, router, "PUT", "/api/config", map[string]any{"backups": body}, nil)
	assertStatus(t, resp, http.StatusBadRequest)
}

func TestApiUpdateBackupConfig_InvalidJSON(t *testing.T) {
	t.Parallel()
	_, router := newOrdersBackupRouter(t)

	// enabled must be bool; sending a string breaks the outer decode.
	body := map[string]any{"enabled": "yes"}
	resp := doRequest(t, router, "PUT", "/api/config", map[string]any{"backups": body}, nil)
	assertStatus(t, resp, http.StatusBadRequest)
}

// ═══════════════════════════════════════════════════════════════════════
// requestBackup — the handlers call it after persisting. With h.backup ==
// nil it must be a safe no-op: TestApiUpdateBackupConfig_DisabledDefaults
// reaches it, and the test below calls it directly.
// ═══════════════════════════════════════════════════════════════════════

func TestRequestBackup_NilServiceIsSafe(t *testing.T) {
	t.Parallel()
	h, _ := newOrdersBackupRouter(t)
	// Must not panic.
	h.requestBackup("unit-test")
}
