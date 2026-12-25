package main

import (
	"context"
	"encoding/json"
	"log"
	"time"
)

// Startup and runtime are separate budgets. A missing worker, a pending image
// pull and a correctly running job must not look alike.
const startupLimit = 5 * time.Minute
const startFailure = "gpu.homelab/startup-failure"

type workerState struct{ Phase, Reason string }

func trackWorker(s *snapshot, p pod) {
	n, err := p.Spec.slots()
	if err == nil && n == 0 {
		return
	}
	s.BatchPod = true
	id := ownerRef(p.Metadata).UID
	s.BatchOwners[p.Metadata.UID] = id
	w := workerState{"starting", "awaiting worker"}
	if p.Spec.NodeName == "" {
		w.Reason = "waiting for node assignment"
	}
	for _, c := range p.Status.ContainerStatuses {
		switch {
		case c.State.Running != nil:
			w = workerState{"running", ""}
		case c.State.Terminated != nil:
			w = workerState{"draining", "worker exited"}
		case c.State.Waiting != nil:
			w.Reason = c.State.Waiting.Reason
		}
	}
	if p.Metadata.DeletionTimestamp != nil {
		w = workerState{"draining", "worker terminating"}
	}
	if p.Status.Phase != "Pending" && w.Phase == "starting" {
		w = workerState{"unknown", "waiting for container status"}
	}
	if _, many := s.Workers[id]; many {
		w = workerState{"unknown", "worker transition"}
	}
	s.Workers[id] = w
}
func stalled(j job, w workerState, now time.Time) bool {
	m := j.Metadata
	if m.Namespace != batchNS || m.UID == "" || m.ResourceVersion == "" || m.DeletionTimestamp != nil ||
		j.Spec.Suspend || j.Status.StartTime.IsZero() || now.Sub(j.Status.StartTime) < startupLimit ||
		j.Status.Ready > 0 || j.Status.Failed > 0 || j.Status.Succeeded > 0 || finished(j) ||
		(j.Spec.ActiveDeadlineSeconds > 0 && j.Spec.ActiveDeadlineSeconds <= int(startupLimit.Seconds())) {
		return false
	}
	if w.Phase == "" {
		return j.Status.Active == 0
	}
	return w.Phase == "starting"
}
func expireUnstarted(ctx context.Context, s snapshot) {
	for uid, j := range s.ActiveJobs {
		if !stalled(j, s.Workers[uid], s.At) {
			continue
		}
		// Re-read the Pod immediately before the UID and resourceVersion fenced
		// deadline patch. Running or terminating workers are never expired here.
		var pods struct{ Items []pod }
		if kube(ctx, &pods, "pods", "-n", batchNS, "-l", "batch.kubernetes.io/controller-uid="+uid) != nil {
			continue
		}
		fresh := snapshot{Workers: map[string]workerState{}, BatchOwners: map[string]string{}}
		for _, p := range pods.Items {
			trackWorker(&fresh, p)
		}
		if !stalled(j, fresh.Workers[uid], time.Now()) {
			continue
		}
		patch, _ := json.Marshal([]map[string]any{
			{"op": "test", "path": "/metadata/uid", "value": uid},
			{"op": "test", "path": "/metadata/resourceVersion", "value": j.Metadata.ResourceVersion},
			{"op": "test", "path": "/spec/suspend", "value": false},
			{"op": "add", "path": "/metadata/annotations/gpu.homelab~1startup-failure", "value": "worker did not start within 5m"},
			{"op": "add", "path": "/spec/activeDeadlineSeconds", "value": int(startupLimit.Seconds())},
		})
		_, err := command(ctx, "kubectl", "patch", "job", j.Metadata.Name, "-n", batchNS, "--type=json", "-p", string(patch), "--request-timeout=4s")
		log.Printf("startup deadline job=%s result=%v", uid, err)
		return
	}
}
