"""Check the paired CUDA benchmark CSV and report medians."""
import csv
import statistics
import sys

with open(sys.argv[1], newline="") as file:
    rows = list(csv.DictReader(file))
if [row["mode"] for row in rows] != ["driver", "pool"] * 5:
    sys.exit("expected five alternating driver and pool pairs")
if len({row["worker_mib"] for row in rows}) != 1:
    sys.exit("worker size changed")
for row in rows:
    if float(row["freed_mib"]) < int(row["worker_mib"]):
        sys.exit("insufficient VRAM released")
    if row["mode"] == "pool" and float(row["mapped_mib"]) < int(row["worker_mib"]):
        sys.exit("invalid checkpoint length")
totals = {}
for mode in ["driver", "pool"]:
    group = [r for r in rows if r["mode"] == mode]
    values = [statistics.median(float(r[k]) for r in group)
              for k in ("save_ms", "restore_ms", "total_ms")]
    print(f"{mode}: median save {values[0]} ms, restore {values[1]} ms, total {values[2]} ms")
    totals[mode] = values[2]
print(f"median round-trip speedup {totals['driver']/totals['pool']:.2f}x")
