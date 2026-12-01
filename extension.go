package main

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed ext/background.js ext/content.js ext/content_main.js
var extensionFiles embed.FS

var nextExtensionJobID atomic.Uint64

type extensionCaptureEvent struct {
	JobID          string            `json:"job_id,omitempty"`
	URL            string            `json:"url"`
	TabID          int               `json:"tab_id"`
	FrameID        int               `json:"frame_id"`
	RequestID      string            `json:"request_id"`
	Type           string            `json:"type"`
	Initiator      string            `json:"initiator,omitempty"`
	RequestHeaders map[string]string `json:"request_headers,omitempty"`
}

type extensionCaptureSession struct {
	jobID    string
	startURL string
	hasTabID bool
	tabID    int
	trackURL func(string)
}

type extensionCaptureHub struct {
	mu       sync.Mutex
	sessions map[*extensionCaptureSession]struct{}
}

type extensionJob struct {
	JobID            string            `json:"job_id"`
	URL              string            `json:"url"`
	WaitMs           int               `json:"wait_ms"`
	TimeoutMs        int               `json:"timeout_ms"`
	LocalStorage     map[string]string `json:"local_storage,omitempty"`
	Headers          map[string]string `json:"headers,omitempty"`
	Actions          []BrowserAction   `json:"actions,omitempty"`
	CloseTab         bool              `json:"close_tab"`
	Stream           bool              `json:"stream"`
	Debug            bool              `json:"debug"`
	IsHLSScrape      bool              `json:"is_hls_scrape,omitempty"`
	IsManifestScrape bool              `json:"is_manifest_scrape,omitempty"`
}

type extensionJobResult struct {
	JobID        string        `json:"job_id"`
	Content      string        `json:"content"`
	Error        string        `json:"error,omitempty"`
	M3u8URLs     []string      `json:"m3u8_urls,omitempty"`
	AllURLs      []string      `json:"all_urls,omitempty"`
	Captures     []m3u8Capture `json:"captures,omitempty"`
	AjaxCaptures []ajaxCapture `json:"ajax_captures,omitempty"`
}

// extensionCommand is the reply to GET /extension-command.
type extensionCommand struct {
	Job   *extensionJob `json:"job,omitempty"`
	Abort []string      `json:"abort,omitempty"`
}

func newExtensionCaptureHub() *extensionCaptureHub {
	return &extensionCaptureHub{sessions: make(map[*extensionCaptureSession]struct{})}
}

func (h *extensionCaptureHub) register(jobID, startURL string, trackURL func(string)) func() {
	s := &extensionCaptureSession{
		jobID:    jobID,
		startURL: normalizeCapturedURL(startURL, ""),
		trackURL: trackURL,
	}
	h.mu.Lock()
	h.sessions[s] = struct{}{}
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		delete(h.sessions, s)
		h.mu.Unlock()
	}
}

func (h *extensionCaptureHub) capture(ev extensionCaptureEvent) {
	if ev.URL == "" || ev.TabID < 0 {
		return
	}
	normalized := normalizeCapturedURL(ev.URL, "")
	var trackers []func(string)
	h.mu.Lock()
	for s := range h.sessions {
		if s.jobID != "" {
			if s.jobID == ev.JobID {
				trackers = append(trackers, s.trackURL)
			}
			continue
		}
		if s.hasTabID {
			if s.tabID == ev.TabID {
				trackers = append(trackers, s.trackURL)
			}
			continue
		}
		if ev.Type == "main_frame" && sameCapturedURL(normalized, s.startURL) {
			s.hasTabID = true
			s.tabID = ev.TabID
			trackers = append(trackers, s.trackURL)
		}
	}
	h.mu.Unlock()
	for _, fn := range trackers {
		fn(ev.URL)
	}
}

func newExtensionToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

type extensionOptions struct {
	Token   string
	MaxJobs int
	MaxJob  time.Duration
}

func jsString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// ensureCaptureExtension writes the capture extension to a temp directory. The
// JavaScript lives in ext/*.js (embedded in the binary); only background.js has
// per-run values substituted in.
func ensureCaptureExtension(serverAddr string, opts extensionOptions) (string, error) {
	portPart := strings.TrimPrefix(serverAddr, ":")
	dir := filepath.Join(os.TempDir(), fmt.Sprintf("webmediautil-ext-%s", portPart))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	apiBase := "http://127.0.0.1" + serverAddr

	manifest := `{
  "manifest_version": 3,
  "name": "WebMediaUtil Capture",
  "version": "1.1.0",
  "permissions": ["webRequest", "declarativeNetRequest", "tabs", "scripting"],
  "host_permissions": ["<all_urls>"],
  "background": { "service_worker": "background.js" },
  "content_scripts": [
    {
      "matches": ["<all_urls>"],
      "js": ["content_main.js"],
      "run_at": "document_start",
      "all_frames": true,
      "world": "MAIN"
    },
    {
      "matches": ["<all_urls>"],
      "js": ["content.js"],
      "run_at": "document_start",
      "all_frames": true
    }
  ]
}`

	maxJobs := opts.MaxJobs
	if maxJobs < 1 {
		maxJobs = 1
	}
	maxJob := opts.MaxJob
	if maxJob <= 0 {
		maxJob = 2 * time.Minute
	}
	bg, err := extensionFiles.ReadFile("ext/background.js")
	if err != nil {
		return "", err
	}
	background := strings.NewReplacer(
		"__API_BASE__", jsString(apiBase),
		"__TOKEN__", jsString(opts.Token),
		"__MAX_JOBS__", strconv.Itoa(maxJobs),
		"__MAX_JOB_MS__", strconv.FormatInt(maxJob.Milliseconds(), 10),
	).Replace(string(bg))

	write := func(name string, data []byte) error {
		return os.WriteFile(filepath.Join(dir, name), data, 0o600)
	}
	if err := write("manifest.json", []byte(manifest)); err != nil {
		return "", err
	}
	if err := write("background.js", []byte(background)); err != nil {
		return "", err
	}
	for _, name := range []string{"content_main.js", "content.js"} {
		data, err := extensionFiles.ReadFile("ext/" + name)
		if err != nil {
			return "", err
		}
		if err := write(name, data); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// jobRun is everything one extension job produced, already capped.
type jobRun struct {
	result   extensionJobResult
	m3u8URLs []string
	allURLs  []string
	captures []m3u8Capture
}

// dispatchJob hands one job to the extension and waits for it. It never holds a
// tab slot beyond the job's real lifetime: the slot belongs to the job hub (see
// extensionJobHub), not to the HTTP handler.
func dispatchJob(ctx context.Context, req TaskRequest, captureHub *extensionCaptureHub, jobHub *extensionJobHub, emit func(StreamEvent), jobDebug, manifest bool, ceiling time.Duration) (jobRun, error) {
	var (
		run jobRun
		mu  sync.Mutex
	)

	trackURL := func(u string) {
		u = normalizeCapturedURL(u, req.URL)
		if u == "" {
			return
		}
		isMedia := !manifest && isMediaCandidateURL(u)
		mu.Lock()
		if len(run.allURLs) < maxTrackedURLs {
			run.allURLs = append(run.allURLs, u)
		}
		if isMedia && len(run.m3u8URLs) < maxMediaURLs {
			run.m3u8URLs = append(run.m3u8URLs, u)
		}
		mu.Unlock()
		if emit != nil {
			emit(StreamEvent{Type: "url", URL: u, IsMedia: isMedia})
		}
	}

	jobID := fmt.Sprintf("%d-%d", time.Now().UnixNano(), nextExtensionJobID.Add(1))
	unregister := captureHub.register(jobID, req.URL, trackURL)
	defer unregister()

	resultCh, err := jobHub.submit(&extensionJob{
		JobID:            jobID,
		URL:              req.URL,
		WaitMs:           req.WaitMs,
		TimeoutMs:        jobTimeoutMs(req.WaitMs, req.Actions, ceiling),
		LocalStorage:     req.LocalStorage,
		Headers:          req.Headers,
		Actions:          req.Actions,
		CloseTab:         true,
		Stream:           emit != nil,
		Debug:            jobDebug,
		IsHLSScrape:      req.IsHLSScrape,
		IsManifestScrape: manifest,
	})
	if err != nil {
		return run, err
	}

	var result extensionJobResult
	select {
	case result = <-resultCh:
	case <-ctx.Done():
		jobHub.abandon(jobID)
		unregister()
		mu.Lock()
		defer mu.Unlock()
		run.m3u8URLs, run.allURLs = dedupe(run.m3u8URLs), dedupe(run.allURLs)
		return run, ctx.Err()
	}
	unregister()

	if len(result.Content) > maxContentBytes {
		result.Content = result.Content[:maxContentBytes]
	}
	for _, u := range extractCandidateURLs(result.Content, req.URL) {
		trackURL(u)
	}

	mu.Lock()
	defer mu.Unlock()
	run.m3u8URLs = dedupe(append(run.m3u8URLs, capStrings(result.M3u8URLs, maxMediaURLs)...))
	run.allURLs = dedupe(append(run.allURLs, capStrings(result.AllURLs, maxTrackedURLs)...))
	run.m3u8URLs = capStrings(run.m3u8URLs, maxMediaURLs)
	run.allURLs = capStrings(run.allURLs, maxTrackedURLs)
	if len(result.Captures) > maxCaptureEntries {
		result.Captures = result.Captures[:maxCaptureEntries]
	}
	run.captures = result.Captures
	run.result = result
	if result.Error != "" {
		return run, errors.New(result.Error)
	}
	return run, nil
}

func scrapeExtension(ctx context.Context, req TaskRequest, captureHub *extensionCaptureHub, jobHub *extensionJobHub, emit func(StreamEvent), ceiling time.Duration) (string, []string, []string, []m3u8Capture, error) {
	run, err := dispatchJob(ctx, req, captureHub, jobHub, emit, req.Debug || req.IncludeHeaders, false, ceiling)
	if errors.Is(err, errBusy) || errors.Is(err, errDraining) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "", run.m3u8URLs, run.allURLs, nil, err
	}
	return run.result.Content, run.m3u8URLs, run.allURLs, run.captures, err
}

// scrapeManifestExtension is like scrapeExtension but also returns the AJAX
// response bodies captured by the extension's fetch/XHR patch.
func scrapeManifestExtension(ctx context.Context, req TaskRequest, captureHub *extensionCaptureHub, jobHub *extensionJobHub, ceiling time.Duration) (string, []string, []ajaxCapture, error) {
	run, err := dispatchJob(ctx, req, captureHub, jobHub, nil, true, true, ceiling)
	ajax := capAjax(run.result.AjaxCaptures)
	return run.result.Content, run.allURLs, ajax, err
}

// capAjax enforces the count and byte ceilings on captured response bodies.
func capAjax(in []ajaxCapture) []ajaxCapture {
	out := make([]ajaxCapture, 0, minInt(len(in), maxAjaxCaptures))
	total := 0
	for _, c := range in {
		if len(out) >= maxAjaxCaptures {
			break
		}
		if len(c.Body) > maxResponseBodyScanBytes {
			c.Body, c.Truncated = c.Body[:maxResponseBodyScanBytes], true
		}
		if total+len(c.Body) > maxAjaxTotalBytes {
			break
		}
		total += len(c.Body)
		out = append(out, c)
	}
	return out
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
