// Copyright 2020 The gVisor Authors.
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

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/refs"
	"gvisor.dev/gvisor/pkg/sentry/devices/amdproxy/amdconf"
	"gvisor.dev/gvisor/pkg/sentry/devices/nvproxy/nvconf"
	"gvisor.dev/gvisor/runsc/flag"
)

// Reused flag names.
const (
	flagDebug                    = "debug"
	flagDebugCommand             = "debug-command"
	flagDebugToUserLog           = "debug-to-user-log"
	flagStrace                   = "strace"
	flagStraceSyscalls           = "strace-syscalls"
	flagStraceLogSize            = "strace-log-size"
	flagHostUDS                  = "host-uds"
	flagNetDisconnectOK          = "net-disconnect-ok"
	flagReproduceNFTables        = "reproduce-nftables"
	flagOCISeccomp               = "oci-seccomp"
	flagOverlay2                 = "overlay2"
	flagAllowFlagOverride        = "allow-flag-override"
	flagPauseExternalNetworking  = "pause-external-networking"
	flagAllowConnectedOnSave     = "allow-connected-on-save"
	flagQDisc                    = "qdisc"
	flagQDiscTBFRate             = "qdisc-tbf-rate"
	flagQDiscTBFBurst            = "qdisc-tbf-burst"
	flagMountCgroupV2            = "mount-cgroup-v2"
	flagNVProxyGPUComputePct     = "nvproxy-gpu-compute-percent"
	flagNVProxyGPUWeight         = "nvproxy-gpu-weight"
	flagNVProxyGPUMemLimit       = "nvproxy-gpu-memory-limit"
	flagNVProxyGPUMemLimitPerDev = "nvproxy-gpu-memory-limit-per-device"
	flagNVProxyManagedMemLimit   = "nvproxy-managed-memory-limit"
	flagNVProxyManagedMemFloor   = "nvproxy-managed-memory-floor"
	flagNVProxyMinComputePreempt = "nvproxy-min-compute-preemption"
	flagNVProxyGPUPreempt        = "nvproxy-gpu-preempt"
	flagNVProxyGPUUnschedule     = "nvproxy-gpu-unschedule"
	flagAMDProxyCUMask           = "amdproxy-cu-mask"
	flagAMDProxyGPUMemLimit      = "amdproxy-gpu-memory-limit"
	flagAMDProxyShareKFDVM       = "amdproxy-share-kfd-vm"
	flagAMDProxyGPUWeight        = "amdproxy-gpu-weight"

	maxQDiscTBFBurst     = uint64(1<<32 - 1)
	defaultQDiscTBFRate  = uint64(0)
	defaultQDiscTBFBurst = uint64(0)
	defaultRootDir       = "/var/run/runsc"
	xdgRuntimeDirEnvVar  = "XDG_RUNTIME_DIR"
)

// RegisterFlags registers flags used to populate Config.
func RegisterFlags(flagSet *flag.FlagSet) {
	// Although these flags are not part of the OCI spec, they are used by
	// Docker, and thus should not be changed.
	flagSet.String("root", "", fmt.Sprintf("root directory for storage of container state, defaults are $%s/runsc, %s.", xdgRuntimeDirEnvVar, defaultRootDir))
	flagSet.String("log", "", "file path where internal debug information is written, default is stdout.")
	flagSet.String("log-format", "text", "log format: text (default), json, or json-k8s.")
	flagSet.Bool(flagDebug, false, "enable debug logging.")
	flagSet.Bool("systemd-cgroup", false, "EXPERIMENTAL. Use systemd for cgroups.")

	// These flags are unique to runsc, and are used to configure parts of the
	// system that are not covered by the runtime spec.

	// Debugging flags.
	flagSet.String("debug-log", "", "additional location for logs. If it ends with '/', log files are created inside the directory with default names. The following variables are available: %TIMESTAMP%, %COMMAND%.")
	flagSet.String(flagDebugCommand, "", `comma-separated list of commands to be debugged if --debug-log is also set. Empty means debug all. "!" negates the expression. E.g. "create,start" or "!boot,events"`)
	flagSet.String("panic-log", "", "file path where panic reports and other Go's runtime messages are written.")
	flagSet.String("coverage-report", "", "file path where Go coverage reports are written. Reports will only be generated if runsc is built with --collect_code_coverage and --instrumentation_filter Bazel flags.")
	flagSet.Bool("log-packets", false, "enable network packet logging.")
	flagSet.String("pcap-log", "", "location of PCAP log file.")
	flagSet.String("debug-log-format", "text", "log format: text (default), json, or json-k8s.")
	flagSet.Bool(flagDebugToUserLog, false, "also emit Sentry logs to user-visible logs")
	// Only register -alsologtostderr flag if it is not already defined on this flagSet.
	if flagSet.Lookup("alsologtostderr") == nil {
		flagSet.Bool("alsologtostderr", false, "send log messages to stderr.")
	}
	flagSet.Bool(flagAllowFlagOverride, false, "allow OCI annotations (dev.gvisor.flag.<name>) to override flags for debugging.")
	flagSet.String("traceback", "system", "golang runtime's traceback level")

	// Metrics flags.
	flagSet.String("metric-server", "", "if set, export metrics on this address. This may either be 1) 'addr:port' to export metrics on a specific network interface address, 2) ':port' for exporting metrics on all interfaces, or 3) an absolute path to a Unix Domain Socket. The substring '%RUNTIME_ROOT%' will be replaced by the root directory. This flag must be specified in both `runsc metric-server` and `runsc create`, and their values must match.")
	flagSet.String("final-metrics-log", "", "if set, write all metric data to this file upon sandbox termination")
	flagSet.String("profiling-metrics", "", "comma separated list of metric names which are going to be written to the profiling-metrics-log file from within the sentry in CSV format. profiling-metrics will be snapshotted at a rate specified by profiling-metrics-rate-us. Requires profiling-metrics-log to be set. (DO NOT USE IN PRODUCTION).")
	flagSet.String("profiling-metrics-log", "", "file name to use for profiling-metrics output; use the special value '-' to write to the user-visible logs. (DO NOT USE IN PRODUCTION)")
	flagSet.Int("profiling-metrics-rate-us", 1000, "the target rate (in microseconds) at which profiling metrics will be snapshotted.")

	// Debugging flags: strace related
	flagSet.Bool(flagStrace, false, "enable strace.")
	flagSet.String(flagStraceSyscalls, "", "comma-separated list of syscalls to trace. If --strace is true and this list is empty, then all syscalls will be traced.")
	flagSet.Uint(flagStraceLogSize, 1024, "default size (in bytes) to log data argument blobs.")
	flagSet.Bool("strace-event", false, "send strace to event.")

	// Flags that control sandbox runtime behavior.
	flagSet.String("platform", "systrap", "specifies which platform to use: systrap (default), ptrace, kvm.")
	flagSet.String("platform_device_path", "", "path to a platform-specific device file (e.g. /dev/kvm for KVM platform). If unset, will use a sane platform-specific default.")
	flagSet.String("watchdog-action", "log", "sets what action the watchdog takes when triggered: log (default), panic.")
	flagSet.Int("panic-signal", -1, "register signal handling that panics. Usually set to SIGUSR2(12) to troubleshoot hangs. -1 disables it.")
	flagSet.Bool("profile", false, "prepares the sandbox to use Golang profiler. Note that enabling profiler loosens the seccomp protection added to the sandbox (DO NOT USE IN PRODUCTION).")
	flagSet.String("profile-block", "", "collects a block profile to this file path for the duration of the container execution. Requires -profile=true.")
	flagSet.String("profile-cpu", "", "collects a CPU profile to this file path for the duration of the container execution. Requires -profile=true.")
	flagSet.Duration("profile-gc-interval", 0, "forces a garbage collection cycle every this duration while another type of time-based profiling is enabled. Requires -profile=true.")
	flagSet.String("profile-heap", "", "collects a heap profile to this file path for the duration of the container execution. Requires -profile=true.")
	flagSet.String("profile-mutex", "", "collects a mutex profile to this file path for the duration of the container execution. Requires -profile=true.")
	flagSet.String("trace", "", "collects a Go runtime execution trace to this file path for the duration of the container execution.")
	flagSet.Bool("rootless", false, "it allows the sandbox to be started with a user that is not root. Sandbox and Gofer processes may run with same privileges as current user.")
	flagSet.Var(leakModePtr(refs.NoLeakChecking), "ref-leak-mode", "sets reference leak check mode: disabled (default), log-names, log-traces.")
	flagSet.Bool("cpu-num-from-quota", true, "set cpu number to cpu quota (least integer greater or equal to quota value, but not less than 2)")
	flagSet.Bool(flagOCISeccomp, false, "Enables loading OCI seccomp filters inside the sandbox.")
	flagSet.Bool("enable-core-tags", false, "enables core tagging. Requires host linux kernel >= 5.14.")
	flagSet.String("pod-init-config", "", "path to configuration file with additional steps to take during pod creation.")
	flagSet.Var(HostSettingsCheck.Ptr(), "host-settings", "how to handle non-optimal host kernel settings: check (default, advisory-only), ignore (do not check), adjust (best-effort auto-adjustment), or enforce (auto-adjustment must succeed).")
	// TODO(gvisor.dev/issue/13718): flip default to `IF_RELEASE_BUILD`.
	flagSet.Var(SidecarNever.Ptr(), "sidecar-release-enforcement-policy", "when spawned sidecar binaries must match runsc's release: NEVER, ALWAYS, or IF_RELEASE_BUILD. May be overridden by setting GVISOR_ENFORCE_RELEASE=SKIP as env var.")
	flagSet.Var(RestoreSpecValidationEnforce.Ptr(), "restore-spec-validation", "how to handle spec validation during restore.")
	flagSet.Bool("systrap-disable-syscall-patching", false, "disables syscall patching when using the Systrap platform. May be necessary to use in case the workload uses the GS register, or uses ptrace within gVisor. Has significant performance implications and is only recommended when the sandbox is known to run otherwise-incompatible workloads. Only relevant for x86.")
	flagSet.Bool("systrap-disable-fast-path", false, "unconditionally disables the Systrap fast path.")
	flagSet.Bool("allow-suid", false, "allows ID elevation when executing binaries with the SUID/SGID bits set. The OCI --no-new-privileges flag continues to prevent ID elevation even when this flag is true.")
	flagSet.Bool("kvm-use-cpu-nums", false, "on KVM use vCPU numbers as CPU numbers in the sentry. This is necessary to support features like rseq.")
	flagSet.Bool("allow-rootfs-tar-annotation", false, "allows the rootfs tar annotation to be set.")
	flagSet.Duration("control-rpc-stop-timeout", 15*time.Second, "grace period given to in-flight RPCs on the sandbox control socket when the sandbox is shutting down. Once this timeout elapses, client connections are closed, and connections still processing an RPC are closed when their current RPC finishes. Set to 0 to close idle clients immediately.")

	// Flags that control sandbox runtime behavior: MM related.
	flagSet.Bool("app-huge-pages", true, "enable use of huge pages for application memory; requires /sys/kernel/mm/transparent_hugepage/shmem_enabled = advise")

	// Flags that control sandbox runtime behavior: FS related.
	flagSet.Var(fileAccessTypePtr(FileAccessExclusive), "file-access", "specifies which filesystem validation to use for the root mount: exclusive (default), shared.")
	flagSet.Var(fileAccessTypePtr(FileAccessShared), "file-access-mounts", "specifies which filesystem validation to use for volumes other than the root mount: shared (default), exclusive.")
	flagSet.Bool("overlay", false, "DEPRECATED: use --overlay2=all:memory to achieve the same effect")
	flagSet.Var(defaultOverlay2(), flagOverlay2, "wrap mounts with overlayfs. Format is\n"+
		"* 'none' to turn overlay mode off\n"+
		"* {mount}:{medium}[,size={size}], where\n"+
		"    'mount' can be 'root' or 'all'\n"+
		"    'medium' can be 'memory', 'self' or 'dir=/abs/dir/path' in which filestore will be created\n"+
		"    'size' optional parameter overrides default overlay upper layer size\n")
	flagSet.Var(hostUDSPtr(HostUDSNone), flagHostUDS, "controls permission to access host Unix-domain sockets. Values: none|open|create|all, default: none")
	flagSet.Var(hostFifoPtr(HostFifoNone), "host-fifo", "controls permission to access host FIFOs (or named pipes). Values: none|open, default: none")
	flagSet.Bool("gvisor-marker-file", false, "enable the presence of the /proc/gvisor/kernel_is_gvisor file that can be used by applications to detect that gVisor is in use")
	flagSet.String("override-procs", "", "comma-separated list of proc files to override with stubs (e.g. kallsyms)")

	flagSet.Bool("ignore-cgroups", false, "don't configure cgroups.")
	flagSet.Bool(flagMountCgroupV2, false, "EXPERIMENTAL. Mount cgroup v2 instead of cgroup v1 inside the sandbox. cgroup v2 support in gVisor is experimental and incomplete. Do not use for production workloads.")
	flagSet.Int("fdlimit", -1, "Specifies a limit on the number of host file descriptors that can be open. Applies separately to the sentry and gofer. Note: each file in the sandbox holds more than one host FD open.")
	flagSet.Int("dcache", -1, "Set the global dentry cache size. This acts as a coarse-grained control on the number of host FDs simultaneously open by the sentry. If negative, per-mount caches are used.")
	flagSet.Bool("iouring", false, "TEST ONLY; Enables io_uring syscalls in the sentry. Support is experimental and very limited.")
	flagSet.Bool("directfs", true, "directly access the container filesystems from the sentry. Sentry runs with higher privileges.")
	flagSet.Bool("TESTONLY-nftables", false, "TEST ONLY; Enables nftables support in the sentry.")

	// Flags that control sandbox runtime behavior: network related.
	flagSet.Var(networkTypePtr(NetworkSandbox), "network", "specifies which network to use: sandbox (default), host, none. Using network inside the sandbox is more secure because it's isolated from the host network.")
	flagSet.Var(goferNetworkNamespacePtr(GoferNetworkNamespaceNull), "gofer-network-namespace", "network namespace for gofers: null (default; an empty namespace shared by all gofers using the same --root), new (a new empty namespace per gofer), host (the current namespace), or an absolute path to an existing namespace.")
	flagSet.Bool("net-raw", false, "enable raw sockets. When false, raw sockets are disabled by removing CAP_NET_RAW from containers (`runsc exec` will still be able to utilize raw sockets). Raw sockets allow malicious containers to craft packets and potentially attack the network.")
	flagSet.Bool("allow-packet-socket-write", false, "allow writes on AF_PACKET sockets. When false, writes on AF_PACKET sockets will fail. When turned on, untrusted workloads may potentially attack the network because of the ability to craft arbitrary packets.")
	flagSet.Bool("allow-live-tcp-migration", true, "allow TCP connection state to be migrated. If false, connected TCP endpoints will be terminated during save/restore.")
	flagSet.Bool("gso", true, "enable host segmentation offload if it is supported by a network device.")
	flagSet.Bool("software-gso", true, "enable gVisor segmentation offload when host offload can't be enabled.")
	flagSet.Bool("gvisor-gro", false, "enable gVisor generic receive offload")
	flagSet.Bool("tx-checksum-offload", false, "enable TX checksum offload.")
	flagSet.Bool("rx-checksum-offload", true, "enable RX checksum offload.")
	flagSet.Var(queueingDisciplinePtr(QDiscFIFO), flagQDisc, "specifies which queueing discipline to apply by default to the non loopback nics used by the sandbox.")
	flagSet.Uint64(flagQDiscTBFRate, defaultQDiscTBFRate, "egress rate limit in bytes/sec when --qdisc=tbf.")
	flagSet.Uint64(flagQDiscTBFBurst, defaultQDiscTBFBurst, "bucket depth in bytes when --qdisc=tbf.")
	flagSet.Int("num-network-channels", 1, "number of underlying channels(FDs) to use for network link endpoints.")
	flagSet.Int("network-processors-per-channel", 0, "number of goroutines in each channel for processng inbound packets. If 0, the link endpoint will divide GOMAXPROCS evenly among the number of channels specified by num-network-channels.")
	flagSet.Var(&xdpConfig, "EXPERIMENTAL-xdp", `whether and how to use XDP. Can be one of: "off" (default), "ns", "redirect:<device name>", or "tunnel:<device name>"`)
	flagSet.Bool("EXPERIMENTAL-xdp-need-wakeup", true, "EXPERIMENTAL. Use XDP_USE_NEED_WAKEUP with XDP sockets.") // TODO(b/240191988): Figure out whether this helps and remove it as a flag.
	flagSet.Bool("reproduce-nat", false, "Scrape the host netns NAT table and reproduce it in the sandbox.")
	flagSet.Bool(flagReproduceNFTables, false, "Attempt to scrape and reproduce nftable rules inside the sandbox. Overrides reproduce-nat when true.")
	flagSet.Bool(flagNetDisconnectOK, true, "Indicates whether open network connections and open unix domain sockets should be disconnected upon save.")
	flagSet.Bool(flagPauseExternalNetworking, false, "Start the sandbox with external networking disabled. Only supported when using the sandbox network type. The network can be unpaused manually after the sandbox is running.")
	flagSet.Bool(flagAllowConnectedOnSave, false, "Allow network connections to stay established on save.")

	// Flags that control sandbox runtime behavior: accelerator related.
	flagSet.Bool("nvproxy", false, "LEGACY: enable support for Nvidia GPUs. GPU support gets automatically enabled if Nvidia devices are present in the OCI spec.")
	flagSet.Bool("nvproxy-docker", false, "LEGACY: Injects nvidia-container-runtime-hook as a prestart hook. Try to use nvidia-container-runtime or `docker run --gpus` instead. Or manually add nvidia-container-runtime-hook as a prestart hook and set up NVIDIA_VISIBLE_DEVICES container environment variable.")
	flagSet.String("nvproxy-driver-version", "", "NVIDIA driver ABI version to use. If empty, autodetect installed driver version. The special value 'latest' may also be used to use the latest ABI.")
	flagSet.Bool("nvproxy-allow-unsupported-driver", false, "allow nvproxy to be initialized with an unsupported driver version.")
	flagSet.String("nvproxy-gpu-scheduler-socket", "", "path of a `runsc gpu-scheduler` socket that divides the GPU between the sandboxes sharing it. When set, the sandbox's share is decided by the scheduler rather than fixed.")
	flagSet.Uint64(flagNVProxyGPUWeight, 0, "this sandbox's share of a GPU relative to others scheduled alongside it. Only meaningful with --nvproxy-gpu-scheduler-socket. 0 is treated as 1.")
	flagSet.Uint64(flagNVProxyGPUComputePct, 0, "percentage of wall-clock time during which the sandbox may submit work to the GPU. Submission is held in the Sentry outside that share, so the limit cannot be bypassed from within the sandbox. 0 means no limit.")
	flagSet.Uint64("nvproxy-max-timeslice-us", 0, "longest GPU scheduler timeslice, in microseconds, that a sandbox may request for its channel groups. A longer timeslice increases the sandbox's share of the GPU relative to others sharing it. 0 means no limit.")
	flagSet.Uint64("nvproxy-set-timeslice-us", 0, "EXPERIMENTAL, operator-only: GPU scheduler timeslice, in microseconds, that nvproxy imposes on every channel group the sandbox creates. Intended to weight a sandbox's share of a contended GPU via the runlist, but measured INERT on Blackwell (the GSP scheduler ignores per-TSG timeslice for division); may work on pre-GSP GPUs. 0 disables. Not container-overridable.")
	flagSet.Uint64("nvproxy-set-interleave-level", 0, "EXPERIMENTAL, operator-only: runlist interleave level nvproxy imposes on every channel group the sandbox creates: 1=LOW, 2=MEDIUM, 3=HIGH. A coarse priority knob distinct from the timeslice, but measured admin-gated (fails INSUFFICIENT_PERMISSIONS from the unprivileged Sentry), so inoperative here. 0 leaves it alone. Not container-overridable.")
	flagSet.String(flagNVProxyMinComputePreempt, "", "least preemptible GPU compute context-switch mode a sandbox may select: \"wfi\", \"cta\" or \"cilp\". Under wfi the GPU cannot take work away from a sandbox until that work finishes on its own, so a sandbox that selects it resists being descheduled. Empty means no limit.")
	flagSet.Bool(flagNVProxyGPUPreempt, false, "preempt the sandbox's GPU channel groups when its share of the GPU ends, evicting work that is already running. Without this, the sandbox is only stopped from submitting more work, so a long kernel submitted just before the deadline runs on into other sandboxes' time. Requires --nvproxy-gpu-compute-percent or --nvproxy-gpu-scheduler-socket.")
	flagSet.Bool(flagNVProxyGPUUnschedule, false, "DO NOT USE: take the sandbox's GPU channel groups off the runlist for the rest of each period once its share of the GPU ends. This starves any sandbox the scheduler marks idle: an idle client keeps only the 5ms MinAllowance floor, which is enough time to fault and be counted active again but not enough GPU time to finish a unit of work and report one, so it stays idle and never recovers. Measured, a weight-100 tenant produced no output at all while its weight-25 neighbour ran unimpeded. The revocation-based limit this was meant to replace works correctly; see ~/vllm-overhead/PLAN.md. Kept only because the control it issues is ground-truthed and works, should a workload ever turn out to need it.")
	flagSet.Uint64(flagNVProxyGPUMemLimit, 0, "maximum number of bytes of GPU memory that the sandbox may allocate, counting device memory and address space reserved for CUDA unified memory. 0 means no limit.")
	flagSet.Uint64(flagNVProxyGPUMemLimitPerDev, 0, "maximum number of bytes of device memory that the sandbox may allocate on any one GPU, and the size each GPU reports to it. Needed for a sandbox given a share of several GPUs, where --nvproxy-gpu-memory-limit bounds only the total. Unified memory is not attributable to a GPU and counts against --nvproxy-gpu-memory-limit only. 0 means no limit.")
	flagSet.Uint64(flagNVProxyManagedMemLimit, 0, "maximum number of bytes of managed memory (CUDA unified memory) the sandbox may reserve. Managed memory is paged to host under pressure; once eviction is enabled this may be set larger than the device share to overcommit. 0 means managed memory is bounded by --nvproxy-gpu-memory-limit alone.")
	flagSet.Uint64(flagNVProxyManagedMemFloor, 0, "bytes of managed memory kept resident for the sandbox under device-wide pressure, reported to the GPU scheduler so it is honored across sandboxes. 0 means none is protected.")
	flagSet.String("nvproxy-allowed-driver-capabilities", "utility,compute", "Comma separated list of NVIDIA driver capabilities that are allowed to be requested by the container. If 'all' is specified here, it is resolved to all driver capabilities supported in nvproxy. If 'all' is requested by the container, it is resolved to this list.")
	flagSet.Bool("amdproxy", false, "WIP: enable support for AMD GPUs. AMD GPU support gets automatically enabled if /dev/kfd is present in the OCI spec.")
	flagSet.Uint64(flagAMDProxyGPUMemLimit, 0, "maximum number of bytes of AMD GPU device memory that the sandbox may allocate at once. The limit is applied where the application's ioctls are interpreted, so sandboxed code cannot bypass it. 0 means no limit.")
	flagSet.Bool(flagAMDProxyShareKFDVM, false, "let the processes of one sandbox share a single AMD GPU address space. The driver binds one address space per process and the Sentry is the process it sees, so without this only the first process in a sandbox to initialise the GPU succeeds and the rest fail with EBUSY; multi-process runtimes such as vLLM need it. The trade is that those processes then allocate from one address space, so an allocation that would overlap another process's is refused rather than aliased. Nothing is shared between sandboxes, so this does not weaken isolation between containers.")
	flagSet.String("amdproxy-gpu-scheduler-socket", "", "path of a `runsc gpu-scheduler` socket that divides an AMD GPU between the sandboxes sharing it. When set, the sandbox's queues are suspended outside the window the scheduler grants it. Unlike the NVIDIA side, no privileged host component is in the enforcement path: the Sentry suspends its own queues. Mutually exclusive with --amdproxy-cu-mask, including a node-wide default.")
	flagSet.Uint64(flagAMDProxyGPUWeight, 0, "this sandbox's share of an AMD GPU relative to the others scheduled alongside it. Only meaningful with --amdproxy-gpu-scheduler-socket, which is what turns slicing on; 0 is treated as 1 rather than leaving the sandbox unsliced. Unlike the CU mask, which partitions the device in space and cannot hand an idle tenant's share to a busy one, this divides it in time and is work-conserving. MUTUALLY EXCLUSIVE with --amdproxy-cu-mask: the amdgpu driver refuses a debug session's CWSR workaround on a CU-masked queue, so a sandbox configured with both is refused at startup.")
	flagSet.String(flagAMDProxyCUMask, "", "hexadecimal bitmask of the GPU compute units the sandbox may run on, one bit per unit. The mask is applied to every queue the sandbox creates, and is enforced by the GPU rather than by anything the sandbox can reach. Empty means every compute unit. Masks are only a partition if they do not overlap, which whatever assigns GPUs to sandboxes is responsible for. MUTUALLY EXCLUSIVE with --amdproxy-gpu-scheduler-socket: a sandbox may be divided in space or in time, not both, and one configured with both is refused at startup.")
	flagSet.Bool("rdmaproxy", false, "WIP: enable RDMA support for containers with /dev/infiniband/uverbs* devices.")
	flagSet.Bool("tpuproxy", false, "LEGACY: enable support for TPU devices. TPU support gets automatically enabled if TPU devices are present in the OCI spec.")

	// Test flags, not to be used outside tests, ever.
	flagSet.Bool("TESTONLY-unsafe-nonroot", false, "TEST ONLY; do not ever use! This skips many security measures that isolate the host from the sandbox.")
	flagSet.String("TESTONLY-test-name-env", "", "TEST ONLY; do not ever use! Used for automated tests to improve logging.")
	flagSet.Bool("TESTONLY-afs-syscall-panic", false, "TEST ONLY; do not ever use! Used for tests exercising gVisor panic reporting.")
	flagSet.String("TESTONLY-autosave-image-path", "", "TEST ONLY; enable auto save for syscall tests and set path for state file.")
	flagSet.Bool("TESTONLY-autosave-resume", false, "TEST ONLY; enable auto save and resume for syscall tests and set path for state file.")

	RegisterDeprecatedFlags(flagSet)
}

// overrideAllowlist lists all flags that can be changed using OCI
// annotations without an administrator setting `--allow-flag-override` on the
// runtime. Flags in this list can be set by container authors and should not
// make the sandbox less secure.
var overrideAllowlist = map[string]struct {
	check func(c *Config, name string, value string) error
}{
	flagDebug:                    {},
	flagDebugCommand:             {},
	flagDebugToUserLog:           {},
	flagStrace:                   {},
	flagStraceSyscalls:           {},
	flagStraceLogSize:            {},
	flagHostUDS:                  {},
	flagNetDisconnectOK:          {},
	flagReproduceNFTables:        {},
	flagOverlay2:                 {check: checkOverlay2},
	flagOCISeccomp:               {check: checkOciSeccomp},
	flagPauseExternalNetworking:  {},
	flagAllowConnectedOnSave:     {},
	flagQDisc:                    {check: checkQDisc},
	flagQDiscTBFRate:             {check: checkQDiscTBFRate},
	flagQDiscTBFBurst:            {check: checkQDiscTBFBurst},
	flagMountCgroupV2:            {},
	flagNVProxyGPUMemLimit:       {check: checkNVProxyGPUMemoryLimit},
	flagNVProxyGPUMemLimitPerDev: {check: checkNVProxyGPUMemoryLimitPerDevice},
	flagNVProxyManagedMemLimit:   {check: checkNVProxyManagedMemoryLimit},
	flagNVProxyManagedMemFloor:   {check: checkNVProxyManagedMemoryFloor},
	flagNVProxyGPUComputePct:     {check: checkNVProxyGPUComputePercent},
	flagNVProxyGPUWeight:         {check: checkNVProxyGPUWeight},
	flagNVProxyMinComputePreempt: {check: checkNVProxyMinComputePreemption},
	flagNVProxyGPUPreempt:        {check: checkNVProxyGPUPreempt},
	flagNVProxyGPUUnschedule:     {check: checkNVProxyGPUUnschedule},
	flagAMDProxyCUMask:           {check: checkAMDProxyCUMask},
	flagAMDProxyGPUMemLimit:      {check: checkAMDProxyGPUMemoryLimit},
	flagAMDProxyGPUWeight:        {check: checkAMDProxyGPUWeight},
	// Sharing an address space grants a container nothing at anyone else's
	// expense: it neither widens the compute units nor raises the memory limit
	// it was given, and no address space crosses a sandbox boundary. What it
	// trades is the container's own protection against its processes
	// overlapping each other, which is the container's business, so a workload
	// that needs it may ask for it and no narrowing validator applies.
	flagAMDProxyShareKFDVM: {},
}

// checkNVProxyGPUPreempt ensures that a container may ask to be preempted when
// its GPU window closes, but may not annotate away preemption the runtime has
// turned on.
//
// Being preemptible is a restriction a container places on itself and costs
// nobody else anything, so enabling it is always allowed. Disabling it would
// let a workload keep running past its share, which is the behaviour the flag
// exists to prevent.
func checkNVProxyGPUPreempt(c *Config, name string, value string) error {
	want, err := strconv.ParseBool(value)
	if err != nil {
		return fmt.Errorf("invalid %s annotation %q: %w", name, value, err)
	}
	if c.NVProxyGPUPreempt && !want {
		return fmt.Errorf("%s=%q cannot disable the GPU preemption required by the runtime", name, value)
	}
	return nil
}

// checkNVProxyGPUUnschedule ensures that a container may ask to be taken off
// the runlist when its GPU window closes, but may not annotate away the
// runtime's decision to do so.
//
// Same direction and same reasoning as checkNVProxyGPUPreempt: submitting to it
// costs nobody else anything, while turning it off would let a workload run
// past its share.
func checkNVProxyGPUUnschedule(c *Config, name string, value string) error {
	want, err := strconv.ParseBool(value)
	if err != nil {
		return fmt.Errorf("invalid %s annotation %q: %w", name, value, err)
	}
	if c.NVProxyGPUUnschedule && !want {
		return fmt.Errorf("%s=%q cannot disable the GPU unscheduling required by the runtime", name, value)
	}
	return nil
}

// checkNVProxyMinComputePreemption ensures that a container may make itself
// more preemptible than the runtime requires, but never less.
//
// The direction matters more here than for the other GPU limits. This one is
// not a share of anything: it decides whether the GPU can take work away from
// the sandbox at all. A sandbox permitted to lower it back to WFI could
// annotate away the very property that lets the host reclaim the device, so
// only tightening is allowed.
func checkNVProxyMinComputePreemption(c *Config, name string, value string) error {
	want, err := nvconf.ParseComputePreemption(value)
	if err != nil {
		return fmt.Errorf("invalid %s annotation: %w", name, err)
	}
	runtime, err := nvconf.ParseComputePreemption(c.NVProxyMinComputePreemption)
	if err != nil {
		return fmt.Errorf("%s configured on the runtime: %w", name, err)
	}
	if want < runtime {
		return fmt.Errorf("%s=%q is less preemptible than the %q required by the runtime; annotations may only raise it", name, value, runtime)
	}
	return nil
}

// checkNVProxyGPUWeight ensures that a container may reduce its share of a GPU
// but not increase it.
//
// A weight is relative, so raising one takes GPU time from every other
// container sharing the device. As with the other limits, the value configured
// on the runtime is the most a container may have, and a spec written by the
// workload itself may only ask for less.
func checkNVProxyGPUWeight(c *Config, name string, value string) error {
	weight, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid %s annotation %q: %w", name, value, err)
	}
	if weight == 0 {
		return fmt.Errorf("%s=%q: a weight of zero would exclude the container from scheduling", name, value)
	}
	runtime := c.NVProxyGPUWeight
	if runtime == 0 {
		// The runtime states no weight, so there is nothing to exceed.
		return nil
	}
	if weight > runtime {
		return fmt.Errorf("%s=%q exceeds the weight of %d configured on the runtime; annotations may only lower it", name, value, runtime)
	}
	return nil
}

// checkAMDProxyGPUWeight ensures that a container may reduce its share of an
// AMD GPU but not increase it, for the same reason as checkNVProxyGPUWeight:
// a weight is relative, so raising one takes GPU time from every other
// container sharing the device.
func checkAMDProxyGPUWeight(c *Config, name string, value string) error {
	weight, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid %s annotation %q: %w", name, value, err)
	}
	if weight == 0 {
		return fmt.Errorf("%s=%q: a weight of zero would exclude the container from scheduling", name, value)
	}
	runtime := c.AMDProxyGPUWeight
	if runtime == 0 {
		// The runtime states no weight, so there is nothing to exceed.
		return nil
	}
	if weight > runtime {
		return fmt.Errorf("%s=%q exceeds the weight of %d configured on the runtime; annotations may only lower it", name, value, runtime)
	}
	return nil
}

// checkAMDProxyGPUMemoryLimit ensures that a container may ask for less GPU
// memory than the runtime allows but not more, for the same reason as
// checkAMDProxyCUMask.
func checkAMDProxyGPUMemoryLimit(c *Config, name string, value string) error {
	limit, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid %s annotation %q: %w", name, value, err)
	}
	if c.AMDProxyGPUMemoryLimit == 0 {
		// The runtime imposes no limit, so any limit is a restriction.
		return nil
	}
	if limit == 0 || limit > c.AMDProxyGPUMemoryLimit {
		return fmt.Errorf("%s=%q exceeds the limit of %d bytes configured on the runtime; annotations may only lower it", name, value, c.AMDProxyGPUMemoryLimit)
	}
	return nil
}

// checkAMDProxyCUMask ensures that a container may give up compute units but
// not claim ones it was not assigned, for the same reason as
// checkNVProxyGPUComputePercent: the spec is frequently written by the
// workload being limited, so an annotation that could widen the mask would be
// no limit at all.
func checkAMDProxyCUMask(c *Config, name string, value string) error {
	mask, err := amdconf.ParseCUMask(value)
	if err != nil {
		return fmt.Errorf("invalid %s annotation %q: %w", name, value, err)
	}
	if mask.Empty() {
		return fmt.Errorf("%s=%q selects no compute units", name, value)
	}
	runtime, err := amdconf.ParseCUMask(c.AMDProxyCUMask)
	if err != nil {
		return fmt.Errorf("runtime %s=%q is invalid: %w", name, c.AMDProxyCUMask, err)
	}
	if len(runtime) == 0 {
		// The runtime imposes no limit, so any mask is a restriction.
		return nil
	}
	if !mask.IsSubsetOf(runtime) {
		return fmt.Errorf("%s=%q is not contained in the mask %v configured on the runtime; annotations may only narrow it", name, value, runtime)
	}
	return nil
}

// checkNVProxyGPUComputePercent ensures that a container may reduce its share
// of GPU compute but not increase it, for the same reason as
// checkNVProxyGPUMemoryLimit: the spec is frequently written by the workload
// being limited.
func checkNVProxyGPUComputePercent(c *Config, name string, value string) error {
	pct, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid %s annotation %q: %w", name, value, err)
	}
	if pct > 100 {
		return fmt.Errorf("%s=%q is not a percentage", name, value)
	}
	runtime := c.NVProxyGPUComputePercent
	if runtime == 0 || runtime >= 100 {
		// The runtime imposes no limit, so any percentage is a restriction.
		return nil
	}
	if pct == 0 || pct > runtime {
		return fmt.Errorf("%s=%q exceeds the limit of %d%% configured on the runtime; annotations may only lower it", name, value, runtime)
	}
	return nil
}

// checkNVProxyGPUMemoryLimit ensures that the GPU memory limit can be lowered
// but not raised. The limit configured on the runtime is a ceiling: a
// container may request a smaller share of the GPU, but must not be able to
// grant itself a larger one by annotating its own spec.
func checkNVProxyGPUMemoryLimit(c *Config, name string, value string) error {
	limit, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid %s annotation %q: %w", name, value, err)
	}
	if c.NVProxyGPUMemoryLimit == 0 {
		// The runtime imposes no limit, so any limit is a restriction.
		return nil
	}
	if limit == 0 || limit > c.NVProxyGPUMemoryLimit {
		return fmt.Errorf("%s=%q exceeds the limit of %d bytes configured on the runtime; annotations may only lower it", name, value, c.NVProxyGPUMemoryLimit)
	}
	return nil
}

// checkNVProxyGPUMemoryLimitPerDevice is checkNVProxyGPUMemoryLimit for the
// per-device limit: it can be lowered but not raised.
func checkNVProxyGPUMemoryLimitPerDevice(c *Config, name string, value string) error {
	limit, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid %s annotation %q: %w", name, value, err)
	}
	if c.NVProxyGPUMemoryLimitPerDevice == 0 {
		// The runtime imposes no limit, so any limit is a restriction.
		return nil
	}
	if limit == 0 || limit > c.NVProxyGPUMemoryLimitPerDevice {
		return fmt.Errorf("%s=%q exceeds the limit of %d bytes configured on the runtime; annotations may only lower it", name, value, c.NVProxyGPUMemoryLimitPerDevice)
	}
	return nil
}

// checkNVProxyManagedMemoryLimit is checkNVProxyGPUMemoryLimit for the managed
// (CUDA unified) memory cap: it can be lowered but not raised.
func checkNVProxyManagedMemoryLimit(c *Config, name string, value string) error {
	limit, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid %s annotation %q: %w", name, value, err)
	}
	if c.NVProxyManagedMemoryLimit == 0 {
		// The runtime imposes no managed cap, so any cap is a restriction.
		return nil
	}
	if limit == 0 || limit > c.NVProxyManagedMemoryLimit {
		return fmt.Errorf("%s=%q exceeds the limit of %d bytes configured on the runtime; annotations may only lower it", name, value, c.NVProxyManagedMemoryLimit)
	}
	return nil
}

// checkNVProxyManagedMemoryFloor ensures a container may only lower its managed
// memory floor: the protected working set the runtime granted is a ceiling on
// what it may claim, not a figure it can raise by annotating its own spec.
// Lowering to zero (asking for no protection) is allowed.
func checkNVProxyManagedMemoryFloor(c *Config, name string, value string) error {
	floor, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid %s annotation %q: %w", name, value, err)
	}
	if c.NVProxyManagedMemoryFloor == 0 {
		// The runtime protects nothing, so there is nothing to exceed.
		return nil
	}
	if floor > c.NVProxyManagedMemoryFloor {
		return fmt.Errorf("%s=%q exceeds the floor of %d bytes configured on the runtime; annotations may only lower it", name, value, c.NVProxyManagedMemoryFloor)
	}
	return nil
}

// checkOverlay2 ensures that overlay2 can only be enabled using "memory" or
// "self" mediums.
func checkOverlay2(_ *Config, name string, value string) error {
	var o Overlay2
	if err := o.Set(value); err != nil {
		return fmt.Errorf("invalid overlay2 annotation: %w", err)
	}
	switch o.medium {
	case NoOverlay, MemoryOverlay, SelfOverlay:
		return nil
	default:
		return fmt.Errorf("%q overlay medium requires flag %q to be enabled", value, flagAllowFlagOverride)
	}
}

// checkOciSeccomp ensures that seccomp can be enabled but not disabled.
func checkOciSeccomp(_ *Config, name string, value string) error {
	enable, err := strconv.ParseBool(value)
	if err != nil {
		return err
	}
	if !enable {
		return fmt.Errorf("disabling %q requires flag %q to be enabled", name, flagAllowFlagOverride)
	}
	return nil
}

// checkQDisc ensures that qdisc annotations can only select TBF, which is more
// restrictive than the default FIFO qdisc.
func checkQDisc(_ *Config, name string, value string) error {
	var q QueueingDiscipline
	if err := q.Set(value); err != nil {
		return err
	}
	if q != QDiscTBF {
		return fmt.Errorf("setting %s=%q requires flag %q to be enabled", name, value, flagAllowFlagOverride)
	}
	return nil
}

// checkQDiscTBFRate ensures an annotation can only lower (or match) the
// runtime-configured egress rate; raising it would weaken operator policy.
// A runtime-configured rate of 0 means the operator hasn't set a ceiling, so
// any pod-supplied rate is accepted.
func checkQDiscTBFRate(c *Config, name string, value string) error {
	v, err := strconv.ParseUint(value, 0, 64)
	if err != nil {
		return fmt.Errorf("invalid %s annotation %q: %w", name, value, err)
	}
	if c.TBFRate != 0 && v > c.TBFRate {
		return fmt.Errorf("%s=%d exceeds runtime-configured rate %d; raising the limit requires flag %q to be enabled",
			name, v, c.TBFRate, flagAllowFlagOverride)
	}
	return nil
}

// checkQDiscTBFBurst ensures an annotation can only lower (or match) the
// runtime-configured bucket depth. A runtime-configured burst of 0 means the
// operator hasn't set a ceiling, so any pod-supplied burst is accepted.
func checkQDiscTBFBurst(c *Config, name string, value string) error {
	v, err := strconv.ParseUint(value, 0, 64)
	if err != nil {
		return fmt.Errorf("invalid %s annotation %q: %w", name, value, err)
	}
	if c.TBFBurst != 0 && v > c.TBFBurst {
		return fmt.Errorf("%s=%d exceeds runtime-configured burst %d; raising the limit requires flag %q to be enabled",
			name, v, c.TBFBurst, flagAllowFlagOverride)
	}
	return nil
}

// isFlagExplicitlySet returns whether the given flag name is explicitly set.
// Doesn't check for flag existence; returns `false` for flags that don't exist.
func isFlagExplicitlySet(flagSet *flag.FlagSet, name string) bool {
	explicit := false

	// The FlagSet.Visit function only visits flags that are explicitly set, as opposed to VisitAll.
	flagSet.Visit(func(fl *flag.Flag) {
		explicit = explicit || fl.Name == name
	})

	return explicit
}

// NewFromFlags creates a new Config with values coming from command line flags.
func NewFromFlags(flagSet *flag.FlagSet) (*Config, error) {
	conf := &Config{explicitlySet: map[string]struct{}{}}

	obj := reflect.ValueOf(conf).Elem()
	st := obj.Type()
	for i := 0; i < st.NumField(); i++ {
		f := st.Field(i)
		name, ok := f.Tag.Lookup("flag")
		if !ok {
			// No flag set for this field.
			continue
		}
		fl := flagSet.Lookup(name)
		if fl == nil {
			panic(fmt.Sprintf("Flag %q not found", name))
		}
		x := reflect.ValueOf(flag.Get(fl.Value))
		obj.Field(i).Set(x)
		if isFlagExplicitlySet(flagSet, name) {
			conf.explicitlySet[name] = struct{}{}
		}
	}

	if len(conf.RootDir) == 0 {
		// If not set, set default root dir to something (hopefully) user-writeable.
		conf.RootDir = defaultRootDir
		// NOTE: empty values for XDG_RUNTIME_DIR should be ignored.
		if runtimeDir := os.Getenv(xdgRuntimeDirEnvVar); runtimeDir != "" {
			conf.RootDir = filepath.Join(runtimeDir, "runsc")
		}
	}

	if err := conf.Validate(); err != nil {
		return nil, err
	}
	return conf, nil
}

// ToFlags returns a slice of flags that correspond to the given Config.
func (c *Config) ToFlags() []string {
	flagSet := flag.NewFlagSet("tmp", flag.ContinueOnError)
	RegisterFlags(flagSet)

	var rv []string
	keyVals := c.keyVals(flagSet, false /*onlyIfSet*/)
	for name, val := range keyVals {
		rv = append(rv, fmt.Sprintf("--%s=%s", name, val))
	}

	// Construct a temporary set for default plumbing.
	return rv
}

func (c *Config) keyVals(flagSet *flag.FlagSet, onlyIfSet bool) map[string]string {
	keyVals := make(map[string]string)

	obj := reflect.ValueOf(c).Elem()
	st := obj.Type()
	for i := 0; i < st.NumField(); i++ {
		f := st.Field(i)
		name, ok := f.Tag.Lookup("flag")
		if !ok {
			// No flag set for this field.
			continue
		}
		val := getVal(obj.Field(i))

		fl := flagSet.Lookup(name)
		if fl == nil {
			panic(fmt.Sprintf("Flag %q not found", name))
		}
		if val == fl.DefValue || onlyIfSet {
			// If this config wasn't populated from a FlagSet, don't plumb through default flags.
			if c.explicitlySet == nil {
				continue
			}
			// If this config was populated from a FlagSet, plumb through only default flags which were
			// explicitly specified.
			if _, explicit := c.explicitlySet[name]; !explicit {
				continue
			}
		}
		keyVals[fl.Name] = val
	}
	return keyVals
}

// Override writes a new value to a flag. It does not validate the resulting
// Config, so flags that are invalid in isolation but valid together (e.g.
// qdisc=tbf and qdisc-tbf-rate) can be overridden in any order. Callers must
// call Validate once they are done overriding to ensure the Config is left in
// a consistent state.
func (c *Config) Override(flagSet *flag.FlagSet, name string, value string, force bool) error {
	obj := reflect.ValueOf(c).Elem()
	st := obj.Type()
	for i := 0; i < st.NumField(); i++ {
		f := st.Field(i)
		fieldName, ok := f.Tag.Lookup("flag")
		if !ok || fieldName != name {
			// Not a flag field, or flag name doesn't match.
			continue
		}
		fl := flagSet.Lookup(name)
		if fl == nil {
			// Flag must exist if there is a field match above.
			panic(fmt.Sprintf("Flag %q not found", name))
		}
		if !force {
			if err := c.isOverrideAllowed(name, value); err != nil {
				return fmt.Errorf("error setting flag %s=%q: %w", name, value, err)
			}
		}

		// Use flag to convert the string value to the underlying flag type, using
		// the same rules as the command-line for consistency.
		if err := fl.Value.Set(value); err != nil {
			return fmt.Errorf("error setting flag %s=%q: %w", name, value, err)
		}
		x := reflect.ValueOf(flag.Get(fl.Value))
		obj.Field(i).Set(x)
		return nil
	}
	return fmt.Errorf("flag %q not found. Cannot set it to %q", name, value)
}

func (c *Config) isOverrideAllowed(name string, value string) error {
	if c.AllowFlagOverride {
		return nil
	}
	// If the global override flag is not enabled, check if the individual flag is
	// safe to apply.
	if allow, ok := overrideAllowlist[name]; ok {
		if allow.check != nil {
			if err := allow.check(c, name, value); err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("flag override disabled, use --allow-flag-override to enable it")
}

// ApplyBundles applies the given bundles by name.
// It returns an error if a bundle doesn't exist, or if the given
// bundles have conflicting flag values.
// Config values which are already specified prior to calling ApplyBundles are overridden.
func (c *Config) ApplyBundles(flagSet *flag.FlagSet, bundleNames ...BundleName) error {
	// Populate a map from flag name to flag value to bundle name.
	flagToValueToBundleName := make(map[string]map[string]BundleName)
	for _, bundleName := range bundleNames {
		b := Bundles[bundleName]
		if b == nil {
			return fmt.Errorf("no such bundle: %q", bundleName)
		}
		for flagName, val := range b {
			valueToBundleName := flagToValueToBundleName[flagName]
			if valueToBundleName == nil {
				valueToBundleName = make(map[string]BundleName)
				flagToValueToBundleName[flagName] = valueToBundleName
			}
			valueToBundleName[val] = bundleName
		}
	}
	// Check for conflicting flag values between the bundles.
	for flagName, valueToBundleName := range flagToValueToBundleName {
		if len(valueToBundleName) == 1 {
			continue
		}
		bundleNameToValue := make(map[string]string)
		for val, bundleName := range valueToBundleName {
			bundleNameToValue[string(bundleName)] = val
		}
		var sb strings.Builder
		first := true
		for _, bundleName := range bundleNames {
			if val, ok := bundleNameToValue[string(bundleName)]; ok {
				if !first {
					sb.WriteString(", ")
				}
				fmt.Fprintf(&sb, "bundle %q sets --%s=%q", bundleName, flagName, val)
				first = false
			}
		}
		return fmt.Errorf("flag --%s is specified by multiple bundles: %s", flagName, sb.String())
	}

	// Actually apply flag values.
	for flagName, valueToBundleName := range flagToValueToBundleName {
		fl := flagSet.Lookup(flagName)
		if fl == nil {
			return fmt.Errorf("flag --%s not found", flagName)
		}
		prevValue := fl.Value.String()
		// Note: We verified earlier that valueToBundleName has length 1,
		// so this loop executes exactly once per flag.
		for val, bundleName := range valueToBundleName {
			if prevValue == val {
				continue
			}
			if isFlagExplicitlySet(flagSet, flagName) {
				log.Infof("Flag --%s has explicitly-set value %q, but bundle %s takes precedence and is overriding its value to --%s=%q.", flagName, prevValue, bundleName, flagName, val)
			} else {
				log.Infof("Overriding flag --%s=%q from applying bundle %s.", flagName, val, bundleName)
			}
			if err := c.Override(flagSet, flagName, val /* force= */, true); err != nil {
				return err
			}
		}
	}

	return c.Validate()
}

func getVal(field reflect.Value) string {
	if str, ok := field.Addr().Interface().(fmt.Stringer); ok {
		return str.String()
	}
	switch field.Kind() {
	case reflect.Bool:
		return strconv.FormatBool(field.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(field.Int(), 10)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(field.Uint(), 10)
	case reflect.String:
		return field.String()
	default:
		panic("unknown type " + field.Kind().String())
	}
}

// IsFlagSafeToOverride returns true if the given flag name is in the override
// allowlist.
// Used by `runsc features`.
func IsFlagSafeToOverride(name string) bool {
	_, ok := overrideAllowlist[name]
	return ok
}
