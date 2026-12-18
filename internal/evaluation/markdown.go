package evaluation

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

func WriteMarkdown(w io.Writer, report Report) error {
	var b strings.Builder
	fmt.Fprintln(&b, "# Evaluation")
	if report.Complete {
		fmt.Fprintln(&b, "\n**Complete**")
	} else {
		fmt.Fprintf(&b, "\n**Incomplete** (%s)\n", markdownCell(string(report.StopReason)))
	}
	writeConfiguration(&b, report.Metadata)
	writeAggregateTable(&b, report, "Coverage",
		"Scope | Planned | Attempted | Investigation started | Completed | Setup failed | Cancelled | Cleanup failed | Unattempted",
		func(a Aggregate) string {
			return fmt.Sprintf("%d | %d | %d | %d | %d | %d | %d | %d",
				a.Planned, a.Attempted, a.InvestigationStarted, a.Completed,
				a.SetupFailed, a.Cancelled, a.CleanupFailed, a.Unattempted)
		})
	fmt.Fprintln(&b, "\nCoverage columns can overlap. Cancelled runs are excluded from completed runs.")
	writeAggregateTable(&b, report, "Outcomes",
		"Scope | Correct | Valid | Accuracy | Wilson 95% | Investigation success | Outcomes",
		func(a Aggregate) string {
			var outcomes []string
			for _, outcome := range slices.Sorted(maps.Keys(a.Outcomes)) {
				outcomes = append(outcomes, fmt.Sprintf("%s %d", outcome, a.Outcomes[outcome]))
			}
			return fmt.Sprintf("%d | %d | %s | %s | %s | %s", a.Correct, a.ValidDiagnoses,
				percentage(a.Accuracy), intervalText(a.AccuracyWilson95), percentage(a.SuccessRate), markdownCell(strings.Join(outcomes, ", ")))
		})
	fmt.Fprintln(&b, "\nAccuracy and investigation success use started investigations as the denominator.")
	writeAggregateTable(&b, report, "Evidence",
		"Scope | Provenance coverage | Correctness | Completeness | Contradictions | Strict passes | Strict pass rate | Wilson 95%",
		func(a Aggregate) string {
			return fmt.Sprintf("%s | %s | %s | %d | %d | %s | %s", percentage(a.Evidence.ProvenanceCoverage),
				percentage(a.Evidence.Correctness), percentage(a.Evidence.Completeness),
				a.Evidence.Contradictions, a.StrictPasses, percentage(a.StrictPassRate), intervalText(a.StrictPassWilson95))
		})
	fmt.Fprintln(&b, "\nEvidence percentages pool counts from valid diagnoses. Strict pass rate uses all started investigations.")
	writeAggregateTable(&b, report, "Work and latency",
		"Scope | Tool calls (mean / median / max) | Failed tools | Duplicate calls | Invalid calls | Rejected diagnoses | LLM requests | LLM retries | Duration (median / p90 ms)",
		func(a Aggregate) string {
			c := a.Totals
			return fmt.Sprintf("%s / %s / %s | %d | %d | %d | %d | %d | %d | %s / %s",
				number(a.MeanToolCalls, "%.1f"), number(a.MedianToolCalls, "%.1f"), number(a.MaxToolCalls, "%.0f"),
				c.FailedToolCalls, c.DuplicateToolCalls, c.InvalidToolCalls, c.RejectedDiagnoses,
				c.LLMRequests, c.LLMRetries, number(a.MedianDurationMS, "%.1f"), number(a.P90DurationMS, "%.1f"))
		})
	writeAggregateTable(&b, report, "Tokens and estimated cost",
		"Scope | Input | Output | Cache read | Cache write | Known cost runs | Total | Mean",
		func(a Aggregate) string {
			c := a.Totals
			total, mean := number(a.Cost.TotalUSD, "$%.4f"), number(a.Cost.MeanUSD, "$%.4f")
			if a.Cost.Partial {
				total = number(a.Cost.KnownSubtotalUSD, "$%.4f") + " (partial subtotal)"
				mean = number(a.Cost.MeanKnownOnlyUSD, "$%.4f") + " (known runs only)"
			}
			return fmt.Sprintf("%d | %d | %d | %d | %d/%d | %s | %s",
				c.InputTokens, c.OutputTokens, c.CacheReadTokens, c.CacheWriteTokens,
				a.Cost.KnownRuns, a.InvestigationStarted, total, mean)
		})
	if len(report.Runs) > 0 {
		fmt.Fprintln(&b, "\n## Attempts")
		if report.Metadata.Reset {
			fmt.Fprintln(&b, "\nWith reset enabled, each trace ID is available only until the next reset.")
		} else {
			fmt.Fprintln(&b, "\nWith reset disabled, trace IDs remain available across attempts, subject to backend retention.")
		}
		fmt.Fprintln(&b, "\n| Scenario | Run | Investigation | Actual | Expected | Provenance | Correctness | Completeness | Strict pass | Lifecycle | Trace ID |")
		fmt.Fprintln(&b, "| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
		for _, run := range report.Runs {
			var outcome, actual, expected, trace string
			strict, provenance, correct, complete := "n/a", "n/a", "n/a", "n/a"
			if inv := run.Investigation; inv != nil {
				outcome, actual, expected, trace = string(inv.Outcome), inv.ActualRootCause, inv.ExpectedRootCause, inv.TraceID
				strict = strconv.FormatBool(inv.StrictPass)
				if e := inv.Evidence; e != nil {
					provenance, correct, complete = percentage(e.ProvenanceCoverage), percentage(e.Correctness), percentage(e.Completeness)
				}
			}
			var lifecycle []string
			if run.Completed {
				lifecycle = append(lifecycle, "completed")
			}
			if run.SetupFailed {
				lifecycle = append(lifecycle, "setup failed")
			}
			if run.Cancelled {
				lifecycle = append(lifecycle, "cancelled")
			}
			if run.CleanupFailed {
				lifecycle = append(lifecycle, "cleanup failed")
			}
			fmt.Fprintf(&b, "| %s | %d | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", markdownCell(run.ScenarioID), run.Number,
				markdownCell(outcome), markdownCell(actual), markdownCell(expected), provenance, correct, complete, strict,
				markdownCell(strings.Join(lifecycle, ", ")), markdownCell(trace))
		}
	}
	writeEvidenceIssues(&b, report.Runs)
	_, err := io.WriteString(w, b.String())
	return err
}

func writeEvidenceIssues(b *strings.Builder, runs []Run) {
	header := "\n## Evidence issues\n\n| Scenario | Run | Evidence index | Call sequence | Claim | Reason |\n| --- | --- | --- | --- | --- | --- |"
	for _, run := range runs {
		if run.Investigation == nil || run.Investigation.Evidence == nil {
			continue
		}
		evidence := run.Investigation.Evidence
		if header != "" && len(evidence.Issues)+len(evidence.Missing) > 0 {
			fmt.Fprintln(b, header)
			header = ""
		}
		for _, issue := range evidence.Issues {
			c := issue.Claim
			fmt.Fprintf(b, "| %s | %d | %d | %d | %s | %s |\n", markdownCell(run.ScenarioID), run.Number,
				issue.ItemIndex, issue.ToolCallSeq, markdownCell(c.Service+"/"+c.Signal+"/"+c.Finding), markdownCell(issue.Reason))
		}
		for _, c := range evidence.Missing {
			fmt.Fprintf(b, "| %s | %d | — | — | %s | %s |\n", markdownCell(run.ScenarioID), run.Number,
				markdownCell(c.Service+"/"+c.Signal+"/"+c.Finding), missingFindingReason)
		}
	}
}

func intervalText(i *Interval) string {
	if i == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.1f%%–%.1f%%", i.Lower*100, i.Upper*100)
}

func writeConfiguration(b *strings.Builder, m Metadata) {
	dirty := ""
	if m.GitDirty != nil {
		dirty = strconv.FormatBool(*m.GitDirty)
	}
	fmt.Fprintln(b, "\n## Configuration\n\n| Key | Value |\n| --- | --- |")
	for _, row := range [][2]string{
		{"Started (UTC)", m.StartedAt.UTC().Format(time.RFC3339Nano)},
		{"Git SHA", m.GitSHA},
		{"Git dirty", dirty},
		{"Agent fingerprint", m.AgentFingerprint},
		{"Configured model", m.ConfiguredModel},
		{"Serving models", strings.Join(m.ServingModels, ", ")},
		{"Effort", m.Effort},
		{"Runs per scenario", strconv.Itoa(m.RunsPerScenario)},
		{"Baseline", m.Baseline},
		{"Traffic (requests/s)", strconv.Itoa(m.RPS)},
		{"Reset", strconv.FormatBool(m.Reset)},
		{"Cooldown", m.Cooldown},
		{"Investigation budgets (LLM requests / tool calls / duration)", fmt.Sprintf("%d / %d / %s", m.MaxLLMRequests, m.MaxToolCalls, m.MaxDuration)},
		{"LLM limits (tokens / retries)", fmt.Sprintf("%d / %d", m.LLMMaxTokens, m.LLMMaxRetries)},
		{"LLM timeouts (attempt / preflight)", m.LLMAttemptTimeout + " / " + m.LLMPreflightTimeout},
		{"Timeouts (tool call / HTTP / health probe)", m.ToolCallTimeout + " / " + m.HTTPTimeout + " / " + m.HealthTimeout},
		{"Tool output limit (bytes)", strconv.Itoa(m.ToolMaxOutputBytes)},
	} {
		fmt.Fprintf(b, "| %s | %s |\n", row[0], markdownCell(row[1]))
	}
	if len(m.BackendImages) > 0 {
		fmt.Fprintln(b, "\n| Backend | Image reference | Repository digests |\n| --- | --- | --- |")
		for _, name := range slices.Sorted(maps.Keys(m.BackendImages)) {
			image := m.BackendImages[name]
			fmt.Fprintf(b, "| %s | %s | %s |\n", markdownCell(name), markdownCell(image.Reference), markdownCell(strings.Join(image.Digests, ", ")))
		}
	}
	if len(m.Scenarios) > 0 {
		fmt.Fprintln(b, "\n| Scenario | Scenario SHA-256 | Ground truth SHA-256 |\n| --- | --- | --- |")
		for _, sc := range m.Scenarios {
			fmt.Fprintf(b, "| %s | %s | %s |\n", markdownCell(sc.ID), markdownCell(sc.ScenarioSHA256), markdownCell(sc.GroundTruthSHA256))
		}
	}
}

func writeAggregateTable(b *strings.Builder, r Report, title, columns string, row func(Aggregate) string) {
	fmt.Fprintf(b, "\n## %s\n\n| %s |\n|%s\n", title, columns, strings.Repeat(" --- |", strings.Count(columns, "|")+1))
	fmt.Fprintf(b, "| Overall | %s |\n", row(r.Overall))
	for _, sc := range r.PerScenario {
		fmt.Fprintf(b, "| %s | %s |\n", markdownCell(sc.ScenarioID), row(sc.Aggregate))
	}
}

func markdownCell(value string) string {
	if value == "" {
		return "n/a"
	}
	return strings.NewReplacer("\\", "\\\\", "|", "\\|", "<", "&lt;", ">", "&gt;", "\r", " ", "\n", " ").Replace(value)
}

func number(value *float64, format string) string {
	if value == nil {
		return "n/a"
	}
	return fmt.Sprintf(format, *value)
}

func percentage(value *float64) string {
	if value == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.1f%%", *value*100)
}
