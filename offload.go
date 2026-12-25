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
func borrowerDone(s snapshot, ticket, _ string) bool { return !holdsLease(s, ticket) }

func residentPod(name string) bool {
	for key := range residents {
		if strings.HasPrefix(name, key+"-") {
			return true
		}
	}
	return false
}

// Select the smallest sufficient checkpoint but report the ceiling across
// all eligible lenders. A ceiling is a projection, never a reservation.
func parkingOptions(s snapshot, mb int, allowed string) (string, int) {
	if s.Parked != "" || s.QuietSeconds < 60 || s.Transition || (mb <= s.FreeMiB-reserveMiB && s.Reserved <= len(residents)) || allowed == "" {
		return "", 0
	}
	best := ""
	ceiling := 0
	smallest := 10241
	for pod, uid := range s.UIDs {
		if uid == "" || s.Pods[pod] != 1 || !canLend(s, uid) || s.At.Sub(s.PodStarted[uid]) < 60*time.Second {
			continue
		}
		// Only lend the standby slot against the extra workload itself.
		if s.Reserved > len(residents) && residentPod(pod) {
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
		if n == 0 || n > 32 || used <= 0 || used > 10240 {
			continue
		}
		check := s
		check.Parked, check.Target = "projection", uid
		check.FreeMiB += used - 256
		if room(&check, 1, time.Now()) != nil {
			continue
		}
		capacity := check.FreeMiB - reserveMiB
		if check.TotalMiB > 0 {
			capacity = min(capacity, check.TotalMiB-reserveMiB)
		}
		ceiling = max(ceiling, capacity)
		if capacity >= mb && (used < smallest || used == smallest && uid < best) {
			best, smallest = uid, used
		}
	}
	return best, ceiling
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

func dispatch(ctx context.Context, s snapshot) {
	sample.Store(&s)
	if len(s.ActiveJobs) > 0 {
		expireUnstarted(ctx, s)
	}
	if s.Plan.Action == "release" || s.Plan.Action == "backfill" {
		if failure := release(ctx, s); failure != "" {
			update := s
			update.Plan.Action = "retry"
			update.Plan.Reason = failure
			sample.Store(&update)
		}
	}
}
func reconcile(ctx context.Context, s snapshot) bool {
	if os.Getenv("GRM_KEEPER") != "true" {
		s.Plan = plan(s, time.Now(), "", os.Getenv("GRM_RELEASE") == "true")
		dispatch(ctx, s)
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
		s.Plan = decision{Action: "wait", Reason: "checkpoint in use or being restored"}
		sample.Store(&s)
		if holdsLease(s, ticket) {
			// Cover active Jobs and their draining workers as well as gated Pods.
			got, _, owner, e := keeper(ctx, target, "renew", ticket)
			if e != nil || got != ticket || owner != target {
				sample.Store(nil)
				keeperUp.Store(false)
			} else if j, ok := s.ActiveJobs[ticket]; ok && stalled(j, s.Workers[ticket], s.At) {
				expireUnstarted(ctx, s)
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
	s.Plan = plan(s, time.Now(), os.Getenv("GRM_OFFLOAD"), os.Getenv("GRM_RELEASE") == "true")
	if s.Plan.Action != "park" {
		dispatch(ctx, s)
		return false
	}
	uid := s.Plan.Target
	q := s.Queue[0]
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
	next.Plan = decision{Action: "release", Reason: "checkpoint ready, rechecking capacity"}
	dispatch(ctx, next)
	return true
}
