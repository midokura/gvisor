// Copyright 2023 The gVisor Authors.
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
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/nvgpu"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/log"
)

func uvmIoctlInvoke[Params any, PtrParams hasStatusPtr[Params]](ui *uvmIoctlState, ioctlParams PtrParams) (uintptr, error) {
	n, _, errno := unix.RawSyscall(unix.SYS_IOCTL, uintptr(ui.fd.hostFD), uintptr(ui.cmd), uintptr(unsafe.Pointer(ioctlParams)))
	if errno != 0 {
		return n, errno
	}
	if log.IsLogging(log.Debug) {
		if status := ioctlParams.GetStatus(); status != nvgpu.NV_OK {
			ui.ctx.Debugf("nvproxy: uvm ioctl failed: status=%#x", status)
		}
	}
	return n, nil
}

// setGmemLimit originates the kernel's gmem control ioctl (UVM_SET_GMEM_LIMIT)
// on a host UVM fd: it enrolls that fd's va_space into the given group and sets
// the group's (or, with group 0, the va_space's) device-resident managed-memory
// cap. A limit of 0 is uncapped (still grouped). It returns the params the
// kernel filled in (ResidentBytes/EvictedBytes) so the caller can read current
// usage back.
//
// Unlike uvmIoctlInvoke this is nvproxy originating a call rather than forwarding
// the application's, so there is no uvmIoctlState. It is best-effort: a kernel
// without gmem support fails the ioctl, and the error is returned for the caller
// to log and ignore.
func setGmemLimit(hostFD int32, group, limit, floor uint64) (nvgpu.UVM_SET_GMEM_LIMIT_PARAMS, error) {
	params := nvgpu.UVM_SET_GMEM_LIMIT_PARAMS{Group: group, Limit: limit, Floor: floor}
	_, _, errno := unix.RawSyscall(unix.SYS_IOCTL, uintptr(hostFD), uintptr(nvgpu.UVM_SET_GMEM_LIMIT), uintptr(unsafe.Pointer(&params)))
	runtime.KeepAlive(&params)
	if errno != 0 {
		return params, errno
	}
	// The ioctl returns 0 even when the kernel declined to act -- notably when the
	// fd has no va_space yet (UVM_INITIALIZE has not run): UVM_ROUTE_CMD_STACK_INIT_
	// CHECK sets RMStatus=NV_ERR_ILLEGAL_ACTION and skips the set. Treat any non-
	// NV_OK status as failure, so the caller does not mark gmem active (and enable
	// managed overcommit) on a cap that was never actually applied.
	if params.RMStatus != nvgpu.NV_OK {
		return params, fmt.Errorf("UVM_SET_GMEM_LIMIT returned status %#x", params.RMStatus)
	}
	return params, nil
}

// BufferReadAt implements memmap.File.BufferReadAt.
func (mf *uvmFDMemmapFile) BufferReadAt(off uint64, dst []byte) (uint64, error) {
	// kernel-open/nvidia-uvm/uvm.c:uvm_fops.{read,read_iter,splice_read} ==
	// NULL, so UVM data can only be read via ioctl.
	if len(dst) == 0 {
		return 0, nil
	}
	defer runtime.KeepAlive(dst)
	params := nvgpu.UVM_TOOLS_READ_PROCESS_MEMORY_PARAMS{
		Buffer:   uint64(uintptr(unsafe.Pointer(&dst[0]))),
		Size:     uint64(len(dst)),
		TargetVA: off,
	}
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(mf.FD()), nvgpu.UVM_TOOLS_READ_PROCESS_MEMORY, uintptr(unsafe.Pointer(&params)))
	if errno != 0 {
		return 0, errno
	}
	if status := params.GetStatus(); status != nvgpu.NV_OK {
		log.Warningf("nvproxy: UVM_TOOLS_READ_PROCESS_MEMORY(targetVa=%#x, len=%d) returned status %d", off, len(dst), status)
		return params.BytesRead, linuxerr.EINVAL
	}
	if params.BytesRead != uint64(len(dst)) {
		log.Warningf("nvproxy: UVM_TOOLS_READ_PROCESS_MEMORY(targetVa=%#x, len=%d) returned %d bytes", off, len(dst), params.BytesRead)
		return params.BytesRead, linuxerr.EINVAL
	}
	return params.BytesRead, nil
}

// BufferWriteAt implements memmap.File.BufferWriteAt.
func (mf *uvmFDMemmapFile) BufferWriteAt(off uint64, src []byte) (uint64, error) {
	// kernel-open/nvidia-uvm/uvm.c:uvm_fops.{write,write_iter,splice_write} ==
	// NULL, so UVM data can only be written via ioctl.
	if len(src) == 0 {
		return 0, nil
	}
	defer runtime.KeepAlive(src)
	params := nvgpu.UVM_TOOLS_WRITE_PROCESS_MEMORY_PARAMS{
		Buffer:   uint64(uintptr(unsafe.Pointer(&src[0]))),
		Size:     uint64(len(src)),
		TargetVA: off,
	}
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(mf.FD()), nvgpu.UVM_TOOLS_WRITE_PROCESS_MEMORY, uintptr(unsafe.Pointer(&params)))
	if errno != 0 {
		return 0, errno
	}
	if status := params.GetStatus(); status != nvgpu.NV_OK {
		log.Warningf("nvproxy: UVM_TOOLS_WRITE_PROCESS_MEMORY(targetVa=%#x, len=%d) returned status %d", off, len(src), status)
		return params.BytesWritten, linuxerr.EINVAL
	}
	if params.BytesWritten != uint64(len(src)) {
		log.Warningf("nvproxy: UVM_TOOLS_WRITE_PROCESS_MEMORY(targetVa=%#x, len=%d) returned %d bytes", off, len(src), params.BytesWritten)
		return params.BytesWritten, linuxerr.EINVAL
	}
	return params.BytesWritten, nil
}
