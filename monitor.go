package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const gpuKey = "nvidia.com/gpu"

type metadata struct {
	ResourceVersion      string
	OwnerReferences      []reference
	Namespace, Name, UID string
	Labels, Annotations  map[string]string
	CreationTimestamp    time.Time
	DeletionTimestamp    *time.Time
}

func (m metadata) key() string { return m.Namespace + "/" + m.Name }

type container struct {
	Name, Image string
	Resources   struct{ Limits, Requests map[string]string }
}
type podSpec struct {
	SchedulingGates                                     []gate
	RuntimeClassName, RestartPolicy, ServiceAccountName string
	AutomountServiceAccountToken                        *bool
	NodeName                                            string
	Containers, InitContainers                          []container
}

type pod struct {
	Metadata metadata
	Spec     podSpec
	Status   struct {
		Phase             string
		ContainerStatuses []struct {
			State struct {
				Running    *struct{}
				Terminated *struct{}
				Waiting    *struct{ Reason string }
			}
		}
		Conditions []struct{ Type, Status string }
	}
}

func (p podSpec) slots() (int, error) {
	count := 0
	add := func(c container) (int, error) {
		v := c.Resources.Requests[gpuKey]
		if v == "" {
			v = c.Resources.Limits[gpuKey]
		}
		if v == "" {
			return 0, nil
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("unsupported GPU quantity %q", v)
		}
		return n, nil
	}
	for _, c := range p.Containers {
		v, e := add(c)
		if e != nil {
			return 0, e
		}
		count += v
	}
	for _, c := range p.InitContainers {
		v, e := add(c)
		if e != nil {
			return 0, e
		}
		if v != 0 {
			return 0, fmt.Errorf("GPU init containers require separate accounting")
		}
	}
	return count, nil
}

type process struct {
	PID     int
	Name    string
	UsedMiB int
	Owner   string
}
type snapshot struct {
	Plan                                                decision
	Workers                                             map[string]workerState
	PodBorrowers                                        map[string]bool
	ActiveJobs                                          map[string]job
	BatchOwners                                         map[string]string
	PodStarted                                          map[string]time.Time
	UIDs                                                map[string]string
	Parked, Target                                      string
	BatchPod, Pinned                                    bool
	Transition                                          bool
	Busy                                                bool
	At                                                  time.Time
	TotalMiB, FreeMiB, ComputePct, EncodePct, DecodePct int
	Allocatable, Reserved                               int
	QuietSeconds                                        int
	Pods                                                map[string]int
	Processes                                           []process
	Queue                                               []request
	Decision                                            string
}

func command(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", name, args[0], err)
	}
	return out, nil
}
func kube(ctx context.Context, dest any, args ...string) error {
	cmd := append([]string{"get"}, args...)
	b, e := command(ctx, "kubectl", append(cmd, "-o", "json", "--request-timeout=6s")...)
	if e != nil {
		return e
	}
	return json.Unmarshal(b, dest)
}

func rows(raw []byte, fields int) ([][]string, error) {
	r := csv.NewReader(strings.NewReader(string(raw)))
	r.FieldsPerRecord = fields
	r.TrimLeadingSpace = true
	return r.ReadAll()
}

func readDevice(raw []byte, s *snapshot) error {
	data, e := rows(raw, 5)
	if e != nil || len(data) != 1 {
		return fmt.Errorf("expected one NVIDIA GPU")
	}
	for i, v := range []*int{&s.TotalMiB, &s.FreeMiB, &s.ComputePct, &s.EncodePct, &s.DecodePct} {
		n, err := strconv.Atoi(data[0][i])
		if err != nil || n < 0 || (i >= 2 && n > 100) {
			return fmt.Errorf("invalid GPU sample %q", data[0][i])
		}
		*v = n
	}
	if s.TotalMiB == 0 || s.FreeMiB > s.TotalMiB {
		return fmt.Errorf("invalid GPU memory sample")
	}
	return nil
}

var podID = regexp.MustCompile(`(?:^|[-/])pod([0-9a-f]{8}[-_][0-9a-f]{4}[-_][0-9a-f]{4}[-_][0-9a-f]{4}[-_][0-9a-f]{12})(?:[./]|$)`)

func owner(cgroup string, owners map[string]string) string {
	match := podID.FindStringSubmatch(cgroup)
	if match != nil {
		if v := owners[strings.ReplaceAll(match[1], "_", "-")]; v != "" {
			return v
		}
	}
	return "unknown"
}

func collect(ctx context.Context) (snapshot, error) {
	var s snapshot
	var nodes struct {
		Items []struct {
			Metadata metadata
			Status   struct {
				Allocatable map[string]string
				Conditions  []struct{ Type, Status string }
			}
		}
	}
	if e := kube(ctx, &nodes, "nodes"); e != nil {
		return s, e
	}
	if len(nodes.Items) != 1 {
		return s, fmt.Errorf("requires one node")
	}
	node := nodes.Items[0]
	host, e := os.Hostname()
	if nodeName := os.Getenv("GRM_NODE_NAME"); nodeName != "" {
		host = nodeName
	}
	if e != nil || node.Metadata.Name != host {
		return s, fmt.Errorf("run on the Kubernetes node itself")
	}
	ready := false
	for _, c := range node.Status.Conditions {
		if c.Type == "Ready" && c.Status == "True" {
			ready = true
		}
	}
	if !ready {
		return s, fmt.Errorf("node not ready")
	}
	s.Allocatable, e = strconv.Atoi(node.Status.Allocatable[gpuKey])
	if e != nil || s.Allocatable <= 0 {
		return s, fmt.Errorf("no allocatable GPU slots")
	}
	var pods struct{ Items []pod }
	if e := kube(ctx, &pods, "pods", "-A", "--field-selector=status.phase!=Succeeded,status.phase!=Failed"); e != nil {
		return s, e
	}
	owners := map[string]string{}
	s.Pods = map[string]int{}
	s.UIDs = map[string]string{}
	s.ActiveJobs = map[string]job{}
	s.BatchOwners = map[string]string{}
	s.PodStarted = map[string]time.Time{}
	s.Workers = map[string]workerState{}
	s.PodBorrowers = map[string]bool{}
	for _, p := range pods.Items {
		trackPod(&s, p)
		if p.Metadata.Namespace == batchNS {
			trackWorker(&s, p)
		}
		if p.Spec.NodeName != node.Metadata.Name {
			continue
		}
		owners[p.Metadata.UID] = p.Metadata.key()
		count, e := p.Spec.slots()
		if e != nil {
			return s, e
		}
		if count > 0 {
			ok := false
			for _, condition := range p.Status.Conditions {
				if condition.Type == "Ready" && condition.Status == "True" {
					ok = true
				}
			}
			if !ok || p.Metadata.DeletionTimestamp != nil {
				s.Transition = true
			}
			s.Reserved += count
			s.Pods[p.Metadata.key()] = count
			s.UIDs[p.Metadata.key()] = p.Metadata.UID
			s.PodStarted[p.Metadata.UID] = p.Metadata.CreationTimestamp
		}
	}
	var jobs struct{ Items []job }
	if e := kube(ctx, &jobs, "jobs", "-n", batchNS, "-l", "gpu.homelab/managed=true"); e != nil {
		return s, e
	}
	var pending []job
	for _, j := range jobs.Items {
		if finished(j) {
			continue
		}
		if !j.Spec.Suspend || j.Status.Active != 0 || j.Metadata.DeletionTimestamp != nil {
			s.Busy = true
			s.ActiveJobs[j.Metadata.UID] = j
			continue
		}
		pending = append(pending, j)
	}
	batch, e := queue(pending)
	s.Queue = append(s.Queue, batch...)
	sortQueue(s.Queue)
	if e != nil {
		return s, e
	}
	b, e := command(ctx, "nvidia-smi", "--query-compute-apps=pid,process_name,used_memory", "--format=csv,noheader,nounits")
	if e != nil {
		return s, e
	}
	records, e := rows(b, 3)
	if e != nil {
		return s, e
	}
	for _, r := range records {
		pid, pe := strconv.Atoi(r[0])
		used, ue := strconv.Atoi(r[2])
		if pe != nil || ue != nil || pid <= 0 || used < 0 {
			return s, fmt.Errorf("invalid CUDA process record")
		}
		cg, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
		s.Processes = append(s.Processes, process{pid, r[1], used, owner(string(cg), owners)})
	}
	b, e = command(ctx, "nvidia-smi", "--query-gpu=memory.total,memory.free,utilization.gpu,utilization.encoder,utilization.decoder", "--format=csv,noheader,nounits")
	if e != nil {
		return s, e
	}
	if e = readDevice(b, &s); e != nil {
		return s, e
	}
	s.At = time.Now()
	return s, nil
}

type window struct{ first, last time.Time }

func (w *window) update(s snapshot, interval time.Duration) int {
	if s.ComputePct+s.EncodePct+s.DecodePct != 0 {
		*w = window{}
		return 0
	}
	if w.first.IsZero() || s.At.Sub(w.last) > interval*2 || s.At.Before(w.last) {
		w.first = s.At
	}
	w.last = s.At
	return int(s.At.Sub(w.first) / time.Second)
}
