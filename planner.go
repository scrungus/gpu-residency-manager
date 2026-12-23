package main

import (
	"fmt"
	"sort"
	"strconv"
	"time"
)

const reserveMiB = 1536

type request struct {
	Deadline int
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
		StartTime  time.Time
		Active     int
		Conditions []struct{ Type, Status string }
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
		q = append(q, request{j.Spec.ActiveDeadlineSeconds, m.key(), n, priority, m.CreationTimestamp, m.UID})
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

// A preview cannot authorize admission. In particular, quiet samples never
// override the protected status of existing workloads.
func preview(s snapshot) string {
	if s.Busy {
		return "managed job active or draining; controller checks checkpoint eligibility separately"
	}
	if len(s.Queue) == 0 {
		return "no managed jobs"
	}
	j := s.Queue[0]
	switch {
	case j.MiB <= 0 || j.MiB > s.TotalMiB-reserveMiB:
		return "reject: request exceeds usable VRAM"
	case s.Reserved >= s.Allocatable:
		return "wait: no Kubernetes GPU slot (offloading will not release a slot)"
	case s.Transition:
		return "wait: GPU workload starting or terminating"
	case s.FreeMiB-headroom(s) < j.MiB:
		return "wait: insufficient spare VRAM; controller evaluates offload separately"
	default:
		return "fits current slot and VRAM snapshot; observe only"
	}
}
