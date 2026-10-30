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

// Package residency decides which model weights are resident in one GPU's VRAM.
//
// It is the "brain" of model paging (see MODEL-PAGING.md in the midori repo):
// model weights are a clean cache of a host-resident master, so eviction is free
// (no copy-out) and only fault-in costs bandwidth. This package is pure policy +
// accounting: it never touches GPU memory. The gpu-scheduler owns one Manager per
// GPU budget and exposes Admit/Pin/Unpin to the serving layer, which enacts the
// decisions (e.g. vLLM sleep/wake) — see doc.go for the wiring.
//
// This is a 1:1 port of the tested Python reference
// (experiments/model-paging/residency.py). Policy:
//   - clean cache: eviction just frees VRAM, never a copy-out;
//   - whole-model granularity;
//   - pluggable eviction policy (LRU, CostAwareLRU, FrequencyCost) with fairness
//     (evict the requesting tenant's own idle models first; never drop a tenant
//     below its reserved floor);
//   - active (pinned) models are never evicted.
//
// Admission is atomic: Admit either plans + applies a full set of evictions and
// reserves the model, or returns an error having changed nothing.
package residency

import (
	"fmt"
	"sort"
	"sync"
)

const bytesPerMiB = 1024 * 1024

// Tier is a place a clean master can live; BWGBps is fault-in bandwidth to VRAM
// in decimal GB/s (1 GB = 1e9 bytes). Order tiers by measured bandwidth.
type Tier struct {
	Name   string
	BWGBps float64
}

// Model is a pageable model and where its clean master lives.
type Model struct {
	Name       string
	Tenant     string
	SizeMiB    int64
	MasterTier string
}

type entry struct {
	model    Model
	lastUsed float64
	pins     int
}

// Rank orders eligible victims; lower sorts first (evicted first). A is the
// primary key, B the tie-breaker.
type Rank struct {
	A float64
	B float64
}

// Less reports whether r should be evicted before o.
func (r Rank) Less(o Rank) bool {
	if r.A != o.A {
		return r.A < o.A
	}
	return r.B < o.B
}

// Policy orders eligible victims and observes accesses. Fairness (own-tenant
// first) and floor/pin protection are applied by the Manager on top, so a Policy
// only reorders among already-eligible victims.
type Policy interface {
	// OnAccess is called once per request (hit or miss), before any eviction.
	OnAccess(name string, now float64)
	// Rank returns the eviction key for a resident model.
	Rank(m Model, lastUsed float64, mgr *Manager) Rank
}

// LRU evicts the least-recently-used first.
type LRU struct{}

// OnAccess implements Policy.
func (LRU) OnAccess(string, float64) {}

// Rank implements Policy.
func (LRU) Rank(m Model, lastUsed float64, mgr *Manager) Rank {
	return Rank{A: lastUsed}
}

// CostAwareLRU is LRU that protects masters expensive to fault back in: among
// similarly-aged idle models it evicts the one cheapest to reload first. Beta is
// seconds of extra staleness tolerated per second of refault cost.
type CostAwareLRU struct {
	Beta float64
}

// NewCostAwareLRU returns a CostAwareLRU with the default beta.
func NewCostAwareLRU() CostAwareLRU { return CostAwareLRU{Beta: 30.0} }

// OnAccess implements Policy.
func (CostAwareLRU) OnAccess(string, float64) {}

// Rank implements Policy.
func (p CostAwareLRU) Rank(m Model, lastUsed float64, mgr *Manager) Rank {
	return Rank{A: lastUsed + p.Beta*mgr.FaultSeconds(m)}
}

// FrequencyCost is the admission cost model (TinyLFU / GDSF-flavored): it keeps a
// decaying access-frequency estimate and evicts, among eligible victims, the one
// with the lowest retention priority freq*(1+beta*refaultSeconds), oldest first
// to break ties. Popular and expensive-to-reload models are kept; a one-off
// starts at frequency 1 and becomes the prime victim next, so a scan of cold
// models cannot push the hot working set out.
type FrequencyCost struct {
	Beta      float64
	AgePeriod int
	freq      map[string]float64
	ops       int
}

// NewFrequencyCost returns a FrequencyCost with default parameters.
func NewFrequencyCost() *FrequencyCost {
	return &FrequencyCost{Beta: 10.0, AgePeriod: 256, freq: make(map[string]float64)}
}

// OnAccess implements Policy.
func (p *FrequencyCost) OnAccess(name string, now float64) {
	p.ops++
	if p.AgePeriod > 0 && p.ops%p.AgePeriod == 0 {
		for k := range p.freq {
			p.freq[k] *= 0.5
		}
	}
	p.freq[name]++
}

// Rank implements Policy.
func (p *FrequencyCost) Rank(m Model, lastUsed float64, mgr *Manager) Rank {
	f := p.freq[m.Name]
	if f == 0 {
		f = 1
	}
	priority := f * (1.0 + p.Beta*mgr.FaultSeconds(m))
	return Rank{A: priority, B: lastUsed}
}

// Manager decides which models are resident in one GPU's VRAM budget. It is safe
// for concurrent use.
type Manager struct {
	mu       sync.Mutex
	budget   int64
	tiers    map[string]Tier
	reserved map[string]int64 // tenant -> MiB floor
	policy   Policy
	resident map[string]*entry
	usedMiB  int64

	// Stats (read under the Manager's lock via Stats()).
	hits, misses, evictions, miBFaulted, capacityStalls int64
}

// NewManager returns a Manager with the given VRAM budget (MiB), tiers, optional
// per-tenant reserved floors (MiB) and eviction policy (LRU if nil).
func NewManager(budgetMiB int64, tiers []Tier, reserved map[string]int64, policy Policy) *Manager {
	tm := make(map[string]Tier, len(tiers))
	for _, t := range tiers {
		tm[t.Name] = t
	}
	if policy == nil {
		policy = LRU{}
	}
	rsv := make(map[string]int64, len(reserved))
	for k, v := range reserved {
		rsv[k] = v
	}
	return &Manager{
		budget:   budgetMiB,
		tiers:    tm,
		reserved: rsv,
		policy:   policy,
		resident: make(map[string]*entry),
	}
}

// FaultSeconds is the fault-in time for a model from its master tier. It reads
// only immutable tier data, so it needs no lock and may be called from a Policy.
func (m *Manager) FaultSeconds(model Model) float64 {
	t := m.tiers[model.MasterTier]
	if t.BWGBps <= 0 {
		return 0
	}
	return (float64(model.SizeMiB) * float64(bytesPerMiB)) / (t.BWGBps * 1e9)
}

// IsResident reports whether the model's weights are currently resident.
func (m *Manager) IsResident(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.resident[name]
	return ok
}

// Admit makes model resident and returns the fault-in seconds together with the
// victims the caller must now actually free (e.g. vLLM sleep). On a hit it
// returns (0, nil, nil). On a miss it evicts the planned victims, reserves the
// model, and returns (faultSeconds, victims, nil). It returns an error (changing
// nothing) if the model can never be admitted. It does NOT pin — pin while
// serving so the model is not evicted mid-request.
func (m *Manager) Admit(model Model, now float64) (float64, []string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if model.SizeMiB > m.budget {
		m.capacityStalls++
		return 0, nil, fmt.Errorf("residency: %s (%d MiB) exceeds budget (%d MiB)", model.Name, model.SizeMiB, m.budget)
	}
	m.policy.OnAccess(model.Name, now)
	if e, ok := m.resident[model.Name]; ok {
		e.lastUsed = now
		m.hits++
		return 0, nil, nil
	}
	m.misses++
	plan := m.planEviction(model)
	if plan == nil {
		m.capacityStalls++
		return 0, nil, fmt.Errorf("residency: cannot fit %s: no eviction plan (used %d/%d MiB)", model.Name, m.usedMiB, m.budget)
	}
	for _, name := range plan {
		m.evict(name)
	}
	m.resident[model.Name] = &entry{model: model, lastUsed: now}
	m.usedMiB += model.SizeMiB
	m.miBFaulted += model.SizeMiB
	return m.FaultSeconds(model), plan, nil
}

// Access is Admit for callers that only need the fault-in time (the simulator).
func (m *Manager) Access(model Model, now float64) (float64, error) {
	f, _, err := m.Admit(model, now)
	return f, err
}

// Pin marks a resident model in-service so it is never evicted.
func (m *Manager) Pin(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.resident[name]; ok {
		e.pins++
	}
}

// Unpin releases a pin.
func (m *Manager) Unpin(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.resident[name]; ok && e.pins > 0 {
		e.pins--
	}
}

// CanEverFit reports whether model could be admitted if every currently-pinned
// model finished and released its pin — i.e. whether waiting for a pin could
// ever help. Used by the serving layer to decide reject-now vs. wait.
func (m *Manager) CanEverFit(model Model) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if model.SizeMiB > m.budget {
		return false
	}
	byTenant := make(map[string]int64)
	for _, e := range m.resident {
		byTenant[e.model.Tenant] += e.model.SizeMiB
	}
	var freeable int64
	for t, used := range byTenant {
		if d := used - m.reserved[t]; d > 0 {
			freeable += d
		}
	}
	free := m.budget - m.usedMiB
	return model.SizeMiB <= free+freeable
}

// planEviction returns the ordered victims to evict so incoming fits, or nil if
// impossible. Pure dry-run: mutates nothing. Must be called with m.mu held.
func (m *Manager) planEviction(incoming Model) []string {
	if m.usedMiB+incoming.SizeMiB <= m.budget {
		return []string{}
	}
	used := m.usedMiB
	tnow := make(map[string]int64)
	for _, e := range m.resident {
		tnow[e.model.Tenant] += e.model.SizeMiB
	}
	removed := make(map[string]bool)
	plan := []string{}
	for used+incoming.SizeMiB > m.budget {
		var bestName string
		var bestKey vkey
		found := false
		for _, name := range m.sortedResidentNames() {
			if removed[name] {
				continue
			}
			e := m.resident[name]
			if e.pins > 0 {
				continue
			}
			t := e.model.Tenant
			if floor := m.reserved[t]; floor > 0 && tnow[t]-e.model.SizeMiB < floor {
				continue // would breach this tenant's reserved floor
			}
			tier := 1.0
			if t == incoming.Tenant {
				tier = 0.0 // evict the requesting tenant's own idle first
			}
			k := vkey{tier: tier, rank: m.policy.Rank(e.model, e.lastUsed, m)}
			if !found || k.less(bestKey) {
				found, bestName, bestKey = true, name, k
			}
		}
		if !found {
			return nil
		}
		removed[bestName] = true
		plan = append(plan, bestName)
		e := m.resident[bestName]
		used -= e.model.SizeMiB
		tnow[e.model.Tenant] -= e.model.SizeMiB
	}
	return plan
}

// vkey is the composite victim key: own-tenant tier, then the policy rank.
type vkey struct {
	tier float64
	rank Rank
}

func (k vkey) less(o vkey) bool {
	if k.tier != o.tier {
		return k.tier < o.tier
	}
	return k.rank.Less(o.rank)
}

func (m *Manager) sortedResidentNames() []string {
	names := make([]string, 0, len(m.resident))
	for n := range m.resident {
		names = append(names, n)
	}
	sort.Strings(names) // deterministic victim selection; name breaks full ties
	return names
}

func (m *Manager) evict(name string) {
	e := m.resident[name]
	delete(m.resident, name)
	m.usedMiB -= e.model.SizeMiB
	m.evictions++
	// clean cache: nothing is written back — the master already holds it.
}

// Stats is a snapshot of Manager counters.
type Stats struct {
	Hits, Misses, Evictions, MiBFaulted, CapacityStalls int64
	ResidentCount                                       int
	UsedMiB, BudgetMiB                                  int64
}

// Stats returns a snapshot of the Manager's counters.
func (m *Manager) Stats() Stats {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Stats{
		Hits:           m.hits,
		Misses:         m.misses,
		Evictions:      m.evictions,
		MiBFaulted:     m.miBFaulted,
		CapacityStalls: m.capacityStalls,
		ResidentCount:  len(m.resident),
		UsedMiB:        m.usedMiB,
		BudgetMiB:      m.budget,
	}
}

// TenantResidentMiB returns the VRAM a tenant's resident models hold.
func (m *Manager) TenantResidentMiB(tenant string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	var sum int64
	for _, e := range m.resident {
		if e.model.Tenant == tenant {
			sum += e.model.SizeMiB
		}
	}
	return sum
}
