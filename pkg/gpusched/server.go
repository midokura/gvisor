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
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"gvisor.dev/gvisor/pkg/gpusched/gcgroup"
	"gvisor.dev/gvisor/pkg/gpusched/memsched"
	"gvisor.dev/gvisor/pkg/log"
)

// Server divides each of a host's GPUs between the sandboxes using it.
//
// It runs outside every sandbox, which is what lets it do what a sandbox
// cannot: see how many others are competing for the same device and how much of
// it each is taking.
//
// One Scheduler is kept per device, so that sandboxes placed on different GPUs
// are not held to shares of each other. A sandbox using several devices is
// registered with each of them, since a device that did not count it would hand
// out more of itself than it has.
type Server struct {
	period time.Duration

	mu sync.Mutex

	// scheds divides one device each, and is grown as devices are used. A
	// device with no sandboxes on it is dropped rather than scheduled empty.
	scheds map[DeviceID]*Scheduler

	// controllers coordinate memory and compute per device (gcgroup). One is
	// created alongside a device's scheduler when a sandbox carrying a memory
	// contract joins a device whose physical memory is known (devMem). A device
	// without one is scheduled for compute only, exactly as before.
	controllers map[DeviceID]*gcgroup.Controller

	// devMem is each device's physical GPU memory in bytes, set by the caller
	// from GPU enumeration. A device absent here is not memory-scheduled.
	devMem map[DeviceID]uint64

	// deviceHeadroomPerContainer is reserved per sandbox below a device's physical
	// memory when deciding device pressure (CUDA context footprint the sandbox does
	// not report). Passed to each controller as it is created. Set by the caller from
	// the --device-headroom-per-container flag; zero reserves nothing.
	deviceHeadroomPerContainer uint64

	conns map[ID]*serverConn

	// prevGrants are the windows that were in effect on each device over the
	// period just ended, which is what the usage reported for it must be judged
	// against. Charging it against the windows being computed for the next
	// period would invent an overrun whenever a sandbox's share shrank.
	prevGrants map[DeviceID]map[ID]Grant

	// pids maps a sandbox to its process on the host, as announced by runsc.
	// It is kept apart from the connections because the announcement and the
	// sandbox's own connection arrive independently, in either order.
	pids map[ID]int

	// devNames maps a sandbox to the GPUs runsc said it was given, in whatever
	// form they were allocated to it. They are resolved against the table each
	// time the registrations are reconciled rather than on arrival, for the
	// same reason as pids: the announcement may arrive after the sandbox has
	// already been registered, and must then move it.
	devNames map[ID][]string

	// table resolves those names onto devices, and is nil on a host whose GPUs
	// could not be enumerated. Every sandbox is then on AnyDevice, which
	// schedules them all together as though they shared one GPU.
	table *DeviceTable

	// sampler measures what each sandbox actually took from each GPU, and is
	// nil if nothing can. Without it a sandbox is credited with the window it
	// was given whenever it submitted anything, which cannot distinguish a
	// sandbox that used its window from one that ran far past it.
	sampler Sampler

	// enforcer, when set, divides the GPU by driving the hardware runlist
	// (detach/attach and per-TSG timeslice) instead of -- or alongside -- the
	// per-sandbox compute gate. It is the only path that can bind a workload
	// submitting by doorbell (cuBLAS), which the gate cannot touch. nil leaves
	// enforcement to the gate, as before.
	enforcer *runlistEnforcer

	// activity, when set, reports which sandboxes are submitting work, read
	// from the driver (GP_PUT) rather than nvidia-smi. It is set together with
	// the enforcer when the control supports it, and is the trusted, doorbell-
	// aware idle signal the sampler cannot be.
	activity ActivityPoller

	// warnedNoPID remembers which connected sandboxes have already been warned
	// about for having no known host pid, so the warning is logged once per
	// sandbox rather than every tick. Cleared when a pid becomes known.
	warnedNoPID map[ID]bool
}

// SetSampler makes the scheduler judge sandboxes by what they took from the GPU
// rather than by whether they submitted anything.
func (s *Server) SetSampler(sampler Sampler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sampler = sampler
}

// SetDeviceTable tells the scheduler which GPUs the host has, so that sandboxes
// on different ones are scheduled apart.
func (s *Server) SetDeviceTable(table *DeviceTable) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.table = table
}

// SetEnforcer makes the scheduler divide each GPU by driving its hardware
// runlist through the given control, in addition to sending each sandbox its
// window for the compute gate. This is what binds doorbell-submission
// workloads, and it requires the ghost-instrumented driver; without it, only
// the gate enforces.
func (s *Server) SetEnforcer(e Enforcer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e == nil {
		s.enforcer = nil
		s.activity = nil
		return
	}
	s.enforcer = newRunlistEnforcer(e)
	if ap, ok := e.(ActivityPoller); ok {
		s.activity = ap
	}
}

// DefaultDeviceHeadroomPerContainer is gcgroup's default per-container device
// headroom, re-exported so the gpu-scheduler command can use it as a flag default
// without importing gcgroup.
const DefaultDeviceHeadroomPerContainer = gcgroup.DefaultDeviceHeadroomPerContainer

// SetDeviceHeadroomPerContainer sets the per-container device headroom reserved below
// each device's physical memory when deciding device pressure. It applies to every
// controller created afterward. The gpu-scheduler command sets it from
// --device-headroom-per-container; zero reserves nothing.
func (s *Server) SetDeviceHeadroomPerContainer(bytes uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deviceHeadroomPerContainer = bytes
}

// SetDeviceMemory tells the scheduler a device's physical GPU memory in bytes,
// which the memory controller needs to admit sandboxes and plan eviction.
// Setting it to zero disables memory scheduling for that device. The caller
// provides it from GPU enumeration.
func (s *Server) SetDeviceMemory(d DeviceID, bytes uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if bytes == 0 {
		delete(s.devMem, d)
		return
	}
	s.devMem[d] = bytes
}

// hasMemContract reports whether the sandbox carries a memory contract, and so
// should be placed under the memory controller.
func (sc *serverConn) hasMemContract() bool {
	return sc.pinnedCap != 0 || sc.managedCap != 0 || sc.managedFloor != 0
}

// serverConn is one connected sandbox.
type serverConn struct {
	id   ID
	conn *Conn

	// weight and maxFraction are what the sandbox asked for, kept so that it
	// can be registered again if the device it is on turns out to be another.
	weight      uint64
	maxFraction float64

	// The sandbox's memory contract from Hello (immutable after connect), for
	// the memory controller. All zero means it is not memory-scheduled.
	pinnedCap    uint64
	managedCap   uint64
	managedFloor uint64
	tier         int

	// devices are the devices this sandbox is currently registered with. It
	// starts empty and is reconciled against what runsc announced.
	devices []DeviceID

	// submissions counts what the sandbox has reported since the last period.
	// It is written by the connection's reader and read by the scheduling tick.
	submissions atomic.Uint64

	// Reported memory state, written by the connection's reader each period and
	// read by the scheduling tick. Bytes.
	mPinned          atomic.Uint64
	mManagedResident atomic.Uint64
	mManagedSwapped  atomic.Uint64
	mDemand          atomic.Uint64

	// lastAllowance is the window this sandbox was most recently given on each
	// device, used to turn "it submitted something" into an amount of time
	// used. A device it has just joined counts as a whole period, so that a
	// sandbox's first report counts as activity rather than as having used
	// nothing.
	lastAllowance map[DeviceID]time.Duration

	// pid is the sandbox's process on the host, by which the driver reports
	// what it used.
	pid int

	// gpuIdleTicks is idleTicks for each GPU the driver reports on
	// separately, so that a sandbox busy on one of its GPUs does not count as
	// contending for another it has left idle.
	gpuIdleTicks map[DeviceID]int

	// idleTicks counts consecutive periods in which the sandbox reported
	// nothing. It is what keeps a sandbox from being judged idle by a single
	// period: a sandbox reports once per period on a clock of its own, so
	// whenever the two drift a period will pass in which nothing arrived, and
	// treating that as idleness would make its share oscillate. A sandbox
	// between kernels behaves the same way.
	idleTicks int
}

// idleTicksBeforeYielding is how many consecutive periods a sandbox must report
// nothing in before its share is given to others.
const idleTicksBeforeYielding = 3

// NewServer returns a Server scheduling in periods of the given length.
func NewServer(period time.Duration) *Server {
	if period <= 0 {
		period = DefaultPeriod
	}
	return &Server{
		period:      period,
		scheds:      make(map[DeviceID]*Scheduler),
		controllers: make(map[DeviceID]*gcgroup.Controller),
		devMem:      make(map[DeviceID]uint64),
		conns:       make(map[ID]*serverConn),
		prevGrants:  make(map[DeviceID]map[ID]Grant),
		pids:        make(map[ID]int),
		devNames:    make(map[ID][]string),
	}
}

// Serve accepts sandboxes on l and schedules them until l is closed.
func (s *Server) Serve(l net.Listener) error {
	go s.tickLoop()
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		go s.handle(c)
	}
}

// handle registers one sandbox and reads its reports until it disconnects.
func (s *Server) handle(nc net.Conn) {
	conn := NewConn(nc)
	defer conn.Close()

	hello, err := conn.RecvHello()
	if err != nil || hello.ID == "" {
		return
	}
	if hello.AnnounceOnly {
		// runsc reporting where a sandbox lives on the host and which GPUs it
		// was given. It may arrive before or after the sandbox itself connects,
		// so it is recorded separately and read when the windows are computed.
		s.mu.Lock()
		if hello.PID != 0 {
			s.pids[ID(hello.ID)] = hello.PID
		}
		// Devices accumulate rather than replace. A sandbox holds the containers
		// of a pod, which are started one at a time and announced as they are,
		// so each announcement describes a part of what the sandbox holds. They
		// share one gate, so the sandbox competes for all of it.
		for _, dev := range hello.Devices {
			if !slices.Contains(s.devNames[ID(hello.ID)], dev) {
				s.devNames[ID(hello.ID)] = append(s.devNames[ID(hello.ID)], dev)
			}
		}
		s.mu.Unlock()
		return
	}
	sc := &serverConn{
		id:            ID(hello.ID),
		conn:          conn,
		weight:        hello.Weight,
		maxFraction:   hello.MaxFraction,
		pinnedCap:     hello.PinnedCap,
		managedCap:    hello.ManagedCap,
		managedFloor:  hello.ManagedFloor,
		tier:          hello.Tier,
		lastAllowance: make(map[DeviceID]time.Duration),
		pid:           hello.PID,
	}

	s.mu.Lock()
	// A sandbox reconnecting under an ID already present replaces it, rather
	// than being refused and left unscheduled.
	if old, ok := s.conns[sc.id]; ok {
		s.deregisterLocked(old)
	}
	s.conns[sc.id] = sc
	s.registerLocked(sc, s.devicesForLocked(sc.id))
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		// Only forget this connection if it has not already been replaced.
		if s.conns[sc.id] == sc {
			delete(s.conns, sc.id)
			s.deregisterLocked(sc)
			// s.pids and s.devNames are deliberately NOT deleted here. They come
			// from a separate, one-shot announcement (announceToGPUScheduler in
			// runsc) that is never re-sent, so deleting them when this connection
			// drops would lose a sandbox's pid for good if it ever reconnected --
			// which left it known by weight but never enforced on the runlist,
			// the one pid the driver records its channels under missing from the
			// enforce set. They are stable properties of the sandbox; a stale
			// entry (a pid with no live connection) is harmless, since the
			// enforcement loop reads s.pids only for sandboxes in s.conns, and a
			// restarted sandbox re-announces and overwrites it.
		}
		s.mu.Unlock()
	}()

	for {
		r, err := conn.RecvReport()
		if err != nil {
			return
		}
		sc.submissions.Add(r.Submissions)
		sc.mPinned.Store(r.Pinned)
		sc.mManagedResident.Store(r.ManagedResident)
		sc.mManagedSwapped.Store(r.ManagedSwapped)
		sc.mDemand.Store(r.Demand)
	}
}

// devicesForLocked returns the devices a sandbox is using, which is AnyDevice
// until runsc has said otherwise.
//
// Preconditions: s.mu must be locked.
func (s *Server) devicesForLocked(id ID) []DeviceID {
	names, ok := s.devNames[id]
	if !ok {
		return []DeviceID{AnyDevice}
	}
	if slices.Contains(names, AllDevices) {
		return s.table.All()
	}
	return s.table.Resolve(names)
}

// registerLocked adds a sandbox to each of the given devices' schedulers.
//
// Preconditions: s.mu must be locked.
func (s *Server) registerLocked(sc *serverConn, devices []DeviceID) {
	sc.devices = devices
	for _, d := range devices {
		sched, ok := s.scheds[d]
		if !ok {
			sched = New(s.period)
			s.scheds[d] = sched
		}
		sched.Add(sc.id, sc.weight, sc.maxFraction)
		if mem := s.devMem[d]; mem > 0 && sc.hasMemContract() {
			ctrl, ok := s.controllers[d]
			if !ok {
				ctrl = gcgroup.New(mem)
				// Reserve per-container device headroom so pressure fires on honest
				// reports (contexts consume device memory the sandbox does not report).
				ctrl.SetDeviceHeadroomPerContainer(s.deviceHeadroomPerContainer)
				s.controllers[d] = ctrl
			}
			if err := ctrl.Admit(&gcgroup.Group{
				ID:           string(sc.id),
				PinnedCap:    sc.pinnedCap,
				ManagedCap:   sc.managedCap,
				ManagedFloor: sc.managedFloor,
				Tier:         memsched.Tier(sc.tier),
				Weight:       sc.weight,
			}); err != nil {
				log.Warningf("gpusched: sandbox %q not memory-admitted on GPU %v: %v", sc.id, d, err)
			}
		}
		if _, ok := sc.lastAllowance[d]; !ok {
			// A device just joined counts as fully used until measured, so that
			// the sandbox is not taken for idle before it has reported once.
			sc.lastAllowance[d] = s.period
		}
	}
	// Which sandboxes ended up on which GPU is the first thing to check when a
	// division looks wrong, and nothing else reports it.
	log.Infof("Sandbox %q is competing for GPU %v", sc.id, devices)
}

// deregisterLocked removes a sandbox from every device it was registered with,
// dropping any device left with nobody on it.
//
// Preconditions: s.mu must be locked.
func (s *Server) deregisterLocked(sc *serverConn) {
	for _, d := range sc.devices {
		sched, ok := s.scheds[d]
		if !ok {
			continue
		}
		sched.Remove(sc.id)
		if ctrl, ok := s.controllers[d]; ok {
			ctrl.Remove(string(sc.id))
			if len(ctrl.Groups()) == 0 {
				delete(s.controllers, d)
			}
		}
		if sched.Len() == 0 {
			delete(s.scheds, d)
			delete(s.prevGrants, d)
		}
		delete(sc.lastAllowance, d)
	}
	sc.devices = nil
}

// reconcileLocked moves sandboxes onto the devices runsc has since said they
// are using.
//
// A sandbox is registered when it connects, which may be before runsc has
// announced anything about it, so its first periods are spent on AnyDevice.
// Rehoming it here costs it at most one period on the wrong device rather than
// requiring the two announcements to arrive in a particular order.
//
// Preconditions: s.mu must be locked.
func (s *Server) reconcileLocked() {
	for id, sc := range s.conns {
		want := s.devicesForLocked(id)
		if slices.Equal(want, sc.devices) {
			continue
		}
		s.deregisterLocked(sc)
		s.registerLocked(sc, want)
	}
}

// tickLoop schedules one period at a time.
func (s *Server) tickLoop() {
	t := time.NewTicker(s.period)
	defer t.Stop()
	for range t.C {
		s.Tick()
	}
}

// enforceClientsLocked adds sc to the runlist clients of each GPU it is on.
//
// Each GPU is divided on its own, as the windows above are: a sandbox is a
// client of each GPU it holds, with its activity and channel-group count on
// that GPU. When GPUs cannot be told apart -- the device table is missing, the
// sandbox's devices are unknown, or the driver reports only per pid -- it is
// a client of AllGPUs with its whole-sandbox state instead, and the commands
// then act on all of its GPUs together, as they always did.
//
// Preconditions: s.mu must be locked.
func (s *Server) enforceClientsLocked(enforce map[string][]EnforceClient, sc *serverConn, pid int, idle bool, tsgs int, byGPU map[string]map[int]TenantState) {
	whole := EnforceClient{PID: pid, Weight: sc.weight, Idle: idle, TSGs: tsgs}
	if byGPU == nil || s.table == nil {
		enforce[AllGPUs] = append(enforce[AllGPUs], whole)
		return
	}
	var gpus []string
	for _, d := range sc.devices {
		bus := s.table.BusID(d)
		if bus == AllGPUs {
			enforce[AllGPUs] = append(enforce[AllGPUs], whole)
			return
		}
		gpus = append(gpus, bus)
	}
	if sc.gpuIdleTicks == nil {
		sc.gpuIdleTicks = make(map[DeviceID]int)
	}
	for i, d := range sc.devices {
		st, reported := byGPU[gpus[i]][pid]
		// A GPU the sandbox has no channel groups on yet reads as idle there;
		// it joins that GPU's division once it starts using it. Hysteresis
		// as for the whole sandbox, so a cuBLAS tenant that drains its GPFIFO
		// between kernels is not taken for idle on one sample.
		if reported && st.Active {
			sc.gpuIdleTicks[d] = 0
		} else {
			sc.gpuIdleTicks[d]++
		}
		enforce[gpus[i]] = append(enforce[gpus[i]], EnforceClient{
			PID:    pid,
			Weight: sc.weight,
			Idle:   sc.gpuIdleTicks[d] >= idleTicksBeforeYielding,
			TSGs:   st.TSGs,
		})
	}
}

// Tick computes and distributes the windows for one period.
//
// It is exported so that the scheduling can be driven directly in tests rather
// than by waiting on a clock.
func (s *Server) Tick() {
	// Read the driver's activity snapshot before taking the lock; it is the
	// trusted, doorbell-aware idle signal, used in place of the fault count and
	// nvidia-smi below when present.
	var driverActive map[int]bool
	var driverTSGs map[int]int
	// driverByGPU is the same snapshot per GPU, keyed by bus ID, from a driver
	// that reports it; nil otherwise, and every GPU is then enforced as one.
	var driverByGPU map[string]map[int]TenantState
	if s.activity != nil {
		var a map[int]TenantState
		var err error
		if dp, ok := s.activity.(DeviceActivityPoller); ok {
			a, driverByGPU, err = dp.PollActiveByGPU()
		} else {
			a, err = s.activity.PollActive()
		}
		if err == nil {
			driverActive = make(map[int]bool, len(a))
			driverTSGs = make(map[int]int, len(a))
			for pid, st := range a {
				driverActive[pid] = st.Active
				driverTSGs[pid] = st.TSGs
			}
		} else {
			driverByGPU = nil
		}
		if len(driverByGPU) == 0 {
			driverByGPU = nil
		}
	}

	s.mu.Lock()
	s.reconcileLocked()

	var measured Usage
	if s.sampler != nil {
		measured = s.sampler.Sample()
	}

	// Take what each sandbox did with its last window. A sandbox that submitted
	// nothing is idle, and its share goes to one that will use it. Submissions
	// are counted per sandbox rather than per device, because the sandbox has
	// one gate covering all of them.
	//
	// The submission count comes from the compute gate's fault path, which only
	// fires when the sandbox writes a revoked command-buffer mapping. That
	// misses a whole class of workload: cuBLAS (and anything replaying a
	// persistent GPFIFO) submits by ringing a doorbell, rewriting no
	// Sentry-revocable mapping, so it faults a handful of times a second while
	// keeping the GPU fully busy. Such a sandbox reported ~zero submissions and
	// was taken for idle, handed the whole period, and never gated at all --
	// weight ignored, neighbours starved. So a direct GPU-utilization reading,
	// when available, is trusted as evidence of activity alongside the fault
	// count: a sandbox the driver says is using the GPU is not idle whatever its
	// fault count. (The reading is used only to tell active from idle here, not
	// to charge overruns; that path is left to the window below, because
	// charging measured use back as debt diverges -- see the device loop.)
	idle := make(map[ID]bool, len(s.conns))
	for id, sc := range s.conns {
		active := sc.submissions.Swap(0) > 0
		pid := sc.pid
		if p, ok := s.pids[id]; ok {
			pid = p
		}
		// The driver's GP_PUT signal sees doorbell submission that the fault
		// count misses and cannot be forged; OR it in, so a sandbox is active if
		// either says so. Fall back to nvidia-smi only when the driver signal is
		// absent.
		if driverActive != nil {
			if a, ok := driverActive[pid]; ok && a {
				active = true
			}
		} else if !active && measured != nil {
			for _, d := range sc.devices {
				if u, ok := measured.Of(d, pid); ok && u > 0 {
					active = true
					break
				}
			}
		}
		if active {
			sc.idleTicks = 0
		} else {
			sc.idleTicks++
		}
		idle[id] = sc.idleTicks >= idleTicksBeforeYielding
	}

	grants := make(map[DeviceID]map[ID]Grant, len(s.scheds))
	for d, sched := range s.scheds {
		for id, sc := range s.conns {
			if !slices.Contains(sc.devices, d) {
				continue
			}
			if idle[id] {
				sched.Observe(id, 0)
				continue
			}
			// It is using the GPU; credit it with the window it was given.
			//
			// Crediting it instead with the driver-measured utilization -- to
			// charge back work still running after the window closed -- was
			// tried and is what --measure-usage did. On an ordinary workload it
			// diverges: nvidia-smi pmon samples once a second and attributes
			// most of a contended device to whichever sandbox happens to be
			// running when it samples, so that sandbox is charged a large
			// overrun, throttled by the resulting debt, and thereby made to run
			// even less -- two equal pods split 31/618 instead of 324/324
			// (CLAUDE.md). Overruns are now bounded by preempting the sandbox's
			// channel groups at the window's close instead, which needs no
			// per-sandbox measurement. The measurement is still taken, but only
			// to distinguish active from idle above, where it cannot diverge.
			used := sc.lastAllowance[d]
			sched.Observe(id, used)
		}
		grants[d] = sched.Grants()
		if len(grants[d]) > 1 {
			// Contention is exactly when a division could go wrong, and it is
			// the one thing nothing else here reports.
			for id, g := range grants[d] {
				weight := uint64(0)
				if sc, ok := s.conns[id]; ok {
					weight = sc.weight
				}
				log.Infof("gpusched: device %v client %q weight=%d idle=%v allowance=%v phase=%v", d, id, weight, idle[id], g.Allowance, g.Phase)
			}
		}
	}

	// Memory coordination (gcgroup): feed each device's controller the memory
	// each sandbox reported, plan the joint memory+compute directives, and record
	// each sandbox's directive to carry in its assignment below. A sandbox on
	// several memory-scheduled GPUs takes the most restrictive of its directives
	// (detach if any, the largest eviction). The compute windows above are not
	// disturbed; a detached sandbox simply has its window zeroed at send time.
	memDir := make(map[ID]Assignment)
	for d, ctrl := range s.controllers {
		for id, sc := range s.conns {
			if !slices.Contains(sc.devices, d) {
				continue
			}
			ctrl.ReportMemory(string(id), sc.mPinned.Load(), sc.mManagedResident.Load(), sc.mManagedSwapped.Load())
			ctrl.ReportDemand(string(id), sc.mDemand.Load())
		}
		for _, dir := range ctrl.Plan() {
			a := memDir[ID(dir.ID)]
			if dir.EvictBytes > a.EvictBytes {
				a.EvictBytes = dir.EvictBytes
			}
			a.SwapIn = a.SwapIn || dir.SwapIn
			if dir.Compute == gcgroup.ComputeDetached {
				a.Detach = true
			}
			memDir[ID(dir.ID)] = a
		}
	}

	// Choose the one window each sandbox will be held to, and record it as what
	// its next report is judged against.
	windows := make(map[ID]Grant, len(s.conns))
	conns := make(map[ID]*serverConn, len(s.conns))
	for id, sc := range s.conns {
		for _, d := range sc.devices {
			if g, ok := grants[d][id]; ok {
				sc.lastAllowance[d] = g.Allowance
			}
		}
		if g, ok := narrowest(grants, sc); ok {
			// When the hardware runlist is doing the division, the compute gate
			// must stand down: if it revokes a sandbox's submission mappings
			// outside a window, the sandbox stops submitting, its GPFIFO drains,
			// and the driver reads it idle -- which flaps the runlist timeslice
			// and dilutes the division. Send a full-period window so the gate
			// never revokes; the runlist alone enforces the share.
			if s.enforcer != nil {
				g = Grant{Period: g.Period, Allowance: g.Period, Phase: 0}
			}
			windows[id] = g
		}
		conns[id] = sc
	}

	for d, sched := range s.scheds {
		sched.Settle(s.prevGrants[d])
	}
	s.prevGrants = grants

	// Drive the hardware runlist, if an enforcer is set. This is the part that
	// binds doorbell workloads. Each connected sandbox becomes one runlist
	// client keyed by its host pid (the process the driver sees allocate
	// channels); active sandboxes are held to a timeslice proportional to their
	// weight, and one idle past the threshold is detached so its time is
	// reclaimed. A sandbox whose pid is not yet known is skipped -- it will be
	// picked up once runsc announces it.
	enforce := make(map[string][]EnforceClient)
	if s.enforcer != nil {
		for id, sc := range s.conns {
			pid := sc.pid
			if p, ok := s.pids[id]; ok && p != 0 {
				pid = p
			}
			if pid == 0 {
				if !s.warnedNoPID[id] {
					log.Warningf("gpusched: sandbox %q connected with weight %d but no host pid known (conn pid %d, announced %d); it cannot be enforced on the runlist until runsc announces its pid", id, sc.weight, sc.pid, s.pids[id])
					if s.warnedNoPID == nil {
						s.warnedNoPID = map[ID]bool{}
					}
					s.warnedNoPID[id] = true
				}
				continue
			}
			delete(s.warnedNoPID, id)
			s.enforceClientsLocked(enforce, sc, pid, idle[id], driverTSGs[pid], driverByGPU)
		}
	}
	enforcer := s.enforcer
	s.mu.Unlock()

	if enforcer != nil {
		enforcer.applyByGPU(enforce)
	}

	// Send outside the lock: a sandbox that has stopped reading must not hold
	// up the scheduling of the others.
	for id, sc := range conns {
		g, ok := windows[id]
		if !ok {
			continue
		}
		a := AssignmentOf(g)
		if m, ok := memDir[id]; ok {
			a.EvictBytes = m.EvictBytes
			a.SwapIn = m.SwapIn
			if m.Detach {
				// Its working set is not resident: take its compute too, until
				// swap-in restores it (GVM §6.5). The gate holds it to no window.
				a.Detach = true
				a.AllowanceNS = 0
			}
		}
		if err := sc.conn.SendAssignment(a); err != nil {
			sc.conn.Close()
		}
	}
}

// narrowest returns the smallest window a sandbox was granted across the
// devices it is using.
//
// A sandbox has one gate, which stops it submitting to every GPU it holds at
// once, so it can be given only one window however many devices it is on. The
// smallest is the only safe choice: a larger one would let it exceed its share
// of whichever device granted the smallest. The cost is that a sandbox sharing
// one GPU and holding another to itself is held to the shared device's window
// on both, which leaves the unshared one idle for the remainder of each period.
func narrowest(grants map[DeviceID]map[ID]Grant, sc *serverConn) (Grant, bool) {
	var best Grant
	var found bool
	for _, d := range sc.devices {
		g, ok := grants[d][sc.id]
		if !ok {
			continue
		}
		if !found || g.Allowance < best.Allowance {
			best, found = g, true
		}
	}
	return best, found
}

// Len returns the number of connected sandboxes.
func (s *Server) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// Devices returns the number of GPUs currently being scheduled.
func (s *Server) Devices() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.scheds)
}

// pidFor returns the host pid recorded for a sandbox, or 0 if none is known.
// It exists for tests; the pid is otherwise read only under s.mu on the tick.
func (s *Server) pidFor(id ID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pids[id]
}
