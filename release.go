package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

var sample atomic.Pointer[snapshot]

func estimate(j job) int {
	n, _ := strconv.Atoi(j.Metadata.Annotations["gpu.homelab/vram-mib"])
	return n
}

// A newly restarted JEV can appear to have several GiB available until its
// first request loads the second model. Keep room for both models.
func headroom(s snapshot) int {
	if s.Parked != "" {
		for name, uid := range s.UIDs {
			if uid == s.Target && strings.HasPrefix(name, "knowledge/jev-") {
				return reserveMiB
			}
		}
	}
	used := 0
	for _, p := range s.Processes {
		if strings.HasPrefix(p.Owner, "knowledge/jev-") {
			used += p.UsedMiB
		}
	}
	return reserveMiB + max(0, 9216-used)
}

func room(s *snapshot, mb int, now time.Time) error {
	if s == nil || now.Sub(s.At) > 45*time.Second || s.At.After(now) {
		return fmt.Errorf("no recent GPU sample")
	}
	// The sixth logical slot is for a single checkpoint borrower only.
	maxHeld := len(residents)
	if s.Parked != "" && s.Target != "" {
		maxHeld++
	}
	if s.Transition || len(s.Pods) != s.Reserved || s.Reserved > maxHeld || s.Allocatable <= s.Reserved {
		return fmt.Errorf("no spare slot alongside the four residents")
	}
	for name := range residents {
		found := false
		for pod, n := range s.Pods {
			if strings.HasPrefix(pod, name+"-") && n == 1 {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("waiting for all protected services")
		}
	}
	if mb < 1 || mb > s.FreeMiB-headroom(*s) {
		return fmt.Errorf("insufficient VRAM above reserve")
	}
	return nil
}
func budget(s *snapshot, mb int, uid string) error {
	if s != nil && s.Parked != "" && s.Parked != uid {
		return fmt.Errorf("GPU reserved for checkpoint owner Job")
	}
	return room(s, mb, time.Now())
}
func spare(mb int, uid string) error { return budget(sample.Load(), mb, uid) }

// The sole writer is a Recreate deployment. The namespace quota is a second
// guard against overlapping Pod allocations. Test both UID and version on patch.
func release(ctx context.Context, s snapshot) {
	if os.Getenv("GRM_RELEASE") != "true" || len(s.Queue) == 0 || !canLend(s, s.Target) {
		return
	}
	q := s.Queue[0]
	if spare(q.MiB, q.UID) != nil {
		return
	}
	raw, e := command(ctx, "nvidia-smi", "--query-gpu=memory.free", "--format=csv,noheader,nounits")
	if e != nil {
		return
	}
	free, e := strconv.Atoi(strings.TrimSpace(string(raw)))
	if e != nil || free-headroom(s) < q.MiB {
		return
	}
	if !strings.HasPrefix(q.Name, batchNS+"/") {
		if err := releasePod(ctx, q); err != nil {
			log.Printf("gate release failed %s: %v", q.Name, err)
			return
		}
		releases.Add(1)
		return
	}
	name := strings.TrimPrefix(q.Name, batchNS+"/")
	var j job
	if e := liveLookup(ctx, "jobs", batchNS, name, &j); e != nil || j.Metadata.UID != q.UID || !j.Spec.Suspend || j.Metadata.DeletionTimestamp != nil || checkBatch(j) != nil || estimate(j) != q.MiB {
		return
	}
	patch, _ := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": q.UID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": j.Metadata.ResourceVersion},
		{"op": "test", "path": "/spec/suspend", "value": true},
		{"op": "replace", "path": "/spec/suspend", "value": false}})
	_, e = command(ctx, "kubectl", "patch", "job", name, "-n", batchNS, "--type=json", "-p", string(patch), "--request-timeout=8s")
	if e != nil {
		log.Printf("release %s failed: %v", q.Name, e)
		return
	}
	releases.Add(1)
	log.Printf("released %s uid=%s estimateMiB=%d", q.Name, q.UID, q.MiB)
}
