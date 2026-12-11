# PufferLib 5.0 Breakout RL Sweep

> **Status:** `production-shaped`
> **Intended use:** run an 8-GPU PufferLib 5.0 Protein hyperparameter sweep on Breakout as a direct Tau Job, publish TauGrid `metrics.history` JSONL for Portal/Stellar, and export Constellation artifacts.
> **Not for:** multi-node distributed sweeps or CPU-only onboarding.

## Reference run

Verified empirically on an 8x NVIDIA H200 node (`aks-ai-runtime-flex`):

- **Workload:** `./puffer sweep --sweep.gpus=8 --sweep.max_runs=64` on `breakout` (`docker.io/pufferai/puffertank:5.0@sha256:ad41cd16363ee040b3b03dccb84810ef6bc81500cbe202b1edeb6a0d8f4f75e5`)
- **Wall time:** 64 trials completed in 66 s
- **Best score:** `862.5 / 864`
- **Throughput:** ~50.2M SPS per GPU

## Files

- `tau.yaml`: direct `engine: job` run config requesting 8 GPUs, mounting a workspace PVC at `/data`, writing durable artifacts to `/data/puffer5-breakout-sweep`, and declaring `metrics.history: [/data/puffer5-breakout-sweep/metrics.jsonl]`.
- `run_sweep.py`: single-file stdlib Python entrypoint that copies `${PUFFER_SRC_DIR:-/puffertank/pufferlib}` to fast local scratch (`${TAU_HOT_DIR:-/mnt}/puffer5-work/pufferlib`), compiles `./build.sh breakout --cu` (falling back to `./build.sh breakout`), runs `./puffer sweep`, builds and runs `./cache_data` for Constellation, converts `sweep.log` into TauGrid `metrics.jsonl`, and publishes `sweep.log`, `metrics.jsonl`, `experiments.ini`, `logs.tar.gz`, and `checkpoints.tar.gz` to `$TAU_OUTPUT_DIR`.
- `test_run_sweep.py`: unit tests for the `sweep.log` -> TauGrid `metrics.history` JSONL parser.

## Prerequisites

1. Install the `tau` CLI from the repository root (`make install-tau-cli`).
2. Target a connected TauGrid workspace with an 8-GPU single-node profile and a Bound PVC (update `storage.data_pvc` in `tau.yaml` to match your workspace PVC).

## Validate and submit

```bash
tau run validate --config examples/pufferlib-breakout-sweep/tau.yaml
tau run --config examples/pufferlib-breakout-sweep/tau.yaml --dry-run=client
tau run --config examples/pufferlib-breakout-sweep/tau.yaml
tau logs pufferlib-breakout-sweep -f
```

Override trial count or GPU count via `runtime.env` (`SWEEP_GPUS`, `MAX_RUNS`).

Run the parser unit tests locally:

```bash
python3 -m unittest discover -s examples/pufferlib-breakout-sweep -p 'test_*.py' -v
```

## Fetch artifacts for Constellation

```bash
tau run get pufferlib-breakout-sweep --artifact experiments.ini -o raw > experiments.ini
tau run get pufferlib-breakout-sweep --artifact logs.tar.gz -o raw > logs.tar.gz
tau run get pufferlib-breakout-sweep --artifact metrics.jsonl -o raw > metrics.jsonl
```

Place `experiments.ini` at `resources/constellation/experiments.ini` in a local PufferLib 5.0 checkout to inspect the Pareto frontier in Constellation (`./seethestars`).

## Known constraints

- **Single-node Protein coordinator:** PufferLib 5.0's `puffer sweep` runs on a single multi-GPU node and does not coordinate across multiple pods.
- **`/dev/shm` for multi-GPU trials:** Default `puffer sweep` runs one single-GPU trial per GPU (`--train.gpus=1`). Multi-GPU individual trials (`--train.gpus > 1`) require more than Kubernetes' default 64 MiB `/dev/shm`.
- **Local scratch vs. `/data` PVC:** Building CUDA C kernels and writing high-churn `logs/` and `checkpoints/` runs on `$TAU_HOT_DIR` (`/mnt`) before publishing archives and `metrics.jsonl` to `$TAU_OUTPUT_DIR`.
