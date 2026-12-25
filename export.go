package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

var observed atomic.Pointer[snapshot]
var keeperUp, restorePending atomic.Bool
var parkFailures atomic.Uint64

func health() string {
	var up, pending, ready int
	if os.Getenv("GRM_RELEASE") == "true" && schedulerReady(time.Now()) {
		ready = 1
	}
	if keeperUp.Load() {
		up = 1
	}
	if restorePending.Load() {
		pending = 1
	}
	return fmt.Sprintf("grm_scheduler_ready %d\ngrm_keeper_up %d\ngrm_restore_pending %d\ngrm_park_deferred_total %d\n", ready, up, pending, parkFailures.Load())
}

func metrics(s snapshot) string {
	var b strings.Builder
	gauge := func(name string, n int) { fmt.Fprintf(&b, "grm_%s %d\n", name, n) }
	gauge("sample_success", 1)
	if s.Parked != "" {
		gauge("parked", 1)
	} else {
		gauge("parked", 0)
	}
	if s.Pinned {
		gauge("pinned_bytes", 10240<<20)
	} else {
		gauge("pinned_bytes", 0)
	}
	gauge("sample_timestamp_seconds", int(s.At.Unix()))
	gauge("vram_total_bytes", s.TotalMiB<<20)
	gauge("vram_free_bytes", s.FreeMiB<<20)
	gauge("request_limit_bytes", requestLimitMiB<<20)
	if s.FreeMiB < reserveMiB {
		gauge("below_reserve", 1)
	} else {
		gauge("below_reserve", 0)
	}
	memory := s.jobMemory()
	for uid, j := range s.ActiveJobs {
		if used, ok := memory[uid]; ok {
			fmt.Fprintf(&b, "grm_job_observed_bytes{uid=%q} %d\n", uid, used<<20)
		}
		fmt.Fprintf(&b, "grm_job_request_bytes{uid=%q} %d\n", uid, estimate(j)<<20)
	}
	gauge("vram_reserve_bytes", reserveMiB<<20)
	gauge("slots_total", s.Allocatable)
	gauge("slots_reserved", s.Reserved)
	gauge("quiet_seconds", s.QuietSeconds)
	gauge("compute_percent", s.ComputePct)
	gauge("encoder_percent", s.EncodePct)
	gauge("decoder_percent", s.DecodePct)
	gauge("compute_processes", len(s.Processes))
	gatedCount := 0
	for _, q := range s.Queue {
		if !strings.HasPrefix(q.Name, batchNS+"/") {
			gatedCount++
		}
	}
	gauge("suspended_jobs", len(s.Queue)-gatedCount)
	gauge("gated_pods", gatedCount)
	gauge("queued_total", len(s.Queue))
	gauge("ordinary_slots_free", max(0, s.Allocatable-1-s.Reserved))
	remaining := 0
	if j, ok := s.ActiveJobs[s.Parked]; ok && !j.Status.StartTime.IsZero() && j.Spec.ActiveDeadlineSeconds > 0 {
		remaining = j.Spec.ActiveDeadlineSeconds - int(s.At.Sub(j.Status.StartTime).Seconds())
	}
	gauge("loan_remaining_seconds", remaining)
	if s.Parked != "" && s.PodBorrowers[s.Parked] {
		for name, uid := range s.UIDs {
			if uid == s.Parked {
				fmt.Fprintf(&b, "grm_interactive_borrower{owner=%q} 1\n", name)
			}
		}
	}
	if s.Plan.Action == "retry" {
		gauge("release_retry", 1)
	} else {
		gauge("release_retry", 0)
	}
	if s.Parked != "" && s.PodBorrowers[s.Parked] {
		gauge("pod_lease", 1)
	} else {
		gauge("pod_lease", 0)
	}

	oldest := 0
	for _, j := range s.Queue {
		if !j.Created.IsZero() {
			oldest = max(oldest, int(s.At.Sub(j.Created).Seconds()))
		}
	}
	gauge("oldest_wait_seconds", oldest)
	if len(s.Queue) > 0 {
		gauge("head_request_bytes", s.Queue[0].MiB<<20)
	}
	for pod, slots := range s.Pods {
		fmt.Fprintf(&b, "grm_pod_slots{owner=%q} %d\n", pod, slots)
	}
	type key struct{ owner, executable string }
	usage := map[key]int{}
	for _, p := range s.Processes {
		usage[key{p.Owner, filepath.Base(p.Name)}] += p.UsedMiB
	}
	for k, mib := range usage {
		fmt.Fprintf(&b, "grm_compute_memory_bytes{owner=%q,executable=%q} %d\n", k.owner, k.executable, mib<<20)
	}
	if s.Busy {
		gauge("batch_active", 1)
	} else {
		gauge("batch_active", 0)
	}
	fmt.Fprintf(&b, "grm_admission_total{decision=\"allow\"} %d\ngrm_admission_total{decision=\"deny\"} %d\ngrm_releases_total %d\n", accepted.Load(), denied.Load(), releases.Load())
	return b.String()
}

// A scrape reads only the latest sample. It never starts NVIDIA or Kubernetes commands.
func serve(ctx context.Context, addr string, interval time.Duration) error {
	if configured() {
		go webhook(ctx)
	}
	var cache atomic.Value
	const failed = "grm_sample_success 0\n"
	cache.Store(failed)
	mux := http.NewServeMux()
	diagnosticRoutes(mux)
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		io.WriteString(w, cache.Load().(string)+health())
	})
	server := http.Server{Addr: addr, Handler: mux, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	go func() {
		var w window
		for ctx.Err() == nil {
			delay := interval
			c, cancel := context.WithTimeout(ctx, 20*time.Second)
			s, e := collect(c)
			cancel()
			if e != nil {
				cache.Store(failed)
				observed.Store(nil)
				w = window{}
				sample.Store(nil)
				fmt.Fprintln(os.Stderr, "sample failed:", e)
			} else {
				s.QuietSeconds = w.update(s, interval)
				if configured() {
					rc, stop := context.WithTimeout(ctx, 30*time.Second)
					if reconcile(rc, s) {
						delay = 4 * time.Second
						w = window{}
					}
					stop()
					if v := sample.Load(); v != nil {
						s = *v
					} else {
						s.Plan = decision{Action: "retry", Reason: "checkpoint transition or keeper unavailable, retrying"}
					}
				}
				if !s.At.IsZero() {
					observed.Store(&s)
					cache.Store(metrics(s))
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		}
	}()
	go func() { <-ctx.Done(); server.Close() }()
	if e := server.ListenAndServe(); e != http.ErrServerClosed {
		return e
	}
	return nil
}
