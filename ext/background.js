"use strict";
// Injected by the Go daemon at startup (see ensureCaptureExtension).
const API_BASE   = __API_BASE__;
const TOKEN      = __TOKEN__;
const MAX_JOBS   = __MAX_JOBS__;     // hard ceiling on simultaneously open job tabs
const MAX_JOB_MS = __MAX_JOB_MS__;   // hard ceiling on one job's lifetime

const CAPTURE = API_BASE + "/extension-capture";
const COMMAND = API_BASE + "/extension-command";
const RESULT  = API_BASE + "/extension-result";

// Per-job memory ceilings. Anything past these is dropped, never buffered.
const LIM = {
  urls: 5000,
  media: 500,
  headers: 500,
  ajax: 64,
  ajaxBytes: 32 * 1024 * 1024,
  content: 8 * 1024 * 1024,
  pending: 2000,
};

const sleep = ms => new Promise(r => setTimeout(r, ms));
const authHeaders = { "Content-Type": "application/json", "X-WMU-Token": TOKEN };

const jobs = new Map();         // tabId -> context
const jobByJobId = new Map();   // jobId -> context
const finishing = new Set();    // jobIds whose tab is closed but whose result is still being delivered
const unowned = new Map();      // tabId -> first time we saw a tab that belongs to no job

async function post(url, body) {
  const r = await fetch(url, { method: "POST", headers: authHeaders, body: JSON.stringify(body) });
  return r.status;
}

function isMediaURL(url) {
  const lower = url.toLowerCase();
  return lower.includes(".m3u8") || lower.includes("playlist") ||
         lower.includes("manifest") || lower.includes(".mpd") ||
         lower.includes(".mp4");
}

// ── network capture ────────────────────────────────────────────────────────
const pendingHeaders = new Map();

chrome.webRequest.onBeforeSendHeaders.addListener((d) => {
  if (!d.url || d.url.startsWith(API_BASE)) return;
  if (!jobs.has(d.tabId) || !isMediaURL(d.url)) return;
  const hdrs = {};
  (d.requestHeaders || []).forEach(h => { hdrs[h.name] = h.value; });
  if (pendingHeaders.size >= LIM.pending) {
    pendingHeaders.delete(pendingHeaders.keys().next().value); // drop oldest
  }
  pendingHeaders.set(d.requestId, hdrs);
}, { urls: ["<all_urls>"] }, ["requestHeaders", "extraHeaders"]);

chrome.webRequest.onSendHeaders.addListener((d) => {
  if (!d.url || d.url.startsWith(API_BASE)) return;
  const context = jobs.get(d.tabId);
  if (!context) return;

  const media = isMediaURL(d.url);
  const reqHeaders = pendingHeaders.get(d.requestId) || {};

  if (media && context.capturedMedia.length < LIM.media) {
    context.capturedMedia.push(d.url);
    if (context.capturedHeaders.length < LIM.headers) {
      context.capturedHeaders.push({ url: d.url, status: 200, request_headers: reqHeaders });
    }
  }
  const countable = context.urlCount < LIM.urls;
  if (countable) context.urlCount++;
  if (context.debug && countable) context.capturedUrls.push(d.url);

  if (context.stream && countable) {
    post(CAPTURE, { job_id: context.jobId, url: d.url, tab_id: d.tabId, frame_id: d.frameId,
                    request_id: d.requestId, type: d.type, initiator: d.initiator || "",
                    request_headers: reqHeaders }).catch(() => {});
  }
}, { urls: ["<all_urls>"] });

chrome.webRequest.onCompleted.addListener((d) => { pendingHeaders.delete(d.requestId); }, { urls: ["<all_urls>"] });
chrome.webRequest.onErrorOccurred.addListener((d) => { pendingHeaders.delete(d.requestId); }, { urls: ["<all_urls>"] });

// ── popups / stray tabs ────────────────────────────────────────────────────
chrome.tabs.onCreated.addListener((tab) => {
  if (tab.openerTabId && jobs.has(tab.openerTabId)) {
    chrome.tabs.remove(tab.id).catch(() => {});
  }
});

// Safety net: any tab that is not (a) the original anchor tab or (b) owned by a
// live job is closed after a short grace period. This catches popups that slip
// past the opener check, tabs orphaned by a service-worker restart, and tabs
// whose job was aborted while chrome.tabs.create() was still in flight.
// Returns the number of tabs seen so the poll loop can report it to the daemon.
async function sweepTabs() {
  let tabs;
  try { tabs = await chrome.tabs.query({}); } catch (_) { return -1; }
  if (!tabs.length) return 0;
  const anchor = Math.min(...tabs.map(t => t.id)); // the original about:blank tab; keeps the browser alive
  const now = Date.now();
  const live = new Set();
  for (const t of tabs) {
    live.add(t.id);
    if (t.id === anchor || jobs.has(t.id)) { unowned.delete(t.id); continue; }
    if (!unowned.has(t.id)) { unowned.set(t.id, now); continue; }
    if (now - unowned.get(t.id) > 3000) {
      chrome.tabs.remove(t.id).catch(() => {});
    }
  }
  for (const id of [...unowned.keys()]) if (!live.has(id)) unowned.delete(id);
  return tabs.length;
}

// ── content-script messages ────────────────────────────────────────────────
chrome.runtime.onMessage.addListener((message, sender, sendResponse) => {
  const tabId = sender.tab ? sender.tab.id : undefined;
  const context = tabId !== undefined ? jobs.get(tabId) : undefined;

  if (message && message.type === "GET_SCRAPER_STATE") {
    sendResponse({
      active: !!(context && context.isHLSScrape),
      isManifestScrape: !!(context && context.isManifestScrape),
    });
    return false;
  }

  if (message && message.type === "AJAX_RESPONSE_BODY") {
    if (context && context.isManifestScrape && context.capturedAjax.length < LIM.ajax) {
      const body = typeof message.body === "string" ? message.body : "";
      if (context.ajaxBytes + body.length <= LIM.ajaxBytes) {
        context.ajaxBytes += body.length;
        context.capturedAjax.push({
          url: message.url || "",
          content_type: message.content_type || "",
          body: body,
          truncated: !!message.truncated,
        });
      }
    }
    return false;
  }
  return false; // never keep a message channel open for unknown messages
});

// ── job execution ──────────────────────────────────────────────────────────
function waitComplete(tabId, ms = 30000) {
  return new Promise(resolve => {
    let done = false;
    let timer;
    const finish = () => {
      if (done) return; done = true;
      clearTimeout(timer);
      chrome.tabs.onUpdated.removeListener(l);
      resolve();
    };
    const l = (id, i) => { if (id === tabId && i.status === "complete") finish(); };
    chrome.tabs.onUpdated.addListener(l);
    chrome.tabs.get(tabId).then(t => { if (t.status === "complete") finish(); }).catch(finish);
    timer = setTimeout(finish, ms);
  });
}

async function runAction(tabId, a) {
  const type = (a.type || "").toLowerCase();
  if (type === "wait" || type === "sleep") { await sleep(Math.min(a.wait_ms || 0, 30000)); return; }
  if (type === "wait_ready") {
    await chrome.scripting.executeScript({ target: { tabId }, args: [a.selector, Math.min(a.wait_ms || 10000, 30000)],
      func: (sel, ms) => { const s = Date.now(); return new Promise(r => { const i = setInterval(() => { if (document.querySelector(sel) || Date.now() - s > ms) { clearInterval(i); r(); } }, 100); }); } });
    return;
  }
  if (type === "click" || type === "double_click") {
    await chrome.scripting.executeScript({ target: { tabId }, args: [a.selector || "", a.x || 0, a.y || 0, type === "double_click"],
      func: (sel, x, y, dbl) => { const el = sel ? document.querySelector(sel) : document.elementFromPoint(x, y); if (!el) return;
        ["mousedown", "mouseup", "click"].forEach(n => el.dispatchEvent(new MouseEvent(n, { bubbles: true, cancelable: true, view: window })));
        if (dbl) el.dispatchEvent(new MouseEvent("dblclick", { bubbles: true, cancelable: true, view: window })); } });
    return;
  }
  if (type === "scroll") {
    await chrome.scripting.executeScript({ target: { tabId }, args: [a.delta_x || 0, a.delta_y || 0],
      func: (dx, dy) => window.scrollBy(dx, dy) });
    return;
  }
  if (type === "send_keys" || type === "type") {
    await chrome.scripting.executeScript({ target: { tabId }, args: [a.selector, a.text || ""],
      func: (sel, txt) => { const el = document.querySelector(sel); if (!el) return; el.focus(); el.value = txt;
        el.dispatchEvent(new Event("input", { bubbles: true })); el.dispatchEvent(new Event("change", { bubbles: true })); } });
    return;
  }
  if (type === "evaluate" || type === "eval") {
    await chrome.scripting.executeScript({ target: { tabId }, args: [a.script || ""], world: "MAIN",
      func: (s) => (0, eval)(s) });
  }
}

async function collectContent(tabId) {
  const frames = await chrome.scripting.executeScript({
    target: { tabId, allFrames: true },
    args: [LIM.content],
    func: (cap) => {
      const h = document.documentElement ? document.documentElement.outerHTML : "";
      return h.length > cap ? h.slice(0, cap) : h;
    },
  });
  const parts = [];
  let total = 0;
  for (const f of frames) {
    const s = f.result || "";
    if (total + s.length > LIM.content) { parts.push(s.slice(0, Math.max(0, LIM.content - total))); break; }
    parts.push(s);
    total += s.length + 1;
  }
  return parts.join("\n");
}

async function teardown(context) {
  jobByJobId.delete(context.jobId);
  const tabId = context.tabId;
  if (tabId >= 0) {
    jobs.delete(tabId);
    try { await chrome.tabs.remove(tabId); } catch (_) {}
    try { await chrome.declarativeNetRequest.updateSessionRules({ removeRuleIds: [tabId] }); } catch (_) {}
  }
}

async function deliver(payload) {
  for (let attempt = 0; attempt < 3; attempt++) {
    try {
      const status = await post(RESULT, payload);
      if (status === 204 || status === 404) return; // 404: daemon already gave up on this job
    } catch (_) {}
    await sleep(300 * (attempt + 1));
  }
}

async function runJob(job) {
  const jobId = job.job_id;
  const budget = Math.max(5000, Math.min(job.timeout_ms || MAX_JOB_MS, MAX_JOB_MS));
  // NOTE: everything up to the first await runs synchronously inside poll(), so
  // the slot is claimed before the next poll can ask for another job.
  const context = {
    jobId, tabId: -1, url: job.url,
    debug: !!job.debug, stream: !!job.stream,
    isHLSScrape: !!job.is_hls_scrape, isManifestScrape: !!job.is_manifest_scrape,
    capturedUrls: [], urlCount: 0, capturedMedia: [], capturedHeaders: [],
    capturedAjax: [], ajaxBytes: 0,
    cancelled: false, abort: null,
  };
  jobByJobId.set(jobId, context);

  let content = "";
  let error = "";
  let timer;
  try {
    const aborted = new Promise((_, reject) => {
      context.abort = (msg) => { context.cancelled = true; reject(new Error(msg)); };
    });
    const timedOut = new Promise((_, reject) => {
      timer = setTimeout(() => { context.cancelled = true; reject(new Error("Job execution timed out in browser extension")); }, budget);
    });
    aborted.catch(() => {}); timedOut.catch(() => {});

    const work = (async () => {
      const tab = await chrome.tabs.create({ url: "about:blank", active: false });
      if (context.cancelled) { chrome.tabs.remove(tab.id).catch(() => {}); throw new Error("cancelled"); }
      const tabId = tab.id;
      context.tabId = tabId;
      jobs.set(tabId, context);

      if (job.headers && Object.keys(job.headers).length > 0) {
        const requestHeaders = [];
        for (const [k, v] of Object.entries(job.headers)) {
          requestHeaders.push({ header: k.toLowerCase() === "user-agent" ? "user-agent" : k, operation: "set", value: v });
        }
        await chrome.declarativeNetRequest.updateSessionRules({
          removeRuleIds: [tabId],
          addRules: [{ id: tabId, priority: 1, action: { type: "modifyHeaders", requestHeaders }, condition: { tabIds: [tabId] } }],
        });
      }

      await chrome.tabs.update(tabId, { url: job.url });
      await waitComplete(tabId);
      if (job.local_storage && Object.keys(job.local_storage).length) {
        await chrome.scripting.executeScript({ target: { tabId }, args: [job.local_storage],
          func: (items) => { for (const [k, v] of Object.entries(items)) localStorage.setItem(k, v); } });
        await chrome.tabs.reload(tabId);
        await waitComplete(tabId);
      }
      for (const action of job.actions || []) {
        if (context.cancelled) throw new Error("cancelled");
        await runAction(tabId, action);
      }
      if (job.wait_ms) await sleep(Math.min(job.wait_ms, 15000));
      if (context.cancelled) throw new Error("cancelled");
      return await collectContent(tabId);
    })();
    work.catch(() => {});

    content = await Promise.race([work, aborted, timedOut]);
  } catch (e) {
    error = e && e.message ? e.message : String(e);
  } finally {
    clearTimeout(timer);
    context.cancelled = true;
    finishing.add(jobId);
    // Close the tab BEFORE reporting back, so "daemon saw the result" always
    // implies "tab is gone" and the daemon's slot accounting is exact.
    await teardown(context);
  }

  const payload = {
    job_id: jobId,
    content: content,
    m3u8_urls: context.capturedMedia,
    all_urls: context.capturedUrls,
    captures: context.capturedHeaders,
    ajax_captures: context.capturedAjax,
  };
  if (error) payload.error = error;
  try { await deliver(payload); } finally { finishing.delete(jobId); }
}

function abortJob(jobId) {
  const context = jobByJobId.get(jobId);
  if (context && context.abort && !context.cancelled) context.abort("Aborted: client gave up");
}

async function poll() {
  let lastSweep = 0;
  let tabCount = -1;
  for (;;) {
    try {
      const now = Date.now();
      if (now - lastSweep > 3000) {
        lastSweep = now;
        tabCount = await sweepTabs();
      }
      const want = jobByJobId.size < MAX_JOBS ? 1 : 0;
      const active = [...jobByJobId.keys(), ...finishing];
      const url = COMMAND + "?want=" + want + "&tabs=" + tabCount + "&active=" + encodeURIComponent(active.join(","));
      const r = await fetch(url, { headers: { "X-WMU-Token": TOKEN } });
      if (r.status === 200) {
        const msg = await r.json();
        for (const id of msg.abort || []) abortJob(id);
        if (msg.job) {
          if (jobByJobId.size < MAX_JOBS) {
            runJob(msg.job).catch(err => console.error("Job error:", err));
          } else {
            deliver({ job_id: msg.job.job_id, content: "", error: "extension at capacity" });
          }
          continue;
        }
      }
      await sleep(250);
    } catch (_) { await sleep(1000); }
  }
}
poll();
