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
	for i, q := range s.Queue {
		reason := "waiting for earlier work"
		if i == 0 {
			reason = waitReason(*s, q, now, allowed)
		}
		result[q.UID] = fmt.Sprintf("position %d/%d, %d MiB available after reserve, %s", i+1, len(s.Queue), max(0, s.FreeMiB-reserveMiB), reason)
	}
	return result
}

func waitReason(s snapshot, q request, now time.Time, allowed string) string {
	switch {
	case s.Parked != "":
		return "checkpoint in use or being restored"
	case s.Transition:
		return "GPU workload starting or stopping"
	case s.Reserved >= s.Allocatable:
		return "no free GPU slot"
	case q.MiB > s.TotalMiB-reserveMiB:
		return "request exceeds usable GPU capacity"
	case candidate(s, q.MiB, allowed) != "":
		return "waiting for checkpoint transfer"
	case !canLend(s, ""):
		return "another batch job is active or draining"
	}
	if err := room(&s, q.MiB, now); err != nil {
		if q.MiB > s.FreeMiB-reserveMiB && allowed != "" {
			if s.QuietSeconds < 60 {
				return fmt.Sprintf("insufficient spare VRAM, waiting for GPU idle (%d/60s)", s.QuietSeconds)
			}
			return "insufficient spare VRAM, no eligible checkpoint frees enough memory"
		}
		return err.Error()
	}
	return "fits latest sample, awaiting final admission checks"
}
