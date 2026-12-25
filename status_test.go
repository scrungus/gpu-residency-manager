package main

import (
	"strings"
	"testing"
	"time"
)

func TestQueueStatus(t *testing.T) {
	now := time.Now()
	s := snapshot{At: now, TotalMiB: 12282, FreeMiB: 8795, Reserved: 4, Allocatable: 6, Pods: map[string]int{}, Queue: []request{{UID: "a", MiB: 1536}, {UID: "b", MiB: 512}}}
	for k := range residents {
		s.Pods[k+"-abc-xyz"] = 1
	}
	check := func(want string) {
		t.Helper()
		m := queueStatus(&s, now, "*")
		if !strings.Contains(m["a"], want) || !strings.Contains(m["b"], "position 2/2") {
			t.Fatal(m)
		}
	}
	check("7259 MiB available after reserve, fits")
	s.Busy = true
	check("active or draining")
	s.Busy = false
	s.FreeMiB = 2200
	check("idle")
	s.QuietSeconds = 70
	check("no eligible checkpoint")
	s.Allocatable = 4
	check("no free GPU slot")
	if len(queueStatus(&s, now.Add(time.Minute), "*")) != 0 {
		t.Fatal("stale sample")
	}
}
func TestResidents(t *testing.T) {
	for _, v := range []string{"", "{}", "null", `{"x":"gpu"}`, `{"ns/app":""}`} {
		if _, err := residentPolicy(v); err == nil {
			t.Fatal(v)
		}
	}
	if m, err := residentPolicy(`{"ns/app":"worker"}`); err != nil || m["ns/app"] != "worker" {
		t.Fatal(err)
	}
}
func TestObservedUsage(t *testing.T) {
	now := time.Now()
	s := snapshot{At: now, UIDs: map[string]string{"ns/p": "pid"}, BatchOwners: map[string]string{"pid": "job"}, Processes: []process{{Owner: "ns/p", UsedMiB: 500}, {Owner: "other", UsedMiB: 100}}}
	if got := queueStatus(&s, now, "*")["job"]; got != "500 MiB CUDA observed" {
		t.Fatal(got)
	}
}
