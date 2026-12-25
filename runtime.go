package main

import (
	"encoding/json"
	"fmt"
	"os"
)

const submitterLabel = "gpu.homelab/submitter"

// Seconds, with zero denoting an omitted Job deadline. Borrowing is always
// bounded. A user-specific limit can also cap jobs that run on spare VRAM.
type runtimeLimit struct {
	Borrow int
	Max    int
}

var limits = map[string]runtimeLimit{"*": {Borrow: 300}}

func configureRuntime() error {
	raw := os.Getenv("GRM_RUNTIME_LIMITS")
	if raw == "" {
		return nil
	}
	var next map[string]runtimeLimit
	if err := json.Unmarshal([]byte(raw), &next); err != nil {
		return err
	}
	if _, ok := next["*"]; !ok {
		return fmt.Errorf("missing default GRM runtime limit")
	}
	for key, v := range next {
		if key == "" || v.Borrow < 1 || v.Borrow > 2147483647 || v.Max < 0 || v.Max > 2147483647 {
			return fmt.Errorf("invalid runtime limit for %q", key)
		}
	}
	limits = next
	return nil
}

func deadline(j job, borrowed bool) int {
	policy, ok := limits[j.Metadata.Labels[submitterLabel]]
	if !ok {
		policy = limits["*"]
	}
	n := j.Spec.ActiveDeadlineSeconds
	if policy.Max > 0 && (n == 0 || n > policy.Max) {
		n = policy.Max
	}
	if borrowed && (n == 0 || n > policy.Borrow) {
		n = policy.Borrow
	}
	return n
}

func releasePatch(j job, borrowed bool) ([]byte, error) {
	ops := []map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": j.Metadata.UID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": j.Metadata.ResourceVersion},
		{"op": "test", "path": "/spec/suspend", "value": true},
	}
	if n := deadline(j, borrowed); n != j.Spec.ActiveDeadlineSeconds {
		ops = append(ops, map[string]any{"op": "add", "path": "/spec/activeDeadlineSeconds", "value": n})
	}
	return json.Marshal(append(ops, map[string]any{"op": "replace", "path": "/spec/suspend", "value": false}))
}
