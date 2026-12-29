package vmacceptance

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// Row is one acceptance item's recorded outcome. Command and Summary are what
// the issue asks for: one command and one output summary per item, not a full
// log.
type Row struct {
	Item    int
	Name    string
	Status  string // PASS, SKIP
	Command string
	Summary string
	At      time.Time
}

// Evidence collects the rows and writes them to a Markdown file when a path was
// configured. A nil Evidence is not used; NewEvidence always returns one.
type Evidence struct {
	mu   sync.Mutex
	path string
	rows []Row
}

// NewEvidence returns a collector that persists to path when path is non-empty.
func NewEvidence(path string) *Evidence {
	return &Evidence{path: path}
}

// Pass records a satisfied item.
func (e *Evidence) Pass(item int, name, command, summary string) {
	e.record(item, name, "PASS", command, summary)
}

// Manual records a case whose automated half ran or is covered elsewhere but
// whose user-facing or procedural half has to be recorded by hand in the issue.
func (e *Evidence) Manual(item int, name, command, note string) {
	e.record(item, name, "MANUAL", command, note)
}

// Skip records an item that could not run in this cluster, with the reason.
func (e *Evidence) Skip(item int, name, reason string) {
	e.record(item, name, "SKIP", "-", reason)
}

func (e *Evidence) record(item int, name, status, command, summary string) {
	clean := func(s string) string {
		s = strings.TrimSpace(s)
		s = strings.ReplaceAll(s, "\n", " ")
		s = strings.ReplaceAll(s, "|", "\\|")
		if len(s) > 400 {
			s = s[:400] + "…"
		}
		return s
	}
	row := Row{
		Item: item, Name: name, Status: status,
		Command: clean(command), Summary: clean(summary), At: time.Now().UTC(),
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rows = append(e.rows, row)
	if e.path != "" {
		_ = os.WriteFile(e.path, []byte(e.renderLocked()), 0o644)
	}
}

// Flush writes the current report to the configured path (if any). The file is
// also written on every record, so this is only needed for an empty report.
func (e *Evidence) Flush() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.path == "" {
		return nil
	}
	return os.WriteFile(e.path, []byte(e.renderLocked()), 0o644)
}

// Rows returns a copy of what has been recorded.
func (e *Evidence) Rows() []Row {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Row, len(e.rows))
	copy(out, e.rows)
	return out
}

// Render renders the Markdown report.
func (e *Evidence) Render() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.renderLocked()
}

func (e *Evidence) renderLocked() string {
	var b strings.Builder
	b.WriteString("# VMEnvironment P2 acceptance evidence\n\n")
	b.WriteString("| Item | Case | Status | Command | Output summary | Recorded (UTC) |\n")
	b.WriteString("|---:|---|---|---|---|---|\n")
	for _, r := range e.rows {
		fmt.Fprintf(&b, "| %d | %s | %s | `%s` | %s | %s |\n",
			r.Item, r.Name, r.Status, r.Command, r.Summary, r.At.Format(time.RFC3339))
	}
	b.WriteString("\nItems without a row in this file did not run. Items 3 (portal VNC/serial login in a browser), " +
		"16 (air-gapped install and upgrade drill) and 18 (node-failure rebuild) include manual steps; see " +
		"test/e2e/vmacceptance/README.md for their runbook and record their evidence in the issue.\n")
	return b.String()
}
