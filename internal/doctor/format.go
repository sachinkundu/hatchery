package doctor

import (
	"encoding/json"
	"fmt"
	"io"
)

const (
	ansiReset  = "\x1b[0m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiRed    = "\x1b[31m"
	ansiBold   = "\x1b[1m"
)

var seamOrder = []struct {
	seam  Seam
	title string
}{
	{seam: SeamControlPlane, title: "Control Plane"},
	{seam: SeamRepo, title: "Repository"},
	{seam: SeamWorker, title: "Worker Capabilities"},
}

// FormatJSON encodes report as indented JSON.
func FormatJSON(w io.Writer, report Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(report)
}

// FormatText renders report as human-readable grouped check output with
// optional ANSI colors for [PASS], [WARN], and [FAIL] badges.
func FormatText(w io.Writer, report Report, useColor bool) error {
	platform := report.Platform
	if platform == "" {
		platform = "unknown"
	}
	if _, err := fmt.Fprintf(w, "Hatchery Doctor — project: %s (platform: %s)\n", report.Project, platform); err != nil {
		return err
	}

	var passCount, warnCount, failCount int
	for _, c := range report.Checks {
		switch c.Status {
		case StatusPass:
			passCount++
		case StatusWarn:
			warnCount++
		case StatusFail:
			failCount++
		}
	}

	for _, section := range seamOrder {
		checks := checksForSeam(report.Checks, section.seam)
		if len(checks) == 0 {
			continue
		}
		if _, err := fmt.Fprintf(w, "\n%s\n", colorize(section.title, ansiBold, useColor)); err != nil {
			return err
		}
		for _, c := range checks {
			if err := writeCheckLine(w, c, useColor); err != nil {
				return err
			}
		}
	}

	summary := "PASSED"
	summaryColor := ansiGreen
	if !report.Passed {
		summary = "FAILED"
		summaryColor = ansiRed
	}
	_, err := fmt.Fprintf(
		w,
		"\nResult: %s (%d passed, %d warnings, %d failed)\n",
		colorize(summary, summaryColor, useColor),
		passCount,
		warnCount,
		failCount,
	)
	return err
}

func checksForSeam(checks []CheckResult, seam Seam) []CheckResult {
	var out []CheckResult
	for _, c := range checks {
		if c.Seam == seam {
			out = append(out, c)
		}
	}
	return out
}

func writeCheckLine(w io.Writer, c CheckResult, useColor bool) error {
	badge := statusBadge(c.Status, useColor)
	if _, err := fmt.Fprintf(w, "  %s %s: %s\n", badge, c.Name, c.Detail); err != nil {
		return err
	}
	if c.Remediation != "" {
		if _, err := fmt.Fprintf(w, "         Remediation: %s\n", c.Remediation); err != nil {
			return err
		}
	}
	return nil
}

func statusBadge(status Status, useColor bool) string {
	switch status {
	case StatusPass:
		return colorize("[PASS]", ansiGreen, useColor)
	case StatusWarn:
		return colorize("[WARN]", ansiYellow, useColor)
	case StatusFail:
		return colorize("[FAIL]", ansiRed, useColor)
	default:
		return fmt.Sprintf("[%s]", status)
	}
}

func colorize(s, code string, useColor bool) string {
	if !useColor {
		return s
	}
	return code + s + ansiReset
}
