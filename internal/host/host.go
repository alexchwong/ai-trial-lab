// Package host collects host capabilities used for compatibility checks
// and size previews. Missing measurements are reported as unknown.
package host

import (
	"bufio"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/alexchwong/ai-trial-lab/internal/config"
)

// Capabilities describes the machine the supervisor runs on.
type Capabilities struct {
	OS              string   `json:"os"`
	Arch            string   `json:"arch"`
	WSL             bool     `json:"wsl"`
	CPUModel        string   `json:"cpu_model,omitempty"`
	CPUs            int      `json:"cpus"`
	InstructionSets []string `json:"instruction_sets"`
	RAMMiB          int64    `json:"ram_mib"`      // 0 = unknown
	AvailRAMMiB     int64    `json:"avail_ram_mib"`
	GPU             string   `json:"gpu"`          // none, nvidia, apple, unknown
	DataFreeMiB     int64    `json:"data_free_mib"`
	HostFreeMiB     int64    `json:"host_free_mib,omitempty"` // Windows drive when in WSL
}

// Detect gathers capabilities. dataDir is measured for free space.
func Detect(dataDir string) Capabilities {
	c := Capabilities{OS: runtime.GOOS, Arch: runtime.GOARCH, WSL: config.IsWSL(), CPUs: runtime.NumCPU(), GPU: "unknown"}
	if c.WSL {
		c.OS = "windows" // the user's platform; the supervisor runs in the WSL distro
	}
	switch runtime.GOOS {
	case "linux":
		c.CPUModel, c.InstructionSets = linuxCPU()
		c.RAMMiB, c.AvailRAMMiB = linuxMem()
		c.GPU = linuxGPU()
	case "darwin":
		c.CPUModel = sysctl("machdep.cpu.brand_string")
		if n, err := strconv.ParseInt(sysctl("hw.memsize"), 10, 64); err == nil {
			c.RAMMiB = n >> 20
		}
		if runtime.GOARCH == "arm64" {
			c.InstructionSets = []string{"neon"}
			c.GPU = "apple"
		} else {
			c.InstructionSets = darwinX86Flags()
			c.GPU = "none"
		}
	}
	c.DataFreeMiB = FreeMiB(dataDir)
	if c.WSL {
		c.HostFreeMiB = FreeMiB("/mnt/c")
	}
	return c
}

// FreeMiB returns available MiB on the filesystem holding path (0 = unknown).
func FreeMiB(path string) int64 {
	var st syscall.Statfs_t
	for p := path; p != ""; {
		if err := syscall.Statfs(p, &st); err == nil {
			return int64(st.Bavail) * int64(st.Bsize) >> 20
		}
		i := strings.LastIndex(p, "/")
		if i <= 0 {
			break
		}
		p = p[:i]
	}
	return 0
}

func linuxCPU() (string, []string) {
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return "", nil
	}
	defer f.Close()
	var model string
	var sets []string
	want := map[string]bool{"avx": true, "avx2": true, "avx512f": true, "fma": true, "f16c": true, "sse4_2": true, "asimd": true, "sve": true, "avx_vnni": true}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		switch k {
		case "model name":
			if model == "" {
				model = strings.TrimSpace(v)
			}
		case "flags", "Features":
			if sets == nil {
				for _, fl := range strings.Fields(v) {
					if want[fl] {
						sets = append(sets, fl)
					}
				}
			}
		}
	}
	return model, sets
}

func linuxMem() (int64, int64) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	var total, avail int64
	for _, l := range strings.Split(string(b), "\n") {
		fs := strings.Fields(l)
		if len(fs) < 2 {
			continue
		}
		n, _ := strconv.ParseInt(fs[1], 10, 64)
		switch fs[0] {
		case "MemTotal:":
			total = n >> 10
		case "MemAvailable:":
			avail = n >> 10
		}
	}
	return total, avail
}

func linuxGPU() string {
	if _, err := os.Stat("/dev/nvidia0"); err == nil {
		return "nvidia"
	}
	if _, err := os.Stat("/dev/dxg"); err == nil {
		return "unknown" // WSL GPU paravirtualisation present; capability not probed
	}
	return "none"
}

func sysctl(name string) string {
	out, err := exec.Command("/usr/sbin/sysctl", "-n", name).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func darwinX86Flags() []string {
	var sets []string
	all := strings.ToLower(sysctl("machdep.cpu.features") + " " + sysctl("machdep.cpu.leaf7_features"))
	for _, f := range []string{"avx1.0", "avx2", "fma", "avx512f", "sse4.2"} {
		if strings.Contains(all, f) {
			sets = append(sets, strings.ReplaceAll(strings.TrimSuffix(f, "1.0"), ".", "_"))
		}
	}
	return sets
}
