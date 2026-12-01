package main

import (
	"errors"
	"strings"
	"sync"
	"time"
)

var (
	errBusy     = errors.New("server busy, try again shortly")
	errDraining = errors.New("browser is being recycled, try again shortly")
)

type jobPhase int

const (
	phaseQueued jobPhase = iota
	phaseRunning
)

type trackedJob struct {
	job        *extensionJob
	phase      jobPhase
	startedAt  time.Time
	deadline   time.Time // hard: the slot is force-released after this
	resultCh   chan extensionJobResult
	missedPoll int // consecutive extension polls that did not list this job as active
}

// extensionJobHub is the single owner of "how many tabs may exist".
//
// A slot is taken in submit() and is released ONLY when the job is really over:
//   - the extension reports a result (which it does after closing the tab), or
//   - the job was still queued and the HTTP request gave up, or
//   - the extension stopped listing the job as active (lost it), or
//   - the hard deadline passed, or the browser died.
//
// It is NOT released just because the HTTP request timed out or the client hung
// up. The old code did exactly that, so a retrying client could open far more
// tabs than -max-tabs while earlier tabs were still alive in the browser.
type extensionJobHub struct {
	mu         sync.Mutex
	maxJobs    int
	jobTimeout time.Duration
	jobs       map[string]*trackedJob
	queue      []*trackedJob
	aborts     map[string]struct{}
	draining   bool
	completed  uint64 // jobs finished since the current browser process started
	total      uint64
	lastPoll   time.Time
	extTabs    int
	extTabsAt  time.Time
}

func newExtensionJobHub(maxJobs int, jobTimeout time.Duration) *extensionJobHub {
	if maxJobs < 1 {
		maxJobs = 1
	}
	return &extensionJobHub{
		maxJobs:    maxJobs,
		jobTimeout: jobTimeout,
		jobs:       make(map[string]*trackedJob),
		aborts:     make(map[string]struct{}),
		extTabs:    -1,
	}
}

func (h *extensionJobHub) submit(job *extensionJob) (<-chan extensionJobResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.draining {
		return nil, errDraining
	}
	if len(h.jobs) >= h.maxJobs {
		return nil, errBusy
	}
	tj := &trackedJob{
		job:      job,
		deadline: time.Now().Add(h.jobTimeout + hardDeadlineGrace),
		resultCh: make(chan extensionJobResult, 1),
	}
	h.jobs[job.JobID] = tj
	h.queue = append(h.queue, tj)
	return tj.resultCh, nil
}

// available is a cheap, racy pre-check used only to choose an HTTP status early.
func (h *extensionJobHub) available() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.draining {
		return errDraining
	}
	if len(h.jobs) >= h.maxJobs {
		return errBusy
	}
	return nil
}

// poll is the extension's heartbeat. It reports what the extension is doing and
// receives (a) jobs to abort and (b) at most one new job, only if it has room.
func (h *extensionJobHub) poll(active []string, tabs int, want bool) (*extensionJob, []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	h.lastPoll = now
	if tabs >= 0 {
		h.extTabs, h.extTabsAt = tabs, now
	}
	activeSet := make(map[string]struct{}, len(active))
	for _, id := range active {
		activeSet[id] = struct{}{}
	}

	// A running job the extension no longer knows about (service worker restart,
	// lost state) would otherwise hold its slot until the hard deadline.
	for id, tj := range h.jobs {
		if tj.phase != phaseRunning || now.Sub(tj.startedAt) < 5*time.Second {
			continue
		}
		if _, ok := activeSet[id]; ok {
			tj.missedPoll = 0
			continue
		}
		tj.missedPoll++
		if tj.missedPoll >= 3 {
			h.finishLocked(tj, extensionJobResult{JobID: id, Error: "browser extension lost the job"})
		}
	}

	var aborts []string
	for id := range h.aborts {
		if _, ok := activeSet[id]; ok {
			aborts = append(aborts, id)
		}
	}

	if want && len(h.queue) > 0 {
		tj := h.queue[0]
		h.queue[0] = nil
		h.queue = h.queue[1:]
		tj.phase = phaseRunning
		tj.startedAt = now
		return tj.job, aborts
	}
	return nil, aborts
}

func (h *extensionJobHub) complete(result extensionJobResult) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	tj := h.jobs[result.JobID]
	if tj == nil {
		return false
	}
	h.finishLocked(tj, result)
	return true
}

// abandon is called when the HTTP request stops caring (timeout / disconnect).
func (h *extensionJobHub) abandon(jobID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	tj := h.jobs[jobID]
	if tj == nil {
		return
	}
	if tj.phase == phaseQueued {
		h.removeFromQueueLocked(tj)
		h.dropLocked(tj)
		return
	}
	// Tab is (or may be) open: tell the extension to close it and keep the slot
	// until it confirms.
	h.aborts[jobID] = struct{}{}
}

// reap force-releases jobs past their hard deadline.
func (h *extensionJobHub) reap(now time.Time) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, tj := range h.jobs {
		if now.After(tj.deadline) {
			h.removeFromQueueLocked(tj)
			h.finishLocked(tj, extensionJobResult{JobID: tj.job.JobID, Error: "job exceeded its hard deadline"})
			n++
		}
	}
	return n
}

// failAll is used when the browser process dies or is recycled.
func (h *extensionJobHub) failAll(reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.queue = nil
	for _, tj := range h.jobs {
		h.finishLocked(tj, extensionJobResult{JobID: tj.job.JobID, Error: reason})
	}
}

func (h *extensionJobHub) setDraining(v bool) {
	h.mu.Lock()
	h.draining = v
	h.mu.Unlock()
}

// browserStarted is called when a fresh browser process comes up.
func (h *extensionJobHub) browserStarted() {
	h.mu.Lock()
	h.draining = false
	h.completed = 0
	h.extTabs = -1
	h.mu.Unlock()
}

func (h *extensionJobHub) activeCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.jobs)
}

type hubStats struct {
	Active         int
	Queued         int
	MaxJobs        int
	Draining       bool
	CompletedSince uint64
	Total          uint64
	ExtensionTabs  int
	LastPollAgo    time.Duration
}

func (h *extensionJobHub) stats() hubStats {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := hubStats{
		Active:         len(h.jobs),
		Queued:         len(h.queue),
		MaxJobs:        h.maxJobs,
		Draining:       h.draining,
		CompletedSince: h.completed,
		Total:          h.total,
		ExtensionTabs:  h.extTabs,
		LastPollAgo:    -1,
	}
	if !h.lastPoll.IsZero() {
		s.LastPollAgo = time.Since(h.lastPoll).Round(time.Millisecond)
	}
	return s
}

// ── helpers (callers hold h.mu) ────────────────────────────────────────────

func (h *extensionJobHub) finishLocked(tj *trackedJob, r extensionJobResult) {
	r.JobID = tj.job.JobID
	tj.resultCh <- r // buffered(1); the job leaves the map below, so this is the only send
	h.completed++
	h.total++
	h.dropLocked(tj)
}

func (h *extensionJobHub) dropLocked(tj *trackedJob) {
	delete(h.jobs, tj.job.JobID)
	delete(h.aborts, tj.job.JobID)
}

func (h *extensionJobHub) removeFromQueueLocked(tj *trackedJob) {
	for i, q := range h.queue {
		if q == tj {
			h.queue = append(h.queue[:i], h.queue[i+1:]...)
			return
		}
	}
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	if len(parts) > 256 {
		parts = parts[:256]
	}
	return parts
}
