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

// An administrator selects eligible Deployments. Resolve the current Pod
// each time. The worker independently checks its cgroup against NVML.
func candidate(s snapshot, mb int, allowed string) string {
	if s.Busy || s.BatchPod || s.QuietSeconds < 60 || s.Transition || mb <= s.FreeMiB-headroom(s) {
		return ""
	}
	check := s
	check.FreeMiB = s.TotalMiB + headroom(s)
	if room(&check, mb, time.Now()) != nil {
		return ""
	}
	for _, name := range strings.Split(allowed, ",") {
		if residents[name] == "" {
			continue
		}
		for pod, uid := range s.UIDs {
			if !strings.HasPrefix(pod, name+"-") {
				continue
			}
			used, n := 0, 0
			for _, p := range s.Processes {
				if p.Owner == pod {
					used += p.UsedMiB
					n++
				}
			}
			// Budget for the first keeper CUDA context and mapping overhead.
			if n < 1 || n > 32 || used > 10240 || uid == "" {
				continue
			}
			if name == "knowledge/jev" && n != 2 {
				continue
			}
			keep := headroom(s)
			if name == "knowledge/jev" {
				keep = reserveMiB
			}
			if s.FreeMiB+used-keep-256 >= mb {
				return uid
			}
		}
	}
	return ""
}

func reconcile(ctx context.Context, s snapshot) bool {
	if os.Getenv("GRM_KEEPER") != "true" {
		sample.Store(&s)
		release(ctx, s)
		return false
	}
	ticket, pinned, target, err := keeper(ctx, noUID, "status", "-")
	if err != nil {
		log.Printf("keeper unavailable, pausing releases: %v", err)
		sample.Store(nil)
		return false
	}
	s.Pinned = pinned
	if ticket != idle {
		s.Parked = ticket
		s.Target = target
		sample.Store(&s)
		if !s.Busy && !s.BatchPod {
			sample.Store(nil)
			got, _, _, e := keeper(ctx, target, "restore", ticket)
			if e != nil || got != idle {
				log.Printf("restore pending for %s: %v", ticket, e)
			} else {
				log.Printf("restored pod=%s after job=%s", target, ticket)
			}
		}
		return true
	}
	sample.Store(&s)
	if os.Getenv("GRM_RELEASE") != "true" || len(s.Queue) == 0 || s.Busy || s.BatchPod {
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
		log.Printf("park deferred for %s: %v", q.Name, e)
		return e != nil || got != idle
	}
	log.Printf("parked pod=%s for %s job=%s", uid, q.Name, q.UID)
	// Re-list after the transfer. A canceled or reprioritized Job must
	// never transfer its temporary memory budget to a different Job.
	next, e := collect(ctx)
	if e != nil || len(next.Queue) == 0 || next.Queue[0].UID != q.UID || next.Busy || next.BatchPod {
		return true
	}
	next.Parked, next.Target, next.Pinned = q.UID, uid, true
	sample.Store(&next)
	release(ctx, next)
	return true
}
