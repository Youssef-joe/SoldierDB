package stress

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
)

// PanicInfo describes a recovered panic.
type PanicInfo struct {
	Value string
	Stack string
}

func (info *PanicInfo) Error() string { return "panic: " + info.Value }

// protect runs fn and turns a panic into a PanicInfo. The engine panics on
// some internal errors (see CONTRIBUTING.md), and the harness must keep
// running to report it.
func protect(fn func()) (caught *PanicInfo) {
	defer func() {
		if value := recover(); value != nil {
			caught = &PanicInfo{Value: fmt.Sprint(value), Stack: trimStack(string(debug.Stack()))}
		}
	}()
	fn()
	return nil
}

// maxStackFrames keeps stacks readable in the report.
const maxStackFrames = 14

var frameOffset = regexp.MustCompile(` \+0x[0-9a-f]+$`)

// trimStack keeps the frames from the panic down to the first frame of the
// harness itself: the engine frames in between are the ones that matter.
// Pointer arguments and pc offsets are noise in a report, so they go too.
func trimStack(stack string) string {
	lines := strings.Split(strings.TrimSpace(stack), "\n")
	start := 0
	for index, line := range lines {
		if strings.HasPrefix(line, "panic(") {
			// Skip the panic frame itself; the next frame raised it.
			start = index + 2
			break
		}
	}
	var kept []string
	frames := 0
	for index := start; index+1 < len(lines); index += 2 {
		function := lines[index]
		location := frameOffset.ReplaceAllString(strings.TrimSpace(lines[index+1]), "")
		if open := strings.LastIndex(function, "("); open > 0 {
			function = function[:open] + "(…)"
		}
		kept = append(kept, function, "\t"+location)
		frames++
		if strings.Contains(function, "/internal/stress.") || frames >= maxStackFrames {
			break
		}
	}
	return sanitizePaths(strings.Join(kept, "\n"))
}

// repoRoot is the source directory of this module at build time, derived
// from this file's own path, so stack paths can be shown relative to it.
var repoRoot = func() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return ""
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(file))) + string(filepath.Separator)
}()

const modulePrefix = "github.com/Youssef-joe/SoldierDB/"

// sanitizePaths makes text safe to share: paths inside the repository become
// relative, the home directory becomes "~", and the module prefix on
// function names is dropped. A report must not reveal who ran it.
func sanitizePaths(text string) string {
	if repoRoot != string(filepath.Separator) && repoRoot != "" {
		text = strings.ReplaceAll(text, repoRoot, "")
	}
	if home, err := os.UserHomeDir(); err == nil && len(home) > 1 {
		text = strings.ReplaceAll(text, home, "~")
	}
	return strings.ReplaceAll(text, modulePrefix, "")
}
