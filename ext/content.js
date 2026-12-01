(function() {
  // 1. Popup blocker. window.open itself is patched in content_main.js (MAIN world);
  //    patching it here only affects this isolated world, not the page.
  document.addEventListener('click', function(e) {
    let target = e.target;
    while (target && target.tagName !== 'A') {
      target = target.parentNode;
    }
    if (target && target.getAttribute('target') === '_blank') {
      console.log("Blocked target=_blank link click");
      e.preventDefault();
    }
  }, true);

  // 2. Query background script to determine which scrapers should run.
  chrome.runtime.sendMessage({ type: "GET_SCRAPER_STATE" }, (response) => {
    if (response && response.active) {
      startSolver();
    }
    if (response && response.isManifestScrape) {
      startManifestCapture();
    } else {
      // Nothing consumes AJAX bodies in this tab: stop the MAIN-world patch from
      // cloning and buffering responses for no reason.
      window.dispatchEvent(new CustomEvent('__wmu_disarm'));
    }
  });

  // ─── HLS / Turnstile solver ────────────────────────────────────────────────
  function startSolver() {
    console.log("HLS Scraper solver active in frame:", window.location.href);

    const checkTurnstile = () => {
      const stage = document.getElementById('challenge-stage') || 
                    document.querySelector('.ctp-checkbox-label') || 
                    document.querySelector('input[type="checkbox"]') ||
                    document.querySelector('.mark');
      if (stage) {
        const cb = stage.querySelector('input') || stage.querySelector('.mark') || stage;
        if (cb) {
          console.log("Turnstile checkbox detected. Click triggered.");
          cb.click();
          const rect = cb.getBoundingClientRect();
          const x = rect.left + rect.width / 2;
          const y = rect.top + rect.height / 2;
          const opts = { bubbles: true, cancelable: true, view: window, clientX: x, clientY: y };
          cb.dispatchEvent(new MouseEvent('mousedown', opts));
          cb.dispatchEvent(new MouseEvent('mouseup', opts));
          cb.dispatchEvent(new MouseEvent('click', opts));
        }
      }
    };

    const checkVideoPlay = () => {
      const videos = document.querySelectorAll('video');
      videos.forEach(v => {
        if (v.paused) {
          console.log("Found paused HTML5 video, playing...");
          v.play().catch(e => {});
          const rect = v.getBoundingClientRect();
          const x = rect.left + rect.width / 2;
          const y = rect.top + rect.height / 2;
          const opts = { bubbles: true, cancelable: true, view: window, clientX: x, clientY: y };
          v.dispatchEvent(new MouseEvent('mousedown', opts));
          v.dispatchEvent(new MouseEvent('mouseup', opts));
          v.dispatchEvent(new MouseEvent('click', opts));
        }
      });

      const playSelectors = [
        '.jw-display-icon-container',
        '.vjs-big-play-button',
        '.plyr__control--overlaid',
        'button[aria-label="Play"]',
        'button[class*="play"]',
        'div[class*="play"]',
        'span[class*="play"]',
        '[id*="play"]',
        '.video-player',
        'div[class*="player"]',
        'video-js'
      ];
      playSelectors.forEach(sel => {
        const elements = document.querySelectorAll(sel);
        elements.forEach(el => {
          const rect = el.getBoundingClientRect();
          if (rect.width > 0 && rect.height > 0) {
            console.log("Found play element:", sel, "- clicking.");
            el.click();
            const opts = { bubbles: true, cancelable: true, view: window };
            el.dispatchEvent(new MouseEvent('mousedown', opts));
            el.dispatchEvent(new MouseEvent('mouseup', opts));
            el.dispatchEvent(new MouseEvent('click', opts));
          }
        });
      });

      const iframes = document.querySelectorAll('iframe');
      iframes.forEach(iframe => {
        try {
          const innerDoc = iframe.contentDocument || iframe.contentWindow.document;
          if (innerDoc) {
            const innerVideos = innerDoc.querySelectorAll('video');
            innerVideos.forEach(v => {
              if (v.paused) {
                v.play().catch(()=>{});
                v.click();
              }
            });
          }
        } catch (e) {
          const rect = iframe.getBoundingClientRect();
          if (rect.width > 0 && rect.height > 0) {
            console.log("Found cross-origin iframe, clicking center.");
            const x = rect.left + rect.width / 2;
            const y = rect.top + rect.height / 2;
            const opts = { bubbles: true, cancelable: true, view: window, clientX: x, clientY: y };
            iframe.dispatchEvent(new MouseEvent('mousedown', opts));
            iframe.dispatchEvent(new MouseEvent('mouseup', opts));
            iframe.dispatchEvent(new MouseEvent('click', opts));
          }
        }
      });
    };

    let checksCount = 0;
    const timer = setInterval(() => {
      checkTurnstile();
      checkVideoPlay();
      checksCount++;
      if (checksCount > 30) {
        clearInterval(timer);
      }
    }, 1500);

    checkTurnstile();
    checkVideoPlay();
  }

  // ─── Manifest (AJAX image-list) capture ───────────────────────────────────
  // Listens for CustomEvents fired by content_main.js (which runs in the MAIN
  // world and patches window.fetch / XMLHttpRequest directly on the page's
  // globals). This isolated-world script forwards captured bodies to the
  // background service worker via chrome.runtime.sendMessage, which is not
  // available in the MAIN world. Activation is gated on isManifestScrape so
  // it is a no-op for HLS/execute tabs.
  function startManifestCapture() {
    console.log("Manifest capture listener active in frame:", window.location.href);
    window.addEventListener('__wmu_ajax_capture', function(e) {
      if (!e || !e.detail) return;
      chrome.runtime.sendMessage({
        type: "AJAX_RESPONSE_BODY",
        url: e.detail.url,
        content_type: e.detail.content_type,
        body: e.detail.body,
        truncated: e.detail.truncated
      }).catch(() => {});
    });
  }
})();