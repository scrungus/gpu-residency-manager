package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"time"
)

const idle = "idle"
const noUID = "00000000-0000-0000-0000-000000000000"

func keeper(ctx context.Context, pod, operation, jobID string) (ticket string, pinned bool, target string, err error) {
	d := net.Dialer{Timeout: time.Second}
	c, e := d.DialContext(ctx, "unix", "/run/grm/keeper.sock")
	if e != nil {
		return "", false, "", e
	}
	defer c.Close()
	deadline := time.Now().Add(18 * time.Second)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	c.SetDeadline(deadline)
	if _, e = fmt.Fprintf(c, "%s %s %s\n", pod, operation, jobID); e != nil {
		return "", false, "", e
	}
	line, e := bufio.NewReader(io.LimitReader(c, 128)).ReadString('\n')
	if e != nil {
		return "", false, "", e
	}
	f := strings.Fields(line)
	if len(f) != 3 || (f[0] != idle && (len(f[0]) != 36 || len(f[2]) != 36)) {
		return "", false, "", fmt.Errorf("invalid keeper response")
	}
	return f[0], f[1] == "1", f[2], nil
}

// Kubernetes keeps counting a parked Job against its deadline. Only lend
// from a lower-priority Job with time for the entire borrower and recovery.
func canLend(s snapshot, target string) bool {
	if !s.Busy && !s.BatchPod {
		return true
	}
	if target == "" || len(s.Queue) == 0 || len(s.ActiveJobs) != 1 || len(s.BatchOwners) != 1 {
		return false
	}
	owner := s.BatchOwners[target]
	j, ok := s.ActiveJobs[owner]
	if owner == "" || !ok || j.Metadata.DeletionTimestamp != nil || j.Status.StartTime.IsZero() || j.Status.Active != 1 {
		return false
	}
	rank, ok := priorityOf(j)
	q := s.Queue[0]
	if j.Spec.ActiveDeadlineSeconds == 0 {
		return ok && q.Priority > rank && q.Deadline > 0
	}
	remaining := j.Status.StartTime.Add(time.Duration(j.Spec.ActiveDeadlineSeconds) * time.Second).Sub(s.At)
	return ok && q.Priority > rank && q.Deadline > 0 && remaining > time.Duration(q.Deadline+30)*time.Second
}

// A parked Job remains active throughout. Wait specifically for the
// borrower and its Pods, including Pods draining after cancellation.
func borrowerDone(s snapshot, ticket, target string) bool {
	if s.PodBorrowers[ticket] {
		return false
	}
	if _, exists := s.ActiveJobs[ticket]; exists {
		return false
	}
	for uid, jobUID := range s.BatchOwners {
		if uid != target || jobUID == ticket {
			return false
		}
	}
	return true
}

// Resolve all admitted GPU allocations each pass. Never target an
// unallocated process (including the keeper) or a host PID directly.
func candidate(s snapshot, mb int, allowed string) string {
	if s.Parked != "" || s.QuietSeconds < 60 || s.Transition || mb <= s.FreeMiB-headroom(s) || allowed == "" {
		return ""
	}
	best := ""
	smallest := 10241
	for pod, uid := range s.UIDs {
		if uid == "" || s.Pods[pod] != 1 || !canLend(s, uid) || s.At.Sub(s.PodStarted[uid]) < 60*time.Second {
			continue
		}
		eligible := allowed == "*"
		for _, name := range strings.Split(allowed, ",") {
			if residents[name] != "" && strings.HasPrefix(pod, name+"-") {
				eligible = true
			}
		}
		if !eligible {
			continue
		}
		used, n := 0, 0
		for _, p := range s.Processes {
			if p.Owner == pod {
				used += p.UsedMiB
				n++
			}
		}
		if n == 0 || n > 32 || used <= 0 || used > 10240 || used > smallest || used == smallest && uid >= best {
			continue
		}
		if strings.HasPrefix(pod, "knowledge/jev-") && n != 2 {
			continue
		}
		check := s
		check.Parked, check.Target = "projection", uid
		check.FreeMiB += used - 256
		if room(&check, mb, time.Now()) == nil {
			best, smallest = uid, used
		}
	}
	return best
}

func podName(s snapshot, uid string) string {
	for name, v := range s.UIDs {
		if v == uid {
			return name
		}
	}
	return ""
}

func holdsLease(s snapshot, ticket string) bool {
	if s.PodBorrowers[ticket] {
		return true
	}
	if _, ok := s.ActiveJobs[ticket]; ok {
		return true
	}
	for _, owner := range s.BatchOwners {
		if owner == ticket {
			return true
		}
	}
	return false
}

func reconcile(ctx context.Context, s snapshot) bool {
	if os.Getenv("GRM_KEEPER") != "true" {
		sample.Store(&s)
		release(ctx, s)
		return false
	}
	ticket, pinned, target, err := keeper(ctx, noUID, "status", "-")
	keeperUp.Store(err == nil)
	if err != nil {
		log.Printf("keeper unavailable, pausing releases: %v", err)
		sample.Store(nil)
		return false
	}
	s.Pinned = pinned
	if ticket == idle {
		restorePending.Store(false)
	}
	if ticket != idle {
		s.Parked = ticket
		s.Target = target
		sample.Store(&s)
		if holdsLease(s, ticket) {
			// Cover active Jobs and their draining workers as well as gated Pods.
			got, _, owner, e := keeper(ctx, target, "renew", ticket)
			if e != nil || got != ticket || owner != target {
				sample.Store(nil)
				keeperUp.Store(false)
			}
			return true
		}
		if borrowerDone(s, ticket, target) {
			restorePending.Store(true)
			sample.Store(nil)
			got, _, _, e := keeper(ctx, target, "restore", ticket)
			if e != nil || got != idle {
				log.Printf("restore pending for %s: %v", ticket, e)
			} else {
				restorePending.Store(false)
				log.Printf("restored pod=%s after job=%s", target, ticket)
			}
		}
		return true
	}
	sample.Store(&s)
	if os.Getenv("GRM_RELEASE") != "true" || len(s.Queue) == 0 {
		return false
	}
	q := s.Queue[0]
	uid := candidate(s, q.MiB, os.Getenv("GRM_OFFLOAD"))
	if uid == "" {
		release(ctx, s)
		return false
	}
	sample.Store(nil)
	got, _, owner, e := keeper(ctx, uid, "park", q.UID)
	if e != nil || got != q.UID || owner != uid {
		parkFailures.Add(1)
		log.Printf("park deferred for %s: %v", q.Name, e)
		return e != nil || got != idle
	}
	log.Printf("parked %s uid=%s for %s job=%s", podName(s, uid), uid, q.Name, q.UID)
	// Re-list after the transfer. A canceled or reprioritized Job must
	// never transfer its temporary memory budget to a different Job.
	next, e := collect(ctx)
	if e != nil || next.ComputePct+next.EncodePct+next.DecodePct != 0 || len(next.Queue) == 0 || next.Queue[0].UID != q.UID || !canLend(next, uid) {
		return true
	}
	if next.UIDs[podName(s, uid)] != uid {
		return true
	}
	next.Parked, next.Target, next.Pinned = q.UID, uid, true
	sample.Store(&next)
	release(ctx, next)
	return true
}
