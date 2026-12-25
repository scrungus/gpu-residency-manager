package main

import (
	"fmt"
	"strconv"
	"time"
)

// The chart supplies one node profile for the webhook and the personal CLI.
// Admission caps are independent of transient load. Release always uses the
// measured device and a second free-memory check.
var reserveMiB, requestLimitMiB int

func deviceProfile(total, reserve string) (int, int, error) {
	capacity, e := strconv.Atoi(total)
	keep, err := strconv.Atoi(reserve)
	if e != nil || err != nil || keep <= 0 || capacity <= keep || capacity-keep < 1024 {
		return 0, 0, fmt.Errorf("invalid GRM_DEVICE_MIB or GRM_RESERVE_MIB")
	}
	return keep, capacity - keep, nil
}

// Exclude unknown processes and helpers. Omit jobs with no assigned Pod.
func (s snapshot) jobMemory() map[string]int {
	usages := map[string]int{}
	for name, pod := range s.UIDs {
		if uid := s.BatchOwners[pod]; uid != "" && name != "" {
			usages[uid] = 0
		}
	}
	for _, p := range s.Processes {
		if pod := s.UIDs[p.Owner]; pod != "" {
			if uid := s.BatchOwners[pod]; uid != "" {
				usages[uid] += p.UsedMiB
			}
		}
	}
	return usages
}

// Keep the webhook available for validating updates even when scheduling is
// paused. Report readiness for new work independently.
func schedulerReady(now time.Time) bool {
	s := sample.Load()
	return s != nil && !now.Before(s.At) && now.Sub(s.At) <= 45*time.Second &&
		s.Parked == "" && !restorePending.Load() && keeperUp.Load()
}
