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

package gpusched

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"time"
)

// The protocol between a sandbox and the scheduler is a line of JSON in each
// direction. It is deliberately unremarkable: the messages are small, one is
// exchanged per period, and being able to read a capture of them is worth more
// than the bytes a compact encoding would save.

// Hello is the first message a sandbox sends, describing what it is asking for.
type Hello struct {
	// ID identifies the sandbox, and is its container ID.
	ID string `json:"id"`

	// Weight is its share relative to other sandboxes competing with it.
	Weight uint64 `json:"weight"`

	// MaxFraction caps its window as a fraction of each period, and is zero if
	// it is uncapped.
	MaxFraction float64 `json:"max_fraction,omitempty"`

	// PID is the sandbox's process ID on the host, by which the GPU driver
	// reports what it has been using. The sandbox cannot measure that itself:
	// work is submitted on the application's behalf and how long the GPU spends
	// on it is not visible from inside.
	//
	// A sandbox cannot fill this in either. It runs in a process namespace of
	// its own, where it is process 1, and the number the driver reports is the
	// one it has on the host. It is sent instead by runsc, which knows both, on
	// a connection of its own; see AnnounceOnly.
	PID int `json:"pid,omitempty"`

	// Devices are the GPUs the sandbox was given, named in whatever form they
	// were allocated to it: a UUID, an index, or minor:N for a device node.
	// The scheduler resolves them, so a name it does not recognize costs the
	// sandbox its place on that device rather than being an error.
	//
	// It is sent by runsc for the same reason as PID: what a sandbox can see of
	// its own devices is the container's view, and the scheduler needs the
	// host's. AllDevices means every GPU on the host.
	Devices []string `json:"devices,omitempty"`

	// AnnounceOnly marks a connection that exists only to report what runsc
	// knows about a sandbox and the sandbox does not. runsc opens one after
	// starting a sandbox, since that is the first moment the process ID exists,
	// and closes it again immediately. Such a connection is not a client and
	// receives no windows.
	AnnounceOnly bool `json:"announce_only,omitempty"`

	// The sandbox's memory contract, for the memory scheduler (gcgroup). Set by
	// runsc from the sandbox's configuration, like Weight. PinnedCap is the hard
	// ceiling on pinned (device) memory; ManagedCap the ceiling on managed (CUDA
	// unified) memory, which may overcommit; ManagedFloor the managed working set
	// protected from eviction by neighbours; Tier the service class (0=best
	// effort, 1=standard, 2=reserved). All zero leaves the sandbox out of memory
	// scheduling.
	PinnedCap    uint64 `json:"pinned_cap,omitempty"`
	ManagedCap   uint64 `json:"managed_cap,omitempty"`
	ManagedFloor uint64 `json:"managed_floor,omitempty"`
	Tier         int    `json:"tier,omitempty"`
}

// AllDevices is the device name meaning every GPU on the host, which is what a
// container permitted all of them is using.
const AllDevices = "all"

// Report is what a sandbox sends each period, describing what it did with the
// window it was given.
type Report struct {
	// Submissions is how many times the sandbox was held before submitting
	// work since its last report. Zero means it did not use the GPU, and its
	// share can go to a sandbox that will.
	Submissions uint64 `json:"submissions"`

	// The sandbox's memory state, for the memory scheduler (gcgroup). Pinned and
	// ManagedResident are bytes resident on the GPU; ManagedSwapped is managed
	// bytes paged to the host; Demand is bytes the sandbox is currently blocked
	// trying to allocate (which justifies preempting a neighbour). All zero from
	// a sandbox that is not reporting memory.
	Pinned          uint64 `json:"pinned,omitempty"`
	ManagedResident uint64 `json:"managed_resident,omitempty"`
	ManagedSwapped  uint64 `json:"managed_swapped,omitempty"`
	Demand          uint64 `json:"demand,omitempty"`
}

// Assignment is what the scheduler sends a sandbox in return: the window during
// which it may submit work.
type Assignment struct {
	PeriodNS    int64 `json:"period_ns"`
	AllowanceNS int64 `json:"allowance_ns"`
	PhaseNS     int64 `json:"phase_ns"`

	// The memory directive from the memory scheduler (gcgroup). EvictBytes asks the
	// sandbox to reclaim that many managed bytes; SwapIn to bring swapped pages back;
	// Detach that its working set is not resident, so its window is zero and it should
	// take its work off the GPU until swap-in completes. All zero/false is an ordinary
	// compute-only assignment.
	//
	// EvictBytes is PER-PERIOD and RELATIVE to the resident the sandbox reported in
	// the report that preceded this assignment -- the amount to shed from where it is
	// now, not a cumulative or until-done total. The scheduler recomputes it each
	// period from the latest report, and the sandbox enacts it by lowering its managed
	// limit to (reported resident - EvictBytes), so the two agree and it does not
	// compound. The sandbox's enactment evicts the kernel's coldest managed pages;
	// app-guided eviction (notify the app via a usermemfd FREE handler before
	// migrating) is a planned refinement, not yet wired.
	EvictBytes uint64 `json:"evict_bytes,omitempty"`
	SwapIn     bool   `json:"swap_in,omitempty"`
	Detach     bool   `json:"detach,omitempty"`
}

// AssignmentOf returns the wire form of a grant.
func AssignmentOf(g Grant) Assignment {
	return Assignment{
		PeriodNS:    int64(g.Period),
		AllowanceNS: int64(g.Allowance),
		PhaseNS:     int64(g.Phase),
	}
}

// Grant returns the grant an assignment describes.
func (a Assignment) Grant() Grant {
	return Grant{
		Period:    time.Duration(a.PeriodNS),
		Allowance: time.Duration(a.AllowanceNS),
		Phase:     time.Duration(a.PhaseNS),
	}
}

// Conn is one end of the protocol.
type Conn struct {
	r *bufio.Reader
	w io.Writer
	c io.Closer
}

// NewConn returns a Conn speaking the protocol over rwc.
func NewConn(rwc io.ReadWriteCloser) *Conn {
	return &Conn{r: bufio.NewReader(rwc), w: rwc, c: rwc}
}

// Close closes the underlying connection.
func (c *Conn) Close() error { return c.c.Close() }

// send writes one message.
func (c *Conn) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if _, err := c.w.Write(b); err != nil {
		return fmt.Errorf("writing to the GPU scheduler: %w", err)
	}
	return nil
}

// recv reads one message into v.
func (c *Conn) recv(v any) error {
	line, err := c.r.ReadBytes('\n')
	if err != nil {
		return err
	}
	return json.Unmarshal(line, v)
}

// SendHello announces a sandbox to the scheduler.
func (c *Conn) SendHello(h Hello) error { return c.send(h) }

// RecvHello reads a sandbox's announcement.
func (c *Conn) RecvHello() (Hello, error) {
	var h Hello
	err := c.recv(&h)
	return h, err
}

// SendReport reports what a sandbox did with its window.
func (c *Conn) SendReport(r Report) error { return c.send(r) }

// RecvReport reads such a report.
func (c *Conn) RecvReport() (Report, error) {
	var r Report
	err := c.recv(&r)
	return r, err
}

// SendAssignment gives a sandbox its window.
func (c *Conn) SendAssignment(a Assignment) error { return c.send(a) }

// RecvAssignment reads the window the scheduler has given.
func (c *Conn) RecvAssignment() (Assignment, error) {
	var a Assignment
	err := c.recv(&a)
	return a, err
}
