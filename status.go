package main

import (
	"fmt"
	"time"
)

// Only report scheduling facts. Job names, commands and other owners stay private.
func queueStatus(s *snapshot, now time.Time, allowed string) map[string]string {
	result := map[string]string{}
	if s == nil || now.Sub(s.At) > 45*time.Second || now.Before(s.At) {
		return result
	}
	for pod, jobID := range s.BatchOwners {
		name := podName(*s, pod)
		if name == "" || jobID == "" {
			continue
		}
		used := 0
		for _, p := range s.Processes {
			if p.Owner == name {
				used += p.UsedMiB
			}
		}
		result[jobID] = fmt.Sprintf("%d MiB CUDA observed", used)
		if s.Target == pod {
			result[jobID] += ", parked for higher priority work"
		}
		if s.Parked == jobID {
			result[jobID] += ", borrowing GPU memory"
		}
	}
	d := s.Plan
	if d.Action == "" {
		d = plan(*s, now, allowed, true)
	}
	for i, q := range s.Queue {
		reason := "waiting for earlier work"
		if i == d.Index {
			reason = d.Reason
		} else if i == 0 {
			reason = "waiting for capacity, short job selected for backfill"
		}
		result[q.UID] = fmt.Sprintf("position %d/%d, %d MiB available after reserve, %s", i+1, len(s.Queue), max(0, s.FreeMiB-reserveMiB), reason)
	}
	return result
}
