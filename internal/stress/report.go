package stress

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed report.html.tmpl
var reportTemplateText string

var reportTemplate = template.Must(template.New("report").Parse(reportTemplateText))

type reportView struct {
	Meta     RunMeta
	Date     string
	Commit   string
	Machine  string
	Duration string
	Passed   int
	Failed   int
	Verdict  string
	Skipped  int
	Total    int
	// Known counts the scenarios that only ran into known issues.
	Known        int
	VerdictClass string
	HeldUp       []heldUpItem
	Measured     []heldUpItem
	Summary      []summaryRow
	Tiles        []statTile
	Findings     []findingView
	Sections     []sectionView
	Method       []string
	Limits       []string
	Reproduce    string
}

// heldUpItem is one line of the "What held up well" block.
type heldUpItem struct {
	Anchor string
	Title  string
	Text   string
}

type summaryRow struct {
	Anchor   string
	Title    string
	Name     string
	Proves   string
	Status   Status
	Class    string
	TotalOps string
	Headline string
}

type statTile struct {
	Label string
	Value string
	Note  string
	Alert bool
}

// findingView is one group of findings with the same description in one
// scenario: the first occurrence in full, the rest summarised.
type findingView struct {
	Anchor       string
	Scenario     string
	Kind         string
	KnownIssue   string
	Summary      string
	Operation    string
	Detail       string
	Stack        string
	Reproduce    string
	CodeLocation string
	Occurrences  int
	Others       []string
	MoreNote     string
	rawKind      string
}

type sectionView struct {
	Anchor      string
	Title       string
	Name        string
	Status      Status
	Class       string
	Performance bool
	Description string
	Verified    []string
	Config      []ConfigItem
	Facts       []ConfigItem
	Notes       []string
	Ops         []opRow
	Charts      []chartView
	Findings    int
	Dropped     int
}

type opRow struct {
	Op        string
	Count     string
	Errors    string
	OpsPerSec string
	P50       string
	P90       string
	P99       string
	P999      string
	Max       string
}

type chartView struct {
	Title   string
	Caption string
	SVG     template.HTML
}

// WriteOutputs writes results.json and report.html into dir and returns
// their paths.
func WriteOutputs(dir string, run *RunResult) (string, string, error) {
	jsonPath := filepath.Join(dir, "results.json")
	htmlPath := filepath.Join(dir, "report.html")
	data, err := json.MarshalIndent(run, "", "  ")
	if err != nil {
		return "", "", err
	}
	if err := os.WriteFile(jsonPath, append(data, '\n'), 0o644); err != nil {
		return "", "", err
	}
	file, err := os.Create(htmlPath)
	if err != nil {
		return "", "", err
	}
	if err := RenderReport(file, run); err != nil {
		file.Close()
		return "", "", err
	}
	return jsonPath, htmlPath, file.Close()
}

// RenderReport writes the HTML report for run.
func RenderReport(out io.Writer, run *RunResult) error {
	return reportTemplate.Execute(out, buildView(run))
}

func buildView(run *RunResult) reportView {
	meta := run.Meta
	view := reportView{
		Meta:      meta,
		Date:      meta.StartedAt.Format("2 January 2006, 15:04 MST"),
		Commit:    describeCommit(meta),
		Machine:   describeMachine(meta),
		Duration:  formatDuration(time.Duration(meta.DurationSeconds * float64(time.Second))),
		Total:     len(run.Scenarios),
		Reproduce: meta.ReproduceCmd,
	}
	for index := range run.Scenarios {
		result := &run.Scenarios[index]
		switch result.Status {
		case StatusPass:
			view.Passed++
		case StatusFail:
			view.Failed++
		case StatusKnown:
			view.Known++
		default:
			view.Skipped++
		}
		anchor := "scenario-" + result.Name
		view.Summary = append(view.Summary, summaryRow{
			Anchor:   anchor,
			Title:    result.Title,
			Name:     result.Name,
			Proves:   result.Proves,
			Status:   result.Status,
			Class:    statusClass(result.Status),
			TotalOps: formatCount(float64(result.TotalOps)),
			Headline: result.Headline,
		})
		view.addHeldUp(result, anchor)
		view.Findings = append(view.Findings, groupFindings(result, anchor)...)
		view.Sections = append(view.Sections, buildSection(result, anchor))
	}
	view.VerdictClass = verdictClass(view.Failed, view.Known)
	view.Verdict = verdictNote(view.Failed, view.Known, view.Skipped)
	view.Tiles = buildTiles(run)
	view.Method = methodNotes()
	view.Limits = buildLimits(run)
	return view
}

// addHeldUp lists what a scenario demonstrated: the whole claim for a
// passing correctness scenario, the scenario's own notes of what held for
// one with findings, and the measurement for performance scenarios.
func (view *reportView) addHeldUp(result *ScenarioResult, anchor string) {
	switch {
	case result.Status == StatusSkipped:
		return
	case result.Performance:
		view.Measured = append(view.Measured, heldUpItem{Anchor: anchor, Title: result.Title, Text: result.Headline})
	case result.Status == StatusPass:
		text := result.Proves
		if result.Headline != "" {
			text += " (" + result.Headline + ")"
		}
		view.HeldUp = append(view.HeldUp, heldUpItem{Anchor: anchor, Title: result.Title, Text: text})
	}
	for _, text := range result.HeldUp {
		view.HeldUp = append(view.HeldUp, heldUpItem{Anchor: anchor, Title: result.Title, Text: text})
	}
}

// maxListedOccurrences caps the one-line list of repeated findings.
const maxListedOccurrences = 6

// groupFindings merges findings of one scenario that share kind and
// summary, so a problem seen many times is described once.
func groupFindings(result *ScenarioResult, anchor string) []findingView {
	var groups []findingView
	index := map[string]int{}
	for _, finding := range result.Findings {
		key := finding.Kind + "\x00" + finding.Summary
		position, seen := index[key]
		if !seen {
			index[key] = len(groups)
			groups = append(groups, findingView{
				Anchor:       anchor,
				Scenario:     result.Title,
				Kind:         describeKind(finding.Kind),
				KnownIssue:   finding.KnownIssue,
				Summary:      finding.Summary,
				Operation:    finding.Operation,
				Detail:       finding.Detail,
				Stack:        finding.Stack,
				Reproduce:    finding.Reproduce,
				CodeLocation: finding.CodeLocation,
				Occurrences:  1,
				rawKind:      finding.Kind,
			})
			continue
		}
		group := &groups[position]
		group.Occurrences++
		if len(group.Others) < maxListedOccurrences && finding.Operation != "" {
			group.Others = append(group.Others, finding.Operation)
		}
	}
	// When a kind has a single group, its true total is the scenario's count
	// for that kind, including occurrences that were not stored.
	groupsPerKind := map[string]int{}
	for _, finding := range groups {
		groupsPerKind[finding.rawKind]++
	}
	for position := range groups {
		group := &groups[position]
		total := result.FindingCounts[group.rawKind]
		if groupsPerKind[group.rawKind] == 1 && total > group.Occurrences {
			group.Occurrences = total
			group.MoreNote = fmt.Sprintf("results.json keeps the first %d occurrences of this scenario in full.", maxStoredFindings)
		}
	}
	return groups
}

// verdictClass picks the colour of the verdict: a run whose only findings
// are known issues does not fail, but it is not shown as clean either.
func verdictClass(failed, known int) string {
	switch {
	case failed > 0:
		return "fail"
	case known > 0:
		return "known"
	default:
		return "pass"
	}
}

func verdictNote(failed, known, skipped int) string {
	note := "No issues were observed in this run."
	if failed == 1 {
		note = "One scenario observed issues; it is described with reproduction steps under Findings."
	} else if failed > 1 {
		note = fmt.Sprintf("%d scenarios observed issues; each is described with reproduction steps under Findings.", failed)
	} else if known > 0 {
		note = "No new issues were observed in this run."
	}
	if known == 1 {
		note += " One scenario ran into an issue that is already tracked and nothing else; it is marked KNOWN and described under Findings."
	} else if known > 1 {
		note += fmt.Sprintf(" %d scenarios ran into issues that are already tracked and nothing else; they are marked KNOWN and described under Findings.", known)
	}
	if skipped == 1 {
		note += " One scenario was skipped."
	} else if skipped > 1 {
		note += fmt.Sprintf(" %d scenarios were skipped.", skipped)
	}
	return note
}

func statusClass(status Status) string {
	switch status {
	case StatusPass:
		return "pass"
	case StatusFail:
		return "fail"
	case StatusKnown:
		return "known"
	default:
		return "skip"
	}
}

func describeKind(kind string) string {
	switch kind {
	case FindingInvariant:
		return "Data mismatch"
	case FindingPanic:
		return "Panic"
	case FindingHang:
		return "Timeout"
	default:
		return "Unexpected error"
	}
}

// methodNotes explains how the numbers were produced.
func methodNotes() []string {
	return []string{
		"Latency is measured around the database call only (time.Now before and after). Checking the answer, copying scan results and updating the reference happen outside the timed section.",
		"Latencies go into a log-linear histogram per worker (64 buckets per power of two, values below 128 ns exact, range up to 60 s). A reported percentile is the midpoint of its bucket, within about 0.8% of the true value; minimum and maximum are exact. Worker histograms are merged after the run, so measuring takes no locks.",
		"p50 is the median, p99 means 99% of calls were at least this fast, p99.9 one in a thousand was slower, max is the single slowest call.",
		"Throughput over time comes from per-worker atomic counters, sampled once a second. Per-second figures in tables are total count divided by the phase's wall-clock time.",
		"Every worker draws from its own PCG random stream derived from the run seed, the scenario name and the worker number, so a seed replays the same decisions per worker. The interleaving between concurrent workers is up to the Go scheduler and differs between runs.",
		"References used for checking: exact per-writer records (kv-mixed), a ledger of committed transfers (bank-transfer), kv.MemoryStore (size-churn), self-validating values with checksums (all key-value readers), transaction numbers acknowledged by the child process (crash-recovery) and an in-memory copy of the table (sql-mixed).",
	}
}

func describeCommit(meta RunMeta) string {
	if meta.GitCommit == "" {
		return "unknown (git not available)"
	}
	text := meta.GitCommit
	if meta.GitBranch != "" {
		text += " on " + meta.GitBranch
	}
	if meta.GitDirty {
		text += " (engine/ has uncommitted changes)"
	}
	return text
}

func describeMachine(meta RunMeta) string {
	parts := []string{}
	if meta.CPUModel != "" {
		parts = append(parts, meta.CPUModel)
	}
	parts = append(parts, fmt.Sprintf("%d cores", meta.Cores), meta.OS+"/"+meta.Arch, meta.GoVersion)
	return strings.Join(parts, ", ")
}

func buildTiles(run *RunResult) []statTile {
	var totalOps, verified uint64
	violations, cycles, recovered := 0, 0, 0
	peakRead := 0.0
	durableCommits := 0.0
	for index := range run.Scenarios {
		result := &run.Scenarios[index]
		totalOps += result.TotalOps
		verified += result.VerifiedReads
		violations += result.InvariantViolations()
		if result.Crash != nil {
			cycles += result.Crash.Cycles
			recovered += result.Crash.Recovered
		}
		for _, point := range result.Scaling {
			peakRead = max(peakRead, point.OpsPerSec)
		}
		for _, point := range result.CommitCost {
			if point.Durable && point.BatchSize == 1 {
				durableCommits = point.CommitsPerSec
			}
		}
	}
	tiles := []statTile{
		{Label: "Operations executed", Value: formatCount(float64(totalOps)), Note: "reads, writes and transactions"},
		{Label: "Values read and verified", Value: formatCount(float64(verified)), Note: "each checked against a reference or checksum"},
		{Label: "Data mismatches", Value: strconv.Itoa(violations), Note: "answers that differed from the reference", Alert: violations > 0},
	}
	if cycles > 0 {
		tiles = append(tiles, statTile{Label: "Process kills recovered", Value: fmt.Sprintf("%d / %d", recovered, cycles),
			Note: "killed mid-write, file reopened intact", Alert: recovered < cycles})
	}
	if peakRead > 0 {
		tiles = append(tiles, statTile{Label: "Peak lookups per second", Value: formatCount(peakRead), Note: "point reads, no writer"})
	}
	if durableCommits > 0 {
		tiles = append(tiles, statTile{Label: "Durable commits per second", Value: formatCount(durableCommits), Note: "one writer, fsync on, 1 key each"})
	}
	return tiles
}

func buildLimits(run *RunResult) []string {
	length := formatDuration(time.Duration(run.Meta.DurationSeconds * float64(time.Second)))
	return []string{
		"Everything ran in one process on one machine (" + describeMachine(run.Meta) + "). Other operating systems, file systems and disks can behave differently, especially around fsync.",
		"The crash test kills the process (SIGKILL). The operating system keeps what the process already handed to it, so this does not simulate a power cut, a kernel crash, a disk that loses or reorders writes, or a full disk.",
		"The SQL clients run at the same time but each on a table of its own, because the reference copy needs to know the order of the changes. Clients that change the same rows are covered by the bank and key-value scenarios.",
		fmt.Sprintf("The run lasted %s with the %q profile. Passing shows that no problem appeared in this many operations; rare problems may need longer runs (the soak profile) or other seeds.", length, run.Meta.Profile),
		"Data sets are deliberately small (thousands to tens of thousands of keys) to keep memory modest. Very large databases, memory pressure and long-lived files were not tested.",
		"Performance numbers are for this machine and this run, measured from inside the same process. They are useful for comparing versions on the same machine, not as absolute figures.",
	}
}

func buildSection(result *ScenarioResult, anchor string) sectionView {
	section := sectionView{
		Anchor:      anchor,
		Title:       result.Title,
		Name:        result.Name,
		Status:      result.Status,
		Class:       statusClass(result.Status),
		Performance: result.Performance,
		Description: result.Description,
		Verified:    result.Verified,
		Config:      result.Config,
		Notes:       result.Notes,
		Dropped:     result.FindingsDropped,
	}
	for _, count := range result.FindingCounts {
		section.Findings += count
	}
	section.Facts = append(section.Facts, ConfigItem{"Run time", fmt.Sprintf("%.1f s", result.DurationSeconds)})
	if result.VerifiedReads > 0 {
		section.Facts = append(section.Facts, ConfigItem{"Values verified", formatCount(float64(result.VerifiedReads))})
	}
	if result.Crash != nil {
		section.Facts = append(section.Facts, crashFacts(result.Crash)...)
	}
	if result.DB != nil {
		section.Facts = append(section.Facts,
			ConfigItem{"Final file size", fmt.Sprintf("%s (%s pages, %s free)", formatBytes(float64(result.DB.FileBytes)),
				formatCount(float64(result.DB.Pages)), formatCount(float64(result.DB.FreePages)))},
			ConfigItem{"Transactions committed", formatCount(float64(result.DB.TxID))},
		)
	}
	for _, op := range result.Ops {
		section.Ops = append(section.Ops, opRow{
			Op:        op.Op,
			Count:     formatCount(float64(op.Count)),
			Errors:    formatCount(float64(op.Errors)),
			OpsPerSec: formatCount(op.OpsPerSec),
			P50:       formatNanos(float64(op.P50Ns)),
			P90:       formatNanos(float64(op.P90Ns)),
			P99:       formatNanos(float64(op.P99Ns)),
			P999:      formatNanos(float64(op.P999Ns)),
			Max:       formatNanos(float64(op.MaxNs)),
		})
	}
	section.Charts = buildCharts(result)
	return section
}

func crashFacts(crash *CrashSummary) []ConfigItem {
	facts := []ConfigItem{
		{"Kill cycles", fmt.Sprintf("%d run, %d recovered cleanly", crash.Cycles, crash.Recovered)},
		{"Last confirmed transaction", strconv.FormatUint(crash.AcknowledgedLast, 10)},
	}
	if len(crash.KillDelaysMs) > 0 {
		facts = append(facts,
			ConfigItem{"Kill delay (min / median / max)", spread(crash.KillDelaysMs, " ms")},
			ConfigItem{"Commits confirmed per cycle (min / median / max)", spread(crash.CommitsPerCycle, "")},
		)
	}
	return facts
}

func spread(values []int64, unit string) string {
	sorted := append([]int64(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return fmt.Sprintf("%d%s / %d%s / %d%s", sorted[0], unit, sorted[len(sorted)/2], unit, sorted[len(sorted)-1], unit)
}

func buildCharts(result *ScenarioResult) []chartView {
	var charts []chartView
	if len(result.Throughput) > 0 {
		charts = append(charts, throughputChart(result))
	}
	if len(result.Scaling) > 0 {
		charts = append(charts, scalingCharts(result.Scaling)...)
	}
	if len(result.CommitCost) > 0 {
		charts = append(charts, commitCostCharts(result.CommitCost)...)
	}
	if len(result.PageGrowth) > 0 {
		charts = append(charts, pageGrowthChart(result.PageGrowth))
	}
	if len(result.Ops) > 0 && len(result.Scaling) == 0 && len(result.CommitCost) == 0 {
		charts = append(charts, latencyChart(result.Ops))
	}
	return charts
}

func secondsLabel(value float64) string { return formatCount(value) + " s" }

func throughputChart(result *ScenarioResult) chartView {
	var series []chartSeries
	for _, throughput := range result.Throughput {
		points := chartSeries{Name: throughput.Op}
		for second, rate := range throughput.PerSecond {
			points.X = append(points.X, float64(second+1))
			points.Y = append(points.Y, rate)
		}
		series = append(series, points)
	}
	chart := lineChart{
		Label:   result.Title + ": operations per second over time",
		XLabel:  "time since start (seconds)",
		YLabel:  "operations per second",
		Series:  series,
		FormatX: secondsLabel,
		FormatY: formatCount,
	}
	return chartView{
		Title:   "Throughput over time",
		Caption: "Completed operations per second, per operation type, sampled once a second. A flat line means steady performance.",
		SVG:     chart.render(),
	}
}

func latencyChart(ops []OpStats) chartView {
	names := []string{"p50 (typical)", "p90", "p99", "max (worst)"}
	values := make([][]float64, len(names))
	var groups []string
	for _, op := range ops {
		groups = append(groups, op.Op)
		values[0] = append(values[0], float64(op.P50Ns))
		values[1] = append(values[1], float64(op.P90Ns))
		values[2] = append(values[2], float64(op.P99Ns))
		values[3] = append(values[3], float64(op.MaxNs))
	}
	chart := hbarChart{
		Label:   "Latency percentiles per operation type",
		Groups:  groups,
		Series:  names,
		Values:  values,
		XLabel:  "latency per call (log scale)",
		FormatX: formatNanos,
		Fills:   []string{barFills[0], barFills[1], barFills[2], barFills[4]},
	}
	return chartView{
		Title:   "Latency",
		Caption: "How long single calls took, per operation type. p50 is the typical call, p99 means 99% of calls were at least this fast, max is the single slowest. Logarithmic scale: each labelled step is ten times the previous one.",
		SVG:     chart.render(),
	}
}

func scalingCharts(points []ScalingPoint) []chartView {
	idle := chartSeries{Name: "no writer"}
	busy := chartSeries{Name: "with one durable writer"}
	idleLatency := chartSeries{Name: "no writer"}
	busyLatency := chartSeries{Name: "with one durable writer"}
	var ticks []float64
	for _, point := range points {
		x := float64(point.Readers)
		if point.WithWriter {
			busy.X, busy.Y = append(busy.X, x), append(busy.Y, point.OpsPerSec)
			busyLatency.X, busyLatency.Y = append(busyLatency.X, x), append(busyLatency.Y, float64(point.P99Ns))
			continue
		}
		ticks = append(ticks, x)
		idle.X, idle.Y = append(idle.X, x), append(idle.Y, point.OpsPerSec)
		idleLatency.X, idleLatency.Y = append(idleLatency.X, x), append(idleLatency.Y, float64(point.P99Ns))
	}
	readers := func(value float64) string { return strconv.Itoa(int(value)) }
	throughput := lineChart{
		Label: "Point reads per second by number of readers", XLabel: "concurrent readers", YLabel: "reads per second (log scale)",
		Series: []chartSeries{idle, busy}, FormatX: readers, FormatY: formatCount, XTicks: ticks, LogX: true, LogY: true, Markers: true,
	}
	latency := lineChart{
		Label: "99th percentile read latency by number of readers", XLabel: "concurrent readers", YLabel: "p99 latency (log scale)",
		Series: []chartSeries{idleLatency, busyLatency}, FormatX: readers, FormatY: formatNanos, XTicks: ticks, LogX: true, LogY: true, Markers: true,
	}
	return []chartView{
		{Title: "Read throughput", Caption: "Total lookups per second across all readers. Ideally the line rises with more readers until the machine's cores are busy. Logarithmic scale: each grid line is ten times the one below.", SVG: throughput.render()},
		{Title: "Read latency (p99)", Caption: "99% of lookups finished within this time. With a writer, readers wait whenever a commit holds the write lock during its fsync. Logarithmic scale.", SVG: latency.render()},
	}
}

func commitCostCharts(points []CommitCostPoint) []chartView {
	var groups []string
	commits := [][]float64{{}, {}}
	keys := [][]float64{{}, {}}
	for _, batch := range commitBatchSizes {
		groups = append(groups, plural(batch, "key", "keys")+" per commit")
		for _, point := range points {
			if point.BatchSize != batch {
				continue
			}
			series := 1
			if point.Durable {
				series = 0
			}
			commits[series] = append(commits[series], point.CommitsPerSec)
			keys[series] = append(keys[series], point.KeysPerSec)
		}
	}
	// A run stopped early may lack some points; pad so the chart stays square.
	for series := range commits {
		for len(commits[series]) < len(groups) {
			commits[series] = append(commits[series], 0)
			keys[series] = append(keys[series], 0)
		}
	}
	names := []string{"fsync on (durable)", "fsync off (NoSync)"}
	fills := []string{barFills[3], barFills[0]}
	commitChart := barChart{Label: "Commits per second", Groups: groups, Series: names, Values: commits,
		YLabel: "commits per second (log scale)", FormatY: formatCount, LogY: true, ValueLabels: true, Fills: fills}
	keyChart := barChart{Label: "Keys written per second", Groups: groups, Series: names, Values: keys,
		YLabel: "keys per second (log scale)", FormatY: formatCount, LogY: true, ValueLabels: true, Fills: fills}
	return []chartView{
		{Title: "Commits per second", Caption: "Transactions committed per second by one writer. Logarithmic scale: each grid line is ten times the one below.", SVG: commitChart.render()},
		{Title: "Keys per second", Caption: "Keys written per second. Larger transactions spread the fixed cost of a commit (and its fsync) over more keys.", SVG: keyChart.render()},
	}
}

func pageGrowthChart(samples []PageSample) chartView {
	total := chartSeries{Name: "pages in file"}
	free := chartSeries{Name: "free pages"}
	live := chartSeries{Name: "live data (in pages)"}
	for _, sample := range samples {
		total.X, total.Y = append(total.X, sample.Seconds), append(total.Y, float64(sample.Pages))
		free.X, free.Y = append(free.X, sample.Seconds), append(free.Y, float64(sample.FreePages))
		live.X, live.Y = append(live.X, sample.Seconds), append(live.Y, float64(sample.LiveBytes)/4096)
	}
	chart := lineChart{
		Label: "Database file size over time", XLabel: "time since start (seconds)", YLabel: "pages (4 KiB each)",
		Series: []chartSeries{total, free, live}, FormatX: secondsLabel, FormatY: formatCount,
	}
	return chartView{
		Title:   "File growth",
		Caption: "Size of the database file in 4 KiB pages, the pages free for reuse, and the size of the live data. With a steady amount of live data the file should level off.",
		SVG:     chart.render(),
	}
}

// LoadResults reads a results.json written by an earlier run, for rebuilding
// the report without rerunning the scenarios.
func LoadResults(path string) (*RunResult, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var run RunResult
	if err := json.Unmarshal(data, &run); err != nil {
		return nil, fmt.Errorf("%s: invalid results JSON: %w", path, err)
	}
	if run.Meta.StartedAt.IsZero() {
		return nil, fmt.Errorf("%s: not a stress results file (no run metadata)", path)
	}
	return &run, nil
}
