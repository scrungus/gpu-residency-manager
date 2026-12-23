package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestGatedNotebook(t *testing.T) {
	t.Setenv("GRM_GATE_NAMESPACES", "jupyterhub,arc-jobs,lab")
	t.Setenv("GRM_POD_CLIENTS", "jupyterhub:hub,lab:runner")
	j := batchFixture(t)
	p := pod{Spec: j.Spec.Template.Spec, Metadata: metadata{Name: "notebook", Namespace: "jupyterhub", UID: "abc", ResourceVersion: "1"}}
	p.Status.Phase = "Pending"
	r := admissionRequest{Operation: "CREATE", Namespace: p.Metadata.Namespace}
	r.UserInfo.Username = "system:serviceaccount:jupyterhub:hub"
	r.Resource.Resource = "pods"
	check := func(ok bool) {
		t.Helper()
		r.Object = raw(t, p)
		err := validate(context.Background(), r, nil, nil)
		if (err == nil) != ok {
			t.Fatalf("expected %v: %v", ok, err)
		}
	}
	check(false)
	p.Spec.SchedulingGates = []gate{{gateName}}
	check(true)
	p.Spec.NodeName = "prebound"
	check(false)
	p.Spec.NodeName = ""
	p.Metadata.Annotations = map[string]string{"gpu.homelab/vram-mib": "2"}
	check(false)
	p.Metadata.Annotations = nil
	r.UserInfo.Username = "system:serviceaccount:lab:runner"
	check(false)
	r.Namespace = "lab"
	check(true)
	s := snapshot{PodBorrowers: map[string]bool{}}
	trackPod(&s, p)
	if len(s.Queue) != 1 || s.Queue[0].MiB != 1024 || s.Queue[0].Deadline != 0 || !borrowerDone(s, "abc", "target") {
		t.Fatal("unexpected queue or premature lease")
	}
	q := s.Queue[0]
	patch, err := podPatch(p, q)
	var ops []map[string]any
	if err != nil || json.Unmarshal(patch, &ops) != nil || len(ops) != 4 || ops[0]["value"] != "abc" || ops[1]["value"] != "1" || ops[3]["op"] != "remove" {
		t.Fatal("missing patch fences")
	}
	for _, change := range []func(*pod){
		func(p *pod) { p.Metadata.UID = "other" },
		func(p *pod) { now := time.Now(); p.Metadata.DeletionTimestamp = &now },
		func(p *pod) { p.Spec.SchedulingGates = []gate{{"other"}, {gateName}} },
		func(p *pod) { p.Metadata.Annotations = map[string]string{"gpu.homelab/vram-mib": "4096"} },
		func(p *pod) { p.Status.Phase = "Running" },
	} {
		bad := p
		change(&bad)
		if _, err := podPatch(bad, q); err == nil {
			t.Fatal("stale release")
		}
	}
	p.Spec.SchedulingGates = nil
	trackPod(&s, p)
	if !s.Transition || borrowerDone(s, "abc", "target") || !borrowerDone(s, "replacement", "target") {
		t.Fatal("unbound release not tracked by UID")
	}
	now := time.Now()
	p.Metadata.DeletionTimestamp = &now
	p.Spec.NodeName = "node"
	s.PodBorrowers = map[string]bool{}
	trackPod(&s, p)
	if borrowerDone(s, "abc", "target") {
		t.Fatal("draining borrower")
	}
}

func TestDirectPodOrdering(t *testing.T) {
	q := []request{{Name: "lab/later", Priority: 1, Created: time.Now()}, {Name: "gpu-batch/first", Priority: 2}, {Name: "lab/earlier", Priority: 1}}
	sortQueue(q)
	if q[0].Priority != 2 || q[1].Name != "lab/earlier" {
		t.Fatal(q)
	}
}
