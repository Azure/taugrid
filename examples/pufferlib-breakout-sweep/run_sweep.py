#!/usr/bin/env python3
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

import json
import math
import os
import re
import shutil
import subprocess
import sys
import tarfile
import time
from pathlib import Path


def parse_sweep_log(text, base_timestamp=None):
    rows, best, elapsed = [], None, 0.0
    for match in re.finditer(r"(?:^|\s)sweep\s+run=(\d+)\s+([^\n]+)", text):
        kv = dict(re.findall(r"\b(\w+)=([^\s,;]+)", match.group(2)))
        score = float(kv.get("score", "nan"))
        if not math.isfinite(score):
            continue
        cost = max(0.0, float(kv.get("cost", "0").rstrip("s")))
        steps = int(float(kv.get("steps") or "0"))
        elapsed += max(cost, 1.0) if rows else 0.0
        best = max(best, score) if best is not None else score
        row = {
            "_step": int(match.group(1)),
            "_timestamp": elapsed,
            "score": score,
            "best_score": best,
            "cost_s": cost,
            "agent_steps": steps,
            "sps": round(steps / cost, 3) if cost else 0.0,
            "pareto_size": int(kv.get("pareto", "1")),
            "is_random": int(kv.get("random", "0").lower() in {"1", "true"}),
        }
        if "gp_obs" in kv:
            row["gp_obs"] = int(kv["gp_obs"])
        rows.append(row)
    origin = base_timestamp if base_timestamp is not None else max(1.0, time.time() - elapsed)
    return [{**row, "_timestamp": round(float(origin + row["_timestamp"]), 6)} for row in rows]


def main():
    out_dir = Path(os.environ.get("TAU_OUTPUT_DIR", "/data/puffer5-breakout-sweep"))
    hot_dir = Path(os.environ.get("TAU_HOT_DIR", "/mnt"))
    work_dir = Path(os.environ.get("WORK_DIR", str(hot_dir / "puffer5-work" / "pufferlib")))
    src_dir = Path(os.environ.get("PUFFER_SRC_DIR", "/puffertank/pufferlib"))
    sweep_gpus = os.environ.get("SWEEP_GPUS", "8")
    max_runs = os.environ.get("MAX_RUNS", "64")

    shutil.rmtree(work_dir, ignore_errors=True)
    out_dir.mkdir(parents=True, exist_ok=True)
    shutil.copytree(src_dir, work_dir, symlinks=True)

    if subprocess.run(["./build.sh", "breakout", "--cu"], cwd=work_dir).returncode != 0:
        subprocess.run(["./build.sh", "breakout"], cwd=work_dir, check=True)

    log_path = work_dir / "sweep.log"
    proc = subprocess.Popen(
        ["./puffer", "sweep", f"--sweep.gpus={sweep_gpus}", f"--sweep.max_runs={max_runs}"],
        cwd=work_dir,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
    )
    with log_path.open("w", encoding="utf-8") as handle:
        for line in proc.stdout:
            sys.stdout.write(line)
            sys.stdout.flush()
            handle.write(line)
    status = proc.wait()

    if subprocess.run(["./build.sh", "cache_data"], cwd=work_dir).returncode == 0:
        subprocess.run(["./cache_data"], cwd=work_dir)

    rows = parse_sweep_log(log_path.read_text(encoding="utf-8"))
    payload = "".join(json.dumps(r, sort_keys=True, allow_nan=False) + "\n" for r in rows)
    tmp_metrics = out_dir / ".metrics.jsonl.tmp"
    tmp_metrics.write_text(payload, encoding="utf-8")
    tmp_metrics.replace(out_dir / "metrics.jsonl")

    shutil.copy2(log_path, out_dir / "sweep.log")
    exp_ini = work_dir / "resources" / "constellation" / "experiments.ini"
    if exp_ini.is_file():
        shutil.copy2(exp_ini, out_dir / "experiments.ini")
    for folder in ("logs", "checkpoints"):
        target = work_dir / folder
        target.mkdir(exist_ok=True)
        with tarfile.open(out_dir / f"{folder}.tar.gz", "w:gz") as archive:
            archive.add(target, arcname=folder)
    return status


if __name__ == "__main__":
    raise SystemExit(main())
