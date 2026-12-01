// Runs in the page's own JS context (world: MAIN, document_start, all frames).
(function () {
  "use strict";
  // Hard ceilings so a hostile or just very chatty page cannot balloon this tab.
  const BODY_CAP   = 2 * 1024 * 1024;   // bytes kept per response; must match maxResponseBodyScanBytes in Go
  const SKIP_ABOVE = 16 * 1024 * 1024;  // if Content-Length says bigger, do not even clone the response
  const MAX_EVENTS = 64;                // captures forwarded per page
  const MAX_TOTAL  = 24 * 1024 * 1024;  // total characters forwarded per page
  const READ_MS    = 10000;             // give up on a body that will not finish
  const EV = "__wmu_ajax_capture";

  let armed = true;                     // the isolated-world script disarms non-manifest tabs
  let events = 0, total = 0;
  window.addEventListener("__wmu_disarm", function () { armed = false; });

  // Popup blocker. This has to live in the MAIN world: patching window.open from
  // the isolated world does not affect the page's own calls.
  try { window.open = function () { return null; }; } catch (e) {}

  function looksLikeData(ct) {
    if (!ct) return false;
    const l = ct.toLowerCase();
    return l.includes("json") || l.includes("xml") || l.includes("text/plain") ||
           l.includes("text/html") || l.includes("application/octet-stream") ||
           l.includes("application/x-www-form-urlencoded");
  }

  function canSend() { return armed && events < MAX_EVENTS && total < MAX_TOTAL; }

  function dispatch(url, contentType, text, truncated) {
    if (!canSend()) return;
    if (text && text.length > BODY_CAP) { text = text.slice(0, BODY_CAP); truncated = true; }
    events++;
    total += text ? text.length : 0;
    window.dispatchEvent(new CustomEvent(EV, {
      detail: { url: url, content_type: contentType || "", body: text || "", truncated: !!truncated }
    }));
  }

  // Read at most BODY_CAP bytes from a (cloned) response, then cancel the rest.
  // The old code called clone.text(), which buffers the ENTIRE body before it
  // could be truncated, so a large or endless response filled the tab's RAM.
  async function readCapped(resp) {
    if (!resp.body || !resp.body.getReader) return null;
    const reader = resp.body.getReader();
    const dec = new TextDecoder();
    let text = "", bytes = 0, truncated = false;
    const timer = setTimeout(function () { try { reader.cancel(); } catch (e) {} }, READ_MS);
    try {
      for (;;) {
        const r = await reader.read();
        if (r.done) break;
        bytes += r.value.byteLength;
        text += dec.decode(r.value, { stream: true });
        if (bytes >= BODY_CAP) { truncated = true; break; }
      }
    } finally {
      clearTimeout(timer);
      try { reader.cancel(); } catch (e) {}
    }
    return { text: text, truncated: truncated };
  }

  // ── window.fetch ─────────────────────────────────────────────────────────
  const _fetch = window.fetch.bind(window);
  window.fetch = function (input, init) {
    const url = (typeof input === "string") ? input
              : (input && input.url) ? input.url : String(input);
    return _fetch(input, init).then(function (response) {
      try {
        if (!canSend()) return response;
        const ct = response.headers.get("content-type") || "";
        const len = parseInt(response.headers.get("content-length") || "0", 10);
        if (looksLikeData(ct) && !(len > SKIP_ABOVE)) {
          readCapped(response.clone()).then(function (r) {
            if (r) dispatch(url, ct, r.text, r.truncated);
          }).catch(function () {});
        }
      } catch (e) {}
      return response;
    });
  };

  // ── XMLHttpRequest ───────────────────────────────────────────────────────
  const _XHROpen = XMLHttpRequest.prototype.open;
  const _XHRSend = XMLHttpRequest.prototype.send;

  XMLHttpRequest.prototype.open = function (method, url) {
    this._wmuURL = typeof url === "string" ? url : String(url);
    return _XHROpen.apply(this, arguments);
  };

  XMLHttpRequest.prototype.send = function () {
    const self = this;
    this.addEventListener("load", function () {
      try {
        if (!canSend()) return;
        if (self.responseType !== "" && self.responseType !== "text") return; // binary: never decode
        const ct = self.getResponseHeader("content-type") || "";
        if (!looksLikeData(ct)) return;
        const len = parseInt(self.getResponseHeader("content-length") || "0", 10);
        if (len > SKIP_ABOVE) return;
        const text = typeof self.responseText === "string" ? self.responseText : "";
        dispatch(self._wmuURL || "", ct, text, false);
      } catch (e) {}
    });
    return _XHRSend.apply(this, arguments);
  };
})();
