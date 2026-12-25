package main

import (
	"fmt"
	"sort"
	"strconv"
	"time"
)

type request struct {
	Deadline int
	RunLimit int
	Name     string
	MiB      int
	Priority int
	Created  time.Time
	UID      string
}

type job struct {
	Metadata metadata
	Spec     struct {
		Suspend                                        bool
		ActiveDeadlineSeconds, TTLSecondsAfterFinished int
		BackoffLimit                                   *int
		ManualSelector                                 bool
		ManagedBy                                      string
		Parallelism, Completions                       *int
		Template                                       struct{ Spec podSpec }
	}
	Status struct {
		StartTime                        time.Time
		Active, Ready, Succeeded, Failed int
		Conditions                       []struct{ Type, Status string }
	}
}

func finished(j job) bool {
	for _, c := range j.Status.Conditions {
		if c.Status == "True" && (c.Type == "Complete" || c.Type == "Failed") {
			return true
		}
	}
	return false
}

func priorityOf(j job) (int, bool) {
	n, ok := map[string]int{"low": 0, "": 1, "normal": 1, "high": 2}[j.Metadata.Annotations["gpu.homelab/priority"]]
	return n, ok
}

func queue(jobs []job) ([]request, error) {
	var q []request
	for _, j := range jobs {
		if finished(j) {
			continue
		}
		m := j.Metadata
		if !j.Spec.Suspend || j.Status.Active != 0 || m.DeletionTimestamp != nil {
			return nil, fmt.Errorf("%s is running or draining; no second job", m.key())
		}
		slots, e := j.Spec.Template.Spec.slots()
		if e != nil || slots != 1 || (j.Spec.Parallelism != nil && *j.Spec.Parallelism != 1) || (j.Spec.Completions != nil && *j.Spec.Completions != 1) {
			return nil, fmt.Errorf("%s needs one GPU slot and one worker", m.key())
		}
		n, e := strconv.Atoi(m.Annotations["gpu.homelab/vram-mib"])
		if e != nil || n <= 0 {
			return nil, fmt.Errorf("%s has invalid VRAM estimate", m.key())
		}
		priority, ok := priorityOf(j)
		if !ok {
			return nil, fmt.Errorf("%s has invalid priority", m.key())
		}
		q = append(q, request{Deadline: deadline(j, true), RunLimit: deadline(j, false), Name: m.key(), MiB: n, Priority: priority, Created: m.CreationTimestamp, UID: m.UID})
	}
	sortQueue(q)
	return q, nil
}
func sortQueue(q []request) {
	sort.Slice(q, func(i, j int) bool {
		a, b := q[i], q[j]
		if a.Priority != b.Priority {
			return a.Priority > b.Priority
		}
		if !a.Created.Equal(b.Created) {
			return a.Created.Before(b.Created)
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.UID < b.UID
	})
}

// Each scheduling pass chooses at most one request. Verification before
// mutation still uses fresh telemetry, job identity and version fences.
type decision struct {
	Action string
	Reason string
	Index  int
	Target string
}

func plan(s snapshot, now time.Time, allowed string, enabled bool) decision {
	wait := func(reason string) decision { return decision{Action: "wait", Reason: reason} }
	if len(s.Queue) == 0 {
		return wait("no queued GPU requests")
	}
	if !enabled {
		return wait("releases paused by operator")
	}
	if s.Parked != "" {
		return wait("checkpoint in use or being restored")
	}
	if s.At.IsZero() || now.Sub(s.At) > 45*time.Second || now.Before(s.At) {
		return wait("no recent GPU sample")
	}
	q := s.Queue[0]
	if s.Transition {
		return wait("GPU workload starting or stopping")
	}
	if s.Reserved >= s.Allocatable {
		return wait("no free GPU slot")
	}
	if s.TotalMiB <= reserveMiB {
		return wait("insufficient GPU capacity")
	}
	ceiling := 0
	if q.MiB > 0 && q.MiB <= s.TotalMiB-reserveMiB {
		if canLend(s, "") && room(&s, q.MiB, now) == nil {
			return decision{Action: "release", Reason: "fits latest sample, awaiting final admission checks"}
		}
		uid, capacity := parkingOptions(s, q.MiB, allowed)
		ceiling = capacity
		if uid != "" {
			return decision{Action: "park", Target: uid, Reason: "waiting for checkpoint transfer"}
		}
	}
	if ceiling > 0 && (s.Busy || s.BatchPod || s.Reserved > len(residents) || s.FreeMiB <= reserveMiB) {
		return wait(fmt.Sprintf("even with checkpointing, up to %d MiB currently projected", ceiling))
	}
	if !canLend(s, "") {
		return wait("another batch job is active or draining")
	}
	if err := room(&s, 1, now); err != nil {
		if s.Reserved == len(residents)+1 {
			return wait("standby slot requires an eligible idle lender")
		}
		return wait(err.Error())
	}
	// Backfill only with explicitly bounded spare work. Once the head has
	// waited five minutes give it a full idle window between backfills.
	if q.MiB > s.FreeMiB-reserveMiB && (now.Sub(q.Created) < 5*time.Minute || s.QuietSeconds >= 60) {
		for i, next := range s.Queue {
			if i > 0 && next.RunLimit > 0 && next.RunLimit <= 120 && room(&s, next.MiB, now) == nil {
				return decision{Action: "backfill", Index: i, Reason: "short job fits spare memory while queue head waits"}
			}
		}
	}
	if q.MiB <= 0 || q.MiB > s.TotalMiB-reserveMiB {
		return wait("request exceeds usable GPU capacity")
	}
	if allowed == "" {
		return wait("insufficient spare VRAM, parking disabled")
	}
	if s.QuietSeconds < 60 {
		return wait(fmt.Sprintf("insufficient spare VRAM, waiting for GPU idle (%d/60s)", s.QuietSeconds))
	}
	if ceiling > 0 {
		return wait(fmt.Sprintf("up to %d MiB currently projected after checkpointing", ceiling))
	}
	return wait("insufficient spare VRAM, no eligible checkpoint frees enough memory")
}
