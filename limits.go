package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Hard ceilings. Every one of these exists to keep a single request (or a
// misbehaving page) from being able to grow memory without bound.
const (
	maxAPIBodyBytes     = 1 << 20  // public API request body
	maxExtResultBytes   = 64 << 20 // result POSTed back by the extension
	maxExtCaptureBytes  = 64 << 10 // one streamed capture event
	maxURLLen           = 8192
	maxActions          = 50
	maxScriptLen        = 64 << 10
	maxSelectorLen      = 2048
	maxActionTextLen    = 8192
	maxHeaderEntries    = 64
	maxHeaderNameLen    = 256
	maxHeaderValueLen   = 8192
	maxLocalStorageKeys = 64
	maxLocalStorageSize = 256 << 10
	maxURLPatterns      = 20
	maxPatternLen       = 512
	maxRegexLen         = 1024
	maxMinMatchCount    = 10_000

	// Total time a single job may spend waiting (wait_ms + every wait action).
	maxJobWaitMs = 60_000
	// Extra time the extension needs for navigation, reloads and DOM capture.
	jobOverheadMs = 35_000

	// Result-side caps (defence in depth: the extension caps too).
	maxContentBytes    = 8 << 20
	maxTrackedURLs     = 5000
	maxMediaURLs       = 500
	maxCaptureEntries  = 500
	maxAjaxCaptures    = 64
	maxAjaxTotalBytes  = 32 << 20
	maxImagesPerResult = 20_000
	maxHLSCandidates   = 12

	// After the HTTP request gives up we ask the extension to close the tab and
	// keep the slot occupied until it confirms. If it never does, the slot is
	// force-released this long after the request deadline.
	hardDeadlineGrace = 20 * time.Second
)

var errBodyTooLarge = errors.New("request body too large")

// decodeJSON reads a size-limited JSON body. The returned status is the HTTP
// status the caller should use when err != nil.
func decodeJSON(w http.ResponseWriter, r *http.Request, limit int64, v interface{}) (int, error) {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return http.StatusRequestEntityTooLarge, fmt.Errorf("%w (limit %d bytes)", errBodyTooLarge, limit)
		}
		return http.StatusBadRequest, errors.New("Invalid JSON: " + err.Error())
	}
	return http.StatusOK, nil
}

func validateTargetURL(raw string) error {
	if raw == "" {
		return errors.New("url is required")
	}
	if len(raw) > maxURLLen {
		return fmt.Errorf("url too long (max %d chars)", maxURLLen)
	}
	parsed, err := url.ParseRequestURI(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return errors.New("url must be a valid http/https URL")
	}
	return nil
}

func validateStringMap(name string, m map[string]string, maxEntries, maxKey, maxValue, maxTotal int) error {
	if len(m) > maxEntries {
		return fmt.Errorf("%s: too many entries (max %d)", name, maxEntries)
	}
	total := 0
	for k, v := range m {
		if k == "" || len(k) > maxKey {
			return fmt.Errorf("%s: invalid key length", name)
		}
		if len(v) > maxValue {
			return fmt.Errorf("%s[%q]: value too long (max %d)", name, k, maxValue)
		}
		total += len(k) + len(v)
		if maxTotal > 0 && total > maxTotal {
			return fmt.Errorf("%s: total size exceeds %d bytes", name, maxTotal)
		}
	}
	return nil
}

// validateJobInputs is the single gatekeeper shared by every scrape endpoint.
func validateJobInputs(rawURL string, waitMs int, headers, localStorage map[string]string, actions []BrowserAction) error {
	if err := validateTargetURL(rawURL); err != nil {
		return err
	}
	if waitMs < 0 || waitMs > 15_000 {
		return errors.New("wait_ms must be between 0 and 15000")
	}
	if err := validateStringMap("headers", headers, maxHeaderEntries, maxHeaderNameLen, maxHeaderValueLen, 0); err != nil {
		return err
	}
	for k := range headers {
		if strings.ContainsAny(k, "\r\n:") {
			return fmt.Errorf("headers: invalid header name %q", k)
		}
	}
	if err := validateStringMap("local_storage", localStorage, maxLocalStorageKeys, maxHeaderNameLen, maxLocalStorageSize, maxLocalStorageSize); err != nil {
		return err
	}
	if len(actions) > maxActions {
		return fmt.Errorf("too many actions (max %d)", maxActions)
	}
	for i, a := range actions {
		if err := validateBrowserAction(a); err != nil {
			return fmt.Errorf("actions[%d]: %w", i, err)
		}
	}
	if budget := jobWaitBudgetMs(waitMs, actions); budget > maxJobWaitMs {
		return fmt.Errorf("total wait time (wait_ms + wait actions) is %dms, max is %dms", budget, maxJobWaitMs)
	}
	return nil
}

// jobWaitBudgetMs is how long a job will deliberately sit waiting.
func jobWaitBudgetMs(waitMs int, actions []BrowserAction) int {
	total := waitMs
	for _, a := range actions {
		switch strings.ToLower(a.Type) {
		case "wait", "sleep":
			total += a.WaitMs
		case "wait_ready":
			if a.WaitMs > 0 {
				total += a.WaitMs
			} else {
				total += 10_000 // extension default
			}
		}
	}
	return total
}

// jobTimeoutMs is the hard lifetime handed to the extension for one job.
func jobTimeoutMs(waitMs int, actions []BrowserAction, ceiling time.Duration) int {
	ms := jobWaitBudgetMs(waitMs, actions) + jobOverheadMs
	if max := int(ceiling / time.Millisecond); ms > max {
		ms = max
	}
	if ms < 5000 {
		ms = 5000
	}
	return ms
}

func capStrings(in []string, max int) []string {
	if len(in) > max {
		return in[:max:max]
	}
	return in
}
