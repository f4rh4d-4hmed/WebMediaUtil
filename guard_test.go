package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func testJob(id string) *extensionJob { return &extensionJob{JobID: id, URL: "http://x"} }

// The core regression: giving up on the HTTP request must NOT free the slot of
// a job whose tab is already open.
func TestSlotHeldUntilExtensionConfirms(t *testing.T) {
	h := newExtensionJobHub(1, time.Minute)
	if _, err := h.submit(testJob("a")); err != nil {
		t.Fatal(err)
	}
	if job, _ := h.poll(nil, 1, true); job == nil || job.JobID != "a" {
		t.Fatal("extension should receive job a")
	}
	h.abandon("a") // client timed out / disconnected
	if _, err := h.submit(testJob("b")); err != errBusy {
		t.Fatalf("slot must stay held while tab may be open, got %v", err)
	}
	if _, aborts := h.poll([]string{"a"}, 1, false); len(aborts) != 1 || aborts[0] != "a" {
		t.Fatalf("extension must be told to abort a, got %v", aborts)
	}
	if !h.complete(extensionJobResult{JobID: "a", Error: "aborted"}) {
		t.Fatal("complete should accept the ack")
	}
	if _, err := h.submit(testJob("b")); err != nil {
		t.Fatalf("slot should be free after ack, got %v", err)
	}
}

func TestAbandonQueuedFreesSlotImmediately(t *testing.T) {
	h := newExtensionJobHub(1, time.Minute)
	h.submit(testJob("a"))
	h.abandon("a")
	if _, err := h.submit(testJob("b")); err != nil {
		t.Fatalf("queued job never opened a tab; slot should be free: %v", err)
	}
}

func TestNeverMoreThanMaxJobs(t *testing.T) {
	h := newExtensionJobHub(3, time.Minute)
	ok := 0
	for i := 0; i < 50; i++ {
		if _, err := h.submit(testJob(string(rune('A' + i)))); err == nil {
			ok++
		}
	}
	if ok != 3 {
		t.Fatalf("admitted %d jobs, want 3", ok)
	}
}

func TestExtensionOnlyGetsJobWhenItHasRoom(t *testing.T) {
	h := newExtensionJobHub(2, time.Minute)
	h.submit(testJob("a"))
	if job, _ := h.poll(nil, 1, false); job != nil {
		t.Fatal("job handed out although extension said want=0")
	}
}

func TestReaperReleasesStuckJob(t *testing.T) {
	h := newExtensionJobHub(1, time.Second)
	ch, _ := h.submit(testJob("a"))
	h.poll(nil, 1, true)
	if n := h.reap(time.Now().Add(time.Second + hardDeadlineGrace + time.Second)); n != 1 {
		t.Fatalf("reaped %d, want 1", n)
	}
	if r := <-ch; r.Error == "" {
		t.Fatal("reaped job should report an error")
	}
	if _, err := h.submit(testJob("b")); err != nil {
		t.Fatal(err)
	}
}

func TestLostJobIsDetected(t *testing.T) {
	h := newExtensionJobHub(1, time.Minute)
	ch, _ := h.submit(testJob("a"))
	h.poll(nil, 1, true)
	h.jobs["a"].startedAt = time.Now().Add(-time.Minute)
	for i := 0; i < 3; i++ {
		h.poll(nil, 1, false) // extension no longer lists "a"
	}
	select {
	case r := <-ch:
		if !strings.Contains(r.Error, "lost") {
			t.Fatalf("unexpected error %q", r.Error)
		}
	default:
		t.Fatal("lost job was not failed")
	}
}

func TestFailAllAndDraining(t *testing.T) {
	h := newExtensionJobHub(2, time.Minute)
	c1, _ := h.submit(testJob("a"))
	c2, _ := h.submit(testJob("b"))
	h.poll(nil, 1, true)
	h.failAll("browser restarted")
	if (<-c1).Error == "" || (<-c2).Error == "" {
		t.Fatal("all jobs should fail")
	}
	h.setDraining(true)
	if _, err := h.submit(testJob("c")); err != errDraining {
		t.Fatalf("want errDraining, got %v", err)
	}
	h.browserStarted()
	if _, err := h.submit(testJob("c")); err != nil {
		t.Fatal(err)
	}
}

func TestValidation(t *testing.T) {
	big := strings.Repeat("a", maxURLLen+1)
	cases := []struct {
		name string
		err  error
	}{
		{"hls wait too long", validateJobInputs("http://x.com", 3_600_000, nil, nil, nil)},
		{"negative wait", validateJobInputs("http://x.com", -1, nil, nil, nil)},
		{"url too long", validateJobInputs("http://x.com/"+big, 0, nil, nil, nil)},
		{"too many actions", validateJobInputs("http://x.com", 0, nil, nil, make([]BrowserAction, maxActions+1))},
		{"wait budget", validateJobInputs("http://x.com", 15000, nil, nil, []BrowserAction{
			{Type: "wait", WaitMs: 30000}, {Type: "wait", WaitMs: 30000}})},
		{"header newline", validateJobInputs("http://x.com", 0, map[string]string{"A\r\nB": "x"}, nil, nil)},
		{"wait_ready huge", validateBrowserAction(BrowserAction{Type: "wait_ready", Selector: "a", WaitMs: 999999})},
	}
	for _, c := range cases {
		if c.err == nil {
			t.Errorf("%s: expected rejection", c.name)
		}
	}
	if err := validateJobInputs("https://x.com/a", 15000, nil, nil, []BrowserAction{{Type: "wait", WaitMs: 1000}}); err != nil {
		t.Errorf("valid request rejected: %v", err)
	}
}

func TestBodyLimit(t *testing.T) {
	h := handleScrapeHLS(nil, Config{Timeout: time.Second}, newExtensionCaptureHub(), newExtensionJobHub(1, time.Second))
	body := `{"url":"http://x.com","local_storage":{"k":"` + strings.Repeat("a", maxAPIBodyBytes) + `"}}`
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/scrape/hls", strings.NewReader(body)))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d, want 413", rec.Code)
	}
}

func TestHLSRejectsUnboundedWait(t *testing.T) {
	h := handleScrapeHLS(nil, Config{Timeout: time.Second}, newExtensionCaptureHub(), newExtensionJobHub(1, time.Second))
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/scrape/hls", strings.NewReader(`{"url":"http://x.com","wait_ms":3600000}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400", rec.Code)
	}
}

func TestBusyReturns503WithRetryAfter(t *testing.T) {
	hub := newExtensionJobHub(1, time.Minute)
	hub.submit(testJob("occupied"))
	h := handleExecute(nil, Config{Timeout: time.Second}, newExtensionCaptureHub(), hub)
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/execute", strings.NewReader(`{"url":"http://x.com"}`)))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("got %d retry-after=%q", rec.Code, rec.Header().Get("Retry-After"))
	}
}

func TestExtensionEndpointsNeedToken(t *testing.T) {
	hub := newExtensionJobHub(1, time.Minute)
	h := requireToken("secret", handleExtensionCommand(hub))
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/extension-command", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("got %d, want 403", rec.Code)
	}
}

func TestCapAjax(t *testing.T) {
	in := make([]ajaxCapture, 200)
	for i := range in {
		in[i].Body = "x"
	}
	if got := len(capAjax(in)); got != maxAjaxCaptures {
		t.Fatalf("got %d captures", got)
	}
}

func TestProcessTreeRSS(t *testing.T) {
	n, err := processTreeRSS(os.Getpid())
	if err != nil || n == 0 {
		t.Fatalf("rss=%d err=%v", n, err)
	}
}

func TestExtensionFilesGenerated(t *testing.T) {
	dir, err := ensureCaptureExtension(":19999", extensionOptions{Token: "tok", MaxJobs: 4, MaxJob: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	b, _ := os.ReadFile(dir + "/background.js")
	s := string(b)
	if strings.Contains(s, "__") && (strings.Contains(s, "__API_BASE__") || strings.Contains(s, "__TOKEN__") || strings.Contains(s, "__MAX_")) {
		t.Fatal("placeholders not substituted")
	}
	if !strings.Contains(s, `"tok"`) || !strings.Contains(s, "const MAX_JOBS   = 4;") {
		t.Fatal("values not injected")
	}
}
