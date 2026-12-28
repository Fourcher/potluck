package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// GPU describes one graphics device. Usable means llama.cpp's prebuilt binaries can run on it.
type GPU struct {
	Name      string `json:"name"`
	Vendor    string `json:"vendor"`
	VRAMTotal uint64 `json:"vramTotal"`
	VRAMFree  uint64 `json:"vramFree"`
	Unified   bool   `json:"unified"` // shares system RAM (Apple Silicon)
	Usable    bool   `json:"usable"`
	Backend   string `json:"backend"` // which engine build drives it: cuda | vulkan | metal
	// ComputeCap is an NVIDIA card's compute capability (6.1, 7.5, 8.6...), 0 when unknown.
	ComputeCap float64 `json:"computeCap,omitempty"`
}

// Limits is how hard a computer is allowed to work: the "pedal".
type Limits struct {
	Pedal         int    `json:"pedal"`                   // 0-100: share of memory and CPU cores offered
	Enabled       bool   `json:"enabled"`                 // off = never used
	SchedOn       bool   `json:"schedOn"`                 // only work between SchedStart and SchedEnd
	SchedStart    string `json:"schedStart"`              // "22:00"
	SchedEnd      string `json:"schedEnd"`                // "07:00"
	ReserveMiB    int    `json:"reserveMiB,omitempty"`    // optional RAM reserve override in MiB (0 = default, <0 = no pre-reserve)
	FullMemory    bool   `json:"fullMemory,omitempty"`    // true = skip pre-reserve and rely on guard.go watchdog
	IgnoreThermal bool   `json:"ignoreThermal,omitempty"` // true = allow work even when macOS CPU_Speed_Limit < 60%
}

func defaultLimits(isMain bool) Limits {
	l := Limits{Pedal: 100, Enabled: true, SchedStart: "22:00", SchedEnd: "07:00"}
	if isMain {
		l.Enabled = false // the main computer coordinates; it only lends muscle if you turn it on
		l.Pedal = 50
	}
	return l
}

// ActiveNow says whether the computer may be used at this moment.
func (l Limits) ActiveNow(now time.Time) bool {
	if !l.Enabled || l.Pedal <= 0 {
		return false
	}
	if !l.SchedOn {
		return true
	}
	parse := func(s string) int {
		p := strings.Split(s, ":")
		if len(p) != 2 {
			return -1
		}
		h, e1 := strconv.Atoi(p[0])
		m, e2 := strconv.Atoi(p[1])
		if e1 != nil || e2 != nil {
			return -1
		}
		return h*60 + m
	}
	s, e, n := parse(l.SchedStart), parse(l.SchedEnd), now.Hour()*60+now.Minute()
	if s < 0 || e < 0 || s == e {
		return true
	}
	if s < e {
		return n >= s && n < e
	}
	return n >= s || n < e // window crosses midnight
}

// NodeInfo is what a computer reports about itself.
type NodeInfo struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	OS      string `json:"os"`
	OSName  string `json:"osName"`
	Arch    string `json:"arch"`
	CPU     string `json:"cpu"`
	Cores   int    `json:"cores"`
	Threads int    `json:"threads"`
	// PerfThreads is the number of hardware threads on the fast cores of a processor that
	// mixes fast and slow cores; 0 when all cores are alike or it is not known.
	PerfThreads int `json:"perfThreads,omitempty"`
	// PerfCores: how many fast cores those threads run on (one thread per core is what the
	// engine wants when hyper-threads measured slower).
	PerfCores int    `json:"perfCores,omitempty"`
	RAMTotal  uint64 `json:"ramTotal"`
	RAMAvail  uint64 `json:"ramAvail"`
	GPUs      []GPU  `json:"gpus"`
	DiskFree  uint64 `json:"diskFree"`
	Musl      bool   `json:"musl"`
	Version   string `json:"version"`
	Limits    Limits `json:"limits"`
	// HeldBytes is model memory this app's own processes hold right now, so that planning a
	// restart does not count it as "in use by something else".
	HeldBytes uint64 `json:"heldBytes"`
	// SpeedLimit is the share of its full processor speed the system lets this computer run
	// at, in percent (0 when not known). macOS lowers it after the computer overheats: seen
	// 2026-11-28 on an Intel MacBook Pro after three "Dark Wake Thermal Emergency" sleeps, held
	// at 20%, where a crew model read 3.3 words a second against 13 to 15 on a like laptop.
	SpeedLimit int `json:"speedLimit,omitempty"`
	// MagnitudePath is non-empty when the optional Magnitude MoE backend binary is available on this node.
	MagnitudePath string `json:"magnitudePath,omitempty"`
	// MLXPath is non-empty when an Apple Silicon MLX backend (omlx / mlx_lm.server / mlx-lm) is available.
	MLXPath string `json:"mlxPath,omitempty"`
}

// throttled says why a computer is too slowed down to be given work now, or "" when it is not
// (or when the user opted to override thermal lockouts via Limits.IgnoreThermal).
func (n NodeInfo) throttled() string {
	if n.Limits.IgnoreThermal {
		return ""
	}
	if n.SpeedLimit > 0 && n.SpeedLimit < 60 {
		return fmt.Sprintf("%s is held at %d%% of its processor speed by the system, usually after it overheated; "+
			"give it air (lid open, on a hard surface) and it recovers", n.Name, n.SpeedLimit)
	}
	return ""
}

var (
	cpuSpeedLimitRe = regexp.MustCompile(`CPU_Speed_Limit\s*=\s*(\d+)`)
	vmStatPageRe    = regexp.MustCompile(`page size of (\d+) bytes`)
	vmStatKeyRes    = []*regexp.Regexp{
		regexp.MustCompile(`Pages free:\s+(\d+)`),
		regexp.MustCompile(`Pages inactive:\s+(\d+)`),
		regexp.MustCompile(`Pages speculative:\s+(\d+)`),
	}
	memPressureFreeRe = regexp.MustCompile(`free percentage: (\d+)%`)
)

// speedLimit reads macOS's processor speed cap from "pmset -g therm" (CPU_Speed_Limit = 20).
func speedLimit(out string) int {
	if m := cpuSpeedLimitRe.FindStringSubmatch(out); m != nil {
		v, _ := strconv.Atoi(m[1])
		return v
	}
	return 0
}

func run(timeout time.Duration, name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	hideWindow(cmd)
	out, _ := cmd.Output()
	return strings.TrimSpace(string(out))
}

func readFile(path string) string { b, _ := os.ReadFile(path); return string(b) }

// countCPUList counts the processors in a kernel list such as "0-7" or "0-3,8,10-11".
// cpuList expands a list such as "0-3,8" into its CPU numbers.
func cpuList(s string) []int {
	var out []int
	for _, part := range strings.Split(strings.TrimSpace(s), ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(strings.TrimSpace(lo))
		if err != nil {
			continue
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(strings.TrimSpace(hi)); err != nil {
				continue
			}
		}
		for c := a; c <= b; c++ {
			out = append(out, c)
		}
	}
	return out
}

// fastCores counts the physical cores behind a list of CPUs (hyper-threads of one core share
// its thread_siblings_list).
func fastCores(list string) int {
	seen := map[string]bool{}
	for _, c := range cpuList(list) {
		sib := strings.TrimSpace(readFile(fmt.Sprintf("/sys/devices/system/cpu/cpu%d/topology/thread_siblings_list", c)))
		if sib == "" {
			sib = strconv.Itoa(c)
		}
		seen[sib] = true
	}
	return len(seen)
}

func countCPUList(s string) int {
	n := 0
	for _, part := range strings.Split(strings.TrimSpace(s), ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(strings.TrimSpace(lo))
		if err != nil {
			continue
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(strings.TrimSpace(hi)); err != nil {
				continue
			}
		}
		if b >= a {
			n += b - a + 1
		}
	}
	return n
}

// staticInfo collects the facts that do not change while running. It can take a second or two.
func staticInfo(dataDir string) NodeInfo {
	n := NodeInfo{OS: runtime.GOOS, Arch: runtime.GOARCH, Threads: runtime.NumCPU(), Cores: runtime.NumCPU(), Version: version}
	host, _ := os.Hostname()
	n.Name = strings.TrimSuffix(host, ".local")
	switch runtime.GOOS {
	case "linux":
		n.OSName = "Linux"
		for _, line := range strings.Split(readFile("/etc/os-release"), "\n") {
			if strings.HasPrefix(line, "PRETTY_NAME=") {
				n.OSName = strings.Trim(strings.TrimPrefix(line, "PRETTY_NAME="), `"`)
			}
		}
		cores := map[string]bool{}
		phys := ""
		for _, line := range strings.Split(readFile("/proc/cpuinfo"), "\n") {
			k, v, _ := strings.Cut(line, ":")
			k, v = strings.TrimSpace(k), strings.TrimSpace(v)
			switch k {
			case "model name":
				if n.CPU == "" {
					n.CPU = v
				}
			case "physical id":
				phys = v
			case "core id":
				cores[phys+":"+v] = true
			}
		}
		if len(cores) > 0 {
			n.Cores = len(cores)
		}
		// Intel processors with two kinds of cores list the fast ones here.
		if fast := countCPUList(readFile("/sys/devices/cpu_core/cpus")); fast > 0 && fast < n.Threads && readFile("/sys/devices/cpu_atom/cpus") != "" {
			n.PerfThreads = fast
			n.PerfCores = fastCores(readFile("/sys/devices/cpu_core/cpus"))
		}
		if n.CPU == "" {
			n.CPU = runtime.GOARCH + " processor"
		}
		musl, _ := filepath.Glob("/lib/ld-musl-*")
		glibc := false
		for _, p := range []string{"/lib64/ld-linux-x86-64.so.2", "/lib/x86_64-linux-gnu/ld-linux-x86-64.so.2", "/lib/ld-linux-aarch64.so.1", "/lib/aarch64-linux-gnu/ld-linux-aarch64.so.1"} {
			if _, err := os.Stat(p); err == nil {
				glibc = true
			}
		}
		n.Musl = len(musl) > 0 && !glibc
		n.GPUs = append(n.GPUs, linuxAMDGPUs(n.Musl)...)
		if out := run(4*time.Second, "lspci"); out != "" && len(n.GPUs) == 0 {
			re := regexp.MustCompile(`(?i)(VGA compatible controller|3D controller|Display controller): (.+)`)
			for _, m := range re.FindAllStringSubmatch(out, -1) {
				n.GPUs = append(n.GPUs, GPU{Name: strings.TrimSpace(regexp.MustCompile(` \(rev .+\)$`).ReplaceAllString(m[2], "")), Vendor: vendorOf(m[2])})
			}
		}
	case "darwin":
		n.OSName = "macOS " + run(3*time.Second, "sw_vers", "-productVersion")
		n.CPU = run(3*time.Second, "sysctl", "-n", "machdep.cpu.brand_string")
		if c, err := strconv.Atoi(run(3*time.Second, "sysctl", "-n", "hw.physicalcpu")); err == nil && c > 0 {
			n.Cores = c
		}
		if m, err := strconv.ParseUint(run(3*time.Second, "sysctl", "-n", "hw.memsize"), 10, 64); err == nil {
			n.RAMTotal = m
		}
		if runtime.GOARCH == "arm64" {
			n.GPUs = []GPU{{Name: "Apple GPU (Metal)", Vendor: "apple", Unified: true, Usable: true, Backend: "metal", VRAMTotal: n.RAMTotal}}
		} else {
			out := run(8*time.Second, "system_profiler", "SPDisplaysDataType")
			for _, m := range regexp.MustCompile(`Chipset Model: (.+)`).FindAllStringSubmatch(out, -1) {
				n.GPUs = append(n.GPUs, GPU{Name: strings.TrimSpace(m[1]), Vendor: vendorOf(m[1])}) // not usable: Intel Mac builds are CPU-only
			}
		}
	case "windows":
		// Video memory comes from the display adapters' registry entries: the usual WMI field
		// stops at 4 GB.
		ps := `$os=Get-CimInstance Win32_OperatingSystem;$cpu=Get-CimInstance Win32_Processor|Select-Object -First 1;` +
			`$g=@(Get-CimInstance Win32_VideoController|ForEach-Object{$_.Name});` +
			`$v=@(Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Class\{4d36e968-e325-11ce-bfc1-08002be10318}\0*' -ErrorAction SilentlyContinue|Where-Object{$_.DriverDesc}|ForEach-Object{@{name=[string]$_.DriverDesc;mem=[string]$_.'HardwareInformation.qwMemorySize'}});` +
			`@{os=$os.Caption;cpu=$cpu.Name;cores=[int](Get-CimInstance Win32_Processor|Measure-Object NumberOfCores -Sum).Sum;gpus=$g;vram=$v}|ConvertTo-Json -Compress -Depth 4`
		var w struct {
			OS    string   `json:"os"`
			CPU   string   `json:"cpu"`
			Cores int      `json:"cores"`
			GPUs  []string `json:"gpus"`
			VRAM  []struct {
				Name string `json:"name"`
				Mem  string `json:"mem"`
			} `json:"vram"`
		}
		_ = json.Unmarshal([]byte(run(20*time.Second, "powershell", "-NoProfile", "-NonInteractive", "-Command", ps)), &w)
		n.OSName, n.CPU = strings.TrimSpace(strings.TrimPrefix(w.OS, "Microsoft ")), strings.TrimSpace(w.CPU)
		if w.Cores > 0 {
			n.Cores = w.Cores
		}
		for _, g := range w.GPUs {
			if !regexp.MustCompile(`(?i)virtual|remote|basic|meta `).MatchString(g) {
				gpu := GPU{Name: g, Vendor: vendorOf(g)}
				for _, v := range w.VRAM {
					if mem, err := strconv.ParseUint(v.Mem, 10, 64); err == nil && v.Name == g {
						gpu.VRAMTotal = mem
					}
				}
				// AMD and Intel cards with real video memory of their own run through Vulkan.
				// Graphics built into the processor share the computer's RAM, so they add nothing.
				if (gpu.Vendor == "amd" || gpu.Vendor == "intel") && gpu.VRAMTotal >= 3<<30 && runtime.GOARCH == "amd64" {
					gpu.Usable, gpu.Backend, gpu.VRAMFree = true, "vulkan", gpu.VRAMTotal-(gpu.VRAMTotal/10)
				}
				n.GPUs = append(n.GPUs, gpu)
			}
		}
		if n.OSName == "" {
			n.OSName = "Windows"
		}
	default:
		n.OSName, n.CPU = runtime.GOOS, runtime.GOARCH+" processor"
	}
	// NVIDIA cards: nvidia-smi gives real memory numbers and tells us the driver works.
	if nv := nvidiaGPUs(); len(nv) > 0 {
		var keep []GPU
		for _, g := range n.GPUs {
			if g.Vendor != "nvidia" {
				keep = append(keep, g)
			}
		}
		n.GPUs = append(nv, keep...)
	}
	n.refresh(dataDir)
	return n
}

// vulkanReady says whether this Linux can run the Vulkan build of the engine.
func vulkanReady(musl bool) bool {
	if runtime.GOOS != "linux" || musl || runtime.GOARCH != "amd64" {
		return false
	}
	for _, pat := range []string{"/usr/lib/x86_64-linux-gnu/libvulkan.so.1", "/usr/lib64/libvulkan.so.1", "/usr/lib/libvulkan.so.1"} {
		if _, err := os.Stat(pat); err == nil {
			return true
		}
	}
	return false
}

// linuxAMDGPUs reads AMD cards' video memory from the kernel driver.
func linuxAMDGPUs(musl bool) []GPU {
	var out []GPU
	cards, _ := filepath.Glob("/sys/class/drm/card[0-9]/device")
	for _, c := range cards {
		if strings.TrimSpace(readFile(filepath.Join(c, "vendor"))) != "0x1002" {
			continue
		}
		total, _ := strconv.ParseUint(strings.TrimSpace(readFile(filepath.Join(c, "mem_info_vram_total"))), 10, 64)
		used, _ := strconv.ParseUint(strings.TrimSpace(readFile(filepath.Join(c, "mem_info_vram_used"))), 10, 64)
		g := GPU{Name: "AMD Radeon graphics card", Vendor: "amd", VRAMTotal: total}
		if total >= 3<<30 && vulkanReady(musl) {
			var free uint64
			if total > used {
				free = total - used
			}
			g.Usable, g.Backend, g.VRAMFree = true, "vulkan", free
		}
		out = append(out, g)
	}
	return out
}

func vendorOf(name string) string {
	l := strings.ToLower(name)
	switch {
	case strings.Contains(l, "nvidia"), strings.Contains(l, "geforce"), strings.Contains(l, "quadro"):
		return "nvidia"
	case strings.Contains(l, "amd"), strings.Contains(l, "radeon"):
		return "amd"
	case strings.Contains(l, "intel"):
		return "intel"
	case strings.Contains(l, "apple"):
		return "apple"
	}
	return "other"
}

func nvidiaGPUs() []GPU {
	if _, err := exec.LookPath("nvidia-smi"); err != nil {
		return nil
	}
	out := run(6*time.Second, "nvidia-smi", "--query-gpu=name,memory.total,memory.free", "--format=csv,noheader,nounits")
	var gpus []GPU
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, ",")
		if len(f) != 3 {
			continue
		}
		total, e1 := strconv.ParseUint(strings.TrimSpace(f[1]), 10, 64)
		free, e2 := strconv.ParseUint(strings.TrimSpace(f[2]), 10, 64)
		if e1 != nil || e2 != nil {
			continue
		}
		g := GPU{Name: "NVIDIA " + strings.TrimPrefix(strings.TrimSpace(f[0]), "NVIDIA "), Vendor: "nvidia", VRAMTotal: total << 20, VRAMFree: free << 20}
		switch {
		case runtime.GOOS == "windows" && runtime.GOARCH == "amd64":
			g.Usable, g.Backend = true, "cuda"
		case vulkanReady(len(muslLoaders()) > 0):
			g.Usable, g.Backend = true, "vulkan" // on Linux the Vulkan build needs nothing beyond the driver
		}
		gpus = append(gpus, g)
	}
	// Asked separately: drivers too old to know the field would fail the whole query above.
	if len(gpus) > 0 {
		caps := strings.Split(strings.TrimSpace(run(6*time.Second, "nvidia-smi", "--query-gpu=compute_cap", "--format=csv,noheader")), "\n")
		for i := range gpus {
			if i < len(caps) {
				if c, err := strconv.ParseFloat(strings.TrimSpace(caps[i]), 64); err == nil {
					gpus[i].ComputeCap = c
				}
			}
		}
	}
	return gpus
}

// refresh updates the numbers that move: free memory, free video memory, free disk.
func (n *NodeInfo) refresh(dataDir string) {
	switch runtime.GOOS {
	case "linux":
		for _, line := range strings.Split(readFile("/proc/meminfo"), "\n") {
			f := strings.Fields(line)
			if len(f) < 2 {
				continue
			}
			v, _ := strconv.ParseUint(f[1], 10, 64)
			switch f[0] {
			case "MemTotal:":
				n.RAMTotal = v << 10
			case "MemAvailable:":
				n.RAMAvail = v << 10
			}
		}
	case "darwin":
		out := run(3*time.Second, "vm_stat")
		page := uint64(4096)
		if m := vmStatPageRe.FindStringSubmatch(out); m != nil {
			page, _ = strconv.ParseUint(m[1], 10, 64)
		}
		var pages uint64
		for _, re := range vmStatKeyRes {
			if m := re.FindStringSubmatch(out); m != nil {
				v, _ := strconv.ParseUint(m[1], 10, 64)
				pages += v
			}
		}
		n.RAMAvail = pages * page
		n.SpeedLimit = speedLimit(run(3*time.Second, "pmset", "-g", "therm"))
		// macOS can reclaim far more than those page counts suggest (compressed and cached
		// memory); its own "free percentage" is the better guide when it is higher.
		if m := memPressureFreeRe.FindStringSubmatch(run(3*time.Second, "memory_pressure")); m != nil {
			pct, _ := strconv.ParseUint(m[1], 10, 64)
			if est := n.RAMTotal / 100 * pct; est > n.RAMAvail {
				n.RAMAvail = est
			}
		}
	default:
		if total, avail, ok := sysMem(); ok {
			n.RAMTotal, n.RAMAvail = total, avail
		}
	}
	hasNvidia := false
	for _, g := range n.GPUs {
		if g.Vendor == "nvidia" && g.Usable {
			hasNvidia = true
		}
	}
	if hasNvidia {
		if nv := nvidiaGPUs(); len(nv) > 0 {
			var keep []GPU
			for _, g := range n.GPUs {
				if !(g.Vendor == "nvidia" && g.Usable) {
					keep = append(keep, g)
				}
			}
			n.GPUs = append(nv, keep...)
		}
	}
	if runtime.GOOS == "linux" {
		for _, fresh := range linuxAMDGPUs(n.Musl) {
			for i := range n.GPUs {
				if n.GPUs[i].Vendor == "amd" && n.GPUs[i].VRAMTotal == fresh.VRAMTotal {
					n.GPUs[i].VRAMFree = fresh.VRAMFree
				}
			}
		}
	}
	for i := range n.GPUs {
		if n.GPUs[i].Unified {
			// The graphics chip shares the RAM but may only hold part of it (see metal.go).
			lim := metalLimit(n.RAMTotal)
			n.GPUs[i].VRAMTotal, n.GPUs[i].VRAMFree = min(n.RAMTotal, lim), min(n.RAMAvail, lim)
		}
	}
	n.DiskFree = diskFree(dataDir)
}

// usableGPU returns the first GPU llama.cpp can use on this computer, if any.
func (n *NodeInfo) usableGPU() *GPU {
	for i := range n.GPUs {
		if n.GPUs[i].Usable {
			return &n.GPUs[i]
		}
	}
	return nil
}

func muslLoaders() []string {
	m, _ := filepath.Glob("/lib/ld-musl-*")
	glibc := false
	for _, p := range []string{"/lib64/ld-linux-x86-64.so.2", "/lib/x86_64-linux-gnu/ld-linux-x86-64.so.2", "/lib/ld-linux-aarch64.so.1", "/lib/aarch64-linux-gnu/ld-linux-aarch64.so.1"} {
		if _, err := os.Stat(p); err == nil {
			glibc = true
		}
	}
	if glibc {
		return nil
	}
	return m
}
