package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Youssef-joe/SoldierDB/internal/stress"
)

func TestUsageErrorsExitWithTwo(t *testing.T) {
	cases := [][]string{
		{"-profile", "enormous"},
		{"-scenarios", "no-such-scenario"},
		{"-duration", "-5s"},
		{"-no-such-flag"},
		{"stray-argument"},
		{"-crash-child", "x.db"},
		{"-render-only", filepath.Join(t.TempDir(), "missing.json")},
	}
	for _, args := range cases {
		var stdout, stderr bytes.Buffer
		if code := run(args, &stdout, &stderr); code != exitUsage {
			t.Errorf("run(%v) = %d, want %d; stderr: %s", args, code, exitUsage, stderr.String())
		}
	}
}

func TestHelpHidesCrashChildFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-h"}, &stdout, &stderr); code != exitPassed {
		t.Fatalf("-h exit code %d", code)
	}
	help := stderr.String()
	if strings.Contains(help, "crash-child") || !strings.Contains(help, "-render-only") {
		t.Fatalf("unexpected help text:\n%s", help)
	}
}

func TestRenderOnlyRebuildsReportFromResults(t *testing.T) {
	source := t.TempDir()
	previous := &stress.RunResult{
		Meta: stress.RunMeta{StartedAt: time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC), Seed: 9, Profile: "quick", DurationSeconds: 40},
		Scenarios: []stress.ScenarioResult{{
			Name: "bank-transfer", Title: "Money transfers", Status: stress.StatusPass, Headline: "all totals correct",
			FindingCounts: map[string]int{},
		}},
	}
	jsonPath, _, err := stress.WriteOutputs(source, previous)
	if err != nil {
		t.Fatal(err)
	}

	out := t.TempDir()
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-render-only", jsonPath, "-out", out}, &stdout, &stderr); code != exitPassed {
		t.Fatalf("exit code %d, stderr: %s", code, stderr.String())
	}
	report, err := os.ReadFile(filepath.Join(out, "report.html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(report), "Money transfers") || !strings.Contains(string(report), "1 of 1 scenarios passed") {
		t.Fatal("rebuilt report lacks the scenario from results.json")
	}
	if !strings.Contains(stdout.String(), "report.html") {
		t.Fatalf("output paths not printed: %s", stdout.String())
	}
}
