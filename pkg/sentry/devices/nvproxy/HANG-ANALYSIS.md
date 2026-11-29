# Analysis: large managed-memory commit stalls under gVisor

> **Update 2026-11-29 — read this first.** A *separate* and primary bug was later
> found and fixed: nvproxy refused a managed VA *reservation* larger than the cap
> (`admitOnLocked`/`reserveUVMVA`), and CUDA responded by retrying
> `mmap(MAP_FIXED)+UVM_VALIDATE_VA_RANGE` **forever** — a hot livelock at
> `cudaMallocManaged`, Sentry at ~57% of a core, **kernel idle**. On a floor-runsc
> gmem kernel, `gmemActive` was false (the `setGmemLimit` ioctl erroring), so the
> overcommit flip never applied. A bpftrace/`runsc debug --stacks` trace pinned it;
> the fix admits managed VA reservations freely (the managed cap is a kernel-
> enforced *residency* cap, not a VA cap). **This livelock — not slow paging — is
> what every recent over-the-cap probe actually hit; those probes never reached the
> memset.** The analysis below concerns a *different, earlier* symptom (a 6-min
> memset block at **loadavg 0**, with the alloc already admitted under the pre-floor
> runsc) and is **unverified since**: it can only be re-tested once allocations
> succeed and the kernel residency cap is actually set (the `gmemActive` fix). Treat
> the hypotheses below as open, not established.

During the nv-0 cap smoke test, a probe that allocated **2 GiB of managed memory
without a cap and touched all of it** (`cudaMallocManaged` + `cudaMemset` +
`cudaDeviceSynchronize`) **blocked for >6 min at loadavg 0** (syscall-blocked, not
spinning). A 512 MiB commit in the same setup completed immediately. This is
orthogonal to the managed cap (which only gates admission) but on the critical
path for overcommit, so it was investigated.

## What it is not

The nvproxy UVM path does **no per-page work in the commit path**, so the stall is
not in the sentry's proxying:

- `uvm_mmap.go` `AddMapping` reserves the VA range once (`reserveUVMVA`, the
  admission charge) and nothing more; `Translate` returns the whole range in a
  single translation to the host UVM file. No per-page loop, no synchronous copy.
- There is **no fault/migrate handling in nvproxy** at all (`grep -n
  fault|migrate uvm*.go` is empty). GPU page faults on managed memory are
  buffered on the device and serviced **entirely by the host `nvidia-uvm` kernel
  module**, which the sentry never enters (consistent with GVM §3.1).

So the blocked thread is waiting on `cudaDeviceSynchronize`, i.e. on the GPU
finishing the `memset`, which is waiting on the in-kernel UVM migration of 2 GiB
onto the device.

## Leading hypothesis: physical contention, stock global evictor thrash

nv-0 was running **live phoenix-serving qwen inference**, which holds most of the
physical GPU's memory. HAMi granted the probe a 6 GiB *logical* slice, but
committing 2 GiB of managed memory needs 2 GiB of *physical* device memory that
was not free. The stock UVM evictor then has to make room — and it evicts by a
**global, cross-tenant CLOCK list** (GVM §4.2, Fig 9), so it thrashes against the
resident qwen working set: migrate out, fault back, repeat, over PCIe at ~3.4
GB/s (GVM §2.3). 512 MiB fit in what was free and so did not trigger it.

This is not a bug — it is the **cross-tenant memory interference the whole project
removes**, reproduced live. It is exactly what Option B fixes: per-`uvm_va_space`
(container-scoped) eviction via the dual CLOCK list keeps one tenant's commit from
evicting another's working set, and the async-swap + 2 MB huge-page paths cut the
per-fault PCIe cost that makes the thrash so slow.

## Alternative: large-range UVM migration is simply slow under gVisor

Less likely but not excluded: even on an idle GPU, migrating a 2 GiB range through
the proxied UVM channels may be pathologically slow (fault-batch round-trips,
64 KB granularity). If so it is still what GVM's huge-page + async-swap work
targets.

## Verification (GPU node, your hands)

Distinguishes the two, and is quick:

1. **Idle-GPU repro.** Run the no-cap 2 GiB probe on a GPU with little else on it
   (an undrained spare, or nv-0 after hours). Watch `nvidia-smi --query-gpu=\
   memory.used,memory.free --format=csv -l 1` during the run.
   - Completes in seconds, lots of free memory → the stall was **contention**
     (leading hypothesis); Option B is the fix, no separate bug.
   - Still stalls on an idle GPU → a **UVM-under-gVisor large-range** issue; next
     step is to `strace -p <pid>` the blocked thread and check the UVM channel
     traffic for where it waits.
2. **Smaller steps.** Sweep the commit size (256, 512, 1024, 1536, 2048 MiB) on
   the loaded GPU; the size where it flips from fast to stalled is the free-memory
   headroom, which supports the contention hypothesis.

Until then: do not benchmark managed overcommit on a contended GPU without
Option B, and size managed working sets to the free physical memory.
