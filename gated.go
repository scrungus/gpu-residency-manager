package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

const gateName = "gpu.homelab/capacity"

type gate struct{ Name string }

// Explicit namespace to submitting service account bindings from the chart.
// This is not the workload's serviceAccountName, which a caller can set.
func direct(ns, user string) bool {
	if ns == batchNS || ns == "" || user == "" {
		return false
	}
	for _, pair := range strings.Split(os.Getenv("GRM_POD_CLIENTS"), ",") {
		name, sa, ok := strings.Cut(pair, ":")
		if ok && name == ns && sa != "" && user == "system:serviceaccount:"+ns+":"+sa {
			return true
		}
	}
	return false
}

func gated(ns string) bool {
	for _, name := range strings.Split(os.Getenv("GRM_GATE_NAMESPACES"), ",") {
		if ns != "" && ns == name && ns != batchNS {
			return true
		}
	}
	return false
}

func gateIndex(p pod) int {
	for i, g := range p.Spec.SchedulingGates {
		if g.Name == gateName {
			return i
		}
	}
	return -1
}

func podRequest(ns string, p pod) (request, error) {
	m := p.Metadata
	mb := 1024
	if arc(ns) {
		mb = 512
	}
	if x, ok := m.Annotations["gpu.homelab/vram-mib"]; ok {
		n, e := strconv.Atoi(x)
		if e != nil || n < mb || n > 12282-reserveMiB {
			return request{}, fmt.Errorf("invalid GPU memory estimate")
		}
		mb = n
	}
	if p.Spec.NodeName != "" || gateIndex(p) < 0 {
		return request{}, fmt.Errorf("GPU Pod must wait for the GRM scheduling gate")
	}
	if n, e := p.Spec.slots(); e != nil || n != 1 {
		return request{}, fmt.Errorf("expected one explicit GPU slot")
	}
	// Unbounded interactive borrowers cannot preempt deadline-bound Jobs.
	return request{Name: ns + "/" + m.Name, UID: m.UID, Created: m.CreationTimestamp, MiB: mb, Priority: 1}, nil
}

func trackPod(s *snapshot, p pod) {
	m := p.Metadata
	if !gated(m.Namespace) {
		return
	}
	n, e := p.Spec.slots()
	if e != nil || n != 1 {
		return
	}
	if gateIndex(p) < 0 {
		// Continue tracking through scheduling, restarts and termination.
		s.PodBorrowers[m.UID] = true
		if p.Spec.NodeName == "" {
			s.Transition = true
		}
		return
	}
	if m.DeletionTimestamp != nil || len(p.Spec.SchedulingGates) != 1 {
		return
	}
	if q, err := podRequest(m.Namespace, p); err == nil {
		s.Queue = append(s.Queue, q)
	}
}

func podPatch(p pod, q request) ([]byte, error) {
	m := p.Metadata
	current, err := podRequest(m.Namespace, p)
	if err != nil || current.UID != q.UID || q.UID == "" || current.Name != q.Name || current.MiB != q.MiB ||
		m.ResourceVersion == "" || m.DeletionTimestamp != nil || len(p.Spec.SchedulingGates) != 1 || p.Status.Phase != "Pending" {
		return nil, fmt.Errorf("gated Pod changed")
	}
	return json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": q.UID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": m.ResourceVersion},
		{"op": "test", "path": "/spec/schedulingGates/0/name", "value": gateName},
		{"op": "remove", "path": "/spec/schedulingGates/0"},
	})
}

func releasePod(ctx context.Context, q request) error {
	ns, name, _ := strings.Cut(q.Name, "/")
	if !gated(ns) {
		return fmt.Errorf("namespace not enrolled")
	}
	var p pod
	if e := kube(ctx, &p, "pod", name, "-n", ns); e != nil {
		return e
	}
	patch, e := podPatch(p, q)
	if e != nil {
		return e
	}
	_, e = command(ctx, "kubectl", "patch", "pod", name, "-n", ns, "--type=json", "-p", string(patch), "--request-timeout=8s")
	return e
}
