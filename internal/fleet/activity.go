package fleet

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/JustVugg/bunshin/internal/engine"
)

// Event is one thing that happened on a desktop.
type Event struct {
	Seq     int64     `json:"seq"`
	Time    time.Time `json:"time"`
	Desktop string    `json:"desktop"`
	Source  string    `json:"source"` // mcp, cli, console, human, fleet
	Action  string    `json:"action"`
	Detail  string    `json:"detail,omitempty"`
}

// Activity is the record of what agents and people did: the latest events in memory for
// the console, and all of them appended to activity.jsonl.
type Activity struct {
	mu     sync.Mutex
	events []Event
	seq    int64
	file   *os.File
}

func newActivity() *Activity {
	a := &Activity{}
	os.MkdirAll(engine.Home(), 0o700)
	a.file, _ = os.OpenFile(filepath.Join(engine.Home(), "activity.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	return a
}

// Add records an event.
func (a *Activity) Add(desktop, source, action, detail string) {
	if len(detail) > 200 {
		detail = detail[:200] + "…"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seq++
	e := Event{Seq: a.seq, Time: time.Now(), Desktop: desktop, Source: source, Action: action, Detail: detail}
	a.events = append(a.events, e)
	if len(a.events) > 500 {
		a.events = a.events[len(a.events)-500:]
	}
	if a.file != nil {
		if line, err := json.Marshal(e); err == nil {
			a.file.Write(append(line, '\n'))
		}
	}
}

// Since returns the events after a sequence number, oldest first.
func (a *Activity) Since(seq int64) []Event {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []Event{}
	for _, e := range a.events {
		if e.Seq > seq {
			out = append(out, e)
		}
	}
	return out
}
