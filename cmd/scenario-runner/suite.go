package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ipekutku/ai-sre-agent/internal/evaluation"
	"github.com/ipekutku/ai-sre-agent/internal/runner"
	"github.com/ipekutku/ai-sre-agent/internal/scenarios"
)

type suiteScenario struct {
	definition scenarios.Scenario
	truth      evaluation.GroundTruth
}

type scenarioExecutor interface {
	Run(context.Context, scenarios.Scenario) (runner.RunRecord, error)
}

func runSuite(ctx context.Context, logger *slog.Logger, out io.Writer, o options) (bool, error) {
	if o.runs <= 0 {
		return false, errors.New("-runs must be a positive integer")
	}
	if o.cooldown < 0 {
		return false, errors.New("-cooldown must be non-negative")
	}
	ids, err := scenarioIDs(o.suiteDir, o.selected)
	if err != nil {
		return false, err
	}
	if o.runs > math.MaxInt/len(ids) {
		return false, errors.New("suite run count overflows int")
	}
	if o.reset && o.cooldown > 0 {
		logger.Warn("suite cooldown requires -reset=false", "requested_cooldown", o.cooldown)
	}

	metadata := suiteMetadata(o, ids)
	captureGit(ctx, &metadata)
	dir, err := createReportDir("eval-results", metadata.StartedAt)
	if err != nil {
		return false, fmt.Errorf("create suite report directory: %w", err)
	}

	runs, stop, runErr := executeSuite(ctx, logger, out, o, &metadata)
	imageCtx, cancelImages := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	metadata.BackendImages = composeBackendImages(imageCtx, o.composeFile)
	cancelImages()
	report := evaluation.BuildReport(metadata, runs, stop)
	writeErr := saveSuiteReport(dir, report)
	if writeErr == nil {
		fmt.Fprintf(out, "\nSuite: %d correct / %d started, %d completed / %d planned.\nReports: %s\n",
			report.Overall.Correct, report.Overall.InvestigationStarted, report.Overall.Completed, report.Overall.Planned, dir)
	}
	err = errors.Join(runErr, writeErr)
	return err == nil && suitePassed(report), err
}

func suitePassed(report evaluation.Report) bool {
	return report.Complete && report.Overall.Correct == report.Overall.Planned
}

func executeSuite(ctx context.Context, logger *slog.Logger, out io.Writer, o options, metadata *evaluation.Metadata) ([]evaluation.Run, evaluation.StopReason, error) {
	selected, err := loadSuiteScenarios(ctx, o.suiteDir, metadata.Scenarios)
	if ctx.Err() != nil {
		return nil, evaluation.StopCancelled, ctx.Err()
	}
	if err != nil {
		return nil, evaluation.StopPreflight, err
	}
	session, err := prepareRunner(ctx, logger, o)
	if err != nil {
		if ctx.Err() != nil {
			return nil, evaluation.StopCancelled, errors.Join(err, ctx.Err())
		}
		return nil, evaluation.StopPreflight, err
	}
	defer session.closeTelemetry()
	metadata.AgentFingerprint, err = session.investigator.Fingerprint()
	if err != nil {
		return nil, evaluation.StopPreflight, err
	}
	return runScenarios(ctx, out, session.execution, session.flushTraces, selected, o.runs, o.effectiveCooldown())
}

func loadSuiteScenarios(ctx context.Context, root string, entries []evaluation.ScenarioMetadata) ([]suiteScenario, error) {
	selected := make([]suiteScenario, 0, len(entries))
	for i := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry := &entries[i]
		dir := filepath.Join(root, entry.ID)
		sc, scHash, err := scenarios.LoadWithHash(dir)
		if err != nil {
			return nil, err
		}
		entry.ScenarioSHA256 = scHash
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		gt, truthHash, err := evaluation.LoadGroundTruthWithHash(dir)
		if err != nil {
			return nil, err
		}
		entry.GroundTruthSHA256 = truthHash
		selected = append(selected, suiteScenario{definition: sc, truth: gt})
	}
	return selected, nil
}

func (o options) effectiveCooldown() time.Duration {
	if o.reset {
		return 0
	}
	return o.cooldown
}

func runScenarios(ctx context.Context, out io.Writer, execution scenarioExecutor, flushTraces func(context.Context), selected []suiteScenario, repeats int, cooldown time.Duration) ([]evaluation.Run, evaluation.StopReason, error) {
	var runs []evaluation.Run
	for _, sc := range selected {
		for i := 0; i < repeats; i++ {
			if err := ctx.Err(); err != nil {
				return runs, evaluation.StopCancelled, err
			}
			if len(runs) > 0 && cooldown > 0 {
				timer := time.NewTimer(cooldown)
				select {
				case <-ctx.Done():
					timer.Stop()
					return runs, evaluation.StopCancelled, ctx.Err()
				case <-timer.C:
					if err := ctx.Err(); err != nil {
						return runs, evaluation.StopCancelled, err
					}
				}
			}
			number := i + 1
			fmt.Fprintf(out, "=== %s: run %d of %d\n", sc.definition.ID, number, repeats)
			record, err := execution.Run(ctx, sc.definition)
			if flushTraces != nil {
				flushTraces(ctx)
			}
			result := evaluation.EvaluateRun(number, sc.definition, sc.truth, record)
			runs = append(runs, result)
			if inv := result.Investigation; inv != nil {
				verdict := "FAIL"
				if inv.Outcome == evaluation.OutcomeCorrect {
					verdict = "PASS"
				}
				fmt.Fprintf(out, "    %s (%s; actual %q, expected %q, strict pass %t)\n", verdict, inv.Outcome, inv.ActualRootCause, inv.ExpectedRootCause, inv.StrictPass)
			}
			if err != nil {
				// The runner returns only cleanup or cancellation errors after investigation starts.
				stop := evaluation.StopSetup
				switch {
				case result.CleanupFailed:
					stop = evaluation.StopCleanup
				case result.Cancelled:
					stop = evaluation.StopCancelled
				}
				return runs, stop, fmt.Errorf("%s run %d: %w", sc.definition.ID, number, err)
			}
		}
	}
	return runs, "", nil
}

func scenarioIDs(root, filter string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read suite: %w", err)
	}
	var all []string
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			all = append(all, entry.Name())
		}
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("no scenario directories in %s", root)
	}
	if filter == "" {
		return all, nil
	}
	var selected []string
	for _, item := range strings.Split(filter, ",") {
		id := strings.TrimSpace(item)
		if !slices.Contains(all, id) {
			return nil, fmt.Errorf("unknown scenario %q in %s", id, root)
		}
		if slices.Contains(selected, id) {
			return nil, fmt.Errorf("duplicate scenario %q", id)
		}
		selected = append(selected, id)
	}
	slices.Sort(selected)
	return selected, nil
}

func createReportDir(root string, now time.Time) (string, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	dir := filepath.Join(root, now.UTC().Format("20060102T150405.000000000Z"))
	return dir, os.Mkdir(dir, 0o755)
}

func saveSuiteReport(dir string, report evaluation.Report) error {
	var md bytes.Buffer
	if err := evaluation.WriteMarkdown(&md, report); err != nil {
		return err
	}
	markdownErr := os.WriteFile(filepath.Join(dir, "evaluation.md"), md.Bytes(), 0o644)
	data, jsonErr := json.MarshalIndent(report, "", "  ")
	if jsonErr == nil {
		jsonErr = os.WriteFile(filepath.Join(dir, "evaluation.json"), append(data, '\n'), 0o644)
	}
	if err := errors.Join(markdownErr, jsonErr); err != nil {
		return fmt.Errorf("write suite report: %w", err)
	}
	return nil
}
