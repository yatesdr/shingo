// Package rds is Core's client for SEER's RDS fleet manager: its HTTP API, the
// Robokit relay through it, and the Poller that turns order reads into state
// events. fleet/seerrds adapts it to fleet.Backend; docs/rds-api-reference.md
// lists the endpoints it calls.
package rds

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"shingo/protocol/lockcheck"
	"shingocore/internal/lockorder"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"time"
)

type Client struct {
	mu         lockcheck.RWMutex[lockorder.RDSClient]
	baseURL    string
	httpClient *http.Client
	DebugLog   func(string, ...any)
}

func NewClient(baseURL string, timeout time.Duration) *Client {
	return &Client{
		baseURL: baseURL,
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

func (c *Client) dbg(format string, args ...any) {
	if fn := c.DebugLog; fn != nil {
		fn(format, args...)
	}
}

// slowResponseThreshold is the latency cutoff above which the response
// body is included in success-path debug logs. Hot endpoints like
// /robotsStatus return 200 in ~2ms with a ~4KB body that's the same
// shape every poll — dumping it on every tick buries every other event
// in the diagnostics log. Bodies are still logged unconditionally on
// non-200 responses (where the body is the error envelope) and on slow
// successes (where the body might explain the slowdown).
const slowResponseThreshold = 1 * time.Second

// logResponse emits the success/slow trace line: URL + status + timing
// always; body only when the status is non-200 or the elapsed time
// exceeds slowResponseThreshold. Centralises the body-or-not gate so
// both request paths (get, post) stay in lockstep.
func (c *Client) logResponse(method, path string, statusCode int, elapsed time.Duration, data []byte) {
	if statusCode != 200 || elapsed > slowResponseThreshold {
		c.dbg("<- %s %s %d after %dms body=%s",
			method, path, statusCode, elapsed.Milliseconds(), truncate(data, 2048))
		return
	}
	c.dbg("<- %s %s %d after %dms", method, path, statusCode, elapsed.Milliseconds())
}

func (c *Client) url(path string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.baseURL + path
}

// http is the current HTTP client, read under the lock Reconfigure swaps it
// under.
func (c *Client) http() *http.Client {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.httpClient
}

func (c *Client) get(path string, result any) error {
	fullURL := c.url(path)
	c.dbg("-> GET %s", fullURL)
	start := time.Now()

	resp, err := c.http().Get(fullURL)
	if err != nil {
		c.dbg("<- GET %s error after %dms: %v", path, time.Since(start).Milliseconds(), err)
		return fmt.Errorf("rds GET %s: %w", path, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("rds read body: %w", err)
	}
	c.logResponse("GET", path, resp.StatusCode, time.Since(start), data)

	return c.decodeBytes(data, resp.StatusCode, result)
}

func (c *Client) post(path string, body any, result any) error {
	var bodyReader io.Reader
	var bodyData []byte
	if body != nil {
		var err error
		bodyData, err = json.Marshal(body)
		if err != nil {
			return fmt.Errorf("rds marshal: %w", err)
		}
		bodyReader = bytes.NewReader(bodyData)
	}

	fullURL := c.url(path)
	c.dbg("-> POST %s body=%s", fullURL, truncate(bodyData, 2048))
	start := time.Now()

	resp, err := c.http().Post(fullURL, "application/json", bodyReader)
	if err != nil {
		c.dbg("<- POST %s error after %dms: %v", path, time.Since(start).Milliseconds(), err)
		return fmt.Errorf("rds POST %s: %w", path, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("rds read body: %w", err)
	}
	c.logResponse("POST", path, resp.StatusCode, time.Since(start), data)

	return c.decodeBytes(data, resp.StatusCode, result)
}

func (c *Client) decodeBytes(data []byte, statusCode int, result any) error {
	if statusCode >= 400 {
		return httpError(statusCode, data)
	}
	if result != nil {
		if err := json.Unmarshal(data, result); err != nil {
			return fmt.Errorf("rds decode: %w", err)
		}
	}
	return nil
}

// BaseURL returns the client's base URL.
func (c *Client) BaseURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.baseURL
}

// Reconfigure updates the client's base URL and timeout for hot-reload.
func (c *Client) Reconfigure(baseURL string, timeout time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.baseURL = baseURL
	c.httpClient = &http.Client{Timeout: timeout}
}

// checkResponse validates the RDS response envelope code.
func checkResponse(r *Response) error {
	if r.Code != 0 {
		return &APIError{Code: r.Code, Msg: r.Msg}
	}
	return nil
}

func truncate(data []byte, maxLen int) string {
	if len(data) == 0 {
		return "<empty>"
	}
	if len(data) <= maxLen {
		return string(data)
	}
	return string(data[:maxLen]) + "...(truncated)"
}
