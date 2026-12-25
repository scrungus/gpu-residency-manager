package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func scenario() snapshot {
	now := time.Now()
	s := snapshot{At: now, TotalMiB: 12282, FreeMiB: 8795, QuietSeconds: 90, Reserved: len(residents), Allocatable: 6, Pods: map[string]int{}, UIDs: map[string]string{}, PodStarted: map[string]time.Time{}, PodBorrowers: map[string]bool{}, Workers: map[string]workerState{}, BatchOwners: map[string]string{}, Queue: []request{{Name: "gpu-batch/first", UID: "first", MiB: 1536, Priority: 1, Deadline: 1800, Created: now}}}
	for k := range residents {
		p := k + "-abc-xyz"
		s.Pods[p] = 1
		s.UIDs[p] = k
		s.PodStarted[k] = now.Add(-2 * time.Minute)
	}
	s.Processes = []process{{Owner: "knowledge/jev-abc-xyz", UsedMiB: 2962}}
	return s
}
func TestSlotAndBackfill(t *testing.T) {
	s := scenario()
	if d := plan(s, s.At, "*", false); d.Action != "wait" || !strings.Contains(d.Reason, "paused") {
		t.Fatal(d)
	}
	s.Queue[0].MiB = 10746
	s.Queue = append(s.Queue, request{MiB: 512, UID: "second", RunLimit: 120})
	if d := plan(s, s.At, "*", true); d.Action != "backfill" || d.Index != 1 {
		t.Fatal(d)
	}
	s.Queue[1].RunLimit = 0
	if d := plan(s, s.At, "*", true); d.Action != "wait" {
		t.Fatal(d)
	}
	s.Queue[1].RunLimit = 30
	s.Queue[0].Created = s.At.Add(-time.Hour)
	s.QuietSeconds = 10
	if d := plan(s, s.At, "*", true); d.Action != "wait" {
		t.Fatal(d)
	}
	s = scenario()
	s.Reserved++
	s.Pods["interactive/lab"] = 1
	s.UIDs["interactive/lab"] = "fifth"
	s.PodStarted["fifth"] = s.At.Add(-time.Hour)
	s.FreeMiB -= 1024
	s.Processes = append(s.Processes, process{Owner: "interactive/lab", UsedMiB: 1024})
	for _, n := range []int{1536, 6500} {
		s.Queue[0].MiB = n
		if d := plan(s, s.At, "*", true); d.Action != "park" || d.Target != "fifth" {
			t.Fatal(n, d)
		}
	}
	s.QuietSeconds = 0
	if plan(s, s.At, "*", true).Action != "wait" {
		t.Fatal("busy slot")
	}
}
func TestStartup(t *testing.T) {
	s := scenario()
	j := batchFixture(t)
	j.Metadata.ResourceVersion = "4"
	j.Spec.Suspend = false
	j.Status.StartTime = s.At.Add(-startupLimit)
	j.Spec.ActiveDeadlineSeconds = 0
	if !stalled(j, workerState{}, s.At) || stalled(j, workerState{}, s.At.Add(-time.Second)) {
		t.Fatal("startup deadline")
	}
	p := pod{Spec: j.Spec.Template.Spec}
	p.Status.Phase = "Pending"
	p.Metadata.OwnerReferences = []reference{{UID: j.Metadata.UID, Controller: true}}
	trackWorker(&s, p)
	if !stalled(j, s.Workers[j.Metadata.UID], s.At) {
		t.Fatal("pending job")
	}
	for _, phase := range []string{"draining", "running", "unknown"} {
		if stalled(j, workerState{Phase: phase}, s.At) {
			t.Fatal(phase)
		}
	}
	j.Status.Ready = 1
	if stalled(j, s.Workers[j.Metadata.UID], s.At) {
		t.Fatal("ready job")
	}
	s = scenario()
	trackWorker(&s, pod{})
	if s.BatchPod || len(s.BatchOwners) != 0 || !borrowerDone(s, "done", "lender") {
		t.Fatal("cpu helper blocked GPU")
	}
}
func TestDispatchWithFakeCluster(t *testing.T) {
	prior := sample.Load()
	defer sample.Store(prior)
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("GRM_RELEASE", "true")
	t.Setenv("GRM_KEEPER", "false")
	j := batchFixture(t)
	j.Metadata.ResourceVersion = "1"
	j.Metadata.Name = "first"
	raw, _ := json.Marshal(j)
	scripts := map[string]string{"kubectl": "if [ \"$1\" = patch ]; then echo \"$@\" > " + dir + "/issued;else echo '" + string(raw) + "';fi", "nvidia-smi": "echo 8795"}
	for k, v := range scripts {
		if err := os.WriteFile(filepath.Join(dir, k), []byte("#!/bin/sh\n"+v), 0700); err != nil {
			t.Fatal(err)
		}
	}
	s := scenario()
	s.Queue, _ = queue([]job{j})
	reconcile(context.Background(), s)
	data, e := os.ReadFile(dir + "/issued")
	if e != nil || !strings.Contains(string(data), "patch job first") || !strings.Contains(string(data), "job-id") {
		t.Fatal(e, string(data))
	}
	if err := os.WriteFile(dir+"/nvidia-smi", []byte("#!/bin/sh\necho 512\n"), 0700); err != nil {
		t.Fatal(err)
	}
	reconcile(context.Background(), s)
	if sample.Load().Plan.Action != "retry" {
		t.Fatal("ignored fresh memory reading")
	}
}
func TestReports(t *testing.T) {
	s := scenario()
	s.Plan = plan(s, s.At, "*", false)
	prior := observed.Load()
	observed.Store(&s)
	defer observed.Store(prior)
	mux := http.NewServeMux()
	diagnosticRoutes(mux)
	for _, path := range []string{"/status", "/preview?mib=0"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if !strings.Contains(w.Body.String(), "paused by operator") || strings.Contains(w.Body.String(), "gpu-batch/") {
			t.Fatal(w.Body.String())
		}
	}
	if len(describeSample(&s, s.At.Add(time.Minute)).Jobs) > 0 {
		t.Fatal("stale report")
	}
}
