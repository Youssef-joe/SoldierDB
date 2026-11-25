package stress

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// CollectMeta gathers what is cheap to learn about the code and machine.
// Missing tools (no git, unknown CPU) leave fields empty rather than failing.
func CollectMeta(started time.Time, seed uint64, profile string, args []string) RunMeta {
	meta := RunMeta{
		StartedAt:   started,
		Seed:        seed,
		Profile:     profile,
		GoVersion:   runtime.Version(),
		OS:          runtime.GOOS,
		Arch:        runtime.GOARCH,
		Cores:       runtime.NumCPU(),
		CPUModel:    cpuModel(),
		CommandLine: sanitizeArgs(args),
	}
	meta.GitCommit = gitOutput("rev-parse", "--short=12", "HEAD")
	meta.GitBranch = gitOutput("rev-parse", "--abbrev-ref", "HEAD")
	if meta.GitCommit != "" {
		// Only engine changes make the measured database differ from the
		// commit; edits to the harness, docs or build files do not.
		meta.GitDirty = gitOutput("status", "--porcelain", "--", "engine") != ""
	}
	return meta
}

func gitOutput(args ...string) string {
	output, err := exec.Command("git", args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

func cpuModel() string {
	switch runtime.GOOS {
	case "darwin":
		output, err := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output()
		if err == nil {
			return strings.TrimSpace(string(output))
		}
	case "linux":
		file, err := os.Open("/proc/cpuinfo")
		if err != nil {
			return ""
		}
		defer file.Close()
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			name, value, found := strings.Cut(scanner.Text(), ":")
			if found && strings.TrimSpace(name) == "model name" {
				return strings.TrimSpace(value)
			}
		}
	}
	return ""
}

// sanitizeArgs keeps the command line but drops the directory of the binary,
// which may sit in a home directory or a temporary build path.
func sanitizeArgs(args []string) []string {
	cleaned := make([]string, len(args))
	for index, arg := range args {
		cleaned[index] = sanitizePaths(arg)
	}
	if len(cleaned) > 0 {
		cleaned[0] = filepath.Base(cleaned[0])
	}
	return cleaned
}
