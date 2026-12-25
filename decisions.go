package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"
)

// Diagnostics never authorize a mutation. Queue consumers join by UID.
type progress struct {
	Phase     string `json:"phase"`
	Reason    string `json:"reason"`
	Position  int    `json:"position,omitempty"`
	Total     int    `json:"total,omitempty"`
	Available int    `json:"available_mib"`
	Observed  *int   `json:"observed_mib,omitempty"`
	Action    string `json:"action,omitempty"`
}
type report struct {
	Sampled time.Time           `json:"sampled"`
	Jobs    map[string]progress `json:"jobs"`
}

func describeSample(s *snapshot, now time.Time) report {
	r := report{Jobs: map[string]progress{}}
	if s == nil || now.Before(s.At) || now.Sub(s.At) > 45*time.Second {
		return r
	}
	r.Sampled = s.At
	for k, v := range s.ActiveJobs {
		w := s.Workers[k]
		if w.Phase == "" {
			w = workerState{"starting", "awaiting worker creation"}
		}
		if v.Metadata.DeletionTimestamp != nil {
			w = workerState{"draining", "job terminating"}
		}
		r.Jobs[k] = progress{Phase: w.Phase, Reason: w.Reason}
	}
	for id, k := range s.BatchOwners {
		name := podName(*s, id)
		if name == "" || k == "" {
			continue
		}
		item := r.Jobs[k]
		used := 0
		for _, p := range s.Processes {
			if p.Owner == name {
				used += p.UsedMiB
			}
		}
		item.Observed = &used
		if s.Target == id {
			item.Phase = "parked"
			item.Reason = "paused for higher priority work"
		}
		if s.Parked == k {
			item.Reason = "borrowing GPU memory"
		}
		r.Jobs[k] = item
	}
	for i, q := range s.Queue {
		item := progress{Phase: "queued", Position: i + 1, Total: len(s.Queue), Available: max(0, s.FreeMiB-reserveMiB), Reason: "waiting for earlier work", Action: "wait"}
		if i == s.Plan.Index {
			item.Reason = s.Plan.Reason
			item.Action = s.Plan.Action
		} else if i == 0 {
			item.Reason = "waiting for capacity during bounded backfill"
		}
		r.Jobs[q.UID] = item
	}
	return r
}

func diagnosticRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(describeSample(observed.Load(), time.Now()))
	})
	mux.HandleFunc("GET /preview", func(w http.ResponseWriter, r *http.Request) {
		v := observed.Load()
		if v == nil || time.Since(v.At) > 45*time.Second {
			http.Error(w, "no current observation", 503)
			return
		}
		s := *v
		mb, e := strconv.Atoi(r.URL.Query().Get("mib"))
		if e != nil || mb < 0 {
			http.Error(w, "invalid estimate", 400)
			return
		}
		if mb > 0 {
			if len(s.Queue) > 0 {
				http.Error(w, "queue already populated", 409)
				return
			}
			s.Queue = []request{{MiB: mb, Created: s.At, Priority: 1, Deadline: limits["*"].Borrow}}
			s.Plan = plan(s, time.Now(), os.Getenv("GRM_OFFLOAD"), os.Getenv("GRM_RELEASE") == "true" && sample.Load() != nil)
		}
		// Don't expose commands, job names or pod identities here.
		type summary struct {
			Reason       string
			Queued       int
			QuietSeconds int
		}
		_ = json.NewEncoder(w).Encode(summary{s.Plan.Reason, len(s.Queue), s.QuietSeconds})
	})
}

func controllerPreview(ctx context.Context, mb int) (string, error) {
	var pods struct{ Items []struct{ Metadata metadata } }
	if err := kube(ctx, &pods, "pods", "-n", "monitoring", "-l", "app=grm-observer"); err != nil || len(pods.Items) != 1 {
		return "", fmt.Errorf("observer unavailable")
	}
	path := fmt.Sprintf("/api/v1/namespaces/monitoring/pods/%s:9837/proxy/preview?mib=%d", pods.Items[0].Metadata.Name, mb)
	data, err := command(ctx, "kubectl", "get", "--raw", path, "--request-timeout=4s")
	var d struct {
		Reason       string
		Queued       int
		QuietSeconds int
	}
	if err != nil || json.Unmarshal(data, &d) != nil || d.Reason == "" {
		return "", fmt.Errorf("no current controller decision or queue already populated")
	}
	if mb == 0 {
		return fmt.Sprintf("%s (%d queued, %ds sampled idle)", d.Reason, d.Queued, d.QuietSeconds), nil
	}
	return d.Reason, nil
}
