package stress

import (
	"fmt"
	"html"
	"html/template"
	"math"
	"strings"
)

// Charts are inline SVG built here, so the report needs no JavaScript, no
// network and no fonts beyond the reader's own. Every text that goes into the
// SVG passes through html.EscapeString.

const (
	chartWidth      = 680.0
	chartPlotHeight = 210.0
	chartLeft       = 70.0
	chartRight      = 16.0
	chartTop        = 12.0
	chartBottom     = 48.0
	legendRowHeight = 18.0
	// charWidth estimates the width of one character at the 11px chart font.
	charWidth = 6.4
)

// seriesStyle pairs a colour with a dash pattern so lines stay apart when
// printed in greyscale.
type seriesStyle struct {
	stroke string
	dash   string
}

var lineStyles = []seriesStyle{
	{"#1f4e79", ""},
	{"#d9822b", "7 4"},
	{"#2e7d32", "2 3"},
	{"#7b1fa2", "10 3 2 3"},
	{"#6d6d6d", "4 2"},
	{"#b71c1c", "12 4"},
	{"#00838f", "1 4"},
	{"#5d4037", "6 2 1 2"},
	{"#c2185b", "3 2 8 2"},
	{"#37474f", "14 3 3 3"},
	{"#9e9d24", "5 5"},
}

// barFills run from light to dark so grouped bars read in greyscale too.
var barFills = []string{"#c6dbef", "#6baed6", "#2171b5", "#08306b", "#041a3a"}

type chartSeries struct {
	Name string
	X    []float64
	Y    []float64
}

type lineChart struct {
	Label   string
	XLabel  string
	YLabel  string
	Series  []chartSeries
	FormatX func(float64) string
	FormatY func(float64) string
	// XTicks fixes the x-axis ticks; otherwise they are computed.
	XTicks []float64
	// LogX spaces x values logarithmically (reader counts 1, 2, 4, ...).
	LogX bool
	// LogY is for series that differ by orders of magnitude.
	LogY    bool
	Markers bool
}

type barChart struct {
	Label       string
	Groups      []string
	Series      []string
	Values      [][]float64 // [series][group]
	YLabel      string
	FormatY     func(float64) string
	LogY        bool
	ValueLabels bool
	Fills       []string
}

// svgBuilder accumulates SVG markup.
type svgBuilder struct {
	builder strings.Builder
}

func (svg *svgBuilder) add(format string, args ...any) {
	fmt.Fprintf(&svg.builder, format, args...)
	svg.builder.WriteByte('\n')
}

func esc(text string) string { return html.EscapeString(text) }

func num(value float64) string {
	return fmt.Sprintf("%.1f", value)
}

// legendLayout places legend entries in rows that fit the chart width.
type legendEntry struct {
	name       string
	xPos, yPos float64
}

func layoutLegend(names []string) ([]legendEntry, float64) {
	if len(names) < 2 {
		return nil, 0
	}
	var entries []legendEntry
	xPos, row := chartLeft, 0
	for _, name := range names {
		width := 30 + float64(len([]rune(name)))*charWidth + 16
		if xPos+width > chartWidth-chartRight && xPos > chartLeft {
			row++
			xPos = chartLeft
		}
		entries = append(entries, legendEntry{name: name, xPos: xPos, yPos: chartTop + float64(row)*legendRowHeight + 9})
		xPos += width
	}
	return entries, float64(row+1)*legendRowHeight + 6
}

func (svg *svgBuilder) open(label string, height float64) {
	svg.add(`<svg class="chart" viewBox="0 0 %s %s" width="100%%" role="img" aria-label="%s">`,
		num(chartWidth), num(height), esc(label))
	svg.add(`<title>%s</title>`, esc(label))
}

func (svg *svgBuilder) close() template.HTML {
	svg.add(`</svg>`)
	// Every dynamic string was escaped above, so the markup is safe to embed.
	return template.HTML(svg.builder.String())
}

// yAxis draws horizontal grid lines with labels and the rotated axis title.
func (svg *svgBuilder) yAxis(ticks []float64, toY func(float64) float64, format func(float64) string, title string, plotTop float64) {
	for _, tick := range ticks {
		yPos := toY(tick)
		svg.add(`<line x1="%s" y1="%s" x2="%s" y2="%s" class="grid"/>`, num(chartLeft), num(yPos), num(chartWidth-chartRight), num(yPos))
		svg.add(`<text x="%s" y="%s" class="tick" text-anchor="end">%s</text>`, num(chartLeft-6), num(yPos+4), esc(format(tick)))
	}
	middle := plotTop + chartPlotHeight/2
	svg.add(`<text x="14" y="%s" class="axis" text-anchor="middle" transform="rotate(-90 14 %s)">%s</text>`, num(middle), num(middle), esc(title))
}

func (svg *svgBuilder) legend(entries []legendEntry, styles func(index int) string) {
	for index, entry := range entries {
		svg.add(`%s`, styles(index))
		svg.add(`<text x="%s" y="%s" class="legend">%s</text>`, num(entry.xPos+30), num(entry.yPos+4), esc(entry.name))
	}
}

func (chart lineChart) render() template.HTML {
	var names []string
	for _, series := range chart.Series {
		names = append(names, series.Name)
	}
	entries, legendHeight := layoutLegend(names)
	plotTop := chartTop + legendHeight
	height := plotTop + chartPlotHeight + chartBottom
	plotBottom := plotTop + chartPlotHeight

	minX, maxX, maxY, minPositiveY := math.Inf(1), math.Inf(-1), 0.0, math.Inf(1)
	points := 0
	for _, series := range chart.Series {
		for index := range series.X {
			minX = math.Min(minX, series.X[index])
			maxX = math.Max(maxX, series.X[index])
			maxY = math.Max(maxY, series.Y[index])
			if series.Y[index] > 0 {
				minPositiveY = math.Min(minPositiveY, series.Y[index])
			}
			points++
		}
	}
	svg := &svgBuilder{}
	svg.open(chart.Label, height)
	if points == 0 {
		svg.add(`<text x="%s" y="%s" class="axis" text-anchor="middle">no data</text>`, num(chartWidth/2), num(plotTop+chartPlotHeight/2))
		return svg.close()
	}
	if maxX == minX {
		maxX = minX + 1
	}
	var yTicks []float64
	var toY func(float64) float64
	if chart.LogY && maxY > 0 {
		var low, high float64
		yTicks, low, high = logTicks(minPositiveY, maxY)
		toY = func(value float64) float64 {
			if value <= 0 {
				return plotBottom
			}
			return plotBottom - chartPlotHeight*(math.Log10(value)-low)/(high-low)
		}
	} else {
		var yTop float64
		yTicks, yTop = linearTicks(maxY, 5)
		toY = func(value float64) float64 { return plotBottom - chartPlotHeight*value/yTop }
	}

	plotWidth := chartWidth - chartLeft - chartRight
	toX := func(value float64) float64 {
		if chart.LogX {
			return chartLeft + plotWidth*(math.Log2(value)-math.Log2(minX))/(math.Log2(maxX)-math.Log2(minX))
		}
		return chartLeft + plotWidth*(value-minX)/(maxX-minX)
	}
	svg.yAxis(yTicks, toY, chart.FormatY, chart.YLabel, plotTop)
	xTicks := chart.XTicks
	if xTicks == nil {
		xTicks = rangeTicks(minX, maxX, maxTickCount(chart.FormatX, minX, maxX))
	}
	for _, tick := range xTicks {
		xPos := toX(tick)
		svg.add(`<line x1="%s" y1="%s" x2="%s" y2="%s" class="axisline"/>`, num(xPos), num(plotBottom), num(xPos), num(plotBottom+4))
		svg.add(`<text x="%s" y="%s" class="tick" text-anchor="%s">%s</text>`, num(xPos), num(plotBottom+17), edgeAnchor(xPos, chart.FormatX(tick)), esc(chart.FormatX(tick)))
	}
	svg.add(`<line x1="%s" y1="%s" x2="%s" y2="%s" class="axisline"/>`, num(chartLeft), num(plotBottom), num(chartWidth-chartRight), num(plotBottom))
	svg.add(`<text x="%s" y="%s" class="axis" text-anchor="middle">%s</text>`, num(chartLeft+plotWidth/2), num(height-8), esc(chart.XLabel))

	for index, series := range chart.Series {
		style := lineStyles[index%len(lineStyles)]
		var coords []string
		for point := range series.X {
			coords = append(coords, num(toX(series.X[point]))+","+num(toY(series.Y[point])))
		}
		svg.add(`<polyline points="%s" fill="none" stroke="%s" stroke-width="2" stroke-dasharray="%s" stroke-linejoin="round"/>`,
			strings.Join(coords, " "), style.stroke, style.dash)
		if chart.Markers {
			for point := range series.X {
				svg.add(`<circle cx="%s" cy="%s" r="3.2" fill="%s"/>`, num(toX(series.X[point])), num(toY(series.Y[point])), style.stroke)
			}
		}
	}
	svg.legend(entries, func(index int) string {
		style := lineStyles[index%len(lineStyles)]
		entry := entries[index]
		return fmt.Sprintf(`<line x1="%s" y1="%s" x2="%s" y2="%s" stroke="%s" stroke-width="2.5" stroke-dasharray="%s"/>`,
			num(entry.xPos), num(entry.yPos), num(entry.xPos+24), num(entry.yPos), style.stroke, style.dash)
	})
	return svg.close()
}

func (chart barChart) render() template.HTML {
	entries, legendHeight := layoutLegend(chart.Series)
	plotTop := chartTop + legendHeight
	if chart.ValueLabels {
		// Room for the value printed above the tallest bar.
		plotTop += 14
	}
	plotBottom := plotTop + chartPlotHeight
	plotWidth := chartWidth - chartLeft - chartRight
	groupWidth := plotWidth / float64(max(1, len(chart.Groups)))
	labelLines := wrapLabels(chart.Groups, groupWidth)
	height := plotTop + chartPlotHeight + chartBottom + float64(labelLines-1)*13

	fills := chart.Fills
	if fills == nil {
		fills = barFills
	}
	minPositive, maxValue := math.Inf(1), 0.0
	for _, values := range chart.Values {
		for _, value := range values {
			maxValue = math.Max(maxValue, value)
			if value > 0 {
				minPositive = math.Min(minPositive, value)
			}
		}
	}
	svg := &svgBuilder{}
	svg.open(chart.Label, height)
	if maxValue <= 0 {
		svg.add(`<text x="%s" y="%s" class="axis" text-anchor="middle">no data</text>`, num(chartWidth/2), num(plotTop+chartPlotHeight/2))
		return svg.close()
	}

	var ticks []float64
	var toY func(float64) float64
	if chart.LogY {
		var low, high float64
		ticks, low, high = logTicks(minPositive, maxValue)
		toY = func(value float64) float64 {
			if value <= 0 {
				return plotBottom
			}
			return plotBottom - chartPlotHeight*(math.Log10(value)-low)/(high-low)
		}
	} else {
		var top float64
		ticks, top = linearTicks(maxValue, 5)
		toY = func(value float64) float64 { return plotBottom - chartPlotHeight*value/top }
	}
	svg.yAxis(ticks, toY, chart.FormatY, chart.YLabel, plotTop)
	svg.add(`<line x1="%s" y1="%s" x2="%s" y2="%s" class="axisline"/>`, num(chartLeft), num(plotBottom), num(chartWidth-chartRight), num(plotBottom))

	seriesCount := float64(max(1, len(chart.Series)))
	barWidth := math.Min(48, groupWidth*0.8/seriesCount)
	for group, name := range chart.Groups {
		groupLeft := chartLeft + groupWidth*float64(group) + (groupWidth-barWidth*seriesCount)/2
		for series := range chart.Series {
			value := chart.Values[series][group]
			xPos := groupLeft + barWidth*float64(series)
			top := toY(value)
			if value > 0 {
				svg.add(`<rect x="%s" y="%s" width="%s" height="%s" fill="%s" stroke="#333" stroke-width="0.6"><title>%s</title></rect>`,
					num(xPos), num(top), num(barWidth-1), num(math.Max(0.5, plotBottom-top)), fills[series%len(fills)],
					esc(chart.Series[series]+": "+chart.FormatY(value)))
			}
			label := chart.FormatY(value)
			if chart.ValueLabels && value > 0 && float64(len([]rune(label)))*charWidth <= barWidth+8 {
				svg.add(`<text x="%s" y="%s" class="value" text-anchor="middle">%s</text>`, num(xPos+barWidth/2), num(top-4), esc(label))
			}
		}
		for line, text := range wrapText(name, groupWidth) {
			svg.add(`<text x="%s" y="%s" class="tick" text-anchor="middle">%s</text>`,
				num(chartLeft+groupWidth*(float64(group)+0.5)), num(plotBottom+16+float64(line)*13), esc(text))
		}
	}
	svg.legend(entries, func(index int) string {
		entry := entries[index]
		return fmt.Sprintf(`<rect x="%s" y="%s" width="24" height="10" fill="%s" stroke="#333" stroke-width="0.6"/>`,
			num(entry.xPos), num(entry.yPos-5), fills[index%len(fills)])
	})
	return svg.close()
}

// linearTicks returns about target ticks from zero and the axis top.
func linearTicks(maxValue float64, target int) ([]float64, float64) {
	if maxValue <= 0 || math.IsNaN(maxValue) || math.IsInf(maxValue, 0) {
		maxValue = 1
	}
	step := niceStep(maxValue/float64(target), true)
	top := math.Ceil(maxValue/step-1e-9) * step
	var ticks []float64
	for tick := 0.0; tick <= top+step/2; tick += step {
		ticks = append(ticks, tick)
	}
	return ticks, top
}

// rangeTicks returns ticks between low and high with at most limit entries.
func rangeTicks(low, high float64, limit int) []float64 {
	step := niceStep((high-low)/float64(max(1, limit-1)), false)
	var ticks []float64
	for tick := math.Ceil(low/step-1e-9) * step; tick <= high+1e-9; tick += step {
		ticks = append(ticks, tick)
	}
	return ticks
}

// maxTickCount keeps x-axis labels from overlapping, based on their length.
func maxTickCount(format func(float64) string, low, high float64) int {
	longest := max(len([]rune(format(low))), len([]rune(format(high))))
	plotWidth := chartWidth - chartLeft - chartRight
	return max(2, min(10, int(plotWidth/(float64(longest)*charWidth+24))))
}

// niceStep rounds raw up to 1, 2, 2.5 or 5 times a power of ten. Steps
// below one are allowed only when fractional is set.
func niceStep(raw float64, fractional bool) float64 {
	if raw <= 0 {
		return 1
	}
	magnitude := math.Pow(10, math.Floor(math.Log10(raw)))
	for _, multiple := range []float64{1, 2, 2.5, 5, 10} {
		step := multiple * magnitude
		if step >= raw {
			if !fractional && step < 1 {
				return 1
			}
			return step
		}
	}
	return 10 * magnitude
}

// logTicks returns decade ticks (plus 2x and 5x when the range is short) and
// the axis bounds as powers of ten.
func logTicks(minPositive, maxValue float64) ([]float64, float64, float64) {
	low := math.Floor(math.Log10(minPositive))
	if minPositive/math.Pow(10, low) < 2 {
		// A value just above a decade would sit on the axis; start one lower
		// so its bar or point stays visible.
		low--
	}
	high := math.Ceil(math.Log10(maxValue))
	if high <= low {
		high = low + 1
	}
	var ticks []float64
	for exponent := low; exponent <= high; exponent++ {
		base := math.Pow(10, exponent)
		ticks = append(ticks, base)
		if high-low <= 2 && exponent < high {
			ticks = append(ticks, 2*base, 5*base)
		}
	}
	return ticks, low, high
}

// wrapText splits a label into lines that fit width. Words are never cut,
// so a report never shows a truncated label.
func wrapText(text string, width float64) []string {
	limit := max(4, int(width/charWidth)-1)
	var lines []string
	current := ""
	for _, word := range strings.Fields(text) {
		candidate := word
		if current != "" {
			candidate = current + " " + word
		}
		if len([]rune(candidate)) <= limit || current == "" {
			current = candidate
			continue
		}
		lines = append(lines, current)
		current = word
	}
	if current != "" {
		lines = append(lines, current)
	}
	return lines
}

func wrapLabels(labels []string, width float64) int {
	most := 1
	for _, label := range labels {
		most = max(most, len(wrapText(label, width)))
	}
	return most
}

// hbarChart draws one horizontal band per group, which leaves room for long
// group labels on the left however many groups there are.
type hbarChart struct {
	Label   string
	Groups  []string
	Series  []string
	Values  [][]float64 // [series][group]
	XLabel  string
	FormatX func(float64) string
	Fills   []string
}

const (
	hbarHeight      = 7.0
	hbarGroupGap    = 12.0
	hbarMaxLabelPad = 230.0
)

func (chart hbarChart) render() template.HTML {
	entries, legendHeight := layoutLegend(chart.Series)
	labelWidth := 0.0
	for _, group := range chart.Groups {
		labelWidth = math.Max(labelWidth, float64(len([]rune(group)))*charWidth)
	}
	left := math.Min(hbarMaxLabelPad, labelWidth+16)
	labelLimit := left - 12
	bandHeight := hbarHeight*float64(len(chart.Series)) + hbarGroupGap
	plotTop := chartTop + legendHeight
	plotHeight := bandHeight * float64(len(chart.Groups))
	plotBottom := plotTop + plotHeight
	height := plotBottom + chartBottom
	plotWidth := chartWidth - left - chartRight

	minPositive, maxValue := math.Inf(1), 0.0
	for _, values := range chart.Values {
		for _, value := range values {
			maxValue = math.Max(maxValue, value)
			if value > 0 {
				minPositive = math.Min(minPositive, value)
			}
		}
	}
	svg := &svgBuilder{}
	svg.open(chart.Label, height)
	if maxValue <= 0 {
		svg.add(`<text x="%s" y="%s" class="axis" text-anchor="middle">no data</text>`, num(chartWidth/2), num(plotTop+20))
		return svg.close()
	}
	ticks, low, high := logTicks(minPositive, maxValue)
	toX := func(value float64) float64 {
		if value <= 0 {
			return left
		}
		return left + plotWidth*(math.Log10(value)-low)/(high-low)
	}
	for index, tick := range ticks {
		xPos := toX(tick)
		svg.add(`<line x1="%s" y1="%s" x2="%s" y2="%s" class="grid"/>`, num(xPos), num(plotTop), num(xPos), num(plotBottom))
		// Intermediate 2x/5x ticks get a grid line only when labels would crowd.
		if len(ticks) > 8 && index%3 != 0 {
			continue
		}
		svg.add(`<text x="%s" y="%s" class="tick" text-anchor="%s">%s</text>`, num(xPos), num(plotBottom+16), edgeAnchor(xPos, chart.FormatX(tick)), esc(chart.FormatX(tick)))
	}
	svg.add(`<line x1="%s" y1="%s" x2="%s" y2="%s" class="axisline"/>`, num(left), num(plotTop), num(left), num(plotBottom))
	svg.add(`<text x="%s" y="%s" class="axis" text-anchor="middle">%s</text>`, num(left+plotWidth/2), num(height-8), esc(chart.XLabel))

	fills := chart.Fills
	if fills == nil {
		fills = barFills
	}
	for group, name := range chart.Groups {
		bandTop := plotTop + bandHeight*float64(group) + hbarGroupGap/2
		lines := wrapText(name, labelLimit)
		firstLine := bandTop + hbarHeight*float64(len(chart.Series))/2 - float64(len(lines)-1)*6.5 + 4
		for line, text := range lines {
			svg.add(`<text x="%s" y="%s" class="tick" text-anchor="end">%s</text>`, num(left-6), num(firstLine+float64(line)*13), esc(text))
		}
		for series := range chart.Series {
			value := chart.Values[series][group]
			if value <= 0 {
				continue
			}
			yPos := bandTop + hbarHeight*float64(series)
			svg.add(`<rect x="%s" y="%s" width="%s" height="%s" fill="%s" stroke="#333" stroke-width="0.5"><title>%s</title></rect>`,
				num(left), num(yPos), num(math.Max(0.5, toX(value)-left)), num(hbarHeight-1), fills[series%len(fills)],
				esc(name+", "+chart.Series[series]+": "+chart.FormatX(value)))
		}
	}
	svg.legend(entries, func(index int) string {
		entry := entries[index]
		return fmt.Sprintf(`<rect x="%s" y="%s" width="24" height="10" fill="%s" stroke="#333" stroke-width="0.6"/>`,
			num(entry.xPos), num(entry.yPos-5), fills[index%len(fills)])
	})
	return svg.close()
}

// edgeAnchor keeps a centred tick label inside the chart near either edge.
func edgeAnchor(xPos float64, label string) string {
	half := float64(len([]rune(label))) * charWidth / 2
	switch {
	case xPos+half > chartWidth-2:
		return "end"
	case xPos-half < 2:
		return "start"
	default:
		return "middle"
	}
}
