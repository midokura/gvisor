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

package nvproxy

import (
	"gvisor.dev/gvisor/pkg/abi/nvgpu"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sync"
)

// memKind distinguishes kinds of memory that are accounted separately.
//
// GPU device memory and host memory pinned for GPU DMA are deliberately not
// conflated: they are drawn from different pools, and charging one against the
// other's budget would produce both spurious rejections and unaccounted usage.
type memKind int

const (
	// memKindNone indicates an object that holds no accounted memory. This
	// includes objects representing purely virtual address space, which
	// commits no physical memory until it is backed.
	memKindNone memKind = iota

	// memKindVRAM is GPU device memory.
	memKindVRAM

	// memKindPinnedHost is host memory pinned for access by the GPU.
	memKindPinnedHost

	// memKindUVMVA is address space reserved on /dev/nvidia-uvm, which backs
	// CUDA unified ("managed") memory.
	//
	// Unlike the other kinds, this is a reservation rather than a measurement
	// of committed memory: UVM commits device memory lazily, in response to
	// GPU page faults serviced entirely within the host nvidia-uvm module,
	// which calls into the resource manager through in-kernel symbols rather
	// than through ioctls. The sentry therefore cannot observe the commitment
	// itself, only the address space it may consume.
	//
	// Charging the reservation is sound as a bound, because committed memory
	// can never exceed the address space reserved for it. It is not tight: a
	// workload that deliberately oversubscribes, reserving far more than it
	// backs, is charged for what it reserved.
	memKindUVMVA
)

// String implements fmt.Stringer.String.
func (k memKind) String() string {
	switch k {
	case memKindNone:
		return "none"
	case memKindVRAM:
		return "vram"
	case memKindPinnedHost:
		return "pinned-host"
	case memKindUVMVA:
		return "uvm-va"
	default:
		return "unknown"
	}
}

// countsAgainstGPULimit returns true if memory of this kind consumes the GPU
// memory budget. Host memory pinned for DMA does not: it is host memory, and
// is bounded by the sandbox's memory limit instead.
func (k memKind) countsAgainstGPULimit() bool {
	return k == memKindVRAM || k == memKindUVMVA
}

// memClassKinds records the accounting decision for every allocation class
// nvproxy supports, including those reached through NV_ESC_RM_ALLOC_MEMORY and
// NV_ESC_RM_VID_HEAP_CONTROL rather than the allocation class table.
//
// Every class must appear here, including those that hold no memory.
// TestAllocationClassesReviewed fails for any class registered in version.go
// that is absent, so that a driver version which introduces a class cannot
// leave it silently unaccounted: the failure is what forces the decision to be
// made. Implementors adding an allocation class must add it here, and must
// determine whether it commits memory rather than assuming it does not.
var memClassKinds = map[nvgpu.ClassID]memKind{
	// Device memory. Allocated by NV_ESC_RM_ALLOC, by NV_ESC_RM_ALLOC_MEMORY,
	// and by NV_ESC_RM_VID_HEAP_CONTROL, which normalizes to these classes in
	// rmVidHeapControlAllocSize().
	nvgpu.NV01_MEMORY_LOCAL_USER:       memKindVRAM,
	nvgpu.NV01_MEMORY_LOCAL_PRIVILEGED: memKindVRAM,

	// Host memory pinned for GPU DMA, not device memory, despite being reached
	// through the same allocation ioctls.
	nvgpu.NV01_MEMORY_SYSTEM:               memKindPinnedHost,
	nvgpu.NV01_MEMORY_SYSTEM_OS_DESCRIPTOR: memKindPinnedHost,

	// Virtual address space only. Physical memory is committed by the
	// allocations that back these ranges and is accounted there; charging the
	// reservation as well would double-count.
	nvgpu.NV01_MEMORY_VIRTUAL: memKindNone,
	nvgpu.NV50_MEMORY_VIRTUAL: memKindNone,

	// Reviewed but deliberately not accounted, pending validation against
	// hardware. NV_MEMORY_EXTENDED_USER (EGM) is device-adjacent memory whose
	// backing pool depends on platform configuration; the fabric classes may be
	// backed by local device memory or by memory imported from another node,
	// which determines whether this sandbox should be charged at all. A wrong
	// answer here silently over- or under-counts, so these are left alone rather
	// than guessed at.
	//
	// Resolving this needs hardware that the accounting has not been validated
	// against: an NVLink/NVSwitch fabric spanning more than one node for the
	// fabric classes, and a platform with extended GPU memory, such as
	// Grace-Hopper, for EGM. What has to be established for each class is
	// whether an allocation consumes this GPU's memory, memory belonging to
	// another node, or only a mapping of memory already charged elsewhere, and
	// which field of its allocation parameters carries the size. Until then a
	// sandbox on such a system can allocate these without being charged; see
	// the memory limit section of g3doc/user_guide/gpu.md.
	nvgpu.NV_MEMORY_EXTENDED_USER:       memKindNone,
	nvgpu.NV_MEMORY_FABRIC:              memKindNone,
	nvgpu.NV_MEMORY_MULTICAST_FABRIC:    memKindNone,
	nvgpu.NV_MEMORY_FABRIC_IMPORTED_REF: memKindNone,
	nvgpu.NV_MEMORY_EXPORT:              memKindNone,

	// Reviewed; these hold no memory charged to the sandbox. They are clients,
	// devices, channels, contexts, engine objects, events and similar. Note
	// that NV_MEMORY_MAPPER and the *_INLINE_TO_MEMORY_* classes name memory but
	// describe engines and mappings of memory allocated elsewhere.
	nvgpu.NV01_ROOT:                    memKindNone,
	nvgpu.NV01_ROOT_NON_PRIV:           memKindNone,
	nvgpu.NV01_CONTEXT_DMA:             memKindNone,
	nvgpu.NV01_ROOT_CLIENT:             memKindNone,
	nvgpu.NV04_DISPLAY_COMMON:          memKindNone,
	nvgpu.NV01_EVENT_OS_EVENT:          memKindNone,
	nvgpu.NV01_DEVICE_0:                memKindNone,
	nvgpu.NV_SEMAPHORE_SURFACE:         memKindNone,
	nvgpu.RM_USER_SHARED_DATA:          memKindNone,
	nvgpu.NV_IMEX_SESSION:              memKindNone,
	nvgpu.NV_MEMORY_MAPPER:             memKindNone,
	nvgpu.NV20_SUBDEVICE_0:             memKindNone,
	nvgpu.NV2081_BINAPI:                memKindNone,
	nvgpu.NV20_SUBDEVICE_DIAG:          memKindNone,
	nvgpu.NV50_P2P:                     memKindNone,
	nvgpu.NV50_THIRD_PARTY_P2P:         memKindNone,
	nvgpu.GT200_DEBUGGER:               memKindNone,
	nvgpu.MPS_COMPUTE:                  memKindNone,
	nvgpu.FERMI_TWOD_A:                 memKindNone,
	nvgpu.FERMI_CONTEXT_SHARE_A:        memKindNone,
	nvgpu.GF100_DISP_SW:                memKindNone,
	nvgpu.GF100_ZBC_CLEAR:              memKindNone,
	nvgpu.GF100_PROFILER:               memKindNone,
	nvgpu.GF100_SUBDEVICE_MASTER:       memKindNone,
	nvgpu.GF100_SUBDEVICE_INFOROM:      memKindNone,
	nvgpu.FERMI_VASPACE_A:              memKindNone,
	nvgpu.KEPLER_CHANNEL_GROUP_A:       memKindNone,
	nvgpu.NVENC_SW_SESSION:             memKindNone,
	nvgpu.KEPLER_INLINE_TO_MEMORY_B:    memKindNone,
	nvgpu.MAXWELL_PROFILER_DEVICE:      memKindNone,
	nvgpu.NVB8B0_VIDEO_DECODER:         memKindNone,
	nvgpu.NVB8D1_VIDEO_NVJPG:           memKindNone,
	nvgpu.NVB8FA_VIDEO_OFA:             memKindNone,
	nvgpu.VOLTA_USERMODE_A:             memKindNone,
	nvgpu.TURING_USERMODE_A:            memKindNone,
	nvgpu.TURING_CHANNEL_GPFIFO_A:      memKindNone,
	nvgpu.NVC4B0_VIDEO_DECODER:         memKindNone,
	nvgpu.NVC4B7_VIDEO_ENCODER:         memKindNone,
	nvgpu.NVC4D1_VIDEO_NVJPG:           memKindNone,
	nvgpu.AMPERE_CHANNEL_GPFIFO_A:      memKindNone,
	nvgpu.TURING_A:                     memKindNone,
	nvgpu.TURING_DMA_COPY_A:            memKindNone,
	nvgpu.TURING_COMPUTE_A:             memKindNone,
	nvgpu.HOPPER_USERMODE_A:            memKindNone,
	nvgpu.AMPERE_A:                     memKindNone,
	nvgpu.NVC6B0_VIDEO_DECODER:         memKindNone,
	nvgpu.AMPERE_DMA_COPY_A:            memKindNone,
	nvgpu.AMPERE_COMPUTE_A:             memKindNone,
	nvgpu.NVC6FA_VIDEO_OFA:             memKindNone,
	nvgpu.BLACKWELL_USERMODE_A:         memKindNone,
	nvgpu.NVC7B0_VIDEO_DECODER:         memKindNone,
	nvgpu.AMPERE_DMA_COPY_B:            memKindNone,
	nvgpu.NVC7B7_VIDEO_ENCODER:         memKindNone,
	nvgpu.AMPERE_COMPUTE_B:             memKindNone,
	nvgpu.NVC7FA_VIDEO_OFA:             memKindNone,
	nvgpu.HOPPER_CHANNEL_GPFIFO_A:      memKindNone,
	nvgpu.HOPPER_DMA_COPY_A:            memKindNone,
	nvgpu.BLACKWELL_CHANNEL_GPFIFO_A:   memKindNone,
	nvgpu.ADA_A:                        memKindNone,
	nvgpu.NVC9B0_VIDEO_DECODER:         memKindNone,
	nvgpu.BLACKWELL_DMA_COPY_A:         memKindNone,
	nvgpu.NVC9B7_VIDEO_ENCODER:         memKindNone,
	nvgpu.ADA_COMPUTE_A:                memKindNone,
	nvgpu.NVC9D1_VIDEO_NVJPG:           memKindNone,
	nvgpu.NVC9FA_VIDEO_OFA:             memKindNone,
	nvgpu.BLACKWELL_CHANNEL_GPFIFO_B:   memKindNone,
	nvgpu.BLACKWELL_DMA_COPY_B:         memKindNone,
	nvgpu.NV_CONFIDENTIAL_COMPUTE:      memKindNone,
	nvgpu.HOPPER_A:                     memKindNone,
	nvgpu.HOPPER_SEC2_WORK_LAUNCH_A:    memKindNone,
	nvgpu.HOPPER_COMPUTE_A:             memKindNone,
	nvgpu.NV_COUNTER_COLLECTION_UNIT:   memKindNone,
	nvgpu.BLACKWELL_INLINE_TO_MEMORY_A: memKindNone,
	nvgpu.BLACKWELL_A:                  memKindNone,
	nvgpu.NVCDB0_VIDEO_DECODER:         memKindNone,
	nvgpu.BLACKWELL_COMPUTE_A:          memKindNone,
	nvgpu.NVCDD1_VIDEO_NVJPG:           memKindNone,
	nvgpu.NVCDFA_VIDEO_OFA:             memKindNone,
	nvgpu.BLACKWELL_B:                  memKindNone,
	nvgpu.NVCEB7_VIDEO_ENCODER:         memKindNone,
	nvgpu.BLACKWELL_COMPUTE_B:          memKindNone,
	nvgpu.NVCFB7_VIDEO_ENCODER:         memKindNone,
	nvgpu.NVD1B7_VIDEO_ENCODER:         memKindNone,
}

// memKindOfClass returns the kind of memory held by driver objects of the
// given class. A class with no recorded decision holds nothing, which keeps a
// driver upgrade from failing allocations outright; TestAllocationClassesReviewed
// is what ensures such a class does not reach a release unreviewed.
func memKindOfClass(class nvgpu.ClassID) memKind {
	return memClassKinds[class]
}

// devKey identifies the physical GPU that device memory was allocated on, for
// the per-device limit. It is the device instance the application named when
// it allocated its NV01_DEVICE_0 (NV0080_ALLOC_PARAMETERS.DeviceID), which is
// what the driver itself places the memory by.
type devKey int64

// devUnattributed is the devKey of device memory whose GPU could not be
// determined. It is charged against every device's limit at once, so that a
// failure to attribute an allocation can only ever restrict the sandbox, never
// let it exceed its share of some GPU.
const devUnattributed devKey = -1

// memCharge records memory charged to a sandbox's account.
//
// A single underlying driver allocation may be referred to by more than one
// nvproxy object: NV_ESC_RM_DUP_OBJECT duplicates a memory handle into another
// client, and objDup() records the duplicate as a distinct object aliasing the
// same memory. A memCharge is therefore shared by all objects aliasing one
// allocation and reference-counted, so that the allocation is charged exactly
// once however many handles refer to it, and is released only when the last
// handle goes away.
//
// +stateify savable
type memCharge struct {
	// kind, size and dev are immutable.
	kind memKind
	size uint64
	dev  devKey

	// refs is the number of objects aliasing this charge. When refs reaches
	// zero the charge is released from the account.
	refs atomicbitops.Int64
}

// incRef records a new object aliasing c.
func (c *memCharge) incRef() {
	if c == nil {
		return
	}
	c.refs.Add(1)
}

// memAccount tracks memory charged to a sandbox and enforces its limit.
//
// A mutex is used rather than atomics because the GPU memory limit spans more
// than one counter: device memory and reserved unified-memory address space
// both consume the GPU's memory, so a limit check across separate atomics
// could not be made atomic with the reservation that follows it, and
// concurrent allocations could both be admitted against headroom that only one
// of them can have.
//
// mu is a leaf: no other lock is acquired while it is held.
//
// +stateify savable
type memAccount struct {
	mu sync.Mutex `state:"nosave"`

	// The following fields are protected by mu.
	vram       uint64
	pinnedHost uint64
	uvmVA      uint64

	// gpuLimit is the maximum number of bytes of GPU memory, being the sum of
	// vram and uvmVA, that may be charged to this sandbox. Zero means no
	// limit. gpuLimit is immutable after Register().
	gpuLimit uint64

	// gpuDevLimit is the maximum number of bytes of device memory that may be
	// charged to this sandbox on any one GPU. Zero means no limit. It is
	// immutable after Register().
	//
	// gpuLimit alone cannot express a multi-GPU share: a pod placed with
	// 50 GB on each of two GPUs needs 100 GB in total but must not put all
	// 100 GB on one of them, where only 50 GB was set aside for it and the
	// rest may belong to another tenant. Unified memory is not attributable
	// to a GPU when reserved, so it counts against gpuLimit only.
	gpuDevLimit uint64

	// managedLimit is the maximum bytes of managed memory (CUDA unified memory,
	// memKindUVMVA) that may be charged to this sandbox. It is a second ceiling
	// layered on gpuLimit: managed memory still counts against gpuLimit today,
	// so this only tightens the bound. Once the scheduler can drive page-out
	// (see OVERCOMMIT.md), managed memory is excluded from gpuLimit and bounded
	// by managedLimit alone, which may then be set larger than the device share
	// to overcommit. Zero means no separate managed cap. Immutable after
	// Register().
	managedLimit uint64

	// managedFloor is the bytes of managed memory kept resident for this sandbox
	// even under device-wide pressure (a best-effort protected working set). The
	// sentry reports it to the scheduler, which honors it across sandboxes when
	// choosing what to evict; it is not enforced locally. Immutable after
	// Register().
	managedFloor uint64

	// managedSwapped is managed memory this sandbox currently has paged to the
	// host, and demand is bytes it is blocked trying to allocate. Both are
	// reported to the scheduler: managedSwapped so it knows a working set is not
	// resident (and must be swapped back before compute resumes), demand so it
	// can preempt a neighbour to make room. They are updated by the eviction/
	// migration and admission-denial paths (see OVERCOMMIT.md); zero until wired.
	managedSwapped uint64
	demand         uint64

	// gmem control: the host kernel's GVM gmem interface (UVM_SET_GMEM_LIMIT).
	// gmemGroup is this sandbox's group id (set at Register); gmemCtlFD is a host
	// UVM fd to issue the control ioctl on, -1 until a UVM device is opened.
	// gmemResident/gmemSwapped are the kernel's reported device-resident and
	// cumulative-evicted managed bytes, read back each period; gmemActive is set
	// once the kernel answers, meaning it supports gmem.
	gmemGroup    uint64
	gmemCtlFD    int32
	gmemResident uint64
	gmemSwapped  uint64
	gmemActive   bool

	// gmemPeakResident is the high-water mark of gmemResident. managed-swapped
	// (bytes currently paged to host) is estimated as peak - current, since the
	// kernel's evicted counter is cumulative (never decremented) and so cannot be
	// read as "currently on host". It is reset when the sandbox frees managed VA
	// (releaseUVMVA), so a deliberate shrink (cudaFree/exit) is not counted as
	// swapped -- which would otherwise misfire SwapIn and the Preempted class.
	// Approximate: see report().
	gmemPeakResident uint64

	// managedEnforced is the managed-memory limit (bytes) currently asserted on the
	// kernel via UVM_SET_GMEM_LIMIT. It starts at managedLimit (no squeeze) and is
	// the value refreshGmem re-asserts each period. The scheduler's memory directives
	// drive it BELOW managedLimit to reclaim this sandbox's VRAM (EvictBytes -> the
	// kernel gmem evictor drains the coldest managed pages to host) and back up to
	// managedLimit to restore it (SwapIn -> pages fault back on access). managedLimit
	// stays the static ceiling reported to the scheduler; managedEnforced is what is
	// enforced. See applyMemDirective.
	managedEnforced uint64

	// devVRAM is the device memory charged on each GPU, and unattributedVRAM
	// the device memory whose GPU is unknown. Both are maintained only while
	// gpuDevLimit is set; without it every charge is unattributed.
	devVRAM          map[devKey]uint64
	unattributedVRAM uint64

	// warnedDenied records that reaching the limit has already been reported.
	warnedDenied bool
}

// noteDenialLocked records that an allocation was denied, and returns true if
// this is the first denial and should be reported.
//
// Preconditions: a.mu must be locked.
func (a *memAccount) noteDenialLocked() bool {
	if a.warnedDenied {
		return false
	}
	a.warnedDenied = true
	return true
}

// warnDenied reports that the GPU memory limit has been reached.
//
// Only the first denial is reported, at a level that is enabled by default:
// an application that retries in a loop would otherwise flood the log, but
// without any report the condition is hard to identify from outside the
// sandbox. Denying a unified memory allocation is particularly opaque, since
// the CUDA driver has no error for it and reports CUDA_ERROR_UNKNOWN; see the
// memory limit section of g3doc/user_guide/gpu.md.
func warnDenied(ctx context.Context, kind memKind, size, used, limit uint64) {
	ctx.Warningf("nvproxy: GPU memory limit reached: denied %d bytes of %s memory with %d of %d bytes in use. "+
		"Further allocations will fail until memory is released; subsequent denials are logged at debug level only.",
		size, kind, used, limit)
}

// Preconditions: a.mu must be locked.
func (a *memAccount) addLocked(kind memKind, delta uint64) uint64 {
	return a.addOnLocked(kind, delta, devUnattributed)
}

// addOnLocked is addLocked for memory on the given device. delta may be the
// two's complement of a size, to release it.
//
// Preconditions: a.mu must be locked.
func (a *memAccount) addOnLocked(kind memKind, delta uint64, dev devKey) uint64 {
	switch kind {
	case memKindVRAM:
		if dev == devUnattributed {
			a.unattributedVRAM += delta
		} else {
			if a.devVRAM == nil {
				a.devVRAM = make(map[devKey]uint64)
			}
			if v := a.devVRAM[dev] + delta; v == 0 {
				delete(a.devVRAM, dev)
			} else {
				a.devVRAM[dev] = v
			}
		}
		a.vram += delta
		return a.vram
	case memKindPinnedHost:
		a.pinnedHost += delta
		return a.pinnedHost
	case memKindUVMVA:
		a.uvmVA += delta
		return a.uvmVA
	}
	return 0
}

// admitLocked returns true if size bytes of the given kind may be charged
// without exceeding the account's limit.
//
// Preconditions: a.mu must be locked.
func (a *memAccount) admitLocked(kind memKind, size uint64) bool {
	return a.admitOnLocked(kind, size, devUnattributed)
}

// admitOnLocked is admitLocked for memory on the given device, additionally
// applying the per-device limit to device memory.
//
// Preconditions: a.mu must be locked.
func (a *memAccount) admitOnLocked(kind memKind, size uint64, dev devKey) bool {
	if !kind.countsAgainstGPULimit() {
		return true
	}
	// Managed memory (CUDA unified memory, memKindUVMVA) is admitted freely. A
	// mapping of /dev/nvidia-uvm reserves address space but commits no device
	// memory: unified memory is demand-paged, so the reservation can far exceed
	// what is ever resident. The managed cap limits device RESIDENCY, not the VA
	// reservation, and the host kernel's gmem enforces that residency cap by
	// evicting the container's own pages (Option B); see managedLimit, set on the
	// kernel via UVM_SET_GMEM_LIMIT.
	//
	// Refusing a reservation larger than the cap here was both wrong -- a
	// reservation is not residency -- and actively harmful: CUDA responds to the
	// failed mmap by retrying mmap(MAP_FIXED)+UVM_VALIDATE_VA_RANGE indefinitely,
	// livelocking (~5700/s, Sentry hot, kernel idle) instead of surfacing a clean
	// cudaErrorMemoryAllocation. So nvproxy never denies a managed VA reservation.
	// It is still tracked (reserveUVMVA charges a.uvmVA) so the gpu scheduler can
	// see it; it is simply never a basis for denial, and never counts against the
	// pinned GPU budget below. Without a gmem kernel there is no per-container
	// managed residency cap at all, which matches stock UVM behavior.
	if kind == memKindUVMVA {
		return true
	}
	// Only pinned device memory (memKindVRAM) is charged against the GPU budget:
	// it is the hard, non-pageable allocation. Written so that an
	// application-chosen size cannot overflow the comparison and be wrongly
	// admitted.
	if a.gpuLimit != 0 {
		if size > a.gpuLimit || a.vram > a.gpuLimit-size {
			return false
		}
	}
	if a.gpuDevLimit != 0 && kind == memKindVRAM {
		used := a.devUsedLocked(dev)
		if size > a.gpuDevLimit || used > a.gpuDevLimit-size {
			return false
		}
	}
	return true
}

// devUsedLocked returns the device memory to count against dev's per-device
// limit: what is charged on dev, plus everything unattributed, which might be
// on any GPU. For devUnattributed itself that is the worst case over every
// GPU, since an unattributed allocation must fit on whichever it landed on.
//
// Preconditions: a.mu must be locked.
func (a *memAccount) devUsedLocked(dev devKey) uint64 {
	if dev != devUnattributed {
		return a.devVRAM[dev] + a.unattributedVRAM
	}
	var most uint64
	for _, v := range a.devVRAM {
		most = max(most, v)
	}
	return most + a.unattributedVRAM
}

// reserve charges size bytes of the given kind against a, unless doing so
// would exceed the account's limit, and returns the resulting charge. It
// returns nil, false if the limit would be exceeded, in which case nothing is
// charged. A size of zero, or a kind that holds no accounted memory, charges
// nothing and succeeds.
//
// The charge is taken before the allocation is forwarded to the driver, so
// that concurrent allocations cannot both be admitted against the same
// headroom. If the driver then fails the allocation, the caller must return
// the charge with release().
func (a *memAccount) reserve(ctx context.Context, kind memKind, size uint64) (*memCharge, bool) {
	return a.reserveOn(ctx, kind, size, devUnattributed)
}

// reserveOn is reserve() for memory allocated on the given device.
func (a *memAccount) reserveOn(ctx context.Context, kind memKind, size uint64, dev devKey) (*memCharge, bool) {
	if size == 0 || kind == memKindNone {
		return nil, true
	}
	if kind != memKindVRAM {
		// Only device memory is placed on a particular GPU.
		dev = devUnattributed
	}
	a.mu.Lock()
	if !a.admitOnLocked(kind, size, dev) {
		used, limit := a.vram+a.uvmVA, a.gpuLimit
		first := a.noteDenialLocked()
		// Record the blocked bytes as demand so the scheduler can preempt a lower-
		// tier neighbour to make room. Reported and cleared each period; max rather
		// than sum so an app retrying the same allocation does not inflate it.
		a.demand = max(a.demand, size)
		a.mu.Unlock()
		if first {
			warnDenied(ctx, kind, size, used, limit)
		} else if ctx.IsLogging(log.Debug) {
			ctx.Debugf("nvproxy: denied %d bytes of %s memory: %d of %d bytes of GPU memory already in use", size, kind, used, limit)
		}
		return nil, false
	}
	total := a.addOnLocked(kind, size, dev)
	a.mu.Unlock()
	if ctx.IsLogging(log.Debug) {
		ctx.Debugf("nvproxy: charged %d bytes of %s memory on device %d, total %d", size, kind, dev, total)
	}
	return &memCharge{
		kind: kind,
		size: size,
		dev:  dev,
		refs: atomicbitops.FromInt64(1),
	}, true
}

// reserveForClass is reserve() for an allocation of the given class.
func (a *memAccount) reserveForClass(ctx context.Context, class nvgpu.ClassID, size uint64) (*memCharge, bool) {
	return a.reserve(ctx, memKindOfClass(class), size)
}

// reserveForClassOn is reserveOn() for an allocation of the given class.
func (a *memAccount) reserveForClassOn(ctx context.Context, class nvgpu.ClassID, size uint64, dev devKey) (*memCharge, bool) {
	return a.reserveOn(ctx, memKindOfClass(class), size, dev)
}

// perDevice returns true if device memory must be attributed to a GPU, which
// is only the case when a per-device limit is set.
func (a *memAccount) perDevice() bool {
	return a.gpuDevLimit != 0
}

// release drops a reference on c, releasing its charge from a if it was the
// last reference. release does nothing if c is nil.
func (a *memAccount) release(ctx context.Context, c *memCharge) {
	if c == nil {
		return
	}
	if remaining := c.refs.Add(-1); remaining > 0 {
		return
	} else if remaining < 0 {
		// The charge has already been released; releasing it again would
		// subtract it from the account twice, permanently understating usage.
		log.Traceback("nvproxy: memCharge released more times than referenced")
		return
	}
	a.mu.Lock()
	total := a.addOnLocked(c.kind, ^(c.size - 1), c.dev)
	a.mu.Unlock()
	if ctx.IsLogging(log.Debug) {
		ctx.Debugf("nvproxy: released %d bytes of %s memory, total %d", c.size, c.kind, total)
	}
}

// reserveUVMVA charges size bytes of newly reserved UVM address space,
// enforcing the GPU memory limit. It returns false if the limit would be
// exceeded, in which case nothing is charged.
//
// Unlike reserve(), this returns no charge: UVM reservations are tracked by
// the mapping set of the /dev/nvidia-uvm file description, which accounts for
// overlapping and duplicated mappings and reports only the ranges whose mapped
// status actually changed.
func (a *memAccount) reserveUVMVA(ctx context.Context, size uint64) bool {
	if size == 0 {
		return true
	}
	a.mu.Lock()
	if !a.admitLocked(memKindUVMVA, size) {
		used, limit := a.vram+a.uvmVA, a.gpuLimit
		first := a.noteDenialLocked()
		a.mu.Unlock()
		if first {
			warnDenied(ctx, memKindUVMVA, size, used, limit)
		} else if ctx.IsLogging(log.Debug) {
			ctx.Debugf("nvproxy: denied %d bytes of %s: %d of %d bytes of GPU memory already in use", size, memKindUVMVA, used, limit)
		}
		return false
	}
	total := a.addLocked(memKindUVMVA, size)
	a.mu.Unlock()
	if ctx.IsLogging(log.Debug) {
		ctx.Debugf("nvproxy: charged %d bytes of %s, total %d", size, memKindUVMVA, total)
	}
	return true
}

// releaseUVMVA releases size bytes of UVM address space that is no longer
// reserved.
func (a *memAccount) releaseUVMVA(ctx context.Context, size uint64) {
	if size == 0 {
		return
	}
	a.mu.Lock()
	total := a.addLocked(memKindUVMVA, ^(size - 1))
	// The working set just shrank, so drop the resident high-water mark; it rebuilds
	// to current resident on the next refresh. This keeps the freed bytes from being
	// reported as swapped (peak - current). See gmemPeakResident.
	a.gmemPeakResident = 0
	a.mu.Unlock()
	if ctx.IsLogging(log.Debug) {
		ctx.Debugf("nvproxy: released %d bytes of %s, total %d", size, memKindUVMVA, total)
	}
}

// usage returns the memory currently charged to a, in bytes, by kind.
func (a *memAccount) usage() (vram, pinnedHost, uvmVA uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.vram, a.pinnedHost, a.uvmVA
}

// managedState reports this sandbox's managed-memory accounting for the GPU
// scheduler: bytes of managed (CUDA unified) memory currently reserved, the
// local managed cap (0 = none), and the protected floor. The scheduler
// combines these across the sandboxes sharing a GPU to apply the cross-
// container eviction order; nvproxy enforces only this sandbox's own caps. See
// OVERCOMMIT.md.
func (a *memAccount) managedState() (reserved, limit, floor uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.uvmVA, a.managedLimit, a.managedFloor
}

// contract returns the sandbox's memory contract for the scheduler: its pinned
// (per-device VRAM) cap, its managed cap, and its protected managed floor. It is
// sent once, in the sandbox's Hello.
func (a *memAccount) contract() (pinnedCap, managedCap, managedFloor uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.gpuDevLimit, a.managedLimit, a.managedFloor
}

// report returns the sandbox's current memory usage for the scheduler: pinned
// (VRAM) and managed (UVM) bytes resident on the GPU, managed bytes paged to the
// host, and bytes it is blocked trying to allocate. It is sent each period.
func (a *memAccount) report() (pinned, managedResident, managedSwapped, demand uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// When the kernel supports gmem, gmemResident is actual device-resident managed
	// memory (vs. uvmVA, only the reserved upper bound). Managed-swapped is estimated
	// as peak resident minus current: the kernel's cumulative evicted counter cannot
	// report "currently on host", and gmemPeakResident is reset on frees so a shrink
	// is not miscounted as swapped. Otherwise fall back to the VA reservation with
	// nothing swapped.
	// demand is report-and-clear: it reflects allocations blocked since the last
	// report, so it does not latch once pressure resolves.
	demand := a.demand
	a.demand = 0
	if a.gmemActive {
		var swapped uint64
		if a.gmemPeakResident > a.gmemResident {
			swapped = a.gmemPeakResident - a.gmemResident
		}
		return a.vram, a.gmemResident, swapped, demand
	}
	return a.vram, a.uvmVA, a.managedSwapped, demand
}

// setGmemCtlFD records a host UVM fd to issue the gmem control ioctl on, if none
// is recorded yet. Called when the sandbox opens a UVM device.
func (a *memAccount) setGmemCtlFD(fd int32) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.gmemCtlFD < 0 {
		a.gmemCtlFD = fd
	}
}

// clearGmemCtlFD forgets the control fd when it is the one being closed, so a
// closed descriptor is not reused for the control ioctl.
func (a *memAccount) clearGmemCtlFD(fd int32) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.gmemCtlFD == fd {
		a.gmemCtlFD = -1
		a.gmemActive = false
	}
}

// refreshGmem re-asserts the sandbox's currently-enforced managed limit on the
// kernel (managedEnforced, which the scheduler's directives move -- see
// applyMemDirective) and reads back its device-resident and evicted bytes, which
// report() then surfaces to the scheduler. No-op without a control fd, and
// best-effort: a kernel without gmem support never sets gmemActive. The ioctl is
// issued without the lock held, since it is a blocking host call.
func (a *memAccount) refreshGmem() {
	a.mu.Lock()
	fd, group, limit, floor := a.gmemCtlFD, a.gmemGroup, a.managedEnforced, a.managedFloor
	a.mu.Unlock()
	if fd < 0 {
		return
	}
	params, err := setGmemLimit(fd, group, limit, floor)
	if err != nil {
		return
	}
	a.markGmemActive(params.ResidentBytes, params.EvictedBytes)
}

// markGmemActive records that the kernel answered the gmem control ioctl -- so
// it supports gmem, which turns on managed overcommit in admitOnLocked -- and
// stores the device-resident and evicted bytes it reported.
func (a *memAccount) markGmemActive(resident, swapped uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.gmemActive = true
	a.gmemResident = resident
	a.gmemSwapped = swapped
	if resident > a.gmemPeakResident {
		a.gmemPeakResident = resident
	}
}

// enforced returns the managed limit currently being enforced on the kernel and the
// protected floor. Callers that assert the limit on a specific fd -- a newly
// UVM_INITIALIZEd va_space enrolling into the group -- use this so the fd picks up
// the scheduler's current squeeze, not the static cap.
func (a *memAccount) enforced() (limit, floor uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.managedEnforced, a.managedFloor
}

// gmemMinSqueezeBytes is the smallest nonzero managed limit a squeeze may assert.
// The kernel reads a limit of 0 as UNCAPPED (uvm_gmem_over_budget: limit > 0 &&
// resident > limit), so a squeeze must never resolve to 0 -- that would unbound the
// very tenant being evicted. One root chunk (the eviction granularity) is enough to
// mean "evict everything evictable".
const gmemMinSqueezeBytes = 2 << 20 // 2 MiB, one UVM root chunk

// applyMemDirective enacts the scheduler's per-period memory directive by moving
// managedEnforced, the managed limit asserted on the kernel. A squeeze (EvictBytes)
// drives the limit below the sandbox's current resident so the kernel's gmem evictor
// drains that many of its coldest managed pages to host (reclaiming VRAM for other
// tenants); SwapIn restores the full static cap so pages fault back on access. The
// squeeze is STICKY -- it persists across directive-free periods until an explicit
// SwapIn -- which avoids flapping the limit (the caller only invokes this on a
// non-empty directive, so an evict-free/swap-in-free period leaves managedEnforced as
// is). A Detach that carries no EvictBytes likewise leaves it unchanged: a detached
// tenant must not have its budget restored. EvictBytes takes precedence over a SwapIn
// in the same directive, so a tenant being evicted this period stays out.
//
// Two invariants a squeeze must hold: it never asserts 0 (the kernel reads 0 as
// uncapped, which would free the tenant we are evicting), and it never drops below the
// protected floor. So an evict-everything/preemption directive drains down to the
// floor, or one root chunk if there is no floor -- never to an unbounded tenant. Only
// managedEnforced changes; the caller re-asserts it via refreshGmem, and managedLimit
// (reported to the scheduler) is untouched.
func (a *memAccount) applyMemDirective(evictBytes uint64, swapIn, detach bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ceiling, floor, resident := a.managedLimit, a.managedFloor, a.gmemResident
	switch {
	case evictBytes > 0:
		var target uint64
		if evictBytes >= resident {
			target = floor // evict the whole working set
		} else {
			target = resident - evictBytes
		}
		if target < floor {
			target = floor // never evict below the protected floor
		}
		if target < gmemMinSqueezeBytes {
			target = gmemMinSqueezeBytes // never 0 (== uncapped); keep a minimal cap
		}
		if ceiling != 0 && target > ceiling {
			target = ceiling
		}
		a.managedEnforced = target
	case swapIn:
		// Explicit restore to the full budget; ceiling == 0 (uncapped) is fine here.
		a.managedEnforced = ceiling
	default:
		// Detach-only, or an otherwise no-op directive: leave the squeeze in place.
	}
}

// fbInfoUnitBytes is the unit, in bytes, of the memory sizes reported by
// NV2080_CTRL_CMD_FB_GET_INFO_V2.
const fbInfoUnitBytes = 1024

// virtualFB returns the framebuffer total and free sizes to report to the
// application, given the values reported by the driver. All values are in
// bytes.
//
// Without this, an application sees the whole device: it sizes its allocations
// against memory it cannot have and fails in ways that look nothing like
// exceeding a quota, and it observes how much memory the device's other
// tenants are using. Frameworks that pre-allocate a fraction of "free" memory,
// as PyTorch and TensorFlow do, are the common case for the former.
//
// Free memory is reported as the smaller of the quota's remaining headroom and
// the device's actual free memory, since memory consumed by other sandboxes is
// genuinely unavailable to this one.
// virtualFBSize returns the size to report for one of the indices that
// describes how much video memory the device has, given the driver's value.
//
// The quota is a ceiling on what the sandbox may allocate, so reporting more
// than it as physically present tells the sandbox about memory it can never
// have. This is deliberately the same clamp virtualFB applies to the heap
// size, so that every size the sandbox can ask about agrees.
func (a *memAccount) virtualFBSize(real uint64) uint64 {
	a.mu.Lock()
	limit, devLimit := a.gpuLimit, a.gpuDevLimit
	a.mu.Unlock()
	if limit != 0 {
		real = min(real, limit)
	}
	if devLimit != 0 {
		real = min(real, devLimit)
	}
	return real
}

func (a *memAccount) virtualFB(realTotal, realFree uint64) (total, free uint64) {
	return a.virtualFBOn(realTotal, realFree, devUnattributed)
}

// virtualFBOn is virtualFB for the given device. With a per-device limit, a
// GPU reports that limit as its size and its own remaining share as free,
// rather than the whole sandbox's: otherwise each of a pod's GPUs claims the
// headroom of all of them, and an allocation sized by it fails.
func (a *memAccount) virtualFBOn(realTotal, realFree uint64, dev devKey) (total, free uint64) {
	a.mu.Lock()
	limit, devLimit := a.gpuLimit, a.gpuDevLimit
	used := a.vram + a.uvmVA
	devUsed := a.devUsedLocked(dev)
	a.mu.Unlock()
	total, free = realTotal, realFree
	if limit != 0 {
		total = min(total, limit)
		var headroom uint64
		if used < limit {
			headroom = limit - used
		}
		free = min(free, headroom)
	}
	if devLimit != 0 {
		total = min(total, devLimit)
		var headroom uint64
		if devUsed < devLimit {
			headroom = devLimit - devUsed
		}
		free = min(free, headroom)
	}
	return total, free
}
