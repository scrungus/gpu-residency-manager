package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

const (
	batchNS     = "gpu-batch"
	manager     = "system:serviceaccount:monitoring:grm-observer"
	controller  = "system:serviceaccount:kube-system:"
	policyLabel = "gpu.homelab/policy"
)

var residents map[string]string

func residentPolicy(raw string) (map[string]string, error) {
	var policy map[string]string
	if json.Unmarshal([]byte(raw), &policy) != nil || len(policy) == 0 {
		return nil, fmt.Errorf("GRM_RESIDENTS requires a nonempty deployment to container map")
	}
	valid := regexp.MustCompile("^[a-z0-9]([-a-z0-9]*[a-z0-9])?$")
	for key, container := range policy {
		ns, name, ok := strings.Cut(key, "/")
		if !ok || !valid.MatchString(ns) || !valid.MatchString(name) || !valid.MatchString(container) {
			return nil, fmt.Errorf("invalid resident %q", key)
		}
	}
	return policy, nil
}

var accepted, denied, releases atomic.Uint64

type reference struct {
	Kind, Name, UID string
	Controller      bool
}
type template struct {
	Metadata metadata
	Spec     podSpec
}
type workloadObject struct {
	Metadata metadata
	Spec     struct {
		Replicas *int
		Template template
	}
}
type admissionRequest struct {
	UID, Namespace, Name, Operation, SubResource string
	Resource                                     struct{ Resource string }
	UserInfo                                     struct{ Username string }
	Object, OldObject                            json.RawMessage
	DryRun                                       bool
}

type lookup func(ctx context.Context, resource, ns, name string, into any) error

func liveLookup(ctx context.Context, resource, ns, name string, into any) error {
	if name == "" || strings.ContainsAny(name, "/\\?#%") || name == "." || name == ".." {
		return fmt.Errorf("invalid owner name")
	}
	api := "apps/v1"
	if resource == "jobs" {
		api = "batch/v1"
	}
	raw, e := command(ctx, "kubectl", "get", "--raw", "/apis/"+api+"/namespaces/"+ns+"/"+resource+"/"+name, "--request-timeout=2s")
	if e != nil {
		return fmt.Errorf("cannot verify %s owner", resource)
	}
	return json.Unmarshal(raw, into)
}
func ownerRef(m metadata) reference {
	for _, r := range m.OwnerReferences {
		if r.Controller {
			return r
		}
	}
	return reference{}
}
func verifyResident(ns string, d workloadObject, p podSpec) error {
	name := residents[ns+"/"+d.Metadata.Name]
	if name == "" || d.Metadata.Labels[policyLabel] != "resident" || d.Metadata.DeletionTimestamp != nil {
		return fmt.Errorf("unregistered GPU deployment")
	}
	if d.Spec.Replicas == nil || *d.Spec.Replicas > 1 {
		return fmt.Errorf("resident replicas must be at most one")
	}
	for _, spec := range []podSpec{d.Spec.Template.Spec, p} {
		n, e := spec.slots()
		if e != nil || n != 1 {
			return fmt.Errorf("resident requires exactly one GPU slot")
		}
		found := false
		for _, c := range spec.Containers {
			if c.Name == name && c.Resources.Limits[gpuKey] == "1" {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("GPU must belong to registered container %s", name)
		}
	}
	return nil
}
func verifyDeploymentOwner(ctx context.Context, get lookup, ns string, m metadata, p podSpec) error {
	ref := ownerRef(m)
	if ref.Kind != "Deployment" || ref.UID == "" || residents[ns+"/"+ref.Name] == "" {
		return fmt.Errorf("expected registered Deployment owner")
	}
	var d workloadObject
	if e := get(ctx, "deployments", ns, ref.Name, &d); e != nil {
		return e
	}
	if d.Metadata.UID != ref.UID {
		return fmt.Errorf("stale deployment UID")
	}
	return verifyResident(ns, d, p)
}

var digestImage = regexp.MustCompile(`@sha256:[a-f0-9]{64}$`)

func checkBatch(j job) error {
	if j.Metadata.Namespace != batchNS || j.Metadata.Labels["gpu.homelab/managed"] != "true" {
		return fmt.Errorf("use managed Jobs in gpu-batch")
	}
	spec := j.Spec
	p := spec.Template.Spec
	if spec.BackoffLimit == nil || *spec.BackoffLimit != 0 || spec.ActiveDeadlineSeconds < 0 || spec.ActiveDeadlineSeconds > 2147483647 || spec.TTLSecondsAfterFinished < 1 || spec.TTLSecondsAfterFinished > 3600 {
		return fmt.Errorf("require backoffLimit 0, optional positive deadline and cleanup TTL 1-3600s")
	}
	if p.RestartPolicy != "Never" || p.RuntimeClassName != "nvidia" || p.AutomountServiceAccountToken == nil || *p.AutomountServiceAccountToken ||
		len(p.Containers) != 1 || len(p.InitContainers) != 0 || !digestImage.MatchString(p.Containers[0].Image) || p.NodeName != "" || spec.ManualSelector || spec.ManagedBy != "" {
		return fmt.Errorf("require one digest-pinned NVIDIA container, Never restart, no token, default scheduling and Job controller")
	}
	if m := p.ServiceAccountName; m != "" && m != "default" {
		return fmt.Errorf("use default batch identity")
	}
	j.Spec.Suspend = true
	j.Status = job{}.Status
	j.Metadata.DeletionTimestamp = nil
	q, e := queue([]job{j})
	if e != nil {
		return e
	}
	if len(q) != 1 || q[0].MiB > requestLimitMiB {
		return fmt.Errorf("GPU request exceeds %d MiB after reserve", requestLimitMiB)
	}
	return nil
}

func validate(ctx context.Context, r admissionRequest, get lookup, capacity func(int, string) error) error {
	ns, user := r.Namespace, r.UserInfo.Username
	if r.Resource.Resource == "deployments" && r.Operation == "UPDATE" && ns == "monitoring" && r.Name == "grm-keeper" {
		if os.Getenv("GRM_RELEASE") == "true" {
			return fmt.Errorf("pause GRM releases and drain the checkpoint before updating the keeper")
		}
		if _, err := os.Stat("/run/grm/active"); !os.IsNotExist(err) {
			return fmt.Errorf("checkpoint marker present or unreadable")
		}
		s := sample.Load()
		if s == nil || time.Since(s.At) > 45*time.Second || s.Parked != "" || !keeperUp.Load() || restorePending.Load() {
			return fmt.Errorf("waiting for a healthy idle keeper")
		}
		return nil
	}
	switch r.Resource.Resource {
	case "deployments", "replicasets":
		var d workloadObject
		if e := json.Unmarshal(r.Object, &d); e != nil {
			return e
		}
		if r.Resource.Resource == "deployments" {
			return verifyResident(ns, d, d.Spec.Template.Spec)
		}
		if user != controller+"deployment-controller" {
			return fmt.Errorf("GPU ReplicaSets must come from Deployment controller")
		}
		return verifyDeploymentOwner(ctx, get, ns, d.Metadata, d.Spec.Template.Spec)
	case "jobs":
		var j, old job
		if e := json.Unmarshal(r.Object, &j); e != nil {
			return e
		}
		if e := checkBatch(j); e != nil {
			return e
		}
		if r.Operation == "CREATE" {
			if !j.Spec.Suspend {
				return fmt.Errorf("submit GPU Jobs with spec.suspend=true")
			}
			return nil
		}
		if e := json.Unmarshal(r.OldObject, &old); e != nil {
			return e
		}
		if old.Metadata.Annotations["gpu.homelab/vram-mib"] != j.Metadata.Annotations["gpu.homelab/vram-mib"] || old.Metadata.Annotations["gpu.homelab/priority"] != j.Metadata.Annotations["gpu.homelab/priority"] {
			return fmt.Errorf("batch estimate and priority are immutable")
		}
		if old.Metadata.Labels[submitterLabel] != j.Metadata.Labels[submitterLabel] {
			return fmt.Errorf("batch submitter is immutable")
		}
		if old.Spec.Suspend != j.Spec.Suspend {
			if user != manager || j.Spec.Suspend {
				return fmt.Errorf("only GRM may release a suspended GPU Job")
			}
			s := sample.Load()
			if deadline(old, s != nil && s.Parked != "" && s.Parked == j.Metadata.UID) != j.Spec.ActiveDeadlineSeconds {
				return fmt.Errorf("invalid GRM release deadline")
			}
			return capacity(estimate(j), j.Metadata.UID)
		}
		if old.Spec.ActiveDeadlineSeconds != j.Spec.ActiveDeadlineSeconds {
			if user == manager && !old.Spec.Suspend && j.Spec.ActiveDeadlineSeconds == int(startupLimit.Seconds()) && j.Metadata.Annotations[startFailure] != "" {
				s := sample.Load()
				if s != nil && time.Since(s.At) < 45*time.Second && stalled(old, s.Workers[old.Metadata.UID], s.At) {
					return nil
				}
			}
			return fmt.Errorf("only GRM can set the release deadline")
		}
		return nil
	case "pods":
		var p pod
		if e := json.Unmarshal(r.Object, &p); e != nil {
			return e
		}
		n, e := p.Spec.slots()
		if e != nil || n != 1 {
			return fmt.Errorf("require one explicit GPU slot")
		}
		if direct(ns, user) {
			_, err := podRequest(ns, p)
			return err
		}
		ref := ownerRef(p.Metadata)
		if ref.UID == "" {
			return fmt.Errorf("direct GPU Pods are disabled; submit a suspended gpu-batch Job")
		}
		if ref.Kind == "ReplicaSet" && user == controller+"replicaset-controller" {
			var rs workloadObject
			if e := get(ctx, "replicasets", ns, ref.Name, &rs); e != nil {
				return e
			}
			if rs.Metadata.UID != ref.UID || rs.Metadata.DeletionTimestamp != nil {
				return fmt.Errorf("inactive ReplicaSet owner")
			}
			return verifyDeploymentOwner(ctx, get, ns, rs.Metadata, p.Spec)
		}
		if ref.Kind == "Job" && user == controller+"job-controller" && ns == batchNS {
			var j job
			if e := get(ctx, "jobs", ns, ref.Name, &j); e != nil {
				return e
			}
			if j.Metadata.UID != ref.UID || j.Spec.Suspend || j.Metadata.DeletionTimestamp != nil {
				return fmt.Errorf("inactive GPU Job owner")
			}
			if e := checkBatch(j); e != nil {
				return e
			}
			return capacity(estimate(j), j.Metadata.UID)
		}
		return fmt.Errorf("unapproved GPU Pod controller")
	}
	return fmt.Errorf("unsupported GPU admission resource")
}

func admission(w http.ResponseWriter, h *http.Request) {
	var in struct{ Request *admissionRequest }
	dec := json.NewDecoder(io.LimitReader(h.Body, 4<<20))
	if dec.Decode(&in) != nil || in.Request == nil || in.Request.UID == "" {
		http.Error(w, "invalid AdmissionReview", 400)
		return
	}
	r := *in.Request
	ctx, cancel := context.WithTimeout(h.Context(), 4*time.Second)
	defer cancel()
	err := validate(ctx, r, liveLookup, spare)
	response := map[string]any{"uid": r.UID, "allowed": err == nil}
	if err != nil {
		response["status"] = map[string]any{"code": 403, "message": "GRM: " + err.Error()}
		denied.Add(1)
	} else {
		accepted.Add(1)
	}
	log.Printf("admission %s %s %s/%s dryRun=%v allowed=%v reason=%v", r.Operation, r.Resource.Resource, r.Namespace, r.Name, r.DryRun, err == nil, err)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"apiVersion": "admission.k8s.io/v1", "kind": "AdmissionReview", "response": response})
}

func webhook(ctx context.Context) {
	cert := func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		c, e := tls.LoadX509KeyPair("/tls/tls.crt", "/tls/tls.key")
		return &c, e
	}
	if _, e := cert(nil); e != nil {
		log.Fatal(e)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /validate", admission)
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	s := http.Server{Addr: ":9443", Handler: mux, ReadTimeout: 6 * time.Second, WriteTimeout: 6 * time.Second, IdleTimeout: 30 * time.Second, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: cert}}
	go func() { <-ctx.Done(); s.Close() }()
	if err := s.ListenAndServeTLS("", ""); err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

func configured() bool { return os.Getenv("GRM_ADMISSION") == "true" }
