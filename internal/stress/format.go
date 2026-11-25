package stress

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// formatCount renders a count or rate compactly: 950, 1.2k, 3.4M.
func formatCount(value float64) string {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return "n/a"
	}
	magnitude := math.Abs(value)
	switch {
	case magnitude >= 1e9:
		return trimDecimal(value/1e9) + "G"
	case magnitude >= 1e6:
		return trimDecimal(value/1e6) + "M"
	case magnitude >= 1e3:
		return trimDecimal(value/1e3) + "k"
	case magnitude >= 10 || magnitude == 0:
		return strconv.FormatFloat(math.Round(value), 'f', 0, 64)
	default:
		return trimDecimal(value)
	}
}

// trimDecimal prints one decimal for values below 100 and none above, and
// drops a trailing ".0".
func trimDecimal(value float64) string {
	text := strconv.FormatFloat(value, 'f', 1, 64)
	if math.Abs(value) >= 100 {
		text = strconv.FormatFloat(value, 'f', 0, 64)
	}
	return strings.TrimSuffix(text, ".0")
}

// formatNanos renders a latency in human units: 850 ns, 12.3 µs, 3.4 ms, 1.2 s.
func formatNanos(nanos float64) string {
	if math.IsNaN(nanos) || math.IsInf(nanos, 0) {
		return "n/a"
	}
	switch {
	case nanos >= 1e9:
		return trimDecimal(nanos/1e9) + " s"
	case nanos >= 1e6:
		return trimDecimal(nanos/1e6) + " ms"
	case nanos >= 1e3:
		return trimDecimal(nanos/1e3) + " µs"
	default:
		return strconv.FormatFloat(math.Round(nanos), 'f', 0, 64) + " ns"
	}
}

// formatDuration renders a wall-clock duration: 0.5 s, 45 s, 4 min 30 s.
func formatDuration(duration time.Duration) string {
	if duration < time.Minute {
		return trimDecimal(duration.Seconds()) + " s"
	}
	if duration < time.Hour {
		minutes := int(duration / time.Minute)
		seconds := int((duration % time.Minute) / time.Second)
		if seconds == 0 {
			return fmt.Sprintf("%d min", minutes)
		}
		return fmt.Sprintf("%d min %d s", minutes, seconds)
	}
	hours := int(duration / time.Hour)
	minutes := int((duration % time.Hour) / time.Minute)
	return fmt.Sprintf("%d h %d min", hours, minutes)
}

// formatBytes renders a size in binary units.
func formatBytes(size float64) string {
	switch {
	case size >= 1<<30:
		return trimDecimal(size/(1<<30)) + " GiB"
	case size >= 1<<20:
		return trimDecimal(size/(1<<20)) + " MiB"
	case size >= 1<<10:
		return trimDecimal(size/(1<<10)) + " KiB"
	default:
		return strconv.FormatFloat(size, 'f', 0, 64) + " B"
	}
}

// formatPercent renders a fraction as a percentage.
func formatPercent(fraction float64) string {
	return trimDecimal(fraction*100) + "%"
}
