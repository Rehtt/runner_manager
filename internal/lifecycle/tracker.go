package lifecycle

import (
	"sync"
	"time"

	"github.com/rehtt/runner_manager/internal/provider"
)

const (
	StatusPending    = "pending"
	StatusRegistered = "registered"
)

type Tracked struct {
	ID         string
	Provider   string
	Region     string
	ChargeType string
	JobID      int64
	CreatedAt  time.Time
	SeenRunner bool
}

type Tracker struct {
	mu      sync.Mutex
	items   map[string]*Tracked
	jobSeen map[int64]string
}

func NewTracker() *Tracker {
	return &Tracker{
		items:   map[string]*Tracked{},
		jobSeen: map[int64]string{},
	}
}

func (t *Tracker) Add(inst provider.Instance, jobID int64) *Tracked {
	t.mu.Lock()
	defer t.mu.Unlock()
	tr := &Tracked{
		ID:         inst.ID,
		Provider:   inst.Provider,
		Region:     inst.Region,
		ChargeType: string(inst.ChargeType),
		JobID:      jobID,
		CreatedAt:  inst.CreatedAt,
	}
	if tr.CreatedAt.IsZero() {
		tr.CreatedAt = time.Now()
	}
	t.items[inst.ID] = tr
	if jobID != 0 {
		t.jobSeen[jobID] = inst.ID
	}
	return tr
}

func (t *Tracker) Adopt(inst provider.Instance) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.items[inst.ID]; ok {
		return
	}
	created := inst.CreatedAt
	if created.IsZero() {
		created = time.Now()
	}
	t.items[inst.ID] = &Tracked{
		ID:         inst.ID,
		Provider:   inst.Provider,
		Region:     inst.Region,
		ChargeType: string(inst.ChargeType),
		CreatedAt:  created,
	}
}

func (t *Tracker) Get(id string) (*Tracked, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	tr, ok := t.items[id]
	if !ok {
		return nil, false
	}
	cp := *tr
	return &cp, true
}

func (t *Tracker) Remove(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.items, id)
}

func (t *Tracker) ReserveJob(jobID int64) bool {
	if jobID == 0 {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.jobSeen[jobID]; ok {
		return false
	}
	t.jobSeen[jobID] = ""
	return true
}

func (t *Tracker) ReleaseJob(jobID int64) {
	if jobID == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if id, ok := t.jobSeen[jobID]; ok && id == "" {
		delete(t.jobSeen, jobID)
	}
}

func (t *Tracker) Snapshot() []Tracked {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Tracked, 0, len(t.items))
	for _, tr := range t.items {
		out = append(out, *tr)
	}
	return out
}

func (t *Tracker) MarkSeen(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if tr, ok := t.items[id]; ok {
		tr.SeenRunner = true
	}
}
