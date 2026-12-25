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
		s.Plan = plan(s, now, "*", true)
		m := describeSample(&s, now).Jobs
		if !strings.Contains(m["a"].Reason, want) || m["b"].Position != 2 || m["b"].Total != 2 || m["a"].Available != max(0, s.FreeMiB-reserveMiB) {
			t.Fatal(m)
		}
	}
	check("fits")
	s.Busy = true
	check("active or draining")
	s.Busy = false
	s.FreeMiB = 2200
	check("idle")
	s.QuietSeconds = 70
	check("no eligible checkpoint")
	s.Allocatable = 4
	check("no free GPU slot")
	if len(describeSample(&s, now.Add(time.Minute)).Jobs) != 0 {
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
	if got := describeSample(&s, now).Jobs["job"].Observed; got == nil || *got != 500 {
		t.Fatal(got)
	}
}

func TestDeviceProfile(t *testing.T) {
	keep, ceiling, err := deviceProfile("8192", "1024")
	if err != nil || keep != 1024 || ceiling != 7168 {
		t.Fatal(keep, ceiling, err)
	}
	for _, input := range [][2]string{{"", "1"}, {"1024", "1024"}, {"8192", "-1"}, {"8192", "0"}, {"2047", "1024"}} {
		if _, _, err := deviceProfile(input[0], input[1]); err == nil {
			t.Fatal(input)
		}
	}
	s := scenario()
	s.Queue[0].MiB = 9966
	if d := plan(s, s.At, "*", true); d.Action != "wait" || !strings.Contains(d.Reason, "9965 MiB") {
		t.Fatal(d)
	}
	s.Queue[0].MiB = 9965
	if d := plan(s, s.At, "*", true); d.Action != "park" {
		t.Fatal(d)
	}
}
func TestReadinessAndUsage(t *testing.T) {
	previous, wasUp := sample.Load(), keeperUp.Load()
	defer sample.Store(previous)
	defer keeperUp.Store(wasUp)
	s := scenario()
	keeperUp.Store(true)
	sample.Store(&s)
	if !schedulerReady(s.At) || schedulerReady(s.At.Add(time.Minute)) {
		t.Fatal("freshness gate")
	}
	keeperUp.Store(false)
	if schedulerReady(s.At) {
		t.Fatal("keeper missing")
	}
	s.ActiveJobs = map[string]job{"job": batchFixture(t)}
	s.BatchOwners[s.UIDs[s.Processes[0].Owner]] = "job"
	usage := describeSample(&s, s.At).Jobs["job"].Observed
	if usage == nil || *usage != 2962 || !strings.Contains(metrics(s), "grm_job_observed_bytes{uid=\"job\"} 3105882112") {
		t.Fatal(metrics(s))
	}
}
