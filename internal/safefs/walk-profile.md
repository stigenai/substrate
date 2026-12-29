# Walk test profile

Run from the repository root with Go 1.27 and an existing `.scratch` directory:

```sh
nix-shell -p go_1_27 --run 'go test -timeout 120s -count=20 -run ^TestWalk$/^path_longer_than_4096_bytes$ -v -cpuprofile .scratch/safefs-cpu.pprof -memprofile .scratch/safefs-mem.pprof ./internal/safefs/'
nix-shell -p go_1_27 --run 'go tool pprof -top .scratch/safefs-cpu.pprof'
nix-shell -p go_1_27 --run 'go tool pprof -top -alloc_space .scratch/safefs-mem.pprof'
nix-shell -p go_1_27 --run 'go test -timeout 15s -count=1 -run ^TestWalk$/^swap_for_a_symlink_to_an_outside_dir$ -v ./internal/safefs/'
```

The profile includes fixture setup, cleanup, test overhead and profiling overhead.
The test binary may be left in the repository root. The timeout prints a stack.

On the factory VM at 7c761fa6, 20 long-path cases passed. Their rounded
durations had a 0.11 s median, 0.22 s nearest-rank p95 and 0.29 s maximum.
The package process completed 20 cases in 2.911 s, or 6.87 cases/s.
Other tests ran concurrently during this sample. CPU profiling recorded 1.92 s
of samples over 2.83 s. Syscall6 accounted for 1.65 s of samples, including
0.31 s under Getdents. The sampled allocation profile reported 20.55 MiB
across the process; it is not peak memory. The swap case timed out at 15 s
with its stack in unlinkat. A full package run timed out at 60 s in the same
case. These observations do not establish the kernel cause.

The shared CI run-tests job in run 52396964748 used 10 min 9 s of elapsed
runner time. This covers the entire test job, not just safefs. Billing and
the safefs share of CI time are unknown.
