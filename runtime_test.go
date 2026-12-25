package main

import (
	"context"
	"encoding/json"
	"testing"
)

func TestRuntimeRelease(t *testing.T) {
	prev := limits
	t.Cleanup(func() { limits = prev })
	t.Setenv("GRM_RUNTIME_LIMITS", `{"*":{"borrow":300},"person":{"borrow":1800},"limited":{"borrow":1800,"max":1800}}`)
	if err := configureRuntime(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		user                   string
		seconds, spare, borrow int
	}{
		{"", 0, 0, 300}, {"", 4000, 4000, 300}, {"person", 0, 0, 1800}, {"person", 3600, 3600, 1800}, {"person", 60, 60, 60}, {"limited", 0, 1800, 1800}, {"limited", 2000, 1800, 1800},
	} {
		j := batchFixture(t)
		j.Metadata.Labels[submitterLabel] = tc.user
		j.Spec.ActiveDeadlineSeconds = tc.seconds
		if err := checkBatch(j); err != nil {
			t.Fatal(err)
		}
		q, err := queue([]job{j})
		if err != nil || q[0].Deadline != tc.borrow {
			t.Fatalf("queue %+v %v", q, err)
		}
		for borrow, want := range map[bool]int{false: tc.spare, true: tc.borrow} {
			raw, err := releasePatch(j, borrow)
			var ops []struct {
				Path  string
				Value any
			}
			if err != nil || json.Unmarshal(raw, &ops) != nil {
				t.Fatal(err)
			}
			n := j.Spec.ActiveDeadlineSeconds
			for _, op := range ops {
				if op.Path == "/spec/activeDeadlineSeconds" {
					n = int(op.Value.(float64))
				}
			}
			if n != want || ops[len(ops)-1].Path != "/spec/suspend" {
				t.Fatalf("%+v %s", tc, raw)
			}
		}
	}
}

func TestParkedJobDeadline(t *testing.T) {
	j := batchFixture(t)
	j.Spec.ActiveDeadlineSeconds = 0
	prior := sample.Load()
	defer sample.Store(prior)
	sample.Store(&snapshot{Parked: j.Metadata.UID})
	r := admissionRequest{Namespace: batchNS, Operation: "UPDATE", OldObject: raw(t, j)}
	r.Resource.Resource = "jobs"
	r.UserInfo.Username = manager
	j.Spec.Suspend = false
	check := func(ok bool) {
		r.Object = raw(t, j)
		err := validate(context.Background(), r, nil, func(int, string) error { return nil })
		if (err == nil) != ok {
			t.Fatalf("allow=%v got %v", ok, err)
		}
	}
	check(false)
	j.Spec.ActiveDeadlineSeconds = 300
	check(true)
	r.OldObject = r.Object
	j.Spec.ActiveDeadlineSeconds = 0
	check(false)
}

func TestJobRenewal(t *testing.T) {
	s := snapshot{ActiveJobs: map[string]job{"active": {}}, BatchOwners: map[string]string{"pod": "draining"}, PodBorrowers: map[string]bool{"interactive": true}}
	for _, ticket := range []string{"active", "draining", "interactive"} {
		if !holdsLease(s, ticket) {
			t.Fatal(ticket)
		}
	}
	if holdsLease(s, "gone") {
		t.Fatal("renewed missing borrower")
	}
	delete(s.BatchOwners, "pod")
	if holdsLease(s, "draining") {
		t.Fatal("renewed drained borrower")
	}
}
