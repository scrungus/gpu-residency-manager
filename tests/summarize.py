"""Check the paired CUDA benchmark CSV and report medians."""
import csv
import statistics
import sys

with open(sys.argv[1], newline="") as file:
    rows = list(csv.DictReader(file))
if not rows:
    sys.exit("missing measurements")
payload = "worker_mib" if "worker_mib" in rows[0] else "competing_mib"
pairs = 5 if payload == "worker_mib" else 3
if [row["mode"] for row in rows] != ["driver", "pool"] * pairs:
    sys.exit(f"expected {pairs} alternating driver and pool pairs")
if len({row[payload] for row in rows}) != 1:
    sys.exit("worker size changed")
for row in rows:
    if float(row["freed_mib"]) < int(row[payload]):
        sys.exit("insufficient VRAM released")
    if row["mode"] == "pool" and float(row["mapped_mib"]) < int(row[payload]):
        sys.exit("invalid checkpoint length")
totals = {}
for mode in ["driver", "pool"]:
    group = [r for r in rows if r["mode"] == mode]
    values = [statistics.median(float(r[k]) for r in group)
              for k in ("save_ms", "restore_ms", "total_ms")]
    print(f"{mode}: median save {values[0]} ms, restore {values[1]} ms, total {values[2]} ms")
    totals[mode] = values[2]
print(f"median round-trip speedup {totals['driver']/totals['pool']:.2f}x")
