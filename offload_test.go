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
	single := s
	single.Processes = s.Processes[:1]
	single.FreeMiB = 8795
	if candidate(single, 8000, "*") != "resident" || candidate(single, 1536, "*") != "" {
		t.Fatal("single process offload must depend on actual need")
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
		t.Fatal("replacement cannot inherit checkpoint identity")
	}
}

func TestAllGPUUsers(t *testing.T) {
	now := time.Now()
	s := snapshot{At: now, FreeMiB: 2100, QuietSeconds: 60, Allocatable: 6, Reserved: 4, Pods: map[string]int{}, UIDs: map[string]string{}, PodStarted: map[string]time.Time{}}
	for name := range residents {
		s.Pods[name+"-abc-xyz"] = 1
		s.UIDs[name+"-abc-xyz"] = name
	}
	s.Processes = []process{{Owner: "knowledge/jev-abc-xyz", UsedMiB: 3000}, {Owner: "knowledge/jev-abc-xyz", UsedMiB: 6200}}
	for _, name := range []string{"plex/plex-plex", "jellyfin/jellyfin", "mamas-image-protection/image-protection", "jupyterhub/lab", "lab/worker"} {
		pod := name + "-abc-xyz"
		_, fixed := residents[name]
		if !fixed {
			s.Reserved++
			s.Pods[pod] = 1
			s.UIDs[pod] = name
		}
		s.Processes = append(s.Processes, process{Owner: pod, UsedMiB: 720})
		if got := candidate(s, 800, "*"); got != name {
			t.Fatalf("%s picked %q", name, got)
		}
		if !fixed {
			if room(&s, 1, now) == nil {
				t.Fatal("ordinary admission used standby slot")
			}
			s.Allocatable = 5
			if candidate(s, 800, "*") != "" {
				t.Fatal("missing slot")
			}
			s.Allocatable = 6
			delete(s.Pods, pod)
			delete(s.UIDs, pod)
			s.Reserved--
		}
		s.Processes = s.Processes[:2]
	}
	s.Processes = append(s.Processes, process{Owner: "monitoring/grm-keeper", UsedMiB: 600})
	if candidate(s, 800, "*") != "knowledge/jev" {
		t.Fatal("unallocated process selected")
	}
}

func TestBatchLending(t *testing.T) {
	now := time.Now()
	j := example(t, "lender", "low", 1)
	j.Spec.Suspend = false
	j.Spec.ActiveDeadlineSeconds = 300
	j.Status.Active = 1
	j.Status.StartTime = now.Add(-time.Minute)
	s := snapshot{At: now, BatchPod: true, Busy: true, ActiveJobs: map[string]job{"A": j}, BatchOwners: map[string]string{"pod-A": "A"}, Queue: []request{{UID: "B", Priority: 2, Deadline: 60}}}
	if !canLend(s, "pod-A") || canLend(s, "other") {
		t.Fatal("wrong lender")
	}
	s.Queue[0].Priority = 0
	if canLend(s, "pod-A") {
		t.Fatal("equal priority")
	}
	s.Queue[0].Priority = 2
	s.Queue[0].Deadline = 250
	if canLend(s, "pod-A") {
		t.Fatal("deadline overrun")
	}
	s.ActiveJobs["B"] = job{}
	if borrowerDone(s, "B", "pod-A") {
		t.Fatal("borrower still active")
	}
	s.BatchOwners["pod-B"] = "B"
	delete(s.ActiveJobs, "B")
	if borrowerDone(s, "B", "pod-A") {
		t.Fatal("orphaned borrower pod")
	}
	delete(s.BatchOwners, "pod-B")
	if !borrowerDone(s, "B", "pod-A") {
		t.Fatal("lender blocked own restore")
	}
}

func candidate(s snapshot, mb int, allowed string) string {
	uid, _ := parkingOptions(s, mb, allowed)
	return uid
}
