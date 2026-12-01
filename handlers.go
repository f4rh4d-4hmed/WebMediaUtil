package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

func isCapacityErr(err error) bool {
	return errors.Is(err, errBusy) || errors.Is(err, errDraining)
}

func setRetryAfter(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "2")
}

func handleExecute(bd *BrowserDaemon, cfg Config, captureHub *extensionCaptureHub, jobHub *extensionJobHub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeError(w, "Only POST allowed", http.StatusMethodNotAllowed)
			return
		}
		var req TaskRequest
		if status, err := decodeJSON(w, r, maxAPIBodyBytes, &req); err != nil {
			writeError(w, err.Error(), status)
			return
		}
		if err := validateRequest(req); err != nil {
			writeError(w, err.Error(), http.StatusBadRequest)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), cfg.Timeout)
		defer cancel()

		if req.Stream {
			handleExecuteStream(w, r, ctx, req, cfg, captureHub, jobHub)
			return
		}

		content, m3u8s, allURLs, captures, err := scrapeExtension(ctx, req, captureHub, jobHub, nil, cfg.Timeout)
		if isCapacityErr(err) {
			setRetryAfter(w)
			writeError(w, err.Error(), http.StatusServiceUnavailable)
			return
		}

		resp := TaskResponse{Content: content, M3u8URLs: m3u8s}
		if req.Debug {
			resp.AllURLs = allURLs
		}
		if req.Debug || req.IncludeHeaders {
			if len(captures) > 0 {
				resp.M3u8Headers = captureSliceToHeaders(captures)
			} else {
				resp.M3u8Headers = collectM3U8Headers(ctx, m3u8s)
			}
		}
		if err != nil {
			resp.Error = err.Error()
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleExecuteStream(w http.ResponseWriter, r *http.Request, ctx context.Context, req TaskRequest, cfg Config, captureHub *extensionCaptureHub, jobHub *extensionJobHub) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, "streaming not supported", http.StatusInternalServerError)
		return
	}
	// Decide on 503 before any header is written.
	if err := jobHub.available(); err != nil {
		setRetryAfter(w)
		writeError(w, err.Error(), http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")

	events := make(chan StreamEvent, 2048)
	emit := func(ev StreamEvent) {
		select {
		case events <- ev:
		default:
			log.Println("[stream] event buffer full, dropping event for URL:", ev.URL)
		}
	}
	results := make(chan scrapeResult, 1)

	go func() {
		var res scrapeResult
		res.content, res.m3u8s, res.allURLs, res.captures, res.err = scrapeExtension(ctx, req, captureHub, jobHub, emit, cfg.Timeout)
		results <- res
	}()

	writeEvent := func(ev StreamEvent) bool {
		if err := json.NewEncoder(w).Encode(ev); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	for {
		select {
		case ev := <-events:
			if !writeEvent(ev) {
				return
			}
		case res := <-results:
			for {
				select {
				case ev := <-events:
					if !writeEvent(ev) {
						return
					}
				default:
					resp := TaskResponse{Content: res.content, M3u8URLs: res.m3u8s}
					if req.Debug {
						resp.AllURLs = res.allURLs
					}
					if req.Debug || req.IncludeHeaders {
						if len(res.captures) > 0 {
							resp.M3u8Headers = captureSliceToHeaders(res.captures)
						} else {
							resp.M3u8Headers = collectM3U8Headers(ctx, res.m3u8s)
						}
					}
					if res.err != nil {
						resp.Error = res.err.Error()
					}
					writeEvent(StreamEvent{Type: "done", Response: &resp})
					return
				}
			}
		case <-r.Context().Done():
			// Client went away. ctx derives from r.Context(), so the job is
			// abandoned and its tab is told to close; the slot frees on confirm.
			return
		}
	}
}

// prioritizeHLS puts real .m3u8 URLs first and caps how many candidates are
// validated, so a page full of "playlist"/"manifest" URLs cannot make one
// request issue hundreds of outbound fetches.
func prioritizeHLS(urls []string) []string {
	out := append([]string(nil), urls...)
	sort.SliceStable(out, func(i, j int) bool {
		return isM3U8URL(out[i]) && !isM3U8URL(out[j])
	})
	return capStrings(out, maxHLSCandidates)
}

func handleScrapeHLS(bd *BrowserDaemon, cfg Config, captureHub *extensionCaptureHub, jobHub *extensionJobHub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeHLSScrapeError(w, "Only POST allowed", http.StatusMethodNotAllowed)
			return
		}
		var req HLSScrapeRequest
		if status, err := decodeJSON(w, r, maxAPIBodyBytes, &req); err != nil {
			writeHLSScrapeError(w, err.Error(), status)
			return
		}
		// Previously only the URL was checked here, so wait_ms was unbounded
		// (README says max 15000) and a huge value kept a tab open for ages.
		if err := validateJobInputs(req.URL, req.WaitMs, req.Headers, req.LocalStorage, nil); err != nil {
			writeHLSScrapeError(w, err.Error(), http.StatusBadRequest)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), cfg.Timeout)
		defer cancel()

		androidChromeUA := "Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Mobile Safari/537.36"

		taskReq := TaskRequest{
			URL:            req.URL,
			WaitMs:         req.WaitMs,
			LocalStorage:   req.LocalStorage,
			Headers:        req.Headers,
			IncludeHeaders: true,
			UserAgent:      androidChromeUA,
			IsHLSScrape:    true,
		}

		_, m3u8s, _, captures, err := scrapeExtension(ctx, taskReq, captureHub, jobHub, nil, cfg.Timeout)
		if isCapacityErr(err) {
			setRetryAfter(w)
			writeHLSScrapeError(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		if err != nil {
			writeHLSScrapeError(w, "Scraping failed: "+err.Error(), http.StatusInternalServerError)
			return
		}

		if len(m3u8s) == 0 {
			writeHLSScrapeError(w, "No HLS streams found", http.StatusNotFound)
			return
		}

		candidates := prioritizeHLS(m3u8s)
		log.Printf("[HLSScraper] Found %d candidate HLS URLs (validating up to %d)", len(m3u8s), len(candidates))

		var playableURL string
		var finalQualities []HLSQuality
		var finalHeaders map[string]string

		for _, candidate := range candidates {
			if ctx.Err() != nil {
				break
			}
			var reqHeaders map[string]string
			for _, capEntry := range captures {
				if capEntry.URL == candidate {
					reqHeaders = capEntry.RequestHeaders
					break
				}
			}
			if reqHeaders == nil {
				reqHeaders = make(map[string]string)
			}
			if _, ok := reqHeaders["User-Agent"]; !ok {
				reqHeaders["User-Agent"] = androidChromeUA
			}

			log.Printf("[HLSScraper] Validating candidate HLS manifest: %s", candidate)
			qualities, playErr := validateAndParseHLS(ctx, candidate, reqHeaders)
			if playErr == nil {
				log.Printf("[HLSScraper] Candidate is valid! Found %d stream qualities.", len(qualities))
				playableURL = candidate
				finalQualities = qualities
				finalHeaders = reqHeaders
				break
			}
			log.Printf("[HLSScraper] Candidate validation failed: %v", playErr)
		}

		if playableURL == "" {
			writeHLSScrapeError(w, "Found HLS links but none were playable", http.StatusNotFound)
			return
		}

		resp := HLSScrapeResponse{
			PlayableURL: playableURL,
			Qualities:   finalQualities,
			Headers:     finalHeaders,
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// requireToken guards the extension<->daemon endpoints. They were reachable by
// any web page (CORS: *), which could poll jobs away from the extension, forge
// results, or POST arbitrarily large bodies.
func requireToken(token string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-WMU-Token")
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func handleExtensionCapture(hub *extensionCaptureHub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var ev extensionCaptureEvent
		if _, err := decodeJSON(w, r, maxExtCaptureBytes, &ev); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		hub.capture(ev)
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleExtensionCommand(hub *extensionJobHub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		tabs := -1
		if v, err := strconv.Atoi(q.Get("tabs")); err == nil && v >= 0 && v < 10_000 {
			tabs = v
		}
		job, aborts := hub.poll(splitCSV(q.Get("active")), tabs, q.Get("want") == "1")
		if job == nil && len(aborts) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, extensionCommand{Job: job, Abort: aborts})
	}
}

func handleExtensionResult(hub *extensionJobHub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var result extensionJobResult
		if _, err := decodeJSON(w, r, maxExtResultBytes, &result); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !hub.complete(result) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"status": "ok",
	})
}

func handleVersion(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(Version))
}

func handleConfigGet(cfg Config, bd *BrowserDaemon, hub *extensionJobHub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status := bd.Status()
		s := hub.stats()
		out := map[string]interface{}{
			"port":         cfg.Port,
			"headless":     cfg.Headless,
			"max_tabs":     cfg.MaxTabs,
			"timeout":      cfg.Timeout.String(),
			"browser":      status["browser"],
			"browser_path": status["path"],
			"status":       status["status"],
			"pid":          status["pid"],
			"uptime":       status["uptime"],

			"active_jobs":           s.Active,
			"queued_jobs":           s.Queued,
			"draining":              s.Draining,
			"jobs_since_restart":    s.CompletedSince,
			"jobs_total":            s.Total,
			"extension_tabs":        s.ExtensionTabs, // tabs the browser really has (-1 = not reported yet)
			"browser_memory_mb":     mb(browserRSS.Load()),
			"max_browser_memory_mb": mb(cfg.MaxBrowserMemBytes),
			"recycle_after_jobs":    cfg.RecycleAfterJobs,
		}
		if s.LastPollAgo >= 0 {
			out["extension_last_poll_ago"] = s.LastPollAgo.String()
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func captureSliceToHeaders(caps []m3u8Capture) []CapturedURLHeader {
	deduped := make(map[string]m3u8Capture)
	for _, c := range caps {
		if _, already := deduped[c.URL]; !already {
			deduped[c.URL] = c
		}
	}
	out := make([]CapturedURLHeader, 0, len(deduped))
	for _, c := range deduped {
		out = append(out, CapturedURLHeader{
			URL:             c.URL,
			Status:          c.Status,
			RequestHeaders:  c.RequestHeaders,
			ResponseHeaders: c.ResponseHeaders,
		})
	}
	return out
}

func handleScrapeAjaxImg(bd *BrowserDaemon, cfg Config, captureHub *extensionCaptureHub, jobHub *extensionJobHub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeManifestError(w, "Only POST allowed", http.StatusMethodNotAllowed)
			return
		}
		var req ManifestScrapeRequest
		if status, err := decodeJSON(w, r, maxAPIBodyBytes, &req); err != nil {
			writeManifestError(w, err.Error(), status)
			return
		}
		if err := validateManifestRequest(req); err != nil {
			writeManifestError(w, err.Error(), http.StatusBadRequest)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), cfg.Timeout)
		defer cancel()

		resp, err := scrapeManifest(ctx, req, captureHub, jobHub, cfg.Timeout)
		if isCapacityErr(err) {
			setRetryAfter(w)
			writeManifestError(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func validateManifestRequest(req ManifestScrapeRequest) error {
	if err := validateJobInputs(req.URL, req.WaitMS, req.Headers, req.LocalStorage, req.Actions); err != nil {
		return err
	}
	if len(req.URLPatterns) > maxURLPatterns {
		return fmt.Errorf("too many url_patterns (max %d)", maxURLPatterns)
	}
	for _, p := range req.URLPatterns {
		if len(p) > maxPatternLen {
			return fmt.Errorf("url_patterns entry too long (max %d chars)", maxPatternLen)
		}
	}
	if len(req.ImageExtRegex) > maxRegexLen {
		return fmt.Errorf("image_ext_regex too long (max %d chars)", maxRegexLen)
	}
	if req.MinMatchCount < 0 || req.MinMatchCount > maxMinMatchCount {
		return fmt.Errorf("min_match_count must be between 0 and %d", maxMinMatchCount)
	}
	return nil
}

func writeManifestError(w http.ResponseWriter, msg string, code int) {
	writeJSON(w, code, ManifestScrapeResponse{
		Images:       []string{},
		ManifestURLs: []string{},
		Error:        msg,
	})
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, msg string, code int) {
	writeJSON(w, code, TaskResponse{Error: msg})
}

func writeHLSScrapeError(w http.ResponseWriter, msg string, code int) {
	writeJSON(w, code, HLSScrapeResponse{Error: msg})
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Extension endpoints are for the extension only: no CORS headers, so a
		// web page cannot read from or preflight against them.
		if strings.HasPrefix(r.URL.Path, "/extension-") {
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/extension-") {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("%s %s — %s", r.Method, r.URL.Path, time.Since(start))
	})
}
