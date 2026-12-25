package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func raw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	return b
}

func batchFixture(t *testing.T) job {
	j := example(t, "test", "normal", 1)
	j.Metadata.Namespace = batchNS
	j.Metadata.UID = "job-id"
	j.Metadata.Labels = map[string]string{"gpu.homelab/managed": "true"}
	j.Spec.ActiveDeadlineSeconds = 60
	j.Spec.TTLSecondsAfterFinished = 300
	j.Spec.BackoffLimit = new(int)
	p := &j.Spec.Template.Spec
	p.RuntimeClassName = "nvidia"
	p.RestartPolicy = "Never"
	p.AutomountServiceAccountToken = new(bool)
	p.Containers[0].Image = "registry.lab/test@sha256:" + strings.Repeat("a", 64)
	return j
}

func TestBatchLifecycle(t *testing.T) {
	j := batchFixture(t)
	r := admissionRequest{Namespace: batchNS, Operation: "CREATE", Object: raw(t, j)}
	r.Resource.Resource = "jobs"
	check := func(ok bool) {
		t.Helper()
		e := validate(context.Background(), r, nil, func(mib int, _ string) error {
			if mib != 1024 {
				t.Fatal(mib)
			}
			return nil
		})
		if (e == nil) != ok {
			t.Fatalf("want allow=%v, got %v", ok, e)
		}
	}
	check(true)
	r.OldObject = r.Object
	j.Spec.Suspend = false
	r.Object = raw(t, j)
	check(false)
	r.Operation = "UPDATE"
	check(false)
	r.UserInfo.Username = manager
	check(true)
	j.Metadata.Annotations["gpu.homelab/vram-mib"] = "64"
	r.Object = raw(t, j)
	check(false)
}

func TestBatchLimits(t *testing.T) {
	for _, mutate := range []func(*job){
		func(j *job) { j.Spec.ActiveDeadlineSeconds = -1 },
		func(j *job) { j.Spec.Template.Spec.Containers[0].Image = "untrusted:latest" },
		func(j *job) { j.Metadata.Labels = nil },
		func(j *job) { j.Metadata.Annotations["gpu.homelab/vram-mib"] = "20000" },
		func(j *job) { j.Spec.Template.Spec.AutomountServiceAccountToken = nil },
		func(j *job) { j.Spec.Template.Spec.NodeName = "node" },
	} {
		j := batchFixture(t)
		mutate(&j)
		if checkBatch(j) == nil {
			t.Fatal("unsafe job accepted")
		}
	}
}

func TestResidentChain(t *testing.T) {
	p := pod{Spec: batchFixture(t).Spec.Template.Spec}
	p.Spec.Containers[0].Name = "scorer"
	p.Metadata.OwnerReferences = []reference{{"ReplicaSet", "jev-rs", "rs-id", true}}
	var rs, d workloadObject
	rs.Metadata.UID = "rs-id"
	rs.Metadata.OwnerReferences = []reference{{"Deployment", "jev", "dep-id", true}}
	d.Metadata = metadata{Name: "jev", UID: "dep-id", Labels: map[string]string{policyLabel: "resident"}}
	one := 1
	d.Spec.Replicas = &one
	d.Spec.Template.Spec = p.Spec
	get := func(_ context.Context, res, ns, name string, dst any) error {
		if res == "replicasets" {
			*dst.(*workloadObject) = rs
		} else {
			*dst.(*workloadObject) = d
		}
		return nil
	}
	r := admissionRequest{Namespace: "knowledge", Object: raw(t, p)}
	r.Resource.Resource = "pods"
	check := func(ok bool) {
		t.Helper()
		e := validate(context.Background(), r, get, nil)
		if (e == nil) != ok {
			t.Fatalf("want allow=%v, got %v", ok, e)
		}
	}
	check(false)
	r.UserInfo.Username = controller + "replicaset-controller"
	check(true)
	d.Metadata.UID = "replacement"
	check(false)
	d.Metadata.UID = "dep-id"
	d.Metadata.Labels = nil
	check(false)
}

func TestReservationProtection(t *testing.T) {
	now := time.Now()
	s := snapshot{At: now, Allocatable: 5, Reserved: 4, FreeMiB: reserveMiB + 1024, Pods: map[string]int{}}
	s.Processes = []process{{Owner: "knowledge/jev-abc-xyz", UsedMiB: 2962}}
	for k := range residents {
		s.Pods[k+"-abc-xyz"] = 1
	}
	if room(&s, 1024, now) != nil || room(&s, 1025, now) == nil || room(&s, 512, now.Add(time.Minute)) == nil {
		t.Fatal("capacity or freshness")
	}
	s.Transition = true
	if room(&s, 1, now) == nil {
		t.Fatal("unready workload")
	}
	s.Transition = false
	s.FreeMiB = 8795
	if room(&s, 1536, now) != nil || room(&s, 7259, now) != nil || room(&s, 7260, now) == nil {
		t.Fatal("single process must use measured free VRAM and global reserve")
	}
	s.Allocatable = 4
	if room(&s, 512, now) == nil {
		t.Fatal("no slot")
	}
	s.Allocatable = 5
	delete(s.Pods, "knowledge/jev-abc-xyz")
	if room(&s, 512, now) == nil {
		t.Fatal("missing resident")
	}
}

func TestFailClosedWithoutKeeperOrOwner(t *testing.T) {
	if budget(nil, 1, "") == nil {
		t.Fatal("missing telemetry")
	}
	p := pod{}
	p.Metadata.OwnerReferences = []reference{{Controller: true, Kind: "ReplicaSet", UID: "owner", Name: "rs"}}
	c := container{Name: "scorer"}
	c.Resources.Limits = map[string]string{gpuKey: "1"}
	p.Spec.Containers = []container{c}
	r := admissionRequest{Operation: "CREATE", Namespace: "knowledge", Object: raw(t, p)}
	r.Resource.Resource = "pods"
	r.UserInfo.Username = controller + "replicaset-controller"
	missing := func(context.Context, string, string, string, any) error { return context.DeadlineExceeded }
	if validate(context.Background(), r, missing, nil) == nil {
		t.Fatal("owner lookup failure accepted")
	}
	r.UserInfo.Username = "unexpected"
	if validate(context.Background(), r, nil, nil) == nil {
		t.Fatal("unexpected controller accepted")
	}
}

func TestDirectAdmissionRoutesAndOwnership(t *testing.T) {
	j := batchFixture(t)
	p := pod{Spec: j.Spec.Template.Spec}
	r := admissionRequest{Operation: "CREATE", Namespace: "jupyterhub", Object: raw(t, p)}
	r.Resource.Resource = "pods"
	r.UserInfo.Username = "system:serviceaccount:jupyterhub:hub"
	ok := func(n int, uid string) error { return nil }
	unavailable := func(n int, uid string) error { return context.DeadlineExceeded }
	if validate(context.Background(), r, nil, ok) != nil || validate(context.Background(), r, nil, unavailable) == nil {
		t.Fatal("notebook capacity gate")
	}
	r.UserInfo.Username = "unexpected"
	if validate(context.Background(), r, nil, ok) == nil {
		t.Fatal("untrusted notebook submitter")
	}
	for _, ns := range []string{"arc-jobs", "arc-exp09"} {
		r.Resource.Resource = "jobs"
		r.Namespace = ns
		r.UserInfo.Username = "system:serviceaccount:" + ns + ":arc-dispatch"
		if validate(context.Background(), r, nil, ok) != nil || validate(context.Background(), r, nil, unavailable) == nil {
			t.Fatal("ARC capacity gate")
		}
	}
	r.Namespace = batchNS
	r.Resource.Resource = "pods"
	r.UserInfo.Username = controller + "job-controller"
	p.Metadata.OwnerReferences = []reference{{"Job", "test", "job-id", true}}
	r.Object = raw(t, p)
	get := func(_ context.Context, _, _, _ string, obj any) error { *obj.(*job) = j; return nil }
	if validate(context.Background(), r, get, ok) == nil {
		t.Fatal("suspended owner")
	}
	j.Spec.Suspend = false
	if validate(context.Background(), r, get, ok) != nil {
		t.Fatal("released Job blocked")
	}
	j.Metadata.UID = "other"
	if validate(context.Background(), r, get, ok) == nil {
		t.Fatal("stale Job identity")
	}
}

func init() {
	residents = map[string]string{
		"knowledge/jev": "scorer", "plex/plex-plex": "plex",
		"jellyfin/jellyfin": "jellyfin", "mamas-image-protection/image-protection": "api",
	}
}
