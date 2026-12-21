package main

import (
	"testing"
	"time"
)

func TestCheckpointBudget(t *testing.T) {
	now := time.Now()
	s := snapshot{At: now, FreeMiB: 2826, TotalMiB: 12282, QuietSeconds: 60, Allocatable: 5, Reserved: 4, Pods: map[string]int{}, UIDs: map[string]string{}}
	for name := range residents {
		s.Pods[name+"-abc-xyz"] = 1
	}
	const jev = "knowledge/jev"
	const pod = jev + "-abc-xyz"
	s.UIDs[pod] = "resident"
	s.Processes = []process{{Owner: pod, UsedMiB: 2962}, {Owner: pod, UsedMiB: 5950}}
	if candidate(s, 8000, jev) != "resident" || candidate(s, 512, jev) != "" || candidate(s, 10600, jev) != "" || candidate(s, 8000, "") != "" {
		t.Fatal("checkpoint selection")
	}
	for _, mutate := range []func(*snapshot){
		func(s *snapshot) { s.BatchPod = true }, func(s *snapshot) { s.Busy = true }, func(s *snapshot) { s.Transition = true }, func(s *snapshot) { s.QuietSeconds = 59 }, func(s *snapshot) { s.At = now.Add(-time.Minute) }, func(s *snapshot) { s.Processes = s.Processes[:1] }, func(s *snapshot) { s.Allocatable = 4 },
	} {
		bad := s
		mutate(&bad)
		if candidate(bad, 8000, jev) != "" {
			t.Fatal("unsafe checkpoint")
		}
	}
	s.Parked = "ticket"
	s.Target = "resident"
	s.Processes = nil
	s.FreeMiB = 11744
	if budget(&s, 8000, "ticket") != nil || budget(&s, 8000, "other") == nil || budget(&s, 512, "") == nil || budget(&s, 11000, "ticket") == nil {
		t.Fatal("exclusive checkpoint budget")
	}
	s.UIDs[pod] = "replacement"
	if budget(&s, 8000, "ticket") == nil {
		t.Fatal("replacement must retain cold model capacity")
	}
}
