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

package residency

import (
	"math"
	"testing"
)

var testTiers = []Tier{{Name: "pinned_ram", BWGBps: 64}, {Name: "nvme", BWGBps: 6}}

func mk(name, tenant string, size int64) Model {
	return Model{Name: name, Tenant: tenant, SizeMiB: size, MasterTier: "pinned_ram"}
}

func mkT(name, tenant string, size int64, tier string) Model {
	return Model{Name: name, Tenant: tenant, SizeMiB: size, MasterTier: tier}
}

func mustAdmit(t *testing.T, m *Manager, model Model, now float64) {
	t.Helper()
	if _, _, err := m.Admit(model, now); err != nil {
		t.Fatalf("Admit(%s) unexpected error: %v", model.Name, err)
	}
}

func TestHitIsFreeMissCosts(t *testing.T) {
	m := NewManager(10000, testTiers, nil, nil)
	a := mk("a", "t0", 4000)
	if f, _, err := m.Admit(a, 0); err != nil || f <= 0 {
		t.Fatalf("miss: f=%v err=%v, want f>0, nil", f, err)
	}
	if f, _, err := m.Admit(a, 1); err != nil || f != 0 {
		t.Fatalf("hit: f=%v err=%v, want 0, nil", f, err)
	}
	if s := m.Stats(); s.Hits != 1 || s.Misses != 1 {
		t.Fatalf("stats hits=%d misses=%d, want 1/1", s.Hits, s.Misses)
	}
}

func TestFaultLatencyScalesWithSizeAndBW(t *testing.T) {
	m := NewManager(100000, testTiers, nil, nil)
	slow := mkT("s", "t0", 6000, "nvme")
	fast := mkT("f", "t0", 6000, "pinned_ram")
	got := m.FaultSeconds(slow) / m.FaultSeconds(fast)
	if math.Abs(got-64.0/6.0) > 1e-6 {
		t.Fatalf("ratio %v, want %v", got, 64.0/6.0)
	}
}

func TestCapacityNeverExceeded(t *testing.T) {
	m := NewManager(10000, testTiers, nil, nil)
	for i := 0; i < 10; i++ {
		mustAdmit(t, m, mk("m"+string(rune('0'+i)), "t0", 4000), float64(i))
		if s := m.Stats(); s.UsedMiB > s.BudgetMiB {
			t.Fatalf("used %d > budget %d", s.UsedMiB, s.BudgetMiB)
		}
	}
	if s := m.Stats(); s.ResidentCount > 2 {
		t.Fatalf("resident=%d, want <=2", s.ResidentCount)
	}
}

func TestCleanEvictFreesWithoutWriteback(t *testing.T) {
	m := NewManager(8000, testTiers, nil, nil)
	mustAdmit(t, m, mk("a", "t0", 4000), 0)
	mustAdmit(t, m, mk("b", "t0", 4000), 1)
	mustAdmit(t, m, mk("c", "t0", 4000), 2) // evicts LRU a
	if m.IsResident("a") || !m.IsResident("b") || !m.IsResident("c") {
		t.Fatalf("resident a=%v b=%v c=%v", m.IsResident("a"), m.IsResident("b"), m.IsResident("c"))
	}
	if m.Stats().Evictions != 1 {
		t.Fatalf("evictions=%d, want 1", m.Stats().Evictions)
	}
}

func TestLRUVictim(t *testing.T) {
	m := NewManager(8000, testTiers, nil, nil)
	mustAdmit(t, m, mk("a", "t0", 4000), 0)
	mustAdmit(t, m, mk("b", "t0", 4000), 1)
	mustAdmit(t, m, mk("a", "t0", 4000), 5) // touch a -> b is LRU
	mustAdmit(t, m, mk("c", "t0", 4000), 6) // evicts b
	if !m.IsResident("a") || m.IsResident("b") {
		t.Fatalf("a=%v b=%v, want a resident, b evicted", m.IsResident("a"), m.IsResident("b"))
	}
}

func TestPinnedNeverEvicted(t *testing.T) {
	m := NewManager(4000, testTiers, nil, nil) // fits one
	mustAdmit(t, m, mk("a", "t0", 4000), 0)
	m.Pin("a")
	if _, _, err := m.Admit(mk("b", "t0", 4000), 1); err == nil {
		t.Fatal("Admit(b) succeeded, want CapacityError (a pinned)")
	}
	if !m.IsResident("a") {
		t.Fatal("a evicted despite pin")
	}
}

func TestOvercommitSumExceedsBudget(t *testing.T) {
	m := NewManager(8000, testTiers, nil, nil)
	var total int64
	for i := 0; i < 6; i++ { // 24000 MiB total
		model := mk("m"+string(rune('0'+i)), "t0", 4000)
		total += model.SizeMiB
		mustAdmit(t, m, model, float64(i))
	}
	s := m.Stats()
	if total <= s.BudgetMiB || s.UsedMiB > s.BudgetMiB || s.Misses < 6 {
		t.Fatalf("overcommit: total=%d used=%d/%d misses=%d", total, s.UsedMiB, s.BudgetMiB, s.Misses)
	}
}

func TestModelBiggerThanBudget(t *testing.T) {
	m := NewManager(3000, testTiers, nil, nil)
	if _, _, err := m.Admit(mk("big", "t0", 4000), 0); err == nil {
		t.Fatal("Admit(big) succeeded, want error")
	}
}

func TestReservedFloorProtectsTenant(t *testing.T) {
	m := NewManager(4000, testTiers, map[string]int64{"t0": 4000}, nil)
	mustAdmit(t, m, mk("a", "t0", 4000), 0)
	if _, _, err := m.Admit(mk("b", "t1", 4000), 1); err == nil {
		t.Fatal("Admit(b) succeeded, want error (a floor-protected)")
	}
	if !m.IsResident("a") {
		t.Fatal("protected a was evicted")
	}
}

func TestEvictsRequestingTenantsOwnIdleFirst(t *testing.T) {
	m := NewManager(8000, testTiers, nil, nil)
	mustAdmit(t, m, mk("a", "t0", 4000), 10) // t0, newer
	mustAdmit(t, m, mk("b", "t1", 4000), 0)  // t1, older (global LRU)
	mustAdmit(t, m, mk("c", "t1", 4000), 20) // t1 asks -> evict own older b, spare a
	if !m.IsResident("a") || m.IsResident("b") {
		t.Fatalf("a=%v b=%v, want a spared, b evicted", m.IsResident("a"), m.IsResident("b"))
	}
}

func TestCostAwareKeepsExpensiveMaster(t *testing.T) {
	run := func(p Policy) *Manager {
		m := NewManager(8000, testTiers, nil, p)
		mustAdmit(t, m, mkT("b", "t0", 4000, "nvme"), 1)       // older, expensive
		mustAdmit(t, m, mkT("a", "t0", 4000, "pinned_ram"), 5) // newer, cheap
		mustAdmit(t, m, mk("c", "t0", 4000), 6)                // evict one
		return m
	}
	lru := run(LRU{})
	if lru.IsResident("b") || !lru.IsResident("a") {
		t.Fatalf("LRU: b=%v a=%v, want b dropped", lru.IsResident("b"), lru.IsResident("a"))
	}
	cost := run(NewCostAwareLRU())
	if !cost.IsResident("b") || cost.IsResident("a") {
		t.Fatalf("CostAware: b=%v a=%v, want expensive b kept", cost.IsResident("b"), cost.IsResident("a"))
	}
}

func TestFrequencyCostIsScanResistant(t *testing.T) {
	run := func(p Policy) *Manager {
		m := NewManager(12000, testTiers, nil, p) // fits 3
		var tm float64
		for i := 0; i < 10; i++ { // warm the hot pair
			tm++
			mustAdmit(t, m, mk("h1", "t0", 4000), tm)
			tm++
			mustAdmit(t, m, mk("h2", "t0", 4000), tm)
		}
		for i := 0; i < 6; i++ { // a scan of cold one-offs
			tm++
			mustAdmit(t, m, mk("c"+string(rune('0'+i)), "t0", 4000), tm)
		}
		return m
	}
	lru := run(LRU{})
	if lru.IsResident("h1") || lru.IsResident("h2") {
		t.Fatalf("LRU kept hot models h1=%v h2=%v, want both evicted by scan", lru.IsResident("h1"), lru.IsResident("h2"))
	}
	freq := run(NewFrequencyCost())
	if !freq.IsResident("h1") || !freq.IsResident("h2") {
		t.Fatalf("FrequencyCost lost hot models h1=%v h2=%v, want both kept", freq.IsResident("h1"), freq.IsResident("h2"))
	}
}
