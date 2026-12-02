// Package debuglog is the subsystem-tagged debug log both servers keep: a ring
// buffer the log page reads, a stderr mirror filtered by subsystem, and the
// file a --log-debug flag opens (ParseDebugFlag).
package debuglog

import (
	"fmt"
	"io"
	"log"
	"os"
	"shingo/protocol/lockcheck"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"time"
)

// Entry represents a single debug log entry.
type Entry struct {
	Time      time.Time `json:"time"`
	Subsystem string    `json:"subsystem"`
	Message   string    `json:"message"`
}

// Logger keeps the last entries in a ring buffer, mirrors them to stderr
// (SetStderr, SetStderrSubsystems) and writes them to a file when New opened one.
type Logger struct {
	mu      lockcheck.Mutex[lockcheck.DebugLog]
	entries []Entry
	pos     int
	full    bool
	size    int

	file    *os.File
	fileLog *log.Logger
	filter  map[string]bool // nil = all subsystems to file; non-nil = only these

	// stderr is the mirror (the journal, under systemd): one formatted line
	// per entry stderrFilter passes. New sets os.Stderr; nil mutes it.
	stderr io.Writer

	// stderrFilter is SetStderrSubsystems' allow-list for the mirror. nil
	// mirrors every subsystem, as in early boot before config is read.
	stderrFilter map[string]bool

	onEntry func(Entry)
}

// New creates a Logger with a ring buffer of the given size.
// fileFilter controls file output:
//   - nil: no file output
//   - empty slice: file output for all subsystems
//   - non-empty: file output only for listed subsystems
//
// The file is "shingo-debug.log" in the working directory, truncated on open.
func New(ringSize int, fileFilter []string) (*Logger, error) {
	l := &Logger{
		entries: make([]Entry, ringSize),
		size:    ringSize,
		stderr:  os.Stderr,
	}

	if fileFilter != nil {
		// O_APPEND, so a write after logrotate's copytruncate lands at the
		// file's new end, not at the old offset past a hole of NUL bytes.
		// PIN: TestOpenUsesAppendMode
		f, err := os.OpenFile("shingo-debug.log", os.O_WRONLY|os.O_CREATE|os.O_TRUNC|os.O_APPEND, 0644)
		if err != nil {
			return nil, fmt.Errorf("open debug log: %w", err)
		}
		l.file = f
		l.fileLog = log.New(f, "", 0)

		if len(fileFilter) > 0 {
			l.filter = make(map[string]bool, len(fileFilter))
			for _, s := range fileFilter {
				l.filter[s] = true
			}
		}
		// filter == nil means all subsystems pass
	}

	return l, nil
}

// Close closes the log file if open.
func (l *Logger) Close() error {
	if l.file != nil {
		return l.file.Close()
	}
	return nil
}

// SetOnEntry sets a callback invoked for each new entry (the log UI's SSE
// broadcast). It runs on the goroutine that called Log, outside the logger's
// lock, and holds that caller up while it runs.
func (l *Logger) SetOnEntry(fn func(Entry)) {
	l.mu.Lock()
	l.onEntry = fn
	l.mu.Unlock()
}

// SetStderr sets (or clears, with nil) the stderr mirror writer. Each entry
// the stderr filter passes is written here as one line, outside the logger's
// lock. New sets os.Stderr; tests set nil for quiet output.
func (l *Logger) SetStderr(w io.Writer) {
	l.mu.Lock()
	l.stderr = w
	l.mu.Unlock()
}

// SetStderrSubsystems restricts the stderr mirror (journald, under systemd) to
// the named subsystems. nil clears the restriction (every subsystem mirrors);
// a non-nil empty slice mutes the mirror entirely. The allow-list makes journal
// retention a decision instead of a side effect. The ring buffer and the
// browser log UI are unaffected: a muted subsystem stays readable there.
// PIN: TestStderrGate_AllowListDropsOthers, TestStderrGate_RingBufferKeepsMutedSubsystems
func (l *Logger) SetStderrSubsystems(subsystems []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if subsystems == nil {
		l.stderrFilter = nil
		return
	}
	m := make(map[string]bool, len(subsystems))
	for _, s := range subsystems {
		m[s] = true
	}
	l.stderrFilter = m
}

// StderrMirrors reports whether the given subsystem currently reaches the
// stderr mirror, so a test can assert the gate without capturing output
// (TestLogGate_DefaultMutesThePerTickSubsystems).
func (l *Logger) StderrMirrors(subsystem string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stderr == nil {
		return false
	}
	return l.stderrFilter == nil || l.stderrFilter[subsystem]
}

// Log adds an entry to the ring buffer, hands it to the SetOnEntry callback,
// mirrors it to stderr when the stderr filter passes it, and writes it to the
// file when one is open and the file filter passes it.
func (l *Logger) Log(subsystem, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	e := Entry{
		Time:      time.Now().UTC(),
		Subsystem: subsystem,
		Message:   msg,
	}

	l.mu.Lock()
	l.entries[l.pos] = e
	l.pos = (l.pos + 1) % l.size
	if l.pos == 0 || l.full {
		l.full = true
	}
	cb := l.onEntry
	stderr := l.stderr
	if l.stderrFilter != nil && !l.stderrFilter[subsystem] {
		stderr = nil
	}
	l.mu.Unlock()

	if cb != nil {
		cb(e)
	}

	if stderr != nil {
		fmt.Fprintf(stderr, "%s [%s] %s\n", e.Time.Format("2006-01-02T15:04:05.000Z"), subsystem, msg)
	}

	if l.file != nil {
		if l.filter == nil || l.filter[subsystem] {
			l.fileLog.Printf("%s [%s] %s", e.Time.Format("2006-01-02T15:04:05.000Z"), subsystem, msg)
		}
	}
}

// Func returns a non-nil log function scoped to a subsystem.
func (l *Logger) Func(subsystem string) func(string, ...any) {
	return func(format string, args ...any) {
		l.Log(subsystem, format, args...)
	}
}

// Entries returns ring buffer entries filtered by subsystem ("" = all), oldest first.
func (l *Logger) Entries(subsystem string) []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()

	var count int
	if l.full {
		count = l.size
	} else {
		count = l.pos
	}

	raw := make([]Entry, count)
	if l.full {
		n := copy(raw, l.entries[l.pos:])
		copy(raw[n:], l.entries[:l.pos])
	} else {
		copy(raw, l.entries[:l.pos])
	}

	if subsystem == "" {
		return raw
	}

	out := make([]Entry, 0, len(raw)/2)
	for _, e := range raw {
		if e.Subsystem == subsystem {
			out = append(out, e)
		}
	}
	return out
}

// Subsystems returns distinct subsystem tags currently in the ring buffer.
func (l *Logger) Subsystems() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	var count int
	if l.full {
		count = l.size
	} else {
		count = l.pos
	}

	seen := make(map[string]bool)
	for i := 0; i < count; i++ {
		s := l.entries[i].Subsystem
		if s != "" {
			seen[s] = true
		}
	}

	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	return out
}

// FileEnabled returns true if file output is active.
func (l *Logger) FileEnabled() bool {
	return l.file != nil
}
