package proto

import "time"

// The logs of a sandbox: what its start hooks and background processes print.
// Its node keeps the end of it outside the sandbox, so it can be read while
// that sleeps, and for a while after it is gone.

// The sources of a LogEntry. That of a start hook is LogHook and its file name.
const (
	LogExec = "exec"
	LogHook = "start.d/"
)

// MaxLogEntries is the most that limit may be, and DefaultLogEntries what it is
// without.
const (
	MaxLogEntries     = 1000
	DefaultLogEntries = 200
)

// LogEntry is what one process printed within a moment.
type LogEntry struct {
	Cursor string    `json:"cursor"`
	Time   time.Time `json:"time" doc:"When the node read it"`
	Source string    `json:"source" doc:"start.d/<file> for a start hook, exec for a background process"`
	PID    int       `json:"pid,omitempty"`
	Text   string    `json:"text" doc:"stdout and stderr together, often several lines or a part of one"`
	Lost   int64     `json:"lost_bytes,omitempty" doc:"Missing before the text: it printed too fast"`
}

// LogPage is the answer of GET /v1/sandboxes/{id}/logs.
type LogPage struct {
	Entries []LogEntry `json:"entries"`
	Cursor  string     `json:"cursor" doc:"The next after, also when there are no entries"`
	More    bool       `json:"more" doc:"Ask again at once"`
	Missed  bool       `json:"missed,omitempty" doc:"What came right after the cursor was deleted to make room"`
	Ended   bool       `json:"ended,omitempty" doc:"The sandbox is gone: nothing more will come"`
}

// GuestLogsRequest asks a guest for what its processes printed.
type GuestLogsRequest struct {
	// After is the Cursor of the last answer: only the guest knows what is in it.
	After string `json:"after,omitempty"`
	// Skip leaves out all that was printed until now.
	Skip bool `json:"skip,omitempty"`
	// Behind is how many of the last bytes of each process are wanted; 0 is all.
	Behind int64 `json:"behind,omitempty"`
	// WaitMs is how long to wait for something to be printed.
	WaitMs int `json:"wait_ms,omitempty"`
}

// MaxGuestLogParts is how many parts a GuestLogs may have.
const MaxGuestLogParts = 256

// GuestLogs is its answer.
type GuestLogs struct {
	Cursor string         `json:"cursor"`
	Parts  []GuestLogPart `json:"parts"`
	More   bool           `json:"more,omitempty"`
}

// GuestLogPart is a part of the output of one process.
type GuestLogPart struct {
	Source string `json:"source"`
	PID    int    `json:"pid"`
	Data   []byte `json:"data"`
	Lost   int64  `json:"lost,omitempty"`
}
