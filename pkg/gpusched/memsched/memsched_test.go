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

package memsched

import "testing"

// evictedFrom sums the bytes a plan reclaims from one container, and reports the
// step of its last directive (0 if none).
func evictedFrom(plan []Evict, name string) (bytes uint64, lastStep int) {
	for _, e := range plan {
		if e.Container == name {
			bytes += e.Bytes
			lastStep = e.Step
		}
	}
	return bytes, lastStep
}

func report(m *Manager, name string, pinned, managed uint64) {
	m.Report(name, pinned, managed)
}

func TestAdmitPinnedPlusFloorsMustFit(t *testing.T) {
	m := New(1000)
	if err := m.Admit(&Container{Name: "a", PinnedCap: 400, ManagedFloor: 100}); err != nil {
		t.Fatalf("admit a: %v", err)
	}
	if err := m.Admit(&Container{Name: "b", PinnedCap: 400, ManagedFloor: 100}); err != nil {
		t.Fatalf("admit b (exactly fits): %v", err)
	}
	if err := m.Admit(&Container{Name: "c", PinnedCap: 100, ManagedFloor: 100}); err == nil {
		t.Fatalf("admit c should exceed physical, got nil")
	}
}

func TestAdmitManagedCapsOvercommit(t *testing.T) {
	m := New(1000)
	if err := m.Admit(&Container{Name: "a", ManagedCap: 2000}); err != nil {
		t.Fatalf("admit a: %v", err)
	}
	if err := m.Admit(&Container{Name: "b", ManagedCap: 2000}); err != nil {
		t.Fatalf("admit b (managed caps may overcommit): %v", err)
	}
}

func TestStep1OverManagedCap(t *testing.T) {
	m := New(1000)
	m.Admit(&Container{Name: "a", ManagedCap: 300})
	report(m, "a", 0, 500) // 200 over cap
	plan := m.Plan()
	b, step := evictedFrom(plan, "a")
	if b != 200 || step != 1 {
		t.Fatalf("want 200 bytes at step 1, got %d at step %d (plan %+v)", b, step, plan)
	}
}

func TestStep2LowestTierFirst(t *testing.T) {
	m := New(1000)
	m.Admit(&Container{Name: "a", Tier: Standard})
	m.Admit(&Container{Name: "b", Tier: BestEffort})
	report(m, "a", 0, 600)
	report(m, "b", 0, 600) // device 1200 > 1000
	plan := m.Plan()
	if ea, _ := evictedFrom(plan, "a"); ea != 0 {
		t.Fatalf("standard tier should be spared, evicted %d", ea)
	}
	if eb, step := evictedFrom(plan, "b"); eb != 200 || step != 2 {
		t.Fatalf("best-effort should give 200 at step 2, got %d at step %d", eb, step)
	}
}

func TestStep3FurthestAboveFairShare(t *testing.T) {
	m := New(900)
	m.Admit(&Container{Name: "a"}) // equal tier + weight
	m.Admit(&Container{Name: "b"})
	report(m, "a", 0, 600)
	report(m, "b", 0, 500) // device 1100 > 900, fair = 450 each
	plan := m.Plan()
	if ea, _ := evictedFrom(plan, "a"); ea != 200 { // a was furthest above
		t.Fatalf("a (furthest above fair share) should give 200, got %d", ea)
	}
	if eb, _ := evictedFrom(plan, "b"); eb != 0 {
		t.Fatalf("b should be spared, evicted %d", eb)
	}
}

func TestStep4BelowFloorLast(t *testing.T) {
	// Floors summing above physical are only reachable by over-admission or
	// pinned growth; populate directly to exercise the step-4 path, as the
	// Python reference does. Admit normally prevents this.
	m := New(500)
	m.c["a"] = &Container{Name: "a", ManagedFloor: 400, ManagedResident: 400}
	m.c["b"] = &Container{Name: "b", ManagedFloor: 400, ManagedResident: 400}
	plan := m.Plan() // device 800 > 500
	if got := m.DeviceResident() - totalEvicted(plan); got > 500 {
		t.Fatalf("plan should bring device to <=500, leaves %d", got)
	}
	if !hasStep(plan, 4) {
		t.Fatalf("expected a step-4 (below floor) eviction, plan %+v", plan)
	}
}

func TestProtectedFloorSparesHotSet(t *testing.T) {
	m := New(500)
	m.Admit(&Container{Name: "a", ManagedFloor: 300})
	m.Admit(&Container{Name: "b", ManagedFloor: 0})
	report(m, "a", 0, 400) // 100 above its floor
	report(m, "b", 0, 300) // device 700 > 500
	plan := m.Plan()
	if ea, _ := evictedFrom(plan, "a"); ea != 0 {
		t.Fatalf("floor-protected a should be spared, evicted %d", ea)
	}
	if eb, _ := evictedFrom(plan, "b"); eb != 200 {
		t.Fatalf("b (floor 0) should give 200, got %d", eb)
	}
}

func TestPlanEmptyWhenUnderPhysical(t *testing.T) {
	m := New(1000)
	m.Admit(&Container{Name: "a"})
	m.Admit(&Container{Name: "b"})
	report(m, "a", 0, 400)
	report(m, "b", 0, 300) // device 700 <= 1000
	if plan := m.Plan(); len(plan) != 0 {
		t.Fatalf("no pressure, expected empty plan, got %+v", plan)
	}
}

func totalEvicted(plan []Evict) uint64 {
	var t uint64
	for _, e := range plan {
		t += e.Bytes
	}
	return t
}

func hasStep(plan []Evict, step int) bool {
	for _, e := range plan {
		if e.Step == step {
			return true
		}
	}
	return false
}
