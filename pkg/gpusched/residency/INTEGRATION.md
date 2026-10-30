# Wiring the residency manager into `runsc gpu-scheduler`

`pkg/gpusched/residency` is the policy brain for model paging (VRAM overcommit):
weights are a clean cache of a host-resident master, so eviction is free and only
fault-in costs bandwidth. It is a 1:1 Go port of the tested Python reference in
the midori repo (`experiments/model-paging/residency.py`), and it decides *which*
models are resident — it never touches GPU memory. The gpu-scheduler is its home
because that process is already the per-node GPU authority (one scheduler per
host, each GPU divided separately), so residency decisions sit next to GPU-time
decisions.

> **Built and tested** with Go 1.26.3 (matching `go.mod`) on midori-cp-0:
> `go test ./pkg/gpusched/residency/` → all 12 tests pass; `go vet` clean;
> `gofmt` clean. The package is stdlib-only, so it builds without the rest of the
> tree. Still to do on a bazel host (the canonical build): `bazel test
> //pkg/gpusched/residency:residency_test` so it goes through gVisor's `nogo`
> static analysis, and wiring the command (below).

## What goes where

- **Brain (this package, in the broker):** one `residency.Manager` per GPU VRAM
  budget. `Admit(model, now)` atomically plans+applies evictions and returns the
  victims to free; `Pin`/`Unpin` hold a model across a request; `CanEverFit`
  answers reject-now vs. wait.
- **Enactment (serving layer, unchanged):** the vLLM OpenAI proxy
  (`experiments/model-paging/serve.py`) performs the actual sleep/wake. Today it
  holds an in-process Python manager; in production it instead calls the broker
  over a socket, and enacts the returned victims (`POST /sleep`) and the acquired
  model (`POST /wake_up`).
- **Request-level coordination stays at the serving layer** (the Python
  `ModelPager`: per-model wake coalescing, serialized DMAs, and waiting when all
  victims are pinned). The broker only owns the policy + accounting, which is why
  the Manager is pure and mutex-guarded rather than carrying its own async loop.

## Wiring into `runsc/cmd/gpuscheduler.go`

Add flags and construct a Manager + a small RPC the serving layer connects to.
Sketch (apply on a bazel host; not applied here to avoid breaking a build that
can't be verified in this environment):

```go
// SetFlags additions:
f.StringVar(&g.residencySocket, "residency-socket", "", "if set, serve model-paging residency decisions on this unix socket")
f.Int64Var(&g.vramBudgetMiB, "vram-budget-mib", 0, "VRAM budget the resident set may use (MiB)")
f.StringVar(&g.residencyPolicy, "residency-policy", "lru", "lru | cost | freq")

// Execute additions, after the time-slice server is set up:
if g.residencySocket != "" && g.vramBudgetMiB > 0 {
    var pol residency.Policy = residency.LRU{}
    switch g.residencyPolicy {
    case "cost":
        pol = residency.NewCostAwareLRU()
    case "freq":
        pol = residency.NewFrequencyCost()
    }
    mgr := residency.NewManager(g.vramBudgetMiB, residencyTiers(), nil /*reserved*/, pol)
    go serveResidency(g.residencySocket, mgr) // JSON over unix socket; see below
    log.Infof("Serving model-paging residency on %q (budget %d MiB, policy %s)",
        g.residencySocket, g.vramBudgetMiB, g.residencyPolicy)
}
```

### RPC shape (JSON over the unix socket)

One request per line, one response per line:

```
-> {"op":"acquire","name":"qwen-14b","tenant":"t0","size_mib":30000,"tier":"pinned_ram"}
<- {"victims":["mistral-7b"],"fault_ms":470,"ok":true}          // caller: sleep victims, wake name
-> {"op":"release","name":"qwen-14b"}
<- {"ok":true}
-> {"op":"acquire", ...}                                        // on a full+pinned node:
<- {"ok":false,"wait":true}                                     // retry; a pin will free room
<- {"ok":false,"wait":false,"error":"exceeds budget"}           // never fits: reject
```

`acquire` = `Manager.Admit` then `Manager.Pin` on success (so the model is held
until `release`); if `Admit` errors, consult `Manager.CanEverFit` to set `wait`.
`release` = `Manager.Unpin`. The serving proxy replaces its local manager with a
client of this socket and keeps its existing wake-coalescing / wait logic.

### Reserved floors and tiers

- Per-tenant reserved floors (`map[tenant]MiB`) come from the tenant controller's
  quota; pass them to `NewManager`. Fairness invariants (own-idle-first; never
  below a floor) are enforced regardless of policy.
- `residencyTiers()` lists the node's interconnect tiers with measured
  bandwidths (pinned RAM / NVMe / peer-VRAM / RDMA) — see the topology section of
  the midori `MODEL-PAGING.md`. Calibrate pinned-RAM bandwidth with the real wake
  latency from `experiments/model-paging/backend.py`.

## Status

Implemented and tested (`go test` passes here; also verified Python-side):
Manager, the three policies, atomic admission, fairness, floors, scan-resistance.
To do on a bazel host: `bazel test` it (for `nogo`), add the flags +
`serveResidency` RPC to the command, point the serving proxy at the socket, and
(separately, isolation-critical) roll the new `runsc` to the GPU nodes.
