# AGENTS.md

Instructions for coding agents (and people) changing this repository.

## Every push to GitHub includes its test results

A change is not pushed without the evidence that it works. Every push that
changes behaviour or performance carries, in the same commit or push:

1. **Unit / regression tests**: `go test ./...` on Linux (the BPF and
   snapshot packages do not build on other OSes). Say where it ran (kernel,
   distro) and paste the pass/fail summary into the commit message or the
   experiment report. A failure that is not caused by the change is still
   reported, with its cause.
2. **An experiment report for any claim about cost, overhead, accuracy or
   behaviour under faults**, in `docs/` (see `docs/raw-seal.md`,
   `docs/dynamic-seal.md`). It follows the experiment-report format below.
3. **The raw data and the scripts that produced it**: raw results in
   `results/<experiment>/`, the scripts in `experiments/` (and any harness in
   `cmd/`), so anyone can rerun them.

Code that is implemented but not yet measured may be pushed to a branch only
if its report says plainly what is NOT measured yet. It is not merged into
`main` on the strength of unit tests alone when the change makes a claim
about behaviour under load or faults.

## Experiment report format

- **Question / hypothesis**: what the experiment decides, stated before the run
- **Observation conditions**: host and hypervisor, kernel, CPU count, memory,
  filesystem and disk, agent version (commit) and every non-default flag,
  workload, fault injected (tool, parameters, duration), timing (warm-up,
  trigger, capture, fault end), repetitions and run order
- **What is measured and how**: each metric's definition and its source
  (`/proc/<pid>/io`, `/proc/<pid>/stat`, PSI, probe), the measurement window
- **Results**: median [min–max] per condition, with the number of runs; raw
  data path
- **Interpretation**: what the numbers support, and what they do not
- **Limitations and threats to validity**: synthetic vs real input, single
  host, noise, anything skipped
- Facts and inferences kept apart; no claim beyond what was measured

## Other conventions

- Docs are written in Korean, concise noun-phrase bullets (see README.md).
- Commit messages: what changed and why, plus the measured result.
- Line endings LF. `gofmt` new files.
