package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"
)

func display(s snapshot) {
	fmt.Printf("%s  VRAM %d/%d MiB free | GPU slots %d/%d reserved\n",
		s.At.Format(time.RFC3339), s.FreeMiB, s.TotalMiB, s.Reserved, s.Allocatable)
	fmt.Printf("Compute %d%%  encode %d%%  decode %d%%  sampled quiet %ds\n", s.ComputePct, s.EncodePct, s.DecodePct, s.QuietSeconds)
	var names []string
	for n := range s.Pods {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Printf("  allocated  %s (%d slot)\n", n, s.Pods[n])
	}
	for _, p := range s.Processes {
		fmt.Printf("  CUDA %6d  %5d MiB  %s  %s\n", p.PID, p.UsedMiB, p.Owner, p.Name)
	}
	for _, q := range s.Queue {
		fmt.Printf("  queued  %s  %d MiB\n", q.Name, q.MiB)
	}
	fmt.Println("Controller:", s.Decision)
}

func main() {
	listen := flag.String("listen", "", "serve cached Prometheus metrics at this address")
	count := flag.Int("samples", 1, "number of snapshots, 0 watches until interrupted")
	interval := flag.Duration("interval", 10*time.Second, "sampling interval (minimum 5s)")
	mib := flag.Int("request-mib", 0, "preview a hypothetical normal-priority Job")
	asJSON := flag.Bool("json", false, "write one JSON object per sample")
	flag.Parse()
	if configured() {
		policy, err := residentPolicy(os.Getenv("GRM_RESIDENTS"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		residents = policy
		reserveMiB, requestLimitMiB, err = deviceProfile(os.Getenv("GRM_DEVICE_MIB"), os.Getenv("GRM_RESERVE_MIB"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	if err := configureRuntime(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if *interval < 5*time.Second || *count < 0 || *mib < 0 || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *listen != "" {
		if *mib != 0 || *asJSON || *count != 1 {
			flag.Usage()
			os.Exit(2)
		}
		if err := serve(ctx, *listen, *interval); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	var w window
	for i := 0; *count == 0 || i < *count; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(*interval):
			}
		}
		c, cancel := context.WithTimeout(ctx, 20*time.Second)
		s, e := collect(c)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if e != nil {
			w = window{}
			fmt.Fprintln(os.Stderr, "no preview:", e)
			if *count != 0 {
				os.Exit(1)
			}
			continue
		}
		s.QuietSeconds = w.update(s, *interval)
		if *mib > 0 {
			if len(s.Queue) > 0 {
				fmt.Fprintln(os.Stderr, "managed queue already populated")
				os.Exit(1)
			}
			s.Queue = []request{{Name: "hypothetical", MiB: *mib, Priority: 1, Created: s.At}}
		}
		probe, stop := context.WithTimeout(ctx, 8*time.Second)
		reason, err := controllerPreview(probe, *mib)
		stop()
		if err != nil {
			reason = "controller preview unavailable, check queue and observer"
		}
		s.Decision = reason
		if *asJSON {
			if err := json.NewEncoder(os.Stdout).Encode(s); err != nil {
				os.Exit(1)
			}
		} else {
			display(s)
		}
	}
}
