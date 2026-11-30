// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package gcgroup is the per-GPU controller that coordinates a sandbox's memory
// and compute together — the "GPU cgroup" of the Explicit GPU Memory Model
// (GVM / Liu et al., ASPLOS '27). One Controller per physical GPU owns one Group
// per sandbox, holding both its memory contract (pinned/managed caps, floor) and
// its compute contract (weight, cap), and produces a single joint directive per
// sandbox.
//
// Memory and compute cannot be scheduled independently. GVM's ablation (§6.5)
// found that an unresolved page fault blocks the GPU from switching process
// contexts, so a sandbox whose pages are being swapped out steals compute time
// from everyone even when the compute scheduler nominally gave them their share.
// The lesson: when a sandbox's working set is taken, its compute must be taken
// too, and its compute must not be restored until its memory is back.
//
// The controller encodes GVM's three states (§5.1, §A.2), with the protected
// floor as the hinge between "has its working set" and "does not":
//
//   - Unlimited:     not under pressure. Full managed budget, full compute weight.
//   - MemoryLimited: giving up managed memory above its floor (cold cache). Still
//     resident enough to run, so it keeps its compute.
//   - Preempted:     its working set is not resident — either we swapped it out to
//     feed a sandbox with unmet demand (the HP→preempt-LP path), or
//     it is still swapping back in. Compute is detached (scheduling
//     it only wastes GPU time and blocks others' context switches),
//     and stays detached until its memory is back above the floor.
//
// It reuses memsched.Manager for the ordinary overcommit eviction order (cold
// cache, above floors) and adds the demand-driven preemption and the compute
// coupling on top. Pure policy, no GPU: the server wires reports in and
// directives out (that glue is bazel-only; this package is plain-Go testable).
package gcgroup

import (
	"sort"

	"gvisor.dev/gvisor/pkg/gpusched/memsched"
)

// Compute is the compute action for a sandbox.
type Compute int

const (
	// ComputeActive schedules the sandbox normally, at its Weight.
	ComputeActive Compute = iota
	// ComputeDetached removes the sandbox from the compute runlist (GVM's
	// DetachTSG): no window until reattached. Used while its memory is swapped out.
	ComputeDetached
)

// State is a sandbox's coordinated memory+compute state (GVM §5.1).
type State int

const (
	// Unlimited: not under pressure.
	Unlimited State = iota
	// MemoryLimited: giving up managed memory above its floor, still running.
	MemoryLimited
	// Preempted: working set not resident, compute detached, awaiting swap-in.
	Preempted
)

func (s State) String() string {
	switch s {
	case Unlimited:
		return "unlimited"
	case MemoryLimited:
		return "memory-limited"
	case Preempted:
		return "preempted"
	default:
		return "unknown"
	}
}

// Group is one sandbox's gcgroup: its memory and compute contract plus last
// report. The memory contract fields mirror memsched.Container.
type Group struct {
	ID     string
	Tenant string

	// Memory contract.
	PinnedCap    uint64
	ManagedCap   uint64
	ManagedFloor uint64
	Tier         memsched.Tier

	// Compute contract. Weight is the share relative to other sandboxes; Max is
	// the fraction of each period it may never exceed (0 = uncapped). These feed
	// gpusched.Scheduler.
	Weight uint64
	Max    float64

	// Last-reported usage. Pinned and ManagedResident are bytes resident on the
	// GPU; ManagedSwapped is managed bytes currently on the host. Demand is bytes
	// the sandbox is blocked trying to allocate (from nvproxy admission denials),
	// which is what justifies preempting a neighbour.
	Pinned          uint64
	ManagedResident uint64
	ManagedSwapped  uint64
	Demand          uint64

	// state is the controller's classification, kept across Plan calls so a
	// preempted sandbox stays detached until its memory is actually back.
	state State

	// preemptedPeriods counts consecutive Plan calls this sandbox looked preempted
	// by the floor-based heuristic (resident below its floor with pages swapped). It
	// only detaches compute once that persists (preemptPersistPeriods), so a single-
	// period swapped spike -- e.g. a process freeing pages at exit before its VA is
	// released, or an over-reported swapped estimate -- cannot detach a running
	// tenant. Deliberate (demand-driven) preemption still acts immediately.
	preemptedPeriods int
}

// Directive is the joint memory+compute action for one sandbox in a plan.
type Directive struct {
	ID    string
	State State

	// Memory.
	EvictBytes uint64 // reclaim this many managed bytes now
	SwapIn     bool   // bring swapped-out pages back

	// Compute, to apply to gpusched.Scheduler.
	Compute Compute
	Weight  uint64  // compute weight to apply (0 when detached)
	Max     float64 // compute cap to apply
}

// Controller coordinates memory and compute for the sandboxes on one GPU.
//
// Not safe for concurrent use; the caller synchronizes.
type Controller struct {
	mem *memsched.Manager
	g   map[string]*Group
}

// New returns a Controller for a GPU with physical bytes of memory.
func New(physical uint64) *Controller {
	return &Controller{mem: memsched.New(physical), g: make(map[string]*Group)}
}

// DefaultDeviceHeadroomPerContainer is the production per-container device headroom
// reserved below physical when deciding device pressure: a context's device
// footprint beyond the bytes a sandbox reports (CUDA context + libraries) plus a
// report-skew buffer. Measured at ~300 MiB per context on A6000-class GPUs (nvidia-smi
// used vs. reported resident), so the default errs a little high to make sure pressure
// fires as tenants approach usable; it is GPU/driver-dependent, so the broker takes
// --device-headroom-per-container to tune it per deployment.
const DefaultDeviceHeadroomPerContainer = 320 << 20 // 320 MiB

// SetDeviceHeadroomPerContainer configures the per-container device headroom used
// when deciding device pressure. The server sets it for real hardware; it defaults
// to zero so the scheduler's unit tests exercise exact physical thresholds.
func (c *Controller) SetDeviceHeadroomPerContainer(bytes uint64) {
	c.mem.SetHeadroomPerContainer(bytes)
}

// Admit adds a sandbox if its memory contract is admissible (the memsched
// invariant: Σ pinned caps + Σ managed floors ≤ physical), returning an error
// having changed nothing otherwise.
func (c *Controller) Admit(g *Group) error {
	if err := c.mem.Admit(&memsched.Container{
		Name:         g.ID,
		Tenant:       g.Tenant,
		PinnedCap:    g.PinnedCap,
		ManagedCap:   g.ManagedCap,
		ManagedFloor: g.ManagedFloor,
		Tier:         g.Tier,
		Weight:       float64(g.Weight),
	}); err != nil {
		return err
	}
	cp := *g
	cp.state = Unlimited
	c.g[g.ID] = &cp
	return nil
}

// Remove drops a sandbox.
func (c *Controller) Remove(id string) {
	c.mem.Remove(id)
	delete(c.g, id)
}

// preemptPersistPeriods is how many consecutive Plan calls the floor-based
// swapped-out signal must hold before a sandbox is detached, so a single-period
// spike cannot stop a running tenant's compute. At ~10 reports/s this is ~0.3 s.
const preemptPersistPeriods = 3

// ReportMemory records a sandbox's reported usage (from nvproxy's MemReport):
// pinned and managed bytes resident on the GPU, and managed bytes swapped to host.
func (c *Controller) ReportMemory(id string, pinned, managedResident, managedSwapped uint64) {
	c.mem.Report(id, pinned, managedResident)
	if g, ok := c.g[id]; ok {
		g.Pinned = pinned
		g.ManagedResident = managedResident
		g.ManagedSwapped = managedSwapped
	}
}

// ReportDemand records that a sandbox is blocked trying to allocate demand more
// managed bytes than it currently can (from nvproxy admission denials). Zero
// clears it.
func (c *Controller) ReportDemand(id string, demand uint64) {
	if g, ok := c.g[id]; ok {
		g.Demand = demand
	}
}

// Plan produces the joint memory+compute directive for every sandbox: the
// overcommit eviction of cold cache, the demand-driven preemption of low-tier
// neighbours, and the compute action coupled to each sandbox's residency.
func (c *Controller) Plan() []Directive {
	// 1. Ordinary overcommit eviction: cold managed cache, above protected floors.
	evict := map[string]uint64{}
	for _, e := range c.mem.Plan() {
		evict[e.Container] += e.Bytes
	}

	// 2. Demand-driven preemption. If any sandbox is blocked wanting more memory
	//    than the shared headroom holds, swap out and detach the lowest-tier
	//    *other* sandboxes until enough is freed (GVM's HP→preempt-LP path).
	preempt := map[string]bool{}
	var demand uint64
	for _, g := range c.g {
		demand += g.Demand
	}
	if demand > 0 {
		need := int64(demand) - int64(c.freeBytes(evict))
		for _, g := range c.victimsByTier() {
			if need <= 0 {
				break
			}
			if g.Demand > 0 {
				continue // never preempt a sandbox that itself wants memory
			}
			preempt[g.ID] = true
			need -= int64(g.ManagedResident - min(evict[g.ID], g.ManagedResident))
		}
	}

	// 3. Classify each sandbox and couple its compute to its memory.
	out := make([]Directive, 0, len(c.g))
	for _, g := range c.sortedGroups() {
		d := Directive{ID: g.ID, Max: g.Max, EvictBytes: evict[g.ID]}
		// The floor-based "swapped out" signal can spike for a single period (a
		// process freeing pages at exit before its VA is released, or an over-
		// reported swapped estimate), so it only counts as preemption once it has
		// persisted. Deliberate (demand-driven) preemption below still acts at once.
		floorSwappedOut := g.ManagedFloor > 0 && g.ManagedResident < g.ManagedFloor && g.ManagedSwapped > 0
		if floorSwappedOut {
			g.preemptedPeriods++
		} else {
			g.preemptedPeriods = 0
		}
		switch {
		case preempt[g.ID]:
			g.state = Preempted
			d.EvictBytes = g.ManagedResident // swap its whole working set out
		case floorSwappedOut && g.preemptedPeriods >= preemptPersistPeriods:
			// Working set has been swapped out (pages on the host) for several
			// periods — not a sandbox that merely has not allocated up to its floor,
			// and not a one-period spike that would falsely detach a running tenant.
			g.state = Preempted
		case evict[g.ID] > 0:
			g.state = MemoryLimited
		default:
			g.state = Unlimited
		}

		d.State = g.state
		if g.state == Preempted {
			d.Compute = ComputeDetached
			d.Weight = 0
			d.SwapIn = g.ManagedSwapped > 0 || g.ManagedResident < g.ManagedFloor
		} else {
			d.Compute = ComputeActive
			d.Weight = g.Weight
			if g.ManagedSwapped > 0 {
				d.SwapIn = true // opportunistically restore while it runs
			}
		}
		out = append(out, d)
	}
	return out
}

// freeBytes is the managed memory that could be made available after the given
// eviction, without preempting anyone: physical minus pinned minus the managed
// that stays resident (down to each sandbox's floor is already in evict).
func (c *Controller) freeBytes(evict map[string]uint64) uint64 {
	var used uint64
	for _, g := range c.g {
		used += g.Pinned
		if r := g.ManagedResident - min(evict[g.ID], g.ManagedResident); r > 0 {
			used += r
		}
	}
	if used >= c.mem.Physical() {
		return 0
	}
	return c.mem.Physical() - used
}

// victimsByTier returns the groups ordered lowest service tier first (then by
// ID), the order in which they are preempted.
func (c *Controller) victimsByTier() []*Group {
	out := c.sortedGroups()
	sort.SliceStable(out, func(i, j int) bool { return out[i].Tier < out[j].Tier })
	return out
}

// sortedGroups returns the groups by ID, so a plan does not depend on map order.
func (c *Controller) sortedGroups() []*Group {
	out := make([]*Group, 0, len(c.g))
	for _, g := range c.g {
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Groups returns the current groups keyed by ID (for monitoring).
func (c *Controller) Groups() map[string]Group {
	m := make(map[string]Group, len(c.g))
	for id, g := range c.g {
		m[id] = *g
	}
	return m
}
