package main

import (
	"context"
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

type guardConfig struct {
	MaxMemBytes  uint64        // soft limit: drain, then restart. 0 disables the memory check.
	RecycleJobs  uint64        // restart after this many jobs on one browser process. 0 disables.
	Interval     time.Duration // sampling period
	DrainTimeout time.Duration // how long to let running jobs finish before restarting
}

// browserRSS is the most recent memory reading (bytes), exposed through /config.
var browserRSS atomic.Uint64

// runGuardian is the last line of defence. Whatever leaks inside Chromium (and
// long-lived headless Chromium does leak), the browser is replaced before it can
// take the machine down:
//   - reaps jobs that outlived their hard deadline,
//   - restarts the browser when its whole process tree passes the memory limit
//     (gracefully first: new requests get 503 while running jobs finish; hard
//     and immediately at 1.5x the limit),
//   - restarts it after N jobs, so slow growth never accumulates.
func runGuardian(ctx context.Context, bd *BrowserDaemon, hub *extensionJobHub, gc guardConfig) {
	t := time.NewTicker(gc.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if n := hub.reap(now); n > 0 {
				log.Printf("Guardian: force-released %d job(s) past their hard deadline", n)
			}
			pid := bd.Pid()
			if pid == 0 {
				continue
			}
			rss, err := processTreeRSS(pid)
			if err == nil {
				browserRSS.Store(rss)
			}
			reason := ""
			hard := false
			switch {
			case err == nil && gc.MaxMemBytes > 0 && rss > gc.MaxMemBytes+gc.MaxMemBytes/2:
				reason, hard = fmt.Sprintf("browser memory %d MB is over the hard limit of %d MB", mb(rss), mb(gc.MaxMemBytes+gc.MaxMemBytes/2)), true
			case err == nil && gc.MaxMemBytes > 0 && rss > gc.MaxMemBytes:
				reason = fmt.Sprintf("browser memory %d MB is over the limit of %d MB", mb(rss), mb(gc.MaxMemBytes))
			case gc.RecycleJobs > 0 && hub.stats().CompletedSince >= gc.RecycleJobs:
				reason = fmt.Sprintf("browser served %d jobs, recycling", gc.RecycleJobs)
			}
			if reason == "" {
				continue
			}
			recycle(ctx, bd, hub, gc, reason, hard)
		}
	}
}

func recycle(ctx context.Context, bd *BrowserDaemon, hub *extensionJobHub, gc guardConfig, reason string, hard bool) {
	log.Printf("Guardian: %s", reason)
	hub.setDraining(true) // cleared by browserStarted() when the new process is up
	if !hard {
		deadline := time.Now().Add(gc.DrainTimeout)
		for hub.activeCount() > 0 && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
			if pid := bd.Pid(); pid != 0 && gc.MaxMemBytes > 0 {
				if rss, err := processTreeRSS(pid); err == nil && rss > gc.MaxMemBytes+gc.MaxMemBytes/2 {
					break // got worse while draining: stop waiting
				}
			}
		}
	}
	bd.Restart(reason) // onExit fails any job still running; onStart re-opens the gate
}

func mb(b uint64) uint64 { return b / (1 << 20) }
