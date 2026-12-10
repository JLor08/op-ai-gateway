// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package runtime

import (
	"errors"
	"fmt"
	"log/slog"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/pkgfmt"
	"path"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// agentOwnEnvPrefix marks the agent's own configuration/credential
// namespace. ${AGENT_ENV:NAME} refuses any NAME starting with this prefix --
// the agent's own environment holds OP_AGENT_TOKEN (its gateway bearer
// credential, which authenticates the certificate, CA, and runtime-config
// endpoints), so without this refusal a gateway-supplied spec could read it
// straight back out and impersonate the agent.
const agentOwnEnvPrefix = "OP_AGENT_"

// baseEnvNames is the complete set of variables the agent copies from its
// OWN environment into a child's minimal base -- and, because the same list
// drives the spec-env reservation in ExpandPlaceholders, the complete set of
// names a spec may never set. ONE list with BOTH uses is deliberate: a name
// added to the base but not reserved hands a gateway-supplied spec a
// duplicate key, and os/exec resolves duplicates last-occurrence-wins (on
// Windows case-insensitively), so the spec's value would WIN over the
// agent's -- precisely the defect the PATH reservation exists to close.
//
// Every entry MUST be spelled in upper case: the reservation compares a
// spec key upper-cased, and these spellings are emitted verbatim into the
// child's environment. TestBaseEnvNamesAreUpperCase pins that invariant.
// Emitting the upper-cased spelling of a name Windows writes as "SystemRoot"
// or "windir" is safe for the same reason the reservation has to fold case
// at all: Windows resolves environment names through GetEnvironmentVariableW,
// which is case-INSENSITIVE, and so is the CRT's getenv there.
//
// The list is the UNION over the platforms the agent is built for, gated on
// presence -- not a runtime.GOOS switch and not a _windows.go/_unix.go
// split. Three reasons, in order of weight:
//
//  1. It stays observable. CI compiles nothing for Windows and runs no
//     Windows job (docs/architecture/11-risks-and-technical-debt.md §11.1),
//     so a GOOS-selected list would put the Windows half of this rule behind
//     a branch no test on any CI host can enter -- the same blind spot that
//     let two case-sensitivity defects ship. As a union it is exercised
//     end-to-end from a Linux or macOS test host through the injected
//     getenv seam.
//  2. It is already correct per platform, because presence does the
//     selecting. A Linux agent defines none of USERPROFILE, LOCALAPPDATA,
//     SYSTEMROOT, WINDIR, so its children receive exactly the PATH/HOME they
//     received before this list existed. A Windows agent normally defines no
//     HOME, so its children receive the Windows four instead. Where a host
//     genuinely defines both (Git-Bash/MSYS on Windows sets HOME; a Wine or
//     WSL-interop shell on Linux may export a Windows name), copying both is
//     the right answer anyway -- the value came from the agent's own
//     environment, which is the operator's, not the gateway's.
//  3. The reservation must be platform-independent regardless, on the
//     precedent already set for the AGENT_ENV guard below: one rule on every
//     platform is the only version a reader can check. Keeping the base
//     platform-independent too means there is one list, not a list and an
//     exception.
//
// Why each name is here -- the bar is "a normal process on that OS does not
// work without it", NOT "it might be handy", because every name added is a
// name an operator can no longer set through a spec:
//
//   - PATH -- where the child resolves helper binaries, and on Windows part
//     of the DLL search order. Agent-owned since the first version of this
//     function: a spec-supplied PATH would steer a permitted binary's dynamic
//     linker and undo the absolute-path allowlist.
//   - HOME -- the POSIX home indicator, from which config and cache
//     directories are derived (~/.cache/huggingface, $HOME/.ollama).
//   - USERPROFILE -- the Windows home indicator, and the one this list was
//     grown for. Windows normally sets no HOME at all, so a child launched by
//     the pre-union base got NO home indicator whatsoever and every per-user
//     path resolution failed; llama-server reported it as
//     "failed to initialize router models: Failed to determine HF cache
//     directory", because the Hugging Face cache root is ~/.cache/huggingface
//     and "~" on Windows IS %USERPROFILE% (Go's os.UserHomeDir, Python's
//     ntpath.expanduser and Node's os.homedir all read this one variable).
//   - LOCALAPPDATA -- the Windows per-user, machine-local cache/data root,
//     i.e. the platform's answer to $XDG_CACHE_HOME. This is NOT redundant
//     with USERPROFILE: llama.cpp's own fs_get_cache_directory() reads
//     LOCALAPPDATA directly on _WIN32 (LLAMA_CACHE overrides it) and fails
//     the same way when it is unset, one function over from the failure that
//     produced this fix. Ollama's Windows paths sit under it too. Passing
//     only USERPROFILE would have cured the reported symptom and left its
//     twin live.
//   - SYSTEMROOT -- do not delete this one as obviously unnecessary. Beyond
//     being where Windows resolves system DLLs, it is required for WINSOCK
//     INITIALISATION: a process whose environment block lacks SystemRoot
//     fails in WSAStartup with 10107 ("a system call that should never fail
//     has failed"), because ws2_32 reaches its provider catalog through that
//     path. Every process this package launches is a network server, so
//     omitting SystemRoot does not produce a missing-cache message -- it
//     produces a model server that cannot open a socket, reported as an
//     opaque startup crash. This is a well-known subprocess trap in other
//     runtimes (Java since JDK 1.5, CPython) for exactly the reason it bit
//     here: hand a child a hand-built environment and this is the variable
//     you forget.
//   - WINDIR -- the same directory under its legacy name, set on every
//     Windows install. Kept because tooling that reads only %WINDIR% still
//     exists and the value is a well-known constant path, so copying it adds
//     no exposure the SYSTEMROOT entry has not already accepted.
//
// Deliberately NOT here, each because a normal Windows process still works
// without it AND leaving it out keeps it available as an operator lever --
// an unreserved key is one a spec may set:
//
//   - TEMP / TMP -- GetTempPath falls back to %USERPROFILE% and then the
//     Windows directory, both of which the child can still resolve, so a
//     temp path exists either way. Leaving these out is the ACTIVE choice:
//     "put this model's scratch space on the big disk, not on C:" is a
//     legitimate per-spec need on a machine that downloads multi-gigabyte
//     weights, and reserving them would take that away.
//   - LOCALAPPDATA's roaming sibling APPDATA -- the roaming CONFIG root. No
//     model server keeps its caches there (roaming them across machines is
//     the opposite of what a weights cache wants), and the two consumers
//     checked read LOCALAPPDATA. Revisit if a real one is found; until then
//     a spec can still set it.
//   - PATHEXT -- only completes an EXTENSIONLESS command name. A spec's
//     binary is an absolute path, and os/exec resolves it in the AGENT's
//     process against the AGENT's environment, never against cmd.Env; both
//     cmd.exe and Go's LookPath fall back to a built-in
//     ".COM;.EXE;.BAT;.CMD" when it is unset.
//   - COMSPEC -- needed only by a child that shells out through the CRT's
//     system(), which falls back to finding cmd.exe on PATH, and the PATH we
//     pass contains System32.
//   - NUMBER_OF_PROCESSORS / PROCESSOR_ARCHITECTURE -- informational copies
//     of what GetSystemInfo and GetNativeSystemInfo report directly. Nothing
//     needs the environment copy to function.
//   - HOMEDRIVE / HOMEPATH -- the pre-USERPROFILE pair, consulted only as a
//     fallback when USERPROFILE is absent, which after this change it no
//     longer is. Worth naming explicitly: because HOME is reserved in ANY
//     spelling, this pair (or the tool's own variable -- HF_HOME,
//     HF_HUB_CACHE, XDG_CACHE_HOME, LLAMA_CACHE, none of them reserved) is
//     what a Windows operator has left to point a child at a different home
//     or cache. The reservation must not close the last door.
var baseEnvNames = []string{
	"PATH",
	"HOME",
	"USERPROFILE",
	"LOCALAPPDATA",
	"SYSTEMROOT",
	"WINDIR",
}

// GPUVendor names the GPU stack the agent actually found on THIS host. It is
// a hardware fact, discovered locally, never a gateway-supplied value: main.go
// derives it from collector.DetectGPUCollectors(), which probes for
// nvidia-smi, then rocm-smi, then Apple's ioreg, in that fixed order and keeps
// whichever reports Available() first. The string values are exactly
// collector.GPUCollector.Name()'s three values, so ParseGPUVendor can map one
// to the other without a second naming convention to keep in sync.
type GPUVendor string

const (
	// GPUVendorNone is a host with no GPU stack the agent recognises -- a
	// CPU-only machine, an Intel/oneAPI box, or a vendor added to the
	// collectors later but not here. Never an error: see VisibleDevicesVar.
	GPUVendorNone   GPUVendor = ""
	GPUVendorNVIDIA GPUVendor = "nvidia"
	GPUVendorAMD    GPUVendor = "amd"
	GPUVendorApple  GPUVendor = "apple"
)

// ParseGPUVendor maps a collector.GPUCollector.Name() to a GPUVendor,
// returning GPUVendorNone for any name this package does not know. Lives here
// rather than in main.go so the mapping is covered by this package's tests
// instead of by a func in package main that nothing exercises.
func ParseGPUVendor(name string) GPUVendor {
	switch GPUVendor(name) {
	case GPUVendorNVIDIA:
		return GPUVendorNVIDIA
	case GPUVendorAMD:
		return GPUVendorAMD
	case GPUVendorApple:
		return GPUVendorApple
	default:
		return GPUVendorNone
	}
}

// VisibleDevicesVar returns the environment variable that restricts a child
// to a chosen set of cards on vendor's stack, or "" when this agent has
// nothing to set. It is decided per spec, from the vendor of the spec's own
// GPUs (planDevices, #434), not once for the host; a Vulkan spec whose cards'
// Vulkan ordinals are known gets GGML_VK_VISIBLE_DEVICES instead, which this
// function does not name.
//
// NVIDIA -> CUDA_VISIBLE_DEVICES. The universal one; every CUDA runtime, and
// therefore llama.cpp/vLLM/ollama on NVIDIA, honours it.
//
// AMD -> ROCR_VISIBLE_DEVICES, and DELIBERATELY NOTHING ELSE. Do not "fix"
// this by also setting HIP_VISIBLE_DEVICES: the two are not synonyms, they are
// STACKED filters. ROCR_VISIBLE_DEVICES is read by the ROCr runtime and
// selects from the machine's real cards; HIP_VISIBLE_DEVICES is read one layer
// up by HIP and selects from WHAT ROCR ALREADY LEFT VISIBLE. Setting both to
// the same host list is the classic double-filter trap -- with
// ROCR_VISIBLE_DEVICES=2,3 the HIP layer sees two devices numbered 0,1, so a
// simultaneous HIP_VISIBLE_DEVICES=2,3 selects two devices that do not exist
// and the child comes up with NO usable GPU at all. One level, the lowest one,
// is the whole of the correct answer.
//
// Apple and GPUVendorNone -> "", and that is a SUCCESSFUL no-op, never an
// error. Apple's unified memory has no per-card visibility concept to
// constrain (there is one integrated GPU and Metal always sees it), and a host
// with no recognised stack has nothing to name. A spec that asks for device
// pinning on such a host simply gets a child with no visibility variable --
// exactly the environment it would have received before this option existed.
func VisibleDevicesVar(vendor GPUVendor) string {
	switch vendor {
	case GPUVendorNVIDIA:
		return "CUDA_VISIBLE_DEVICES"
	case GPUVendorAMD:
		return "ROCR_VISIBLE_DEVICES"
	case GPUVendorApple, GPUVendorNone:
		return ""
	default:
		return ""
	}
}

// injectsVisibleDevices is the single rule for whether the agent may put a
// visibility variable into the child's environment at all: only for a
// SetVisibleDevices spec in env mode. Which variable, if any, is the per-spec
// device plan's decision (planDevices).
func injectsVisibleDevices(spec Spec) bool {
	return spec.SetVisibleDevices && spec.VisibleDevicesMode != VisibleDevicesModeArgs
}

// visibleDevicesOwnedVars is the set of environment variables the
// SetVisibleDevices option OWNS: a spec may not hand-set any of them while the
// option is on (ExpandPlaceholders refuses the pair outright -- trap 3).
//
// It is deliberately VENDOR-INDEPENDENT, i.e. the same four names are refused
// on every host, even though only one of them would ever be SET for any given
// spec. GGML_VK_VISIBLE_DEVICES is the Vulkan backend's filter, which the agent
// sets for a Vulkan spec whose cards' Vulkan ordinals it knows (#434). Two
// reasons, and the second is the load-bearing one:
//
//  1. The portal enforces the identical rule at save time and cannot know the
//     agent's vendor (the gateway is OS- and hardware-agnostic; the config
//     document is authored before anyone knows which card is in the machine).
//     A vendor-dependent agent rule and a vendor-independent portal rule are
//     two rules that disagree -- the portal would refuse a spec the agent
//     accepts, which is the "two states that look identical and mean different
//     things" defect this option exists to remove, reintroduced in the
//     validator.
//  2. HIP_VISIBLE_DEVICES is in the set even though this agent never sets it,
//     precisely BECAUSE it double-filters what ROCR_VISIBLE_DEVICES already
//     filtered (see VisibleDevicesVar). A hand-set HIP_VISIBLE_DEVICES
//     alongside agent-managed ROCR filtering is the trap in its purest form,
//     so it must be refused rather than merged.
//
// NOT in the set, and that is also deliberate: ONEAPI_DEVICE_SELECTOR,
// GPU_DEVICE_ORDINAL and any other runtime-specific selector. This agent
// neither sets nor filters through those, so an operator combining the
// checkbox with a hand-written ONEAPI_DEVICE_SELECTOR (built from
// ${HOST_GPU_IDS}) is composing two independent things, not contradicting
// itself -- that composition is the documented escape hatch and must keep
// working.
var visibleDevicesOwnedVars = []string{
	"CUDA_VISIBLE_DEVICES",
	"ROCR_VISIBLE_DEVICES",
	"HIP_VISIBLE_DEVICES",
	vulkanVisibleDevicesVar,
}

// hostGPUIDs renders the host indices of keys -- a spec's GPU keys, ordered
// and deduplicated (specGPUKeys, planKeys) -- as a comma-separated decimal list
// ("5,2"): the value ${HOST_GPU_IDS} emits, and the value a CUDA or ROCm
// visibility variable carries. Empty string when the spec declares no GPUs.
//
// DECLARED ORDER, not sorted. The gateway persists an explicit position column
// (agent_runtime_spec_gpus.position) and reads the rows back ORDER BY position,
// so spec.GPUs arrives in the operator's chosen order; that order is honored
// here and reaches the child's visibility variable and --device list intact.
//
// HOST indices, always. These are the numbers the AGENT's own nvidia-smi /
// rocm-smi report and the numbers the gateway's per-GPU budgets and
// measurement rows are keyed by. They are NOT the numbers the child will see:
// a child launched with CUDA_VISIBLE_DEVICES=3,4 enumerates its two devices as
// 0 and 1. That renumbering is trap 2, and it is why the placeholder is named
// HOST_GPU_IDS and not GPU_IDS.
//
// Deduplicated because a duplicate index is not merely redundant: CUDA stops
// parsing the list at the first invalid or repeated entry, so
// CUDA_VISIBLE_DEVICES=1,1,2 silently yields ONE visible device, not three.
// The gateway already refuses a duplicate index at save time; a file-mode
// document is hand-written and has no such gate.
//
// The keys of one vendor never repeat an index, so this is a list of distinct
// indices; a spec whose GPUs span NVIDIA and AMD has no host-index list at all
// (specDevices.refuseSpanning).
func hostGPUIDs(keys []GPUKey) string {
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = strconv.Itoa(k.Index)
	}
	return strings.Join(parts, ",")
}

// hostGPUIDsMainLast renders gpus (already ordered and deduplicated, as
// specDevices.hostIndices returns them) as a comma-separated list with the
// FIRST declared index moved to the END: [2,0,1] -> "0,1,2". The first declared
// GPU is the operator's main card; tools that treat the last listed device as
// the main one (Strata) need it there while the rest keep their declared order.
// Empty string for an empty list. Defensive dedup (first wins) keeps it safe
// for a caller that passes a raw list.
func hostGPUIDsMainLast(gpus []int) string {
	seen := make(map[int]bool, len(gpus))
	uniq := make([]int, 0, len(gpus))
	for _, g := range gpus {
		if seen[g] {
			continue
		}
		seen[g] = true
		uniq = append(uniq, g)
	}
	if len(uniq) > 1 {
		uniq = append(uniq[1:], uniq[0])
	}
	parts := make([]string, len(uniq))
	for i, idx := range uniq {
		parts[i] = strconv.Itoa(idx)
	}
	return strings.Join(parts, ",")
}

// deviceList renders the host indices of keys (as hostGPUIDs takes them) as
// backend-prefixed llama.cpp --device names -- "CUDA3,CUDA2" for prefix
// "CUDA", "Vulkan3,Vulkan2" for "Vulkan", "MTL3,MTL2" for "MTL". It is the
// value the ${CUDA_DEVICES}/${METAL_DEVICES} placeholders emit, and
// ${VULKAN_DEVICES} where the agent did not inject GGML_VK_VISIBLE_DEVICES;
// the order and dedup are identical to hostGPUIDs, only the formatting
// differs. Empty string when the spec declares no GPUs.
//
// CAVEAT (documented, not enforced): a backend enumerates its own devices
// independently of the host's GPU index, so Vulkan2/MTL2 are not guaranteed to
// be the same physical card as host index 2; the operator verifies with
// --list-devices. CUDA with CUDA_VISIBLE_DEVICES unset matches the host order.
// The caveat does not apply where the mapping exists: a Vulkan spec whose cards'
// Vulkan ordinals the agent knows gets GGML_VK_VISIBLE_DEVICES and renders
// Vulkan0.. in declared order instead (specDevices.vulkanNames).
func deviceList(keys []GPUKey, prefix string) string {
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = prefix + strconv.Itoa(k.Index)
	}
	return strings.Join(parts, ",")
}

// LocalPolicy is the agent-operator-controlled counterweight to the
// gateway-supplied Spec. The gateway decides WHEN and HOW a process runs
// (binary, args, env, work_dir); LocalPolicy, populated from the agent's OWN
// config (env var or local file, never from the gateway), decides WHETHER it
// may run AT ALL.
type LocalPolicy struct {
	// AllowedBinaries lists the absolute paths a spec's Binary must exactly
	// match to be permitted. An entry of the form wsl://<distro>/<absolute
	// Linux path> allowlists a binary inside a WSL2 distro instead (see
	// wslentry.Scheme); only WSL specs consult those, and only native specs
	// consult the rest. EMPTY (the default, meaning the operator has
	// configured nothing) means NOTHING may start -- a deliberate hard
	// refusal, not a permissive default: a freshly provisioned agent must
	// not execute whatever the gateway happens to ask for. The one exception
	// is InstalledBinaries below (the operator's own opt-in): with it set, a
	// verified installed binary may start even on an empty list.
	AllowedBinaries []string
	// AllowedDirs lists permitted work_dir prefixes. EMPTY means any
	// work_dir is permitted (for native specs: no native entry; for a WSL
	// spec: no wsl:// entry of its distro) -- unlike AllowedBinaries, an operator who does
	// not care about work_dir containment is not forced to enumerate one.
	AllowedDirs []string
	// AllowedLogDirs lists the directories, besides a spec's own
	// ${CONFIG_DIR}, from which a spec's declared log_files may be tailed.
	// EMPTY means ONLY the spec's own ${CONFIG_DIR} (fail closed) -- unlike
	// AllowedDirs, where empty means any work_dir. Same entry syntax as
	// AllowedDirs, same operator-only provenance (local config, never the
	// gateway).
	AllowedLogDirs []string
	// AllowBinaryDirs (R3), when true, treats each allowed binary's PARENT
	// directory as an allowed dir WITHOUT the operator listing it in
	// AllowedDirs -- so a spec whose work_dir sits under any allowlisted
	// binary's own directory is permitted. It shares the exact subtree check
	// (withinDir) that AllowedDirs uses, so an auto-added binary dir and an
	// explicit AllowedDirs entry mean the same thing.
	//
	// FOOTGUN, stated because it is intended: turning this on while AllowedDirs
	// is empty flips work_dir handling from permissive (any work_dir) to
	// restrictive (only the binary subtrees, plus R2's empty case) -- exactly as
	// adding the first AllowedDirs entry does. Same operator-only provenance as
	// the two allowlists: it comes ONLY from the agent's own config.
	AllowBinaryDirs bool
	// InstalledBinaries, when non-nil, lets Permit allow a native binary that
	// is not in AllowedBinaries because this agent installed it through a
	// verified copy job: the verifier must report it installed AND every file
	// of its package unchanged (the install ledger's hashes). main
	// sets it only when the operator turned runtime_allow_installed_binaries on
	// AND install_binaries_dir is set AND the ledger opened; nil (the default)
	// leaves Permit exactly as it was before the opt-in existed -- including
	// the empty-allowlist refusal. It is never a typed-nil interface. Same
	// operator-only provenance as the allowlists (ADR-024): nothing the gateway
	// sends can set it or change what the verifier answers.
	//
	// Cost bound: Permit runs on the manager's event loop and never walks a
	// package there, let alone hashes one: it asks only
	// CheckInstalledEntrypoint (the deleting mark and one Lstat of the entry
	// point against the last off-loop result) and requires that result to
	// be at most installedVerifyFreshness old. Anything else is
	// ErrVerificationCold: the manager holds the start back, checks the
	// package off the loop (the stat-only warm check, then the full
	// verification on a cache miss) and asks Permit again
	// (requestInstalledVerify).
	InstalledBinaries InstalledBinaryVerifier
	// now is Permit's clock for installedVerifyFreshness; nil is time.Now.
	// Tests set it.
	now func() time.Time
	// WSL is the launcher configuration for specs that run inside a WSL2
	// distribution (Spec.IsWSL): the wsl.exe and the user. WHICH binaries,
	// distros and directories are permitted is not here but in the two lists
	// above, as wsl://<distro>/<path> entries. Same operator-only provenance
	// as everything else here.
	WSL WSLPolicy
}

// ErrVerificationCold is Permit's answer for an installed binary that has
// no off-loop result fresh enough to start on: the start needs an off-loop
// check first (requestInstalledVerify). It is not a refusal.
var ErrVerificationCold = errors.New("runtime: installed binary needs verification")

// ErrEntrypointChanged is ErrVerificationCold (errors.Is holds for both) for
// an entry point that is no longer the file its last off-loop check saw. Only
// this kind of miss counts towards the manager's retry bound
// (heldForInstalledVerify); a result that merely aged does not.
var ErrEntrypointChanged = fmt.Errorf("%w: the entry point changed since it was verified", ErrVerificationCold)

// installedVerifyFreshness is how long an off-loop result lets the event
// loop start an installed binary on the entry-point check alone (spec
// install packages section 5.5: 30 s, natively and in WSL; the WSL path is
// meant to reuse this constant). A change elsewhere in the tree within the
// window is caught by the next start's check and by the background
// re-verification, not by this start.
const installedVerifyFreshness = 30 * time.Second

// InstalledBinaryVerifier answers whether a path is a binary this agent
// installed through a verified copy job, and whether its package is still
// exactly what was installed. It is implemented by *install.Ledger (wired in
// main; this package does not import install).
//
// All methods answer alike. installed=false: the path is not an installed
// binary at all (nothing is recorded at exactly that path, through exactly
// the recorded directories, or the record is being deleted). installed=true
// with a non-nil err: it is, but the package failed verification; err may
// carry the failure class through a ReasonClass() string method ("file
// missing", "file changed", "unexpected file", "link changed").
// installed=true with err == nil: exec'ing the path verbatim runs the
// verified binary from its verified package directory.
//
// The two checks of the package run off the manager's event loop:
// VerifyInstalledBinary may hash the whole package; CheckInstalledBinaryWarm
// walks it with stat calls and directory reads only, takes hashes from the
// cache VerifyInstalledBinary fills, and answers cold (below) for any file
// the cache does not cover as it is now. Each success records a result: when
// it ended and the entry point as it saw it.
//
// CheckInstalledEntrypoint is the only method called on the loop (by
// Permit): the deleting mark and one Lstat of the entry point against the
// last result, nothing else. verifiedAt is when that result's check ended
// (so a check longer than installedVerifyFreshness still lets its start go);
// with no result the answer is cold, with an entry point that is not the
// file the result saw it is cold and "changed".
//
// Cold is an error for which errors.Is(err, ErrVerificationCold) holds or
// that has a VerificationCold() bool method reporting true; changed is
// errors.Is(err, ErrEntrypointChanged) or an EntrypointChanged() bool method
// reporting true.
//
// The two WSL methods answer for a declared entry point of a package this
// agent installed into a WSL distro (distro as the spec names it, path the
// Linux path inside it), alike. CheckInstalledWSLWarm is the only one called
// on the loop: the deleting mark and the last off-loop result, nothing else
// -- no call into the distro and no stat (the entry point is a file inside
// the distro); verifiedAt is when that result's check ended, and without one
// the answer is cold. VerifyInstalledWSL runs off the loop: it reconciles the
// distro's pending installs and has the install helper verify the package
// in the distro (it may start the distro, spec install packages 5.4), and a
// success records the result CheckInstalledWSLWarm reads.
type InstalledBinaryVerifier interface {
	VerifyInstalledBinary(path string) (installed bool, err error)
	CheckInstalledBinaryWarm(path string) (installed bool, err error)
	CheckInstalledEntrypoint(path string) (installed bool, verifiedAt time.Time, err error)
	VerifyInstalledWSL(distro, path string) (installed bool, err error)
	CheckInstalledWSLWarm(distro, path string) (installed bool, verifiedAt time.Time, err error)
}

// isVerificationCold reports whether err is the verifier's cold answer.
func isVerificationCold(err error) bool {
	if errors.Is(err, ErrVerificationCold) {
		return true
	}
	var c interface{ VerificationCold() bool }
	return errors.As(err, &c) && c.VerificationCold()
}

// isEntrypointChanged reports whether err is the verifier's "entry point
// changed" answer.
func isEntrypointChanged(err error) bool {
	if errors.Is(err, ErrEntrypointChanged) {
		return true
	}
	var c interface{ EntrypointChanged() bool }
	return errors.As(err, &c) && c.EntrypointChanged()
}

// installedClass is a bare failure class (ReasonClass), for a refusal the
// manager makes itself (heldForInstalledVerify).
type installedClass string

func (c installedClass) Error() string       { return string(c) }
func (c installedClass) ReasonClass() string { return string(c) }

// installedVerifyFailure is the refusal of an installed binary that failed
// verification (off the loop, or Permit's entry-point check): the setting
// and the class, never a path.
func installedVerifyFailure(err error) error {
	return fmt.Errorf("runtime: installed binary failed verification (runtime_allow_installed_binaries): %s", installedReason(err))
}

// InstalledVerifyRefusal is installedVerifyFailure for the wiring tests in
// package main, which join Permit to the real ledger and drive the off-loop
// verification by hand: they must report a failure exactly as the manager
// does. Nothing else calls it.
func InstalledVerifyRefusal(err error) error { return installedVerifyFailure(err) }

// installedReasonClasses are the failure classes a refusal may name. A class
// outside this set (or none) is reported as "verification error": the refusal
// text never carries a verifier's own wording, which could hold a path.
var installedReasonClasses = map[string]bool{"file missing": true, "file changed": true, "unexpected file": true, "link changed": true}

func installedReason(err error) string {
	var rc interface{ ReasonClass() string }
	if errors.As(err, &rc) && installedReasonClasses[rc.ReasonClass()] {
		return rc.ReasonClass()
	}
	return "verification error"
}

// installedExecOK reports whether an installed binary at this absolute path
// may be exec'd on goos. Elsewhere than Windows an absolute path is never
// re-resolved, so any name is fine. On Windows only a name ending in ".exe"
// (ASCII case-insensitive) is accepted:
//   - exec.Command passes an absolute path through lookExtensions, which for
//     a name without an extension tries name.com, name.exe, name.bat, ... --
//     a different file than the one verified;
//   - a .bat or .cmd runs through cmd.exe, whose parsing Go's argument
//     quoting does not defend against, so gateway-chosen arguments could
//     become commands (defence in depth: a gateway that can ship a package
//     could ship an .exe too, but it should not get cmd.exe for free);
//   - .com and every other PATHEXT entry add nothing a built server needs.
//
// Separators are recognised as Go's hasExt does (`:`, `\`, `/`), so the rule
// is testable on every GOOS (pkgfmt.HasExeSuffix, which the install record
// shares).
func installedExecOK(binary, goos string) bool {
	return goos != "windows" || pkgfmt.HasExeSuffix(binary)
}

// InstalledExecOK is installedExecOK for this host's GOOS: whether binary
// could ever be permitted as an installed binary by name alone. The binary
// inventory uses it so it never probes what Permit would refuse.
func InstalledExecOK(binary string) bool { return installedExecOK(binary, goruntime.GOOS) }

// WSLPolicy is the launcher configuration for WSL specs. The zero value refuses
// every WSL spec: nothing is permitted until the operator names the wsl.exe, a
// user and, as wsl:// entries in LocalPolicy.AllowedBinaries, a binary.
type WSLPolicy struct {
	// Exe is the wsl.exe to launch through; empty means WSL is not configured.
	Exe string
	// User is the distro user the process runs as. Empty and "root" are
	// refused: no gateway-chosen argv or env may reach a root process.
	User string
}

// isZero reports whether w configures nothing at all (ManagerOptions.WSL).
func (w WSLPolicy) isZero() bool {
	return w.Exe == "" && w.User == ""
}

// effectiveWorkDir is the directory a spec's child process ACTUALLY runs in
// (R2). An explicit spec.WorkDir is returned verbatim; an EMPTY one means "run
// beside the binary" and resolves to filepath.Dir(spec.Binary).
//
// This is a pure READ, never a write-back: reconcile diffs the stored spec with
// reflect.DeepEqual (manager.go), so rewriting an empty spec.WorkDir to the
// binary dir would read as a changed spec and could trigger a needless restart.
// The three call sites that need the concrete directory -- Permit (below), the
// exec (cmd.Dir in the manager) and the reported ResolvedCommand (command.go)
// -- each call this helper instead of mutating the spec, so all three agree on
// one value.
//
// The binary directory is trusted BY CONSTRUCTION, independent of AllowedDirs:
// trust comes from AllowedBinaries (the exact, absolute-path boundary), so the
// directory an allowlisted binary lives in is inherently a permitted place to
// run. This is why Permit returns nil for an empty work_dir on its own merit
// and does NOT run the binary dir through withinDir against AllowedDirs -- a
// narrow AllowedDirs must not be able to reject the binary's own directory.
//
// For an allowlisted binary the value is never empty (Permit requires
// filepath.IsAbs(spec.Binary), so filepath.Dir is a real absolute directory).
func effectiveWorkDir(spec Spec) string {
	if spec.WorkDir != "" {
		return spec.WorkDir
	}
	return filepath.Dir(spec.Binary)
}

// Permit reports whether spec may be launched under p: nil when permitted,
// otherwise an error naming the violated rule. The error text names only
// the binary path or work_dir and the rule violated -- never a value from
// spec.Env or spec.Args -- so it is always safe to log verbatim or surface
// as a Status.LastError.Message alongside StateNotPermitted.
//
// Order for a native spec: (1) an empty native allowlist with no
// InstalledBinaries refuses everything (unchanged); (2) the binary must be an
// absolute path; (3) an exact AllowedBinaries match permits the binary; (4)
// otherwise, with InstalledBinaries set, the binary must verify as an
// installed one (permitInstalled) -- not installed is the ordinary
// not-in-the-list refusal, a failed verification names
// runtime_allow_installed_binaries and the failure class, never a path, and
// a package the verifier's cache cannot decide is ErrVerificationCold, which
// is not a refusal: the manager verifies off its loop and asks again; (5)
// then the RPC member and work_dir rules, where a verified installed binary's
// directory counts like an allowlisted binary's (R2, R3).
//
// The manager execs exactly spec.Binary -- the string verified here -- with
// no rewrite between Permit and exec (startProcess reads the same st.spec);
// permitInstalled refuses a path that os/exec would re-resolve (Windows
// extension lookup), so what runs is the verified file from the verified
// package directory. That is all the verification covers: spec.Env
// (LD_LIBRARY_PATH, LD_PRELOAD, DYLD_*) and a spec-set work_dir (on the
// Windows DLL search path) can still make the process load other code, as for
// an allowlisted binary.
func (p LocalPolicy) Permit(spec Spec) error {
	// A WSL spec is judged ONLY by its wsl:// entries (permitWSL): its binary
	// is a path inside the distro, so the native entries (Windows or host
	// paths) are neither consulted nor required to be non-empty.
	if spec.IsWSL() {
		return p.permitWSL(spec)
	}
	// Only native entries count here: a wsl:// entry (well-formed or not) names
	// a path inside a distro and can never permit a native binary or dir.
	nativeBinaries, _ := splitAllowlist(p.AllowedBinaries)
	nativeDirs, _ := splitAllowlist(p.AllowedDirs)
	if len(nativeBinaries) == 0 && p.InstalledBinaries == nil {
		return fmt.Errorf("runtime: binary allowlist is empty, refusing to start %q (configure the agent's runtime_allowed_binaries / OP_AGENT_RUNTIME_ALLOWED_BINARIES)", spec.Binary)
	}
	// Absolute paths only -- this also closes the concrete bypass where a
	// config file's runtime_allowed_binaries contains an empty string (e.g.
	// [""]): resolveStringList only drops empty entries on the env path, so
	// a file-sourced [""] survives as a non-empty allowlist that would
	// otherwise match a spec with Binary: "" verbatim.
	if !filepath.IsAbs(spec.Binary) {
		return fmt.Errorf("runtime: binary %q must be an absolute path", spec.Binary)
	}
	binaryAllowed := false
	for _, b := range nativeBinaries {
		if !filepath.IsAbs(b) {
			continue // a non-absolute allowlist entry can never permit anything
		}
		if spec.Binary == b {
			binaryAllowed = true
			break
		}
	}
	installed := false
	if !binaryAllowed {
		if p.InstalledBinaries == nil {
			return fmt.Errorf("runtime: binary %q is not in the allowed-binaries list", spec.Binary)
		}
		if err := p.permitInstalled(spec.Binary); err != nil {
			return err
		}
		installed = true
	}

	if spec.IsRPCServer() {
		if err := permitMember(spec); err != nil {
			return err
		}
	}

	// R2: an EMPTY work_dir means "run beside the binary" (effectiveWorkDir),
	// and is permitted UNCONDITIONALLY here -- before, and independent of, any
	// AllowedDirs containment. The binary's own directory is trusted BY
	// CONSTRUCTION: trust comes from AllowedBinaries (the exact, absolute-path
	// boundary this function already enforced above), so the directory an
	// allowlisted binary lives in is inherently a permitted place to run. It is
	// deliberately NOT run through withinDir against AllowedDirs -- a narrow
	// AllowedDirs must not be able to reject the binary's own directory, which
	// would defeat the stand-alone property (R2 does not depend on R3's
	// runtime_allow_binary_dirs). The child ACTUALLY runs there because the exec
	// (cmd.Dir in the manager) and the reported ResolvedCommand (command.go)
	// both read effectiveWorkDir(spec). Before R2 an empty work_dir under a
	// configured AllowedDirs was refused with its own message; that refusal is
	// gone, and the inherited-agent-cwd behaviour it described (typically "/")
	// is replaced by the strictly more useful binary directory.
	if spec.WorkDir == "" {
		return nil
	}
	// R3: the effective allowed set is AllowedDirs plus, when AllowBinaryDirs is
	// on, each allowlisted binary's PARENT directory. An entirely empty set --
	// no AllowedDirs and the toggle off -- means containment was never
	// configured, so any work_dir is permitted (unchanged from before R3).
	if len(nativeDirs) == 0 && !p.AllowBinaryDirs {
		return nil
	}
	for _, dir := range nativeDirs {
		if withinDir(spec.WorkDir, allowedDirBase(dir)) { // R4: <dir>/* is an accepted synonym for the bare subtree
			return nil
		}
	}
	// The auto-added binary dirs are plain paths handed to the SAME withinDir
	// subtree check R4's non-wildcard path uses, so R3 and R4 agree on
	// semantics by construction. The toggle always has at least one dir to
	// add: the native binary entries are non-empty, or (with InstalledBinaries
	// set and an empty allowlist) this spec's binary verified as installed. A
	// non-absolute entry can never permit anything (it was skipped by the
	// binary match above), so it contributes no dir. A verified installed
	// binary's own directory is added like an allowlisted binary's: its trust
	// comes from the ledger verification above instead of the list.
	if p.AllowBinaryDirs {
		for _, b := range nativeBinaries {
			if filepath.IsAbs(b) && withinDir(spec.WorkDir, filepath.Dir(b)) {
				return nil
			}
		}
		if installed && withinDir(spec.WorkDir, filepath.Dir(spec.Binary)) {
			return nil
		}
	}
	return fmt.Errorf("runtime: work_dir %q is not within any allowed directory", spec.WorkDir)
}

// permitInstalled is Permit's installed-binary step (p.InstalledBinaries is
// non-nil). A binary that is not an installed one gets the ordinary
// not-in-the-list refusal, so an operator who never installed anything sees
// what they always saw. A failed verification names the setting and the
// failure class but never a path. It asks only the entry-point check
// (CheckInstalledEntrypoint) and requires its result to be at most
// installedVerifyFreshness old; any miss is ErrVerificationCold
// (ErrEntrypointChanged when the entry point changed), which the manager
// answers with an off-loop check and a second ask. On Windows a binary whose name does not end
// in ".exe" is not treated as installed (installedExecOK): os/exec would
// re-resolve an extension-less name to a different file, and a .bat/.cmd runs
// through cmd.exe.
func (p LocalPolicy) permitInstalled(binary string) error {
	notListed := fmt.Errorf("runtime: binary %q is not in the allowed-binaries list", binary)
	if !installedExecOK(binary, goruntime.GOOS) {
		return notListed
	}
	// 1. the deleting mark (Lookup), 2. the entry point's identity, 3. the
	// result's age -- in that order, so a marked package is refused however
	// fresh its result.
	installed, verifiedAt, err := p.InstalledBinaries.CheckInstalledEntrypoint(binary)
	switch {
	case !installed:
		return notListed
	case isEntrypointChanged(err):
		return ErrEntrypointChanged
	case isVerificationCold(err):
		return ErrVerificationCold
	case err != nil:
		return installedVerifyFailure(err)
	}
	if !p.fresh(verifiedAt, installedVerifyFreshness) {
		return ErrVerificationCold
	}
	return nil
}

// fresh reports whether an off-loop result that ended at verifiedAt is at
// most window old (a result more than window in the future is not either:
// a clock that jumped back proves nothing).
func (p LocalPolicy) fresh(verifiedAt time.Time, window time.Duration) bool {
	now := time.Now
	if p.now != nil {
		now = p.now
	}
	age := now().Sub(verifiedAt)
	return age <= window && age >= -window
}

// wslVerifyFreshness is installedVerifyFreshness for a WSL entry point:
// the same 30 s (spec install packages 5.5, natively and in WSL), named so
// the WSL rule reads as one.
const wslVerifyFreshness = installedVerifyFreshness

// errNotInstalledWSL is permitInstalledWSL's "not an installed WSL entry
// point": permitWSL then refuses the spec exactly as it refuses any
// binary that is not allowlisted.
var errNotInstalledWSL = errors.New("runtime: not an installed WSL entry point")

// permitInstalledWSL is permitWSL's installed-binary step (p.InstalledBinaries
// is non-nil): a declared entry point of a committed WSL package of the
// spec's distro (the ledger's CheckInstalledWSLWarm: the deleting mark and
// the last off-loop result, nothing else -- the event loop never calls into
// a distro) is permitted while that result is at most wslVerifyFreshness
// old. No result, or an older one, is ErrVerificationCold: the manager has
// the package verified off its loop (VerifyInstalledWSL) and asks again.
// Not an installed entry point (or marked deleting) is errNotInstalledWSL.
func (p LocalPolicy) permitInstalledWSL(distro, binary string) error {
	installed, verifiedAt, err := p.InstalledBinaries.CheckInstalledWSLWarm(distro, binary)
	switch {
	case !installed:
		return errNotInstalledWSL
	case isVerificationCold(err):
		return ErrVerificationCold
	case err != nil:
		return installedVerifyFailure(err)
	}
	if !p.fresh(verifiedAt, wslVerifyFreshness) {
		return ErrVerificationCold
	}
	return nil
}

// permitWSL is Permit for a WSL spec. Check order: the operator configured WSL
// at all (exe, then user), an installed entry point (permitInstalledWSL,
// under runtime_allow_installed_binaries, for a binary no wsl:// entry
// names), the distro, the binary, the work_dir. Every refusal
// names the setting and, for a list, how many well-formed wsl:// entries it
// holds (all distros for the distro check, the spec's distro for the binary and
// work_dir checks) -- never a path, distro or user name, so the text is safe to
// surface as a Status message (agent-runtime-manager section 3.1).
func (p LocalPolicy) permitWSL(spec Spec) error {
	w := p.WSL
	if w.Exe == "" {
		return fmt.Errorf("runtime: WSL is not configured, refusing a wsl spec (configure the agent's runtime_wsl_exe / OP_AGENT_RUNTIME_WSL_EXE)")
	}
	// Root is refused by name here; the launcher additionally never passes -u
	// root, so the two cannot drift into letting a gateway-chosen command line
	// run with UID 0. "0" is refused as well, since wsl.exe -u accepts a UID.
	if WSLUserRefused(w.User) {
		return fmt.Errorf("runtime: no non-root WSL user is configured, refusing a wsl spec (set the agent's runtime_wsl_user / OP_AGENT_RUNTIME_WSL_USER to a non-root distro user)")
	}
	distro := spec.WSLDistro()
	_, wslBinaries := splitAllowlist(p.AllowedBinaries)
	_, wslDirs := splitAllowlist(p.AllowedDirs)
	// Under runtime_allow_installed_binaries a declared entry point of a
	// package this agent installed into the distro is permitted without a
	// wsl:// entry, while its last off-loop verification is fresh
	// (permitInstalledWSL). Absolute POSIX only, as for an entry. One that
	// is not installed falls through to the ordinary refusals below.
	installed := false
	listed := distro != "" && strings.HasPrefix(spec.Binary, "/") && slices.Contains(wslBinaries[distro], spec.Binary)
	if !listed && p.InstalledBinaries != nil && distro != "" && strings.HasPrefix(spec.Binary, "/") {
		switch err := p.permitInstalledWSL(distro, spec.Binary); {
		case err == nil:
			installed = true
		case !errors.Is(err, errNotInstalledWSL):
			return err
		}
	}
	// A distro is permitted only by being named by a well-formed wsl:// binary
	// entry (or by an installed entry point there). The refusal names the
	// setting, never the distro.
	if !installed && (distro == "" || len(wslBinaries[distro]) == 0) {
		total := 0
		for _, paths := range wslBinaries {
			total += len(paths)
		}
		return fmt.Errorf("runtime: the spec's WSL distro is not named by any wsl:// entry in runtime_allowed_binaries (use wsl://<distro>/<absolute Linux path>; the list holds %d wsl:// binary entries)", total)
	}
	// Absolute POSIX only: a bare name would resolve through the distro's PATH,
	// and a Windows path can never be an executable inside it. Compared
	// verbatim against THIS distro's entries; another distro's entry for the
	// same path permits nothing here.
	if !installed && !listed {
		return fmt.Errorf("runtime: the spec's WSL binary is not an allowed absolute path (add a wsl://<distro>/<absolute Linux path> entry to runtime_allowed_binaries; %d wsl:// binary entries name this distro)", len(wslBinaries[distro]))
	}
	// As for native specs, an empty work_dir runs beside the (allowlisted)
	// binary and is permitted on its own merit.
	if spec.WorkDir == "" {
		return nil
	}
	if !strings.HasPrefix(spec.WorkDir, "/") {
		return fmt.Errorf("runtime: a WSL work_dir must be an absolute POSIX path")
	}
	// The allowed set of the distro: its wsl:// dir entries plus, with
	// runtime_allow_binary_dirs, the directory of each of its binary entries.
	// An empty set means containment was never configured for this distro --
	// unless a malformed or look-alike wsl: dir entry shows the operator tried
	// to configure it: then it stays on for every distro and permits only the
	// well-formed entries (and binary dirs), failing closed.
	dirs := make([]string, 0, len(wslDirs[distro])+len(wslBinaries[distro]))
	for _, d := range wslDirs[distro] {
		dirs = append(dirs, allowedDirBase(d))
	}
	if p.AllowBinaryDirs {
		for _, b := range wslBinaries[distro] {
			dirs = append(dirs, path.Dir(b))
		}
		// A verified installed entry point's own directory counts like an
		// allowlisted binary's, as natively.
		if installed {
			dirs = append(dirs, path.Dir(spec.Binary))
		}
	}
	if len(dirs) == 0 && !hasMalformedWSLEntry(p.AllowedDirs) {
		return nil
	}
	for _, dir := range dirs {
		if withinPosixDir(spec.WorkDir, dir) {
			return nil
		}
	}
	return fmt.Errorf("runtime: the spec's WSL work_dir is not within any allowed directory (wsl:// entries of runtime_allowed_dirs, or runtime_allow_binary_dirs; %d wsl:// dir entries name this distro)", len(wslDirs[distro]))
}

// withinPosixDir is withinDir for POSIX paths inside a distro: path.Clean (not
// filepath.Clean, whose separator is the agent's host's) on both sides, then
// equality or a prefix ending at a "/" boundary, so "/home/aix" is not inside
// "/home/ai" and "/home/ai/../etc" resolves to "/etc" before comparing.
func withinPosixDir(candidate, dir string) bool {
	if candidate == "" || dir == "" {
		return false
	}
	c, d := path.Clean(candidate), path.Clean(dir)
	if c == d {
		return true
	}
	if d == "/" {
		return strings.HasPrefix(c, "/")
	}
	return strings.HasPrefix(c, d+"/")
}

// effectiveWSLWorkDir is effectiveWorkDir for a WSL spec: the explicit work_dir,
// else the directory of the POSIX binary (path.Dir, since filepath.Dir would
// treat the path with the host's separator rules).
func effectiveWSLWorkDir(spec Spec) string {
	if spec.WorkDir != "" {
		return spec.WorkDir
	}
	return path.Dir(spec.Binary)
}

// wslOwnedEnvNames are the variables the agent's WSL launcher sets itself;
// a WSL spec may not set them. WSLENV would let a spec forward Windows
// variables across the boundary, WSL_UTF8 changes wsl.exe's output encoding the
// agent parses, and XDG_RUNTIME_DIR is the systemd user-session socket the
// agent derives from the configured user's UID. Native specs are unaffected.
var wslOwnedEnvNames = []string{"WSLENV", "WSL_UTF8", "XDG_RUNTIME_DIR"}

// withinDir reports whether candidate, once cleaned, is dir itself or sits
// strictly beneath it. Both sides are run through filepath.Clean first so a
// "../" traversal is resolved before comparison, and containment requires a
// path-separator boundary rather than a bare string prefix -- otherwise
// "/srv/models-evil" would read as inside "/srv/models" merely because the
// raw strings share a prefix.
//
// SYMLINKS ARE DELIBERATELY NOT RESOLVED -- accepted residual risk, recorded
// here so the next reader does not have to rediscover the reasoning (Task 13
// decision; stated operator-side in server-agent/README.md's
// runtime_allowed_dirs entry, which points back at this comment). Fix round
// 1, M5: this used to claim the acceptance was "catalogued in
// docs/architecture/11-risks-and-technical-debt.md §11.4". That section is
// real but has no such entry -- the architecture docs carry no
// runtime-manager content yet at all -- so the citation was a false trail.
// Cite something that exists, or nothing.
//
// The gap: a symlink at, or under, an allowed dir can point outside it, so a
// spec whose work_dir passes this lexical check can still give the child a
// working directory elsewhere on the filesystem.
//
// Why not filepath.EvalSymlinks: that call resolves the path as it exists AT
// CHECK TIME, and os/exec applies cmd.Dir at START time. Anything that can
// rewrite the symlink between those two moments defeats the check while
// making it LOOK enforced -- a textbook TOCTOU window, and a strictly worse
// position than the honest lexical check, because it would invite treating
// containment as a security boundary rather than the operator-convenience
// guard it is. (It would also break the legitimate case of an allowed dir
// that is itself a symlink to a mounted volume, which the lexical check
// accepts as written.)
//
// Why that is acceptable: work_dir containment is defense in depth, not the
// boundary. The boundary is AllowedBinaries -- an exact, absolute-path match
// against a list that comes ONLY from the agent's own local config, never
// from the gateway (LocalPolicy's doc comment). A gateway-supplied spec
// cannot choose WHAT executes; work_dir only influences where an
// already-allowlisted binary resolves relative paths. An attacker who can
// plant symlinks under the operator's model directory already has local
// write access there.
//
// The non-TOCTOU fix would be openat/O_NOFOLLOW-based resolution plus fchdir
// in the child, which os/exec's cmd.Dir cannot express portably; it is a
// platform-specific change well beyond this guard's value. If containment
// ever needs to BE a boundary, that is the direction -- not EvalSymlinks.
func withinDir(candidate, dir string) bool {
	if candidate == "" || dir == "" {
		return false
	}
	cleanCandidate := filepath.Clean(candidate)
	cleanDir := filepath.Clean(dir)
	if cleanCandidate == cleanDir {
		return true
	}
	return strings.HasPrefix(cleanCandidate, cleanDir+string(filepath.Separator))
}

// allowedDirBase reduces a runtime_allowed_dirs entry to the concrete
// directory whose subtree it permits. A bare entry is already a subtree
// (withinDir permits the dir and everything strictly beneath it), so it is
// returned unchanged. A trailing whole-segment wildcard -- "<dir>/*" or
// "<dir>\*" -- is an accepted, EXACTLY EQUIVALENT spelling of that subtree:
// the trailing separator+"*" is dropped and the base is returned. Both
// separators are recognised on EVERY GOOS (this is a Windows deployment and
// CI runs no Windows job, so the backslash form must be handled -- and
// unit-tested -- on a POSIX host); recognising either separator can only make
// the base SHORTER, never longer, so it can never widen the permitted set.
//
// A '*' that is not a whole trailing segment ("name*", "a/*/b", "**") is NOT a
// wildcard here and is returned verbatim; withinDir then treats it as an
// ordinary path character (filepath.Clean leaves it untouched), so the entry
// matches only a real directory literally named that -- nothing useful -- and
// "/srv/models*" does NOT permit "/srv/models-evil". A bare "*" reduces to ""
// so withinDir permits NOTHING (fail closed), never the whole filesystem.
//
// This is the ENTIRETY of R4's wildcard support, and deliberately so: the
// untrusted candidate is never matched against a glob -- there is no glob
// engine. This function only ever SHORTENS the trusted operator config entry
// to a concrete base, which is then handed to the unchanged, audited withinDir
// (filepath.Clean + separator boundary). A '*' therefore never participates in
// matching and can never swallow a separator to jump levels. Mid-path globbing
// is explicitly not supported.
func allowedDirBase(entry string) string {
	if entry == "*" {
		return ""
	}
	if strings.HasSuffix(entry, "/*") || strings.HasSuffix(entry, `\*`) {
		return entry[:len(entry)-2]
	}
	return entry
}

// placeholderPattern matches ANY "${...}" shape, including an empty body
// (${AGENT_ENV:} and ${} both match). ExpandPlaceholders classifies every
// match in a single pass over the ORIGINAL text -- see the classification
// logic inside ExpandPlaceholders's expand closure for the exact rule. Using
// one broad
// pattern (rather than a narrow pattern for the two valid forms plus a
// second pattern re-scanning the substituted result) is what makes that
// single-pass, original-text-only classification possible: the near-miss
// check needs to see every "${...}" occurrence exactly once, before any
// substitution happens, never after.
var placeholderPattern = regexp.MustCompile(`\$\{[^}]*\}`)

// ExpandPlaceholders resolves every ${PORT}, ${MODEL}, ${HOST_GPU_IDS},
// ${CONFIG_DIR} and ${AGENT_ENV:NAME} occurrence in spec.Args and spec.Env
// values, and builds the exact environment the child process will receive.
//
// ${PORT} becomes the decimal port chosen for this process. ${MODEL} becomes
// spec.UpstreamModel, the application-side model name (see the ${MODEL}
// paragraph further down for why it is that one and not spec.Model, and why
// it has no near-miss rule). For a further instance of a replicable spec
// (#340) that is still the BASE model name: the per-instance copy
// (specForInstance in manager.go) shares UpstreamModel with its spec, so a
// child never sees an instance address "m#k". ${AGENT_ENV:NAME}
// resolves NAME from the agent's own process environment via getenv -- this
// is the only path a secret takes to reach a model process without ever
// being stored in the gateway database or sent over the wire. An unset (or
// empty) NAME is a hard error naming the variable: a missing secret must
// fail loudly at start time, never launch a child with an empty token that
// produces a confusing downstream auth failure instead.
//
// The returned env is os/exec-shaped "KEY=value" strings containing ONLY the
// expanded spec.Env entries plus the baseEnvNames variables taken from the
// agent's own environment (each present only if the agent itself has it) --
// never the agent's full environment, which holds its gateway bearer token
// and every ${AGENT_ENV:...} secret configured for OTHER models. spec.Env
// entries are emitted in sorted-key order so the result is deterministic
// across calls (spec.Env is a Go map with randomized iteration order).
//
// That base is OS-appropriate, not POSIX-only: it carries HOME on unix and
// USERPROFILE/LOCALAPPDATA/SYSTEMROOT/WINDIR on Windows, which is what a
// Windows child needs to resolve a per-user cache directory at all -- and,
// for SYSTEMROOT, to initialise Winsock. baseEnvNames carries the full
// justification, name by name, including what was left out and why.
//
// A spec.Env key matching any baseEnvNames entry -- in ANY case spelling,
// since Windows resolves and deduplicates environment names
// case-insensitively -- is refused outright rather than allowed to override
// the agent-provided base: these are agent-owned, not spec-negotiable. A
// gateway-supplied PATH (or SystemRoot) would let a spec choose where the
// child resolves shared libraries and helper subprocesses -- the same class
// of risk Permit's absolute-binary-path requirement exists to close -- so
// this treats "minimal base" as agent-controlled rather than
// spec-overridable. The operator lever that survives is the tool's own
// variable (HF_HOME, HF_HUB_CACHE, XDG_CACHE_HOME, LLAMA_CACHE, HOMEDRIVE/
// HOMEPATH): none of those is reserved.
//
// A near-miss placeholder -- text shaped like "${...}" that does not exactly
// match ${PORT} or ${AGENT_ENV:NAME} (non-empty NAME), but whose inner text,
// upper-cased, STARTS WITH "PORT" or "AGENT_ENV" -- is a hard error naming
// the malformed token, on the same reasoning as the missing-variable error:
// silently launching with that text as a literal argument produces a
// confusing downstream auth or bind failure instead of an honest refusal
// here. This catches typos such as ${AGENT_ENVV:...}, ${PORTX}, ${PORT_1},
// the lowercase ${port}, and the empty-name ${AGENT_ENV:}.
//
// The check is a PREFIX match on the classification, not a substring
// (Contains) check -- and it runs during a SINGLE pass over the ORIGINAL
// text, never over the substituted result. Both properties are load-bearing
// fixes from a prior round that got this rule wrong:
//
//   - Prefix instead of Contains: a substring check refuses every
//     legitimate token that merely CONTAINS "PORT" or "AGENT_ENV" anywhere
//     -- ${TRANSPORT}, ${EXPORT_DIR}, ${REPORT_INTERVAL}, ${IMPORT_PATH},
//     ${SUPPORT_EMAIL}, ${MY_AGENT_ENVIRONMENT} -- breaking the arbitrary
//     "${...}" pass-through a model server's own templating syntax relies
//     on. A prefix match accepts all of these while still catching every
//     near-miss listed above, because a near-miss is always a malformed
//     PORT or AGENT_ENV token, never an unrelated word that happens to
//     embed one.
//   - Original text, not substituted result: classifying post-substitution
//     text means a RESOLVED secret whose value happens to contain a
//     "${...}"-shaped substring (plausible for a JSON blob or connection
//     string) gets misclassified as a near-miss and that literal fragment
//     of the secret is echoed into the error message -- exactly what this
//     file exists to prevent. Classifying each match during the single
//     ReplaceAllStringFunc pass over the ORIGINAL argument/env-value text
//     means resolved values are never re-scanned at all.
//
// Accepted, deliberate consequence: a hypothetical ${PORT_RANGE} intended as
// a model server's OWN templating token is refused rather than passed
// through. In this function's context that shape is far more likely a typo
// of ${PORT} than genuine unrelated templating, so failing loudly is the
// right trade -- unlike, say, ${TRANSPORT}, nothing plausible starts with
// "PORT" or "AGENT_ENV" except an attempt at one of these two placeholders.
//
// ${MODEL} is the THIRD token, and it is deliberately NOT part of that
// near-miss rule -- exact match only. It resolves to spec.UpstreamModel, the
// APPLICATION-side model name (the owning mapping's app_model_name), so a
// spec can write ["--alias", "${MODEL}"] or build a path from it. Anything
// else beginning with "MODEL" passes through literally like any other
// unrecognised "${...}".
//
// That asymmetry with ${PORT} is the point, not an oversight. The near-miss
// rule's own justification above is that "nothing plausible starts with PORT
// or AGENT_ENV except an attempt at one of these two placeholders". That
// reasoning simply does not transfer: ${MODEL_PATH}, ${MODELS_DIR},
// ${MODEL_ID} and ${MODEL_NAME} are all plausible tokens an operator wants
// passed through for a model server to expand itself, and a prefix rule on
// MODEL would refuse every one of them -- reintroducing, under a new name,
// exactly the defect a prior round fixed when a containment rule on PORT
// wrongly refused ${TRANSPORT}, ${EXPORT_DIR} and ${IMPORT_PATH}.
//
// The accepted cost, stated so it is a decision and not a surprise: a typo
// (${MDOEL}, or the lowercase ${model}) reaches the child as those literal
// characters instead of erroring. That is the same silent outcome every
// other unrecognised placeholder already has, and it is the cheaper of the
// two mistakes -- an over-eager refusal breaks working specs, a literal
// pass-through breaks only the spec that was already wrong.
//
// An EMPTY spec.UpstreamModel with ${MODEL} present is a hard error, on the
// same reasoning as an unset ${AGENT_ENV:NAME}: substituting "" would launch
// a child with `--alias ""` or a path with a hole in it and fail somewhere
// downstream, confusingly. The error is raised only when the placeholder is
// actually used, so a spec that never mentions ${MODEL} is unaffected by an
// empty upstream_model.
//
// Only spec.UpstreamModel is exposed. The gateway-facing spec.Model has no
// placeholder: it was not asked for, and a second token would have to be
// named so that neither reading is ambiguous (${GATEWAY_MODEL}, never
// ${MODEL_NAME}, which reads as a synonym of ${MODEL}). Adding one later is
// a behaviour change for anyone using that text as literal templating, which
// is the reason to name it right rather than early.
//
// ${HOST_GPU_IDS} is the FOURTH token, exact match only for the same reason as
// ${MODEL} (${GPU_IDS_FILE}, ${HOST_GPU_IDS_JSON} and friends are plausible
// pass-through tokens, and an over-eager prefix rule breaks working specs
// while a literal pass-through breaks only a spec that was already wrong). It
// resolves to hostGPUIDs of the spec's GPU keys -- the spec's own declared GPU
// indices as the HOST sees them, in declared order, comma-separated, e.g.
// "2,3". Host indices are vendor-local, so the token is refused for a spec
// whose GPUs span NVIDIA and AMD (#434), as are ${HOST_GPU_IDS_MAIN_LAST} and
// the fixed-backend ${CUDA_*}/${METAL_*} device tokens.
//
// It exists as the manual escape hatch beside spec.SetVisibleDevices: an
// operator on a runtime this agent has no vendor mapping for writes
// "ONEAPI_DEVICE_SELECTOR": "level_zero:${HOST_GPU_IDS}" themselves instead of
// hand-copying the index list into a second place where it can drift from the
// GPU rows that drive admission. The two compose: the checkbox sets the
// vendor-appropriate variable, the placeholder builds any other.
//
// THE NAME CARRIES THE INVARIANT ON PURPOSE. These are host indices; the child
// renumbers from zero (trap 2, see the SetVisibleDevices section below), so
// "3,4" here and "3,4" inside the child name different cards. A token called
// ${GPU_IDS} would have read as either. See hostGPUIDs for the ordering and
// deduplication rules.
//
// A spec that uses ${HOST_GPU_IDS} while declaring NO GPUs is a hard error, on
// exactly the ${MODEL}-with-empty-upstream_model reasoning: substituting ""
// would produce "ONEAPI_DEVICE_SELECTOR=level_zero:" or a bare
// "CUDA_VISIBLE_DEVICES=", and an EMPTY visibility value does not mean "no
// restriction" -- it means NOTHING IS VISIBLE. The error fires only where the
// placeholder is actually used.
//
// # SetVisibleDevices: making the GPU list an enforcement, not a declaration
//
// When spec.SetVisibleDevices is set in the default env mode, this function
// adds ONE agent-owned variable to the child's environment, which the per-spec
// device plan decides from the vendor of the spec's own GPUs and the backend
// they resolve to (planDevices, #434; topo is the agent's own locally-detected
// hardware, never anything the gateway said): CUDA_VISIBLE_DEVICES or
// ROCR_VISIBLE_DEVICES with the host indices for a CUDA or ROCm spec, and
// GGML_VK_VISIBLE_DEVICES with the cards' Vulkan ordinals for a Vulkan spec
// whose cards the hardware report mapped (on a single-vendor host without that
// mapping a Vulkan spec keeps the vendor variable it always got). On Apple or
// an unrecognised stack the variable name is "" and nothing is added at all --
// a successful no-op, not an error. In args mode (VisibleDevicesMode ==
// "args") it adds NO variable: the operator enforces visibility through a
// ${CUDA_DEVICES}/${VULKAN_DEVICES}/${METAL_DEVICES} placeholder in args
// instead, so the vendor env var is deliberately left unset.
//
// A spec the plan refuses -- a device_backend that cannot drive one of its
// GPUs, a Vulkan spec on a host with NVIDIA and AMD GPUs whose cards are not
// mapped or that runs without the variable -- fails with a *GPUPlanError; its
// stable code reaches last_error. On such a mixed host a model spec is refused
// outright, and a Vulkan device token is refused unless the agent injected
// GGML_VK_VISIBLE_DEVICES. On any other host the refusal is raised only where
// the plan is consumed (the variable, ${DEVICES}, the Vulkan tokens), so a spec
// that uses none of them starts as it did before the plan existed.
//
// The four traps this option has to defuse, and where each is handled:
//
//  1. AN EMPTY VALUE IS NOT "NO RESTRICTION" -- IT MEANS "NOTHING VISIBLE".
//     SetVisibleDevices with no GPU rows would emit "CUDA_VISIBLE_DEVICES="
//     and hide every card from the model, which presents as a model that
//     loads onto the CPU (or fails with "no CUDA-capable device is detected")
//     for reasons nothing in the config hints at. Refused here, before any
//     resource is acquired, and refused AGAIN at save time by the portal --
//     both, deliberately. The portal is where an operator gets an error they
//     can act on in the moment, but a file-mode agent
//     (OP_AGENT_RUNTIME_SOURCE=file) never passes through the portal at all,
//     so the portal alone would leave the whole file path unguarded. The
//     refusal here is VENDOR-INDEPENDENT -- an Apple host refuses the
//     combination too, even though it would set nothing -- because one rule
//     on every platform is the only version a reader can check (the same
//     reasoning baseEnvNames and the ${AGENT_ENV:...} case fold state), and
//     because a spec document that is silently fine on the laptop and
//     dangerous on the GPU box is the worst of the available behaviours.
//
//  2. THE CHILD RENUMBERS FROM 0. With CUDA_VISIBLE_DEVICES=3,4 the child
//     enumerates devices 0 and 1, not 3 and 4 -- so any ARGUMENT that names a
//     device number (--main-gpu, --tensor-split, --device, CUDA_DEVICE_ORDER
//     reasoning) is expressed in the CHILD's numbering from then on, while
//     the spec's GPU rows, the budgets and the measurements stay in the
//     host's. This is not enforceable here -- the agent cannot parse an
//     arbitrary model server's argv -- so it is surfaced where the operator
//     turns the option on: the portal states it at the checkbox, and the
//     architecture doc states it in full. It does NOT make two specs
//     interfere; see the isolation note below.
//
//  3. CONFLICT WITH A HAND-SET ENTRY. SetVisibleDevices together with any
//     visibleDevicesOwnedVars key in spec.Env is refused outright rather than
//     silently resolved in either direction. Both orderings are defensible
//     and that is exactly the problem: a spec where the checkbox is on and
//     CUDA_VISIBLE_DEVICES is also typed in looks identical whichever value
//     wins, so an operator cannot tell from the config which cards the model
//     is on. Refusing turns an invisible ambiguity into a message. Checked
//     case-insensitively, like every other env-key rule here, because Windows
//     resolves environment names case-insensitively and os/exec deduplicates
//     them that way.
//
//  4. HOST INDICES, NOT CHILD INDICES. The emitted CUDA/ROCm value is the
//     spec's declared indices as the host sees them (hostGPUIDs), and so is
//     ${HOST_GPU_IDS}; GGML_VK_VISIBLE_DEVICES carries Vulkan ordinals. Pinned in that token's name, in hostGPUIDs's doc, and
//     by TestExpandPlaceholdersHostGPUIDsAreHostIndices.
//
// ISOLATION IS STRUCTURAL, NOT ADDED. Every value above is computed from the
// spec passed to THIS call, and this function returns a fresh []string that
// becomes exactly one exec.Cmd.Env. There is no shared or process-wide state
// to leak between specs, so two specs on disjoint GPU sets running
// concurrently each receive only their own list by construction -- pinned
// against the real two-process path by
// TestManagerVisibleDevicesIsPerSpecIsolated rather than assumed.
//
// A spec with SetVisibleDevices FALSE takes none of these paths and receives a
// byte-identical environment to the one it received before this option existed
// (TestExpandPlaceholdersVisibleDevicesOffIsUnchanged).
//
// ${CONFIG_DIR} is the FIFTH token (#257), exact match only for the same reason
// as ${MODEL}. It resolves to filepath.Join(configFilesDir, spec.ID): the
// per-spec directory the agent writes spec.ConfigFiles into -- per INSTANCE
// for a replicable spec (#340), whose further instances carry their instance
// key S#k as spec.ID, because a config file may hold that instance's own
// ${PORT} -- so a spec can
// point its model server at them (["--models-preset", "${CONFIG_DIR}/models.ini"])
// without hard-coding an agent-side path that differs per host. configFilesDir
// is the agent's config_files_dir setting, passed in rather than read from
// package state so this function stays a pure function of its arguments. It is
// a plain, NON-secret value: no secretSpan is recorded and the reported
// command shows the resolved path.
//
// Arbitrary OTHER "${...}" text -- a model server's own templating syntax --
// still passes through untouched; this function owns only these five tokens
// (plus ${API_TOKEN} and the ${*_DEVICES} family documented where they resolve).
// Provenance is recorded, not reconstructed. expandSpec below returns, beside
// the argv and environment the child actually receives, the exact byte spans
// of each result string that came from an ${AGENT_ENV:NAME} substitution --
// which is the one thing only this function can know, because it is the code
// that performed the substitution. command.go turns that into the masked,
// reportable ResolvedCommand; see its doc for why span-level provenance is
// the only honest basis for masking a resolved command.
//
// The environment it returns carries no mirror entries (ManagerOptions.
// MirrorEnv): those are defaults the launch adds, never a reason to refuse a
// spec, so the validation this function serves does not need them.
func ExpandPlaceholders(spec Spec, port int, topo GPUTopology, getenv func(string) string, configFilesDir string) (args []string, env []string, err error) {
	ex, err := expandSpec(spec, port, topo, getenv, configFilesDir, nil)
	if err != nil {
		return nil, nil, err
	}
	return ex.args, ex.env, nil
}

// secretSpan is one byte range inside ONE expanded string that came from an
// ${AGENT_ENV:NAME} substitution, together with the variable name that
// supplied it.
//
// It exists so that masking can be a statement about PROVENANCE rather than
// about content. The alternative -- searching a resolved string for the
// secret's value -- is not merely less precise, it is actively wrong: a
// one-character secret would mask every occurrence of that character in
// "--port 54331", and a secret that happens to equal a substring of a
// legitimate value would silently swallow it. Recording the span at the moment
// of substitution is exact by construction and costs one integer pair.
//
// Offsets are into the EXPANDED string, and for an env entry they are into the
// final "KEY=value" form (expandSpec shifts them by len(key)+1), so a consumer
// never needs to know how the string was assembled.
//
// mask is the EXACT placeholder text the reported command renders in place of
// the substituted value -- the operator's own template text for THIS span, and
// the whole reason masking can name where a value came from. It is recorded at
// the substitution site because that is the only place the producing
// placeholder is known: an ${AGENT_ENV:NAME} span carries "${AGENT_ENV:NAME}"
// (a host variable to go and check), an ${API_TOKEN} span carries "${API_TOKEN}"
// (the gateway-pushed wire field, a mechanism ${AGENT_ENV:...} cannot express).
// maskSecretSpans emits this verbatim rather than reconstructing a placeholder
// from name, so the two secret sources never get rendered as each other.
type secretSpan struct {
	start int
	end   int
	name  string
	mask  string
}

// expandedSpec is expandSpec's full result: what the child receives, plus the
// provenance a reportable view of it needs.
//
// argSpans/envSpans are index-aligned with args/env (one entry per string,
// possibly nil). envFromSpec is index-aligned with env and marks the entries
// whose VALUE came from spec.Env, as opposed to the agent-provided base block
// (baseEnvNames) and the agent-computed GPU visibility variable. That
// distinction is not cosmetic: it is exactly the line the upward report draws
// when it masks env values, and ResolvedCommand reuses it rather than
// inventing a second, drifting rule.
type expandedSpec struct {
	args        []string
	env         []string
	argSpans    [][]secretSpan
	envSpans    [][]secretSpan
	envFromSpec []bool
}

// deviceBackendByToken maps each llama.cpp --device placeholder token to the
// backend prefix deviceList uses. One table so resolveNonSecretToken handles
// the three exact-match siblings (${CUDA_DEVICES}/${VULKAN_DEVICES}/
// ${METAL_DEVICES}) in a single branch with one shared empty-list guard.
var deviceBackendByToken = map[string]string{
	"CUDA_DEVICES":   backendCUDA,
	"VULKAN_DEVICES": backendVulkan,
	"METAL_DEVICES":  backendMetal,
}

// resolveNonSecretToken resolves inner -- the text between "${" and "}" -- when
// it is one of the exact-match, NON-secret placeholders: ${PORT}, ${MODEL},
// ${HOST_GPU_IDS}, ${HOST_GPU_IDS_MAIN_LAST}, ${CUDA_DEVICES},
// ${VULKAN_DEVICES}, ${METAL_DEVICES} and ${CONFIG_DIR}. handled reports whether inner was one of them; err is non-nil
// only when handled (the token exists but cannot be resolved for this spec).
// dev is the spec's device view (newSpecDevices), built by the caller once per
// expansion rather than once per match.
//
// This is the ONE copy of that resolution. expandSpec (Args/Env) and
// expandNonSecretText (config_files content, #257, and log_files paths, #430)
// both call it, so the surfaces cannot drift apart on what ${MODEL} or
// ${CONFIG_DIR} means. The secret tokens (${API_TOKEN}, ${AGENT_ENV:NAME}) are
// deliberately NOT here: expandSpec resolves and masks them,
// expandNonSecretText refuses them.
func resolveNonSecretToken(inner string, spec Spec, port int, configFilesDir string, dev specDevices) (value string, handled bool, err error) {
	if v, ok, derr := resolveClusterDeviceToken(inner, spec, dev); ok {
		return v, true, derr
	}
	// Every token below is an EXACT match only -- ${MODEL...} anything is NOT
	// a near-miss. See ExpandPlaceholders' doc comment for why the ${PORT}
	// prefix rule deliberately does not extend here.
	switch inner {
	case "PORT":
		return strconv.Itoa(port), true, nil
	case "MODEL":
		value, err = resolveModelToken(spec)
	case "HOST_GPU_IDS", "HOST_GPU_IDS_MAIN_LAST":
		value, err = resolveHostGPUIDsToken(inner, dev)
	case "CONFIG_DIR":
		value, err = resolveConfigDirToken(spec, configFilesDir)
	default:
		backend, ok := deviceBackendByToken[inner]
		if !ok {
			return "", false, nil
		}
		value, err = resolveDeviceListToken(inner, backend, dev)
	}
	if err != nil {
		return "", true, err
	}
	return value, true, nil
}

// resolveModelToken resolves ${MODEL}: the spec's upstream model.
func resolveModelToken(spec Spec) (string, error) {
	if spec.UpstreamModel == "" {
		return "", fmt.Errorf("${MODEL} cannot be resolved: this spec has no upstream_model (the owning mapping's app_model_name is empty)")
	}
	return spec.UpstreamModel, nil
}

// resolveHostGPUIDsToken resolves ${HOST_GPU_IDS} and its sibling
// ${HOST_GPU_IDS_MAIN_LAST}: HOST, not child, indices -- the name says so
// because the digits do not. The sibling lists the same host indices with the
// first declared (main) GPU moved last. Both refuse an empty list.
func resolveHostGPUIDsToken(inner string, dev specDevices) (string, error) {
	if len(dev.keys) == 0 {
		return "", fmt.Errorf("${%s} cannot be resolved: this spec declares no gpus, and an empty visible-devices value means NO device is visible, not every device", inner)
	}
	if err := dev.refuseSpanning(inner); err != nil {
		return "", err
	}
	if inner == "HOST_GPU_IDS_MAIN_LAST" {
		return hostGPUIDsMainLast(dev.hostIndices()), nil
	}
	return hostGPUIDs(dev.keys), nil
}

// resolveDeviceListToken resolves the three llama.cpp --device placeholders,
// exact-match siblings of ${HOST_GPU_IDS}: same ordered/deduped index list,
// backend-prefixed. Same empty-list refusal, on the same reasoning (an empty
// --device list selects NO device, not every device). One table-driven
// branch for the three, so the shared guard and message live once.
// ${VULKAN_DEVICES} names the renumbered Vulkan0.. devices where the agent
// injected GGML_VK_VISIBLE_DEVICES (specDevices.vulkanNames).
func resolveDeviceListToken(inner, backend string, dev specDevices) (string, error) {
	if len(dev.keys) == 0 {
		return "", fmt.Errorf("${%s} cannot be resolved: this spec declares no gpus, and an empty device list selects NO device, not every device", inner)
	}
	if backend == backendVulkan {
		names, err := dev.vulkanNames(inner)
		if err != nil {
			return "", err
		}
		return strings.Join(names, ","), nil
	}
	if err := dev.refuseSpanning(inner); err != nil {
		return "", err
	}
	return deviceList(dev.keys, backend), nil
}

// resolveConfigDirToken resolves ${CONFIG_DIR} (EXACT match only, like
// ${MODEL}/${HOST_GPU_IDS}: ${CONFIG_DIR_X} and friends are plausible
// pass-through tokens): the per-spec directory the agent provisions this
// spec's config_files into (#257), <config_files_dir>/<spec.ID> (the instance
// key for a further instance of a replicable spec, #340). NOT a secret -- it
// is an agent-chosen path the operator needs to read in the reported command
// -- so it records no secretSpan and is never masked, exactly like ${PORT}
// and ${MODEL}. No empty-value refusal: configFilesDir has a non-empty
// default at runtime, and spec.ID is the spec's identity, so the join is
// never a hole in a path.
func resolveConfigDirToken(spec Spec, configFilesDir string) (string, error) {
	if !spec.IsWSL() {
		return filepath.Join(configFilesDir, spec.ID), nil
	}
	// The child runs inside the distro, so the agent-side Windows directory
	// must be named by its /mnt/<drive> path. Joined with path, not filepath:
	// the result is a POSIX path whatever the agent's host is. An
	// untranslatable directory (UNC, or one whose .. climbs above its drive's
	// root) is a placeholder error, which the dry run reports as
	// not_permitted and a start as its last_error -- both travel to the
	// gateway, so the error names the setting and not the agent-local path,
	// which goes to the agent's own log (the rule every policy refusal
	// follows, §3.1).
	dir, err := windowsPathToWSL(configFilesDir)
	if err != nil {
		slog.Warn("runtime: config_files_dir does not map into a WSL distro", "spec", spec.ID, "error", err)
		return "", fmt.Errorf("${CONFIG_DIR} cannot be resolved for a wsl spec: the agent's config_files_dir does not map into a WSL distro (UNC paths and paths climbing above their drive's root cannot); see the agent log")
	}
	return path.Join(dir, spec.ID), nil
}

// placeholderExpander resolves the placeholders of one spec's args and env
// values (expandSpec): the spec, its port, the agent's environment and
// config-files base, and the spec's device view every device token resolves
// against.
type placeholderExpander struct {
	spec           Spec
	port           int
	configFilesDir string
	dev            specDevices
	getenv         func(string) string
}

// expand resolves every placeholder in s in one left-to-right pass over the
// ORIGINAL text, returning the result and the secret spans it recorded; the
// first placeholder that fails ends the pass with its error.
func (e placeholderExpander) expand(s string) (string, []secretSpan, error) {
	matches := placeholderPattern.FindAllStringIndex(s, -1)
	if len(matches) == 0 {
		return s, nil, nil
	}
	var b strings.Builder
	var spans []secretSpan
	copied := 0
	for _, m := range matches {
		b.WriteString(s[copied:m[0]])
		copied = m[1]
		match := s[m[0]:m[1]]
		inner := match[2 : len(match)-1] // strip "${" and "}"
		if err := e.writeToken(&b, &spans, match, inner); err != nil {
			return "", nil, err
		}
	}
	b.WriteString(s[copied:])
	return b.String(), spans, nil
}

// writeToken writes the resolution of one placeholder (match, whose text
// between "${" and "}" is inner) to b, recording a secret span in spans when
// it carries a secret. The classification order is load-bearing (see
// ExpandPlaceholders): the clear-text tokens, ${API_TOKEN}, ${AGENT_ENV:NAME},
// the PORT/AGENT_ENV near-miss refusal, and finally pass-through as literal
// text.
func (e placeholderExpander) writeToken(b *strings.Builder, spans *[]secretSpan, match, inner string) error {
	if v, handled, resolveErr := resolveNonSecretToken(inner, e.spec, e.port, e.configFilesDir, e.dev); handled {
		if resolveErr != nil {
			return resolveErr
		}
		b.WriteString(v)
		return nil
	}

	// EXACT match only, like ${MODEL}/${*_DEVICES}: a near-miss such as
	// ${API_TOKENS} is NOT resolved and passes through as literal text
	// (it does not join the PORT/AGENT_ENV near-miss guard below).
	// Unlike those clear-text siblings, ${API_TOKEN} carries a SECRET --
	// the decrypted per-mapping upstream token the gateway pushed on the
	// wire in spec.APIToken -- so it records its OWN secret span here,
	// exactly the way ${AGENT_ENV:NAME} does, so maskSecretSpans scrubs
	// it from the reported command wherever it landed. This is NOT the
	// AGENT_ENV branch: that reads the agent's OWN environment via
	// getenv; this reads a wire field, and the two must not be folded.
	// An empty spec.APIToken (mode off, app-unset, or a fail-closed
	// decrypt) is a HARD ERROR -- never a silent empty substitution.
	if inner == "API_TOKEN" {
		return e.writeAPIToken(b, spans)
	}

	if name, ok := strings.CutPrefix(inner, "AGENT_ENV:"); ok && name != "" {
		return e.writeAgentEnv(b, spans, name)
	}

	// Not a valid ${PORT} or ${AGENT_ENV:NAME}. Near-miss iff the
	// upper-cased inner text STARTS WITH one of the two supported
	// prefixes -- this also catches the empty-name ${AGENT_ENV:}
	// falling through from the case above. Anything else (including
	// text that merely CONTAINS "PORT" or "AGENT_ENV") passes
	// through untouched -- see the doc comment above for why this
	// must be a prefix match, not Contains.
	upper := strings.ToUpper(inner)
	if strings.HasPrefix(upper, "PORT") || strings.HasPrefix(upper, "AGENT_ENV") {
		return fmt.Errorf("malformed placeholder %s looks like a PORT or AGENT_ENV reference but does not match the expected syntax", match)
	}
	b.WriteString(match)
	return nil
}

// writeAPIToken writes the spec's api token, recording its secret span (see
// writeToken).
func (e placeholderExpander) writeAPIToken(b *strings.Builder, spans *[]secretSpan) error {
	if e.spec.APIToken == "" {
		return fmt.Errorf("${API_TOKEN} cannot be resolved: no api_token was provided for this spec (mode off, app-unset, or a fail-closed decrypt)")
	}
	start := b.Len()
	b.WriteString(e.spec.APIToken)
	*spans = append(*spans, secretSpan{start: start, end: b.Len(), name: "API_TOKEN", mask: "${API_TOKEN}"})
	return nil
}

// writeAgentEnv writes the value of the agent's own environment variable name
// for ${AGENT_ENV:NAME}, recording its secret span.
func (e placeholderExpander) writeAgentEnv(b *strings.Builder, spans *[]secretSpan, name string) error {
	// CASE-INSENSITIVE, and that is a security property, not a
	// nicety (S1). The refusal decides whether a
	// gateway-supplied spec may read the agent's OWN namespace;
	// the LOOKUP it guards is os.Getenv, which on Windows is
	// GetEnvironmentVariableW and resolves case-INSENSITIVELY.
	// A case-sensitive guard in front of a case-insensitive
	// lookup is not a guard: ${AGENT_ENV:op_agent_token} walked
	// straight past it and received OP_AGENT_TOKEN -- the
	// agent's gateway bearer credential, which authenticates the
	// certificate endpoint that issues a private key. The value
	// then has a ready path back to the gateway even without
	// network egress from the child, because a model server that
	// echoes its argv (vLLM and llama.cpp both do) and then
	// exits non-zero has that line captured into
	// LastError.StderrTail and reported upward. (Since #430
	// a LITERAL echo of a resolved secret is masked in the
	// child's output -- secret_mask.go -- but any encoded or
	// reshaped form is not, so this refusal stays the guard.)
	//
	// Deliberately folded on unix too, where a variable named
	// "op_agent_token" IS distinct from "OP_AGENT_TOKEN":
	// refusing that hypothetical is the safe direction, and one
	// rule on every platform is the only version a reader can
	// check. Note the near-miss classifier in writeToken
	// already upper-cases before comparing -- the asymmetry was
	// visible inside the one function this code was part of.
	if strings.HasPrefix(strings.ToUpper(name), agentOwnEnvPrefix) {
		return fmt.Errorf("agent environment variable %q is in the agent's own %s namespace and may not be read via ${AGENT_ENV:...} (this would let a gateway-supplied spec exfiltrate the agent's own credentials)", name, agentOwnEnvPrefix)
	}
	val := e.getenv(name)
	if val == "" {
		return fmt.Errorf("required agent environment variable %q is not set (referenced via ${AGENT_ENV:%s})", name, name)
	}
	// The ONE place a secret enters a resolved string, and
	// therefore the one place its extent can be recorded exactly.
	start := b.Len()
	b.WriteString(val)
	*spans = append(*spans, secretSpan{start: start, end: b.Len(), name: name, mask: "${AGENT_ENV:" + name + "}"})
	return nil
}

// checkSpecEnv refuses a spec env that sets an agent-owned name, and the two
// set_visible_devices traps, before anything is built (expandSpec). envKeys are
// the spec's env keys, sorted.
func checkSpecEnv(spec Spec, envKeys []string, gpuIDs string) error {
	// Every baseEnvNames entry is agent-owned, not spec-negotiable: refuse
	// outright rather than let a spec silently override one (see
	// docs/architecture/cross-cutting/agent-runtime-manager.md §3.2's
	// PATH/HOME/etc. reservation, and baseEnvNames for why the reservation
	// set IS the base set rather than a copy of it that can drift). This is
	// checked unconditionally, even when the
	// agent's own environment defines none of them, because the rule is
	// about which party controls these keys, not about detecting an actual
	// collision.
	for _, k := range envKeys {
		// Case-insensitive for the same reason as the AGENT_ENV guard
		// (writeAgentEnv, S2): on Windows the native spelling is "Path", and os/exec
		// deduplicates the child's environment case-insensitively there --
		// so a spec key of "Path" passed this reservation and then WON
		// against the agent-provided PATH, handing a gateway-supplied spec
		// exactly the control over library and helper-binary resolution
		// this rule exists to keep agent-side. Refusing a lowercase "path"
		// on unix, where it is a different variable, is the safe direction.
		// The same fold is what makes the Windows names here meaningful at
		// all: a spec key of "SystemRoot" -- the ONLY spelling a Windows
		// operator would ever type -- is a DLL-resolution hijack of exactly
		// the class this reservation exists to close, and an unfolded
		// comparison against "SYSTEMROOT" would wave it through.
		if slices.Contains(baseEnvNames, strings.ToUpper(k)) {
			return fmt.Errorf("runtime: spec env %q is reserved for the agent-provided base environment and may not be set by a spec", k)
		}
	}

	// A WSL spec additionally may not set the variables the WSL launcher owns
	// (see wslOwnedEnvNames); same case-fold as above.
	if spec.IsWSL() {
		for _, k := range envKeys {
			if slices.Contains(wslOwnedEnvNames, strings.ToUpper(k)) {
				return fmt.Errorf("runtime: spec env %q is owned by the agent's WSL launcher and may not be set by a wsl spec", k)
			}
		}
	}

	// Trap 3, and trap 1, in that order -- both BEFORE any value is built, so
	// a spec that can never launch fails on the same validate-before-acquire
	// path as every other refusal here (startProcess's dry run reaches this
	// code before grabEphemeralPort). Both are vendor-independent; see the
	// SetVisibleDevices section of ExpandPlaceholders' doc comment for why.
	if spec.SetVisibleDevices {
		for _, k := range envKeys {
			if slices.Contains(visibleDevicesOwnedVars, strings.ToUpper(k)) {
				return fmt.Errorf("runtime: spec env %q conflicts with set_visible_devices: this spec both asks the agent to set the gpu visibility variable and sets one by hand, and the two cannot be resolved into a single unambiguous answer -- turn set_visible_devices off, or remove the env entry", k)
			}
		}
		if gpuIDs == "" {
			return fmt.Errorf("runtime: set_visible_devices is on but this spec declares no gpus: an empty visible-devices value means NO device is visible, not every device, so the child would see no gpu at all -- add the gpu rows this model runs on, or turn set_visible_devices off")
		}
	}
	return nil
}

// agentBaseEnv is the agent-provided block of a child's environment, in order:
// baseEnvNames from the agent's OWN environment, each only if actually present
// -- never fabricated, and never the agent's full environment (see
// expandSpec's doc comment); which of them exist is what makes this list
// correct on both platform families (see baseEnvNames). Then the agent-owned
// visibility variable: it joins the agent-provided block, not the spec block,
// because that is what it is -- a value this agent computed from local
// hardware. It cannot collide with a spec key: checkSpecEnv's conflict
// refusal is what guarantees that, exactly as the baseEnvNames reservation
// guarantees it for PATH. visVar and visValue are the per-spec plan's
// variable (specDevices.visibility); a "" name means none (Apple, an
// unrecognised stack, or no injection): nothing is added and the child's
// environment is byte-identical to the SetVisibleDevices-off one. Last, a
// cluster head runs with the RPC backend's collective communication off: it is
// unsupported across rpc-server members, and agent-owned like the visibility
// variable.
//
// After that come the mirror entries (mirror, ManagerOptions.MirrorEnv: the
// agent's clientcfg.Env), only clientcfg.EnvNames, each name once. Unlike
// the variables above they are defaults, not reservations: an entry whose
// name the spec's own env sets (in any case spelling) is dropped, so the
// spec wins and the child sees the name once. They are never added to
// baseEnvNames.
func agentBaseEnv(spec Spec, visVar, visValue string, getenv func(string) string, mirror []string) []string {
	env := make([]string, 0, len(baseEnvNames)+2+len(mirror))
	for _, name := range baseEnvNames {
		if v := getenv(name); v != "" {
			env = append(env, name+"="+v)
		}
	}
	if visVar != "" {
		env = append(env, visVar+"="+visValue)
	}
	if spec.IsClusterHead() {
		env = append(env, "GGML_RPC_NO_COMM=1")
	}
	return append(env, mirrorEntries(spec, mirror)...)
}

// mirrorEntries are the entries of mirror whose name is one of
// clientcfg.EnvNames and not set by spec.Env (case-insensitively), in order,
// each name once (the first wins). Anything else is dropped silently: the
// list is the agent's own.
func mirrorEntries(spec Spec, mirror []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, kv := range mirror {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || seen[k] || !slices.Contains(clientcfg.EnvNames, k) || specSetsEnv(spec, k) {
			continue
		}
		seen[k] = true
		out = append(out, kv)
	}
	return out
}

// specSetsEnv reports whether spec.Env sets name in any case spelling.
func specSetsEnv(spec Spec, name string) bool {
	for k := range spec.Env {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

// expandSpec is ExpandPlaceholders' worker. Everything in ExpandPlaceholders'
// doc comment describes this function; the exported wrapper exists only
// because most callers want nothing but the argv and environment.
//
// The single pass over the ORIGINAL text, and the classification order inside
// it, are unchanged from the version that used ReplaceAllStringFunc -- both
// properties are load-bearing fixes from prior rounds (see the doc comment).
// The rewrite to an index walk is what makes the substitution's byte offsets
// observable; it changes no classification and no error. A failing match
// returns immediately rather than setting a first-error and walking on, which
// yields the identical error because the walk was, and is, left to right.
// topo is the host's GPU topology (owner.topology), from which the per-spec
// device plan decides the visibility variable and the device tokens.
//
// mirror is the agent's mirror environment for this launch (see
// agentBaseEnv); nil means none.
func expandSpec(spec Spec, port int, topo GPUTopology, getenv func(string) string, configFilesDir string, mirror []string) (expandedSpec, error) {
	dev := newSpecDevices(spec, topo)
	if err := dev.mixedHostRefusal(spec); err != nil {
		return expandedSpec{}, err
	}

	expand := placeholderExpander{spec: spec, port: port, configFilesDir: configFilesDir, dev: dev, getenv: getenv}.expand

	expandedArgs := make([]string, len(spec.Args))
	argSpans := make([][]secretSpan, len(spec.Args))
	for i, a := range spec.Args {
		v, spans, expandErr := expand(a)
		if expandErr != nil {
			return expandedSpec{}, fmt.Errorf("runtime: expand arg %d: %w", i, expandErr)
		}
		expandedArgs[i] = v
		argSpans[i] = spans
	}

	envKeys := make([]string, 0, len(spec.Env))
	for k := range spec.Env {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)

	if err := checkSpecEnv(spec, envKeys, hostGPUIDs(dev.keys)); err != nil {
		return expandedSpec{}, err
	}
	visVar, visValue, err := dev.visibility(spec)
	if err != nil {
		return expandedSpec{}, err
	}

	// Minimal base: the agent-provided block (agentBaseEnv, the mirror
	// defaults last), then the spec's own entries.
	base := agentBaseEnv(spec, visVar, visValue, getenv, mirror)
	resultEnv := make([]string, 0, len(envKeys)+len(base))
	// Index-aligned with resultEnv throughout: every append below appends to
	// all three, so a later reader can never be off by one between a value
	// and its provenance.
	resultSpans := make([][]secretSpan, 0, cap(resultEnv))
	fromSpec := make([]bool, 0, cap(resultEnv))
	for _, kv := range base {
		resultEnv = append(resultEnv, kv)
		resultSpans = append(resultSpans, nil)
		fromSpec = append(fromSpec, false)
	}
	for _, k := range envKeys {
		v, spans, expandErr := expand(spec.Env[k])
		if expandErr != nil {
			return expandedSpec{}, fmt.Errorf("runtime: expand env %s: %w", k, expandErr)
		}
		// Shift into the final "KEY=value" form so every offset in
		// expandedSpec means the same thing: a range of the string as it
		// appears in env.
		shift := len(k) + 1
		for i := range spans {
			spans[i].start += shift
			spans[i].end += shift
		}
		resultEnv = append(resultEnv, k+"="+v)
		resultSpans = append(resultSpans, spans)
		fromSpec = append(fromSpec, true)
	}

	return expandedSpec{
		args:        expandedArgs,
		env:         resultEnv,
		argSpans:    argSpans,
		envSpans:    resultSpans,
		envFromSpec: fromSpec,
	}, nil
}
