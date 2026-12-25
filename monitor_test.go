package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDevice(t *testing.T) {
	var s snapshot
	if readDevice([]byte("12282, 3003, 0, 1, 0\n"), &s) != nil || s.FreeMiB != 3003 || s.EncodePct != 1 {
		t.Fatal(s)
	}
	for _, bad := range []string{"", "1, 0, -, 0, 0", "1, 2, 1, 0, 0", "1,0,0,0,0\n1,0,0,0,0", "1,0,0,0,101"} {
		if readDevice([]byte(bad), &s) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestQuietWindow(t *testing.T) {
	var w window
	for _, test := range []struct{ second, compute, enc, dec, want int }{
		{1, 0, 0, 0, 0}, {11, 0, 0, 0, 10}, {21, 0, 8, 0, 0}, {31, 0, 0, 0, 0},
		{41, 0, 0, 0, 10}, {67, 0, 0, 0, 0}, {77, 1, 0, 0, 0}, {87, 0, 0, 1, 0},
	} {
		s := snapshot{At: time.Unix(int64(test.second), 0), ComputePct: test.compute, EncodePct: test.enc, DecodePct: test.dec}
		if got := w.update(s, 10*time.Second); got != test.want {
			t.Errorf("%+v got %d", test, got)
		}
	}
}

func TestOwner(t *testing.T) {
	uid := "11111111-2222-3333-4444-555555555555"
	m := map[string]string{uid: "lab/demo"}
	for _, path := range []string{"0::/kubepods/burstable/pod" + uid + "/123", "0::/kubepods.slice/kubepods-besteffort-pod" + strings.ReplaceAll(uid, "-", "_") + ".slice/cri.scope"} {
		if owner(path, m) != "lab/demo" {
			t.Fatal(path)
		}
	}
	if owner("0::/other", m) != "unknown" {
		t.Fatal("unidentified process matched")
	}
}

func TestPreview(t *testing.T) {
	s := snapshot{At: time.Now(), Pods: map[string]int{}, TotalMiB: 12282, FreeMiB: 3000, Reserved: 4, Allocatable: 4, QuietSeconds: 3600, Queue: []request{{MiB: 512}}}
	for k := range residents {
		s.Pods[k+"-pod"] = 1
	}
	if !strings.Contains(preview(s), "no free GPU slot") {
		t.Fatal(preview(s))
	}
	s.Allocatable++
	s.FreeMiB = reserveMiB + 511
	if !strings.Contains(preview(s), "insufficient spare VRAM") {
		t.Fatal(preview(s))
	}
	s.FreeMiB++
	if !strings.HasPrefix(preview(s), "fits") {
		t.Fatal(preview(s))
	}
	s.Queue[0].MiB = 13000
	if !strings.Contains(preview(s), "exceeds usable") {
		t.Fatal(preview(s))
	}
}

func example(t *testing.T, name, priority string, created int64) job {
	t.Helper()
	var j job
	if err := json.Unmarshal([]byte(`{"metadata":{"namespace":"batch","annotations":{"gpu.homelab/vram-mib":"1024"}},"spec":{"suspend":true,"template":{"spec":{"containers":[{"resources":{"limits":{"nvidia.com/gpu":"1"}}}]}}}}`), &j); err != nil {
		t.Fatal(err)
	}
	j.Metadata.Name = name
	j.Metadata.CreationTimestamp = time.Unix(created, 0)
	j.Metadata.Annotations["gpu.homelab/priority"] = priority
	return j
}

func TestManagedQueue(t *testing.T) {
	q, e := queue([]job{example(t, "low", "low", 1), example(t, "later", "high", 3), example(t, "earlier", "high", 2)})
	if e != nil || len(q) != 3 || q[0].Name != "batch/earlier" || q[1].Name != "batch/later" {
		t.Fatal(q, e)
	}
}

func TestNoSecondJobOrInvalidInput(t *testing.T) {
	for _, change := range []func(*job){
		func(j *job) { j.Spec.Suspend = false },
		func(j *job) { j.Status.Active = 1 },
		func(j *job) { j.Metadata.Annotations["gpu.homelab/vram-mib"] = "0" },
		func(j *job) { j.Metadata.Annotations["gpu.homelab/priority"] = "urgent" },
		func(j *job) { j.Spec.Template.Spec.Containers = nil },
		func(j *job) { j.Spec.Template.Spec.InitContainers = j.Spec.Template.Spec.Containers },
		func(j *job) { n := 2; j.Spec.Parallelism = &n },
	} {
		j := example(t, "test", "normal", 1)
		change(&j)
		if _, e := queue([]job{j}); e == nil {
			t.Fatal("invalid job allowed")
		}
	}
}

func TestMetrics(t *testing.T) {
	s := snapshot{At: time.Unix(50, 0), TotalMiB: 5000, FreeMiB: 50, Reserved: 1, Pods: map[string]int{"lab/a": 1},
		Processes: []process{{1, "/bin/model", 3, "lab/a"}, {2, "/bin/model", 2, "lab/a"}},
		Queue:     []request{{MiB: 777}}}
	out := metrics(s)
	for _, sample := range []string{"grm_sample_success 1", "grm_sample_timestamp_seconds 50", "grm_vram_free_bytes 52428800",
		`grm_pod_slots{owner="lab/a"} 1`, `grm_compute_memory_bytes{owner="lab/a",executable="model"} 5242880`, "grm_head_request_bytes 814743552"} {
		if !strings.Contains(out, sample+"\n") {
			t.Errorf("missing %q in %s", sample, out)
		}
	}
	if strings.Contains(out, "/bin") || strings.Count(out, "grm_compute_memory_bytes") != 1 {
		t.Fatal(out)
	}
}

func TestQueueHealth(t *testing.T) {
	now := time.Now()
	s := snapshot{At: now, Queue: []request{{Created: now.Add(-time.Minute)}, {Created: now.Add(-12 * time.Minute)}}}
	if !strings.Contains(metrics(s), "grm_oldest_wait_seconds 720\n") {
		t.Fatal("oldest queued job hidden by priority")
	}
	s.Queue = nil
	if !strings.Contains(metrics(s), "grm_oldest_wait_seconds 0\n") {
		t.Fatal("stale queue age")
	}
}

func preview(s snapshot) string { return plan(s, time.Now(), "", true).Reason }
