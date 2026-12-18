package evaluation

import (
	"math"
	"slices"
)

type Aggregate struct {
	Planned              int             `json:"planned"`
	Attempted            int             `json:"attempted"`
	InvestigationStarted int             `json:"investigation_started"`
	Completed            int             `json:"completed"`
	SetupFailed          int             `json:"setup_failed"`
	Cancelled            int             `json:"cancelled"`
	CleanupFailed        int             `json:"cleanup_failed"`
	Unattempted          int             `json:"unattempted"`
	Correct              int             `json:"correct"`
	StrictPasses         int             `json:"strict_passes"`
	StrictPassRate       *float64        `json:"strict_pass_rate"`
	StrictPassWilson95   *Interval       `json:"strict_pass_wilson_95"`
	Evidence             EvidenceScore   `json:"evidence"`
	ValidDiagnoses       int             `json:"valid_diagnoses"`
	Accuracy             *float64        `json:"accuracy"`
	AccuracyWilson95     *Interval       `json:"accuracy_wilson_95"`
	SuccessRate          *float64        `json:"investigation_success_rate"`
	Outcomes             map[Outcome]int `json:"investigation_outcomes"`
	Totals               Counters        `json:"totals"`
	MeanToolCalls        *float64        `json:"tool_calls_mean"`
	MedianToolCalls      *float64        `json:"tool_calls_median"`
	MaxToolCalls         *float64        `json:"tool_calls_max"`
	MedianDurationMS     *float64        `json:"median_duration_ms"`
	P90DurationMS        *float64        `json:"p90_duration_ms"`
	Cost                 CostSummary     `json:"cost"`
}

type Interval struct {
	Lower float64 `json:"lower"`
	Upper float64 `json:"upper"`
}

type CostSummary struct {
	KnownRuns        int      `json:"known_runs"`
	UnknownRuns      int      `json:"unknown_runs"`
	TotalUSD         *float64 `json:"total_usd"`
	MeanUSD          *float64 `json:"mean_usd"`
	Partial          bool     `json:"partial"`
	KnownSubtotalUSD *float64 `json:"known_subtotal_usd"`
	MeanKnownOnlyUSD *float64 `json:"mean_known_only_usd"`
}

func aggregate(planned int, runs []Run) Aggregate {
	a := Aggregate{
		Planned: planned, Attempted: len(runs), Unattempted: planned - len(runs),
		Outcomes: map[Outcome]int{},
	}
	var calls, durations []float64
	var cost float64
	for _, run := range runs {
		a.SetupFailed += count(run.SetupFailed)
		a.Cancelled += count(run.Cancelled)
		a.CleanupFailed += count(run.CleanupFailed)
		a.Completed += count(run.Completed)
		inv := run.Investigation
		if inv == nil {
			continue
		}
		a.InvestigationStarted++
		a.Correct += count(inv.Outcome == OutcomeCorrect)
		a.ValidDiagnoses += count(inv.ValidDiagnosis)
		a.StrictPasses += count(inv.StrictPass)
		if e := inv.Evidence; inv.ValidDiagnosis && e != nil {
			a.Evidence.Items += e.Items
			a.Evidence.Resolved += e.Resolved
			a.Evidence.Correct += e.Correct
			a.Evidence.Required += e.Required
			a.Evidence.Established += e.Established
			a.Evidence.Contradictions += e.Contradictions
		}
		a.Outcomes[inv.Outcome]++
		a.Totals.add(inv.Counters)
		calls = append(calls, float64(inv.ToolCalls))
		durations = append(durations, inv.DurationMS)
		if inv.CostUSD != nil {
			a.Cost.KnownRuns++
			cost += *inv.CostUSD
		}
	}

	n := a.InvestigationStarted
	if n == 0 {
		return a
	}
	a.Accuracy = ratio(float64(a.Correct), n)
	a.StrictPassRate = ratio(float64(a.StrictPasses), n)
	a.StrictPassWilson95 = wilson95(a.StrictPasses, n)
	a.Evidence.ProvenanceCoverage = ratio(float64(a.Evidence.Resolved), a.Evidence.Items)
	a.Evidence.Correctness = ratio(float64(a.Evidence.Correct), a.Evidence.Items)
	a.Evidence.Completeness = ratio(float64(a.Evidence.Established), a.Evidence.Required)
	a.SuccessRate = ratio(float64(a.ValidDiagnoses), n)
	a.AccuracyWilson95 = wilson95(a.Correct, n)
	a.MeanToolCalls = ratio(float64(a.Totals.ToolCalls), n)
	slices.Sort(calls)
	slices.Sort(durations)
	a.MedianToolCalls = percentile(calls, 0.5)
	a.MaxToolCalls = percentile(calls, 1)
	a.MedianDurationMS = percentile(durations, 0.5)
	a.P90DurationMS = percentile(durations, 0.9)
	a.Cost.UnknownRuns = n - a.Cost.KnownRuns
	switch {
	case a.Cost.KnownRuns == n:
		a.Cost.TotalUSD, a.Cost.MeanUSD = &cost, ratio(cost, n)
	case a.Cost.KnownRuns > 0:
		a.Cost.Partial = true
		a.Cost.KnownSubtotalUSD = &cost
		a.Cost.MeanKnownOnlyUSD = ratio(cost, a.Cost.KnownRuns)
	}
	return a
}

func (c *Counters) add(v Counters) {
	c.ToolCalls += v.ToolCalls
	c.FailedToolCalls += v.FailedToolCalls
	c.DuplicateToolCalls += v.DuplicateToolCalls
	c.InvalidToolCalls += v.InvalidToolCalls
	c.RejectedDiagnoses += v.RejectedDiagnoses
	c.LLMRequests += v.LLMRequests
	c.LLMRetries += v.LLMRetries
	c.InputTokens += v.InputTokens
	c.OutputTokens += v.OutputTokens
	c.CacheReadTokens += v.CacheReadTokens
	c.CacheWriteTokens += v.CacheWriteTokens
}

func count(b bool) int {
	if b {
		return 1
	}
	return 0
}

func ratio(numerator float64, denominator int) *float64 {
	if denominator == 0 {
		return nil
	}
	value := numerator / float64(denominator)
	return &value
}

// percentile interpolates between adjacent values at p*(n-1) in sorted samples.
func percentile(sorted []float64, p float64) *float64 {
	if len(sorted) == 0 {
		return nil
	}
	rank := p * float64(len(sorted)-1)
	lo, hi := int(math.Floor(rank)), int(math.Ceil(rank))
	value := sorted[lo] + (rank-float64(lo))*(sorted[hi]-sorted[lo])
	return &value
}

func wilson95(correct, started int) *Interval {
	if started == 0 {
		return nil
	}
	const z = 1.959963984540054
	n := float64(started)
	p := float64(correct) / n
	denominator := 1 + z*z/n
	center := (p + z*z/(2*n)) / denominator
	margin := z * math.Sqrt((p*(1-p)+z*z/(4*n))/n) / denominator
	return &Interval{Lower: max(0, center-margin), Upper: min(1, center+margin)}
}
