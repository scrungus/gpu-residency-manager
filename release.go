package main

import (
	"context"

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

func room(s *snapshot, mb int, now time.Time) error {
	if s == nil || now.Sub(s.At) > 45*time.Second || s.At.After(now) {
		return fmt.Errorf("no recent GPU sample")
	}
	// The sixth logical slot is for a single checkpoint borrower only.
	maxHeld := len(residents)
	if s.Parked != "" && s.Target != "" {
		if podName(*s, s.Target) == "" {
			return fmt.Errorf("checkpoint target disappeared")
		}
		maxHeld++
	}
	if s.Transition || len(s.Pods) != s.Reserved || s.Reserved > maxHeld || s.Allocatable <= s.Reserved {
		return fmt.Errorf("no ordinary GPU slot available")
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
	if mb < 1 || mb > s.FreeMiB-reserveMiB {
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
func release(ctx context.Context, s snapshot) (failure string) {
	if os.Getenv("GRM_RELEASE") != "true" || len(s.Queue) == 0 || !canLend(s, s.Target) {
		return
	}
	q := s.Queue[s.Plan.Index]
	if spare(q.MiB, q.UID) != nil {
		return "waiting for fresh capacity"
	}
	raw, e := command(ctx, "nvidia-smi", "--query-gpu=memory.free", "--format=csv,noheader,nounits")
	if e != nil {
		return "GPU memory recheck failed"
	}
	free, e := strconv.Atoi(strings.TrimSpace(string(raw)))
	if e != nil || free-reserveMiB < q.MiB {
		return "GPU capacity changed on final check"
	}
	if !strings.HasPrefix(q.Name, batchNS+"/") {
		if err := releasePod(ctx, q); err != nil {
			log.Printf("gate release failed %s: %v", q.Name, err)
			return "gate release failed, retrying"
		}
		releases.Add(1)
		return
	}
	name := strings.TrimPrefix(q.Name, batchNS+"/")
	var j job
	if e := liveLookup(ctx, "jobs", batchNS, name, &j); e != nil || j.Metadata.UID != q.UID || !j.Spec.Suspend || j.Metadata.DeletionTimestamp != nil || checkBatch(j) != nil || estimate(j) != q.MiB || deadline(j, false) != q.RunLimit {
		return "job changed, refreshing"
	}
	patch, err := releasePatch(j, s.Parked != "" && s.Parked == q.UID)
	if err != nil {
		return
	}
	_, e = command(ctx, "kubectl", "patch", "job", name, "-n", batchNS, "--type=json", "-p", string(patch), "--request-timeout=8s")
	if e != nil {
		log.Printf("release %s failed: %v", q.Name, e)
		return "job admission failed, retrying"
	}
	releases.Add(1)
	log.Printf("released %s uid=%s estimateMiB=%d", q.Name, q.UID, q.MiB)
	return ""
}
