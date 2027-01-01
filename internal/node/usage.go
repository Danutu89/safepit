package node

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/metrics"
	"github.com/Danutu89/safepit/internal/proto"
)

// meter counts how long each sandbox of the node ran and its traffic, by the
// hour, in totals that only grow. They are on the disk before the gateway hears
// of them, so a node that starts again goes on from there, and stay until the
// gateway has them and the hour is over.
type meter struct {
	log     *slog.Logger
	path    string // "" without a StateDir: the count ends with the node
	now     func() time.Time
	metrics *metrics.Node // hears of the traffic of all together

	saving sync.Mutex // one writer of the file at a time
	// write puts the file on the disk; writeDurable, except in tests.
	write func(path string, b []byte) error
	// saved is closed when the save that a heartbeat started ends; nil while
	// none runs. Under mu.
	saved chan struct{}

	mu sync.Mutex
	usageFile
	changed bool // since the last save
	savedAt time.Time
	failed  bool // the last save, which was logged
	told    map[usageKey]proto.UsageTotal
}

// usageFile is what the meter keeps.
type usageFile struct {
	// Source tells this count from another one that this node began, when it
	// found no file.
	Source string `json:"source"`
	// Floor is the first hour that may still get a total. What ran before it is
	// with the gateway, and must not begin again at zero if the clock goes back.
	Floor int64        `json:"floor"`
	Rows  []usageCount `json:"rows"`

	at map[usageKey]int // of each row in Rows
}

type usageKey struct {
	sandbox          string
	hour             int64 // since 1970
	vcpus, memoryMiB int
}

type usageCount struct {
	Sandbox   string        `json:"sandbox"`
	Hour      int64         `json:"hour"`
	VCPUs     int           `json:"vcpus"`
	MemoryMiB int           `json:"memory_mib"`
	Active    time.Duration `json:"active_ns"`
	In        int64         `json:"bytes_in"`
	Out       int64         `json:"bytes_out"`
}

func (c usageCount) key() usageKey { return usageKey{c.Sandbox, c.Hour, c.VCPUs, c.MemoryMiB} }

func (c usageCount) total() proto.UsageTotal {
	return proto.UsageTotal{SandboxID: c.Sandbox, Hour: time.Unix(c.Hour*3600, 0).UTC(), VCPUs: c.VCPUs, MemoryMiB: c.MemoryMiB,
		ActiveMs: c.Active.Milliseconds(), EgressBytesIn: c.In, EgressBytesOut: c.Out}
}

const (
	// usageSaveEvery is how much a crash may lose, also when the gateway doesn't
	// answer.
	usageSaveEvery = 10 * time.Second
	// usageSaveWait is how long a heartbeat waits for the count to be on the
	// disk. Past it, it goes without the count.
	usageSaveWait = time.Second
	// maxUsageTold bounds one heartbeat, whose body the gateway reads up to 1 MiB.
	maxUsageTold = 2000
	// maxUsageRows bounds what is kept for a gateway that never takes it.
	maxUsageRows = 50_000
)

// metered is what the meter knows of an entry. Under meter.mu.
type metered struct {
	since   time.Time // counted up to here; zero while it doesn't run
	in, out int64     // of the proxy, counted already

	allowed, denied int64 // of the proxy, that the metrics know
}

func newMeter(path string, log *slog.Logger) *meter {
	m := &meter{path: path, log: log, now: time.Now, told: map[usageKey]proto.UsageTotal{}}
	if path != "" {
		b, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(b, &m.usageFile)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Error("the count of how long sandboxes ran can't be read; it is kept aside and begins again", "file", path+".bad", "err", err)
			if err := os.Rename(path, path+".bad"); err != nil {
				log.Error("the file of the count could not be moved", "file", path, "err", err)
			}
			m.usageFile = usageFile{}
		}
	}
	if m.Source == "" {
		b := make([]byte, 8)
		rand.Read(b)
		m.usageFile = usageFile{Source: hex.EncodeToString(b)}
	}
	m.index()
	return m
}

func (m *meter) index() {
	m.at = make(map[usageKey]int, len(m.Rows))
	for i, r := range m.Rows {
		m.at[r.key()] = i
	}
}

// moved counts e up to now, and from now on only if it is running.
func (m *meter) moved(e *entry, state string) {
	if m == nil {
		return // see entry.meter
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.count(e, now)
	if state != proto.StateRunning {
		e.metered.since = time.Time{}
	} else if e.metered.since.IsZero() {
		e.metered.since = now
	}
}

// upTo counts all of es up to now.
func (m *meter) upTo(es ...*entry) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for _, e := range es {
		if e.meter != nil {
			m.count(e, now)
		}
	}
}

func (m *meter) count(e *entry, now time.Time) {
	var size proto.Size
	if s := e.sizes.Load(); s != nil {
		size = s.now
	}
	k := usageKey{sandbox: e.id, hour: now.Unix() / 3600, vcpus: size.VCPUs, memoryMiB: size.MemoryMiB}
	if in, out := e.bytes(); in != e.metered.in || out != e.metered.out {
		r := m.row(k)
		r.In += in - e.metered.in
		r.Out += out - e.metered.out
		m.metrics.Traffic(in-e.metered.in, out-e.metered.out)
		e.metered.in, e.metered.out = in, out
	}
	if m.metrics != nil {
		allowed, denied := e.proxy.Stats()
		m.metrics.Egress(allowed-e.metered.allowed, denied-e.metered.denied)
		e.metered.allowed, e.metered.denied = allowed, denied
	}
	if e.metered.since.IsZero() {
		return
	}
	// How long is by the clock that doesn't jump; which hours, by the other one,
	// back from now.
	ran := now.Sub(e.metered.since)
	e.metered.since = now
	for end := now.UnixNano(); ran > 0; {
		k.hour = (end - 1) / int64(time.Hour)
		part := min(ran, time.Duration(end-k.hour*int64(time.Hour)))
		m.row(k).Active += part
		ran -= part
		end -= int64(part)
	}
}

// row is valid until the next call.
func (m *meter) row(k usageKey) *usageCount {
	m.changed = true
	k.hour = max(k.hour, m.Floor)
	i, ok := m.at[k]
	if !ok {
		if len(m.Rows) >= maxUsageRows {
			m.drop()
		}
		i = len(m.Rows)
		m.at[k] = i
		m.Rows = append(m.Rows, usageCount{Sandbox: k.sandbox, Hour: k.hour, VCPUs: k.vcpus, MemoryMiB: k.memoryMiB})
	}
	return &m.Rows[i]
}

// drop makes room by forgetting the oldest hours.
func (m *meter) drop() {
	m.log.Error("the gateway never took what sandboxes used, and the oldest of it is forgotten", "rows", len(m.Rows)/10)
	slices.SortFunc(m.Rows, byHour)
	m.Rows = slices.Delete(m.Rows, 0, len(m.Rows)/10)
	m.index()
}

func byHour(a, b usageCount) int {
	return cmp.Or(cmp.Compare(a.Hour, b.Hour), cmp.Compare(a.Sandbox, b.Sandbox), cmp.Compare(a.VCPUs, b.VCPUs), cmp.Compare(a.MemoryMiB, b.MemoryMiB))
}

// news is what the gateway doesn't have yet, the oldest first.
func (m *meter) news() *proto.NodeUsage {
	m.mu.Lock()
	defer m.mu.Unlock()
	var rows []usageCount
	for _, r := range m.Rows {
		if t := r.total(); t != m.told[r.key()] && (t.ActiveMs > 0 || t.EgressBytesIn > 0 || t.EgressBytesOut > 0) {
			rows = append(rows, r)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	slices.SortFunc(rows, byHour)
	u := &proto.NodeUsage{Source: m.Source}
	for _, r := range rows[:min(len(rows), maxUsageTold)] {
		u.Totals = append(u.Totals, r.total())
	}
	return u
}

// taken notes that the gateway has u, and forgets the hours that are over.
func (m *meter) taken(u *proto.NodeUsage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if u != nil {
		for _, t := range u.Totals {
			m.told[usageKey{t.SandboxID, t.Hour.Unix() / 3600, t.VCPUs, t.MemoryMiB}] = t
		}
	}
	hour, n := m.now().Unix()/3600, len(m.Rows)
	m.Rows = slices.DeleteFunc(m.Rows, func(r usageCount) bool {
		t := r.total()
		told, ok := m.told[r.key()]
		nothing := t.ActiveMs == 0 && t.EgressBytesIn == 0 && t.EgressBytesOut == 0
		if r.Hour >= hour || !(nothing || ok && told == t) {
			return false
		}
		delete(m.told, r.key())
		m.Floor = max(m.Floor, r.Hour+1)
		return true
	})
	if len(m.Rows) != n {
		m.changed = true
		m.index()
	}
}

// save writes the count to the disk, when it changed.
func (m *meter) save() {
	m.saving.Lock()
	defer m.saving.Unlock()
	m.mu.Lock()
	m.savedAt = time.Now()
	if m.path == "" || !m.changed {
		m.mu.Unlock()
		return
	}
	m.changed = false
	b, err := json.Marshal(m.usageFile)
	m.mu.Unlock()
	if err == nil {
		err = os.MkdirAll(filepath.Dir(m.path), 0o700)
	}
	if err == nil {
		if m.write != nil {
			err = m.write(m.path, b)
		} else {
			err = writeDurable(m.path, b, os.Rename)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.changed = true
		if !m.failed {
			m.log.Error("how long sandboxes ran can't be saved: what is counted from now on is lost if the node stops", "file", m.path, "err", err)
		}
	}
	m.failed = err != nil
}

// retire has it count and save nothing more: another process does.
func (m *meter) retire() {
	m.saving.Lock()
	defer m.saving.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.path = ""
}

func (m *meter) saveDue() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return time.Since(m.savedAt) >= usageSaveEvery
}

// saveSoon has do count and save in the background, unless a save that it
// started still runs, and returns what is closed when that one ends. A disk that
// holds an fsync for minutes holds only that save, and at most one.
func (m *meter) saveSoon(do func()) <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.saved == nil {
		done := make(chan struct{})
		m.saved = done
		go func() {
			do()
			m.mu.Lock()
			m.saved = nil
			m.mu.Unlock()
			close(done)
		}()
	}
	return m.saved
}

// meterAll counts every sandbox up to now, and saves the count.
func (n *Node) meterAll() {
	n.mu.Lock()
	es := make([]*entry, 0, len(n.sbx))
	for _, e := range n.sbx {
		es = append(es, e)
	}
	n.mu.Unlock()
	n.meter.upTo(es...)
	n.meter.save()
}
