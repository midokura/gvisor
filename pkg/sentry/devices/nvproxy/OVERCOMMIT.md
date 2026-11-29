# nvproxy: explicit GPU memory model (pinned / managed overcommit)

Driver-layer half of the **Explicit GPU Memory Model** proposal (GVM / Liu et
al., ASPLOS '27). The policy/accounting brain lives in the broker
(`pkg/gpusched/residency/` and the `experiments/explicit-memory/` reference in
the midori repo); this is where it meets the hardware.

## The mapping (why it fits the existing code)

The fork already accounts two kinds of GPU memory separately in `memquota.go`,
and they line up exactly with the proposal's two classes:

| proposal class | nvproxy `memKind` | charged in | cap today |
| --- | --- | --- | --- |
| **pinned** (hard, never paged) | `memKindVRAM` | the RM alloc handlers (`frontend.go`), attributed to a GPU (`devKey`) | `gpuDevLimit` (per-GPU) + `gpuLimit` |
| **managed** (overcommittable, paged) | `memKindUVMVA` | the UVM mmap path (`uvm_mmap.go` → `reserveUVMVA`, **tracked only**) | **kernel gmem residency cap** — never a VA-reservation cap |

"Managed" is therefore **CUDA unified memory** (`cudaMallocManaged` / UVM): the
app opts in by allocating managed, exactly as the proposal describes. Pinned is
the default `cudaMalloc`. The seam is real and pre-existing; this work adds caps,
a floor, eviction, and an app notification on top of it.

**A managed VA reservation is not device residency.** Mapping `/dev/nvidia-uvm`
reserves address space; unified memory is demand-paged, so the reservation commits
no device memory and can far exceed what is ever resident. The managed cap limits
device **residency**, which the host kernel's gmem enforces by evicting the
container's own pages. So `admitOnLocked` admits every managed VA reservation
(`reserveUVMVA` still charges `a.uvmVA` for *reporting* to the broker, never for
denial), and managed memory never counts against the pinned `gpuLimit`. Refusing a
reservation larger than the cap — the earlier behavior — was wrong and livelocked:
CUDA retries `mmap(MAP_FIXED)+UVM_VALIDATE_VA_RANGE` forever (~5700/s, Sentry hot,
kernel idle) rather than surfacing a clean `cudaErrorMemoryAllocation`. Without a
gmem kernel there is no per-container managed residency cap at all (stock UVM
behavior); overcommit isolation requires Option B (the kernel gmem).

## Architecture: who decides vs. who enacts

`nvproxy` is **per sandbox** — one `memAccount` each, and it cannot see other
sandboxes. So the split is:

- **Broker (shared, `runsc gpu-scheduler`)** — the brain. Collects every
  sandbox's managed state, runs the cross-container **4-step eviction order** and
  the **global admission** check (`Σ pinned caps + Σ managed floors ≤ physical`),
  and issues per-sandbox *evict(bytes)* directives. This is the already-built
  `residency` / `memmodel` policy.
- **nvproxy (per sandbox, this layer)** — the hands. Enforces *this* sandbox's
  pinned/managed caps, reports its managed state, and enacts an evict directive
  by (a) asking the app to release via the notification FD, then (b) migrating
  cold managed pages to host.

This mirrors the existing compute path: `computeGate.follow()` already runs one
donated-socket connection per sandbox to the broker (`Hello`/`Report`/
`Assignment`). Memory reuses that connection (below), not a second one.

## What this commit adds (and deliberately does not)

**Added** — per-class caps + floor accounting, enforced and reportable:
- `memAccount.managedLimit`, `memAccount.managedFloor` (`memquota.go`), set from
  `Options` via the flags `--nvproxy-managed-memory-limit` /
  `--nvproxy-managed-memory-floor` (lowerable per-container by annotation, like
  the other GPU limits).
- `admitOnLocked` caps managed (UVM) allocations at `managedLimit` when set.
- `managedState() (reserved, limit, floor)` — the reporter the broker reads.

**Deliberately deferred** (needs eviction to be safe):
- The **overcommit flip**: excluding managed from the hard `gpuLimit` ceiling so
  `managedLimit` may exceed the device share. Letting managed exceed physical
  *before* eviction exists would let the stock in-kernel UVM evictor reclaim
  across tenants by global recency — the exact interference the proposal removes.
  So today `managedLimit` is only an extra ceiling; the flip lands with eviction.

## The eviction mechanism (the hard, net-new part)

There is **no sentry-side memory reclaim today** — this is what to build.

Managed memory is UVM. The sentry cannot see UVM commits (they happen via
in-kernel GPU page faults), but it *can* drive migration: the UVM ioctl surface
(already intercepted in `uvm.go`) includes `UVM_MIGRATE`, which moves a VA range
between GPU and CPU. That is the lever.

On a broker *evict(size)* directive, nvproxy:
1. **Ask first (advisory).** Emit `FREE(size)` on the notification FD (below).
   A cooperating app (vLLM) drops rebuildable state — KV cache, offloaded
   weights — which releases device memory without a forced copy. Grace period,
   non-blocking.
2. **Migrate the shortfall.** For whatever the app did not release, issue
   `UVM_MIGRATE` on this sandbox's coldest managed ranges to the CPU. The pages
   fault back to GPU on next access (UVM handles re-migration transparently).
   - *Cold-range selection:* start coarse (least-recently-faulted reservation
     first; UVM access counters refine later). Whole-reservation migrate is the
     v1; sub-range is an optimization.
   - *Fast path (proposal build-item 3):* async migrate both directions +
     `UVM_PREFETCH`/2 MB huge-page hints to cut fault latency.
3. **Account it.** Track migrated bytes so `managedState` reports device-resident
   vs. host-resident managed separately (add a `managedSwapped` counter beside
   `uvmVA`), and so the broker sees the relief.

For **pinned** memory the FREE handler is the *only* reclaim path (pinned is
never migrated); so the pinned cap must be runtime-adjustable — a broker
directive lowers `gpuDevLimit`/a new pinned cap and emits `FREE` on pinned; if
the app does not comply, the sandbox is frozen/terminated (proposal failure
table). That path is lower priority than managed eviction.

## The notification FD (`usermemfd`, build-item 4)

Modelled on GVM's `usermemfd`. runsc creates a socketpair at sandbox start and
donates one end as `Options.MemNotifyFD` (exactly as `SchedulerFD` is donated);
nvproxy writes events, the app reads them through a known descriptor (env
`MIDORI_MEMNOTIFY_FD`, or a tiny client lib). Message set (mirror
`pkg/gpusched/wire.go` framing):
- `FREE(size)` — release up to `size` bytes of rebuildable state. Advisory.
- `ALLOC(size)` — capacity is available again; you may grow.
The vLLM reference handler maps these to `sleep(level=1)` / `wake_up` or
KV-cache drop/rebuild — see `experiments/model-paging/agent.py` in the midori
repo, which already speaks this shape to the broker.

## The wire protocol (broker ↔ nvproxy, build-item 5)

`pkg/gpusched/wire.go` carries only compute scheduling today (`Hello`,
`Report{Submissions}`, `Assignment{Grant}`). Extend the *same* per-sandbox
connection:
- **`MemReport`** (nvproxy → broker, periodic): `managedState()` — reserved,
  limit, floor, device-resident vs. swapped. Fold into `Report` or add a message.
- **`Evict`** (broker → nvproxy): `evict(bytes)` directive. Handle it in
  `computeGate.follow()`'s receive loop by calling the enactment above.
Keep it on the existing socket; do not stand up the separate residency socket
sketched in `residency/INTEGRATION.md` unless the compute and memory cadences
diverge.

## Remaining work (ordered; proposal build-items in brackets)

1. **[done]** nvproxy managed cap + floor accounting + `managedState` [1,2].
2. **[done]** Broker memory policy `pkg/gpusched/memsched` — global admission
   `Σ pinned + Σ floor ≤ physical` + the 4-step eviction order, report-driven
   `Plan()`. 8 tests, pure Go [5].
3. **[done]** Unified controller `pkg/gpusched/gcgroup` — coordinates memory and
   compute (GVM §6.5): three states (unlimited/memory-limited/preempted) with the
   floor as the hinge, demand-driven preemption, joint memory+compute directives.
   6 tests. See "Memory↔compute coordination" below [5].
4. **[done]** Control-plane wire (`3c49c290e`, `82bccb0ce`, `25312244b`):
   `Hello` contract / `Report` state / `Assignment` directive on
   `gpusched/wire.go`; the controller stood up in `server.go` + `gpuscheduler.go`
   (`SetDeviceMemory` from `nvidia-smi`); the sandbox side in `computegate.go`
   (sends contract + `managedState`, applies the directive; detach via the zeroed
   window). Full gpusched suite + new coordination tests pass [5].
5. **Kernel (Option B) — ALREADY ~70% BUILT in the `gpuslicing` tree** as `gmem`
   (see "Kernel state" below). PRESENT: per-`uvm_va_space` + per-group tenant
   accounting (`gmem_resident_bytes`/`gmem_limit_bytes`, `gmem_group`),
   container-scoped eviction (`get_over_budget_allocated_chunk`), an async evictor
   kthread (`gmem_evictor_thread`, 4 ms), and the control ioctl
   `UVM_SET_GMEM_LIMIT` (set cap per va_space/group, read back resident + evicted
   bytes). ABSENT: the **protected floor** (gmem.limit.low), per-tenant
   **LRU/dual-CLOCK** victim order, **2 MB huge pages**, and the **usermemfd**
   FREE/ALLOC fd.
5a. **nvproxy enactment via `UVM_SET_GMEM_LIMIT`** (this replaces the earlier
    nvproxy-does-`UVM_MIGRATE` sketch): the broker's managed cap / `Evict` is
    enacted by nvproxy issuing the ioctl to set the tenant's `gmem_limit`; the
    kernel's evictor then drains it. The ioctl's read-back `residentBytes` /
    `evictedBytes` feed `managedState` (resident / `managedSwapped`). Add the
    ioctl to nvproxy's UVM abi + a per-sandbox group id.
5b. **Kernel floor** — add `gmem_floor_bytes` to the va_space/group + a `floor`
    field to `UVM_SET_GMEM_LIMIT`, and make the global-pressure evictor protect a
    tenant at/below its floor (go below floor only as a last resort). This is the
    piece our `gcgroup` floor + detach-below-floor coupling depends on.
6. vLLM reference FREE/ALLOC handler; benchmark recompute vs. offload on the real
   context-length mix (proposal open question) [4].
7. Controller side (midori repo): pinned/managed caps + floor + tier on the
   Tenant spec + quota webhook; resident/swapped/state in observability [5,6].

## Memory↔compute coordination (GVM §6.5)

An unresolved GPU page fault blocks the device from switching process contexts,
so a swapping sandbox stalls every other sandbox even under fair time-slicing —
memory and compute cannot be scheduled independently. `gcgroup` couples them:
evicting a sandbox's cold cache above its floor leaves its compute alone
(**memory-limited** — it can still run); taking its *working set* — because it
was swapped out, or preempted to feed a higher-tier sandbox's unmet demand —
**detaches** its compute (`DetachTSG`, weight 0) until its memory is swapped back
above the floor (**preempted** → **unlimited**). The fork already has the compute
half (`computegate` preempt/unschedule = GVM's `SetTimeslice`/`DetachTSG`), so
gcgroup's compute directive drives existing machinery; the broker applies the
memory half to `memsched` and the UVM control interface.

## Tests

`memquota_test.go` should gain: managed alloc admitted up to `managedLimit` and
denied past it; managed cap independent of pinned `gpuDevLimit`; floor reported
by `managedState`; `managedLimit==0` preserves current behavior. The cross-
container order + admission are already covered by `memmodel`'s suite
(`experiments/explicit-memory/test_memmodel.py`) and `residency_test.go`. Node
smoke test: see `NVPROXY-OVERCOMMIT-RUNBOOK.md` in the midori repo.
