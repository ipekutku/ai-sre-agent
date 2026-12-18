package evaluation

import (
	"encoding/json"
	"math"
	"strconv"
	"time"

	"github.com/ipekutku/ai-sre-agent/internal/agent"
	"github.com/ipekutku/ai-sre-agent/internal/diagnosis"
	"github.com/ipekutku/ai-sre-agent/internal/tools"
)

type citedObservation struct {
	service      string
	at           time.Time
	callFinished time.Time
	metric       *tools.Measurement
	samples      []tools.Sample
	log          *tools.LogEntry
	span         *tools.TraceSpan
	status       string
}

const (
	missingObservation     = "selector does not resolve to a returned observation"
	needsMeasurement       = "signal and finding need a standard measurement"
	notRequestOrTimeout    = "log is not a request or timeout event"
	notErrorStatus         = "status code is not an error"
	belowDurationThreshold = "duration is below the threshold"
)

func resolveCitation(item diagnosis.Evidence, call agent.ToolCall, submissionRequest int) (citedObservation, string) {
	if call.Seq <= 0 || call.ErrorCode != "" {
		return citedObservation{}, "citation does not reference a successful recorded call"
	}
	if call.Tool != item.Tool {
		return citedObservation{}, "citation tool does not match the recorded call"
	}
	if submissionRequest > 0 && call.LLMRequest >= submissionRequest {
		return citedObservation{}, "cited tool result was unavailable at submission"
	}
	observation, ok := selectObservation(item, call)
	if !ok {
		return citedObservation{}, missingObservation
	}
	if observation.service != item.Service {
		return citedObservation{}, "cited observation has a different or unidentified service"
	}
	observation.callFinished = call.StartedAt.Add(call.Duration)
	return observation, ""
}

func selectObservation(item diagnosis.Evidence, call agent.ToolCall) (citedObservation, bool) {
	c := item.Citation
	switch item.Tool {
	case "query_metrics":
		var result tools.MetricResult
		if json.Unmarshal(call.Output, &result) != nil {
			break
		}
		series, ok := selected(result.Series, c.ItemIndex)
		if !ok {
			break
		}
		samples := series.Values
		if series.Value != nil {
			samples = []tools.Sample{*series.Value}
		}
		sample, ok := selected(samples, c.SampleIndex)
		if !ok {
			break
		}
		return citedObservation{
			service: series.Labels["job"], metric: result.Measurement,
			at: parsedTime(sample.Time), samples: samples[:*c.SampleIndex+1],
		}, true
	case "query_traces":
		if c.TraceIndex != nil {
			var result tools.TraceSearchResult
			if json.Unmarshal(call.Output, &result) != nil {
				break
			}
			trace, ok := selected(result.Traces, c.TraceIndex)
			if !ok {
				break
			}
			span, ok := selected(trace.Spans, c.ItemIndex)
			return citedObservation{service: span.Service}, ok
		}
		var result tools.Trace
		if json.Unmarshal(call.Output, &result) != nil {
			break
		}
		span, ok := selected(result.Spans, c.ItemIndex)
		return citedObservation{service: span.Service, span: &span, at: parsedTime(span.Start)}, ok
	case "query_logs":
		var result tools.LogResult
		if json.Unmarshal(call.Output, &result) != nil {
			break
		}
		entry, ok := selected(result.Entries, c.ItemIndex)
		return citedObservation{service: entry.Service, log: &entry, at: parsedTime(entry.Time)}, ok
	case "inspect_service":
		var result tools.ServiceInfo
		if json.Unmarshal(call.Output, &result) == nil && c.Field == "status" && result.Status != "" {
			return citedObservation{service: result.Name, status: result.Status, at: call.StartedAt}, true
		}
	}
	return citedObservation{}, false
}

func selected[T any](items []T, index *int) (T, bool) {
	if index != nil && *index >= 0 && *index < len(items) {
		return items[*index], true
	}
	var zero T
	return zero, false
}

func parsedTime(raw string) time.Time {
	value, _ := time.Parse(time.RFC3339Nano, raw)
	return value
}

func (o citedObservation) supports(claim diagnosis.Claim, threshold float64, window time.Duration, faultAppliedAt time.Time) string {
	switch {
	case len(o.samples) > 0:
		if o.metric == nil || o.metric.Service != claim.Service || o.metric.Signal != claim.Signal {
			return needsMeasurement
		}
	case o.status != "":
		if claim.Signal != diagnosis.Availability {
			return "health status only supports availability"
		}
	case o.span == nil && o.log == nil:
		return "trace search span lacks the fields needed to verify the finding"
	}
	if faultAppliedAt.IsZero() {
		return "fault application time is unavailable for evidence"
	}
	if o.at.IsZero() {
		return "observation timestamp is missing or malformed"
	}
	if o.at.Before(faultAppliedAt) {
		return "observation timestamp is before the incident"
	}
	if o.at.After(o.callFinished) {
		return "observation timestamp is after the cited call"
	}

	switch {
	case len(o.samples) > 0:
		return o.supportsMetric(claim, threshold, window, faultAppliedAt)
	case o.status != "":
		if (claim.Finding == diagnosis.Available && o.status == "healthy") ||
			(claim.Finding == diagnosis.Unavailable && (o.status == "unhealthy" || o.status == "unreachable")) {
			return ""
		}
		return "health status does not support the finding"
	case o.log != nil:
		return supportsLog(*o.log, claim, threshold)
	default:
		return supportsSpan(*o.span, claim, threshold)
	}
}

func supportsLog(entry tools.LogEntry, claim diagnosis.Claim, threshold float64) string {
	if claim.Signal == diagnosis.Availability {
		return "availability needs a health probe or standard measurement"
	}
	if claim.Finding != diagnosis.Elevated {
		return needsMeasurement
	}
	switch claim.Signal {
	case diagnosis.Timeouts:
		if entry.Attributes["error_kind"] != "timeout" {
			return notRequestOrTimeout
		}
	case diagnosis.ServerLatency, diagnosis.ServerErrors:
		if entry.Message != "request" || entry.Attributes["route"] == "" {
			return notRequestOrTimeout
		}
		if claim.Signal == diagnosis.ServerErrors {
			if !isServerError(entry.Attributes["status"]) {
				return notErrorStatus
			}
			return ""
		}
		ms, ok := metricValue(entry.Attributes["duration_ms"])
		if !ok {
			return "log duration is missing or non-finite"
		}
		if ms/1000 < threshold {
			return belowDurationThreshold
		}
	default:
		return needsMeasurement
	}
	return ""
}

func supportsSpan(span tools.TraceSpan, claim diagnosis.Claim, threshold float64) string {
	if claim.Signal == diagnosis.Availability {
		return "availability needs a health probe or standard measurement"
	}
	if claim.Signal == diagnosis.Timeouts {
		return "timeouts need a structured timeout log"
	}
	if claim.Finding != diagnosis.Elevated {
		return needsMeasurement
	}
	var kind string
	switch claim.Signal {
	case diagnosis.ServerLatency, diagnosis.ServerErrors:
		kind = "server"
	case diagnosis.DependencyLatency, diagnosis.DependencyErrors:
		kind = "client"
	default:
		return needsMeasurement
	}
	if span.Kind != kind {
		return "span kind does not match the signal"
	}
	code := span.Attributes["http.response.status_code"]
	if claim.Signal == diagnosis.ServerErrors || claim.Signal == diagnosis.DependencyErrors {
		if code == "" && span.Attributes["http.request.method"] == "" {
			return "span lacks HTTP attributes"
		}
		if isServerError(code) || (kind == "client" && code == "" && span.Status == "error") {
			return ""
		}
		return notErrorStatus
	}
	if span.Attributes["http.request.method"] == "" {
		return "span lacks HTTP attributes"
	}
	if span.DurationMS/1000 < threshold {
		return belowDurationThreshold
	}
	return ""
}

func isServerError(raw string) bool {
	code, err := strconv.Atoi(raw)
	return err == nil && code >= 500 && code < 600
}

func (o citedObservation) supportsMetric(claim diagnosis.Claim, threshold float64, window time.Duration, faultAppliedAt time.Time) string {
	latest := o.samples[len(o.samples)-1]
	value, ok := metricValue(latest.Value)
	if !ok {
		return "cited measurement value is missing or non-finite"
	}
	switch claim.Signal {
	case diagnosis.Availability:
		if (claim.Finding == diagnosis.Available && value == 1) ||
			(claim.Finding == diagnosis.Unavailable && value == 0) {
			return ""
		}
	case diagnosis.ServerLatency, diagnosis.DependencyLatency, diagnosis.ServerErrors, diagnosis.DependencyErrors:
		if claim.Finding == diagnosis.Elevated && value >= threshold && validMeasurementValue(claim.Signal, value) {
			return ""
		}
		if claim.Finding == diagnosis.Normal {
			return o.supportsNormal(claim.Signal, threshold, window, faultAppliedAt)
		}
	}
	return "measurement value does not support the finding"
}

func (o citedObservation) supportsNormal(signal string, threshold float64, window time.Duration, faultAppliedAt time.Time) string {
	earliest := faultAppliedAt.Add(tools.MeasurementWindow)
	var newer time.Time
	for i := len(o.samples) - 1; i >= 0; i-- {
		sample := o.samples[i]
		at := parsedTime(sample.Time)
		value, ok := metricValue(sample.Value)
		if !ok || !validMeasurementValue(signal, value) || value >= threshold ||
			at.IsZero() || at.Before(earliest) ||
			(!newer.IsZero() && (newer.Sub(at) <= 0 || newer.Sub(at) > 5*time.Second)) {
			break
		}
		if o.at.Sub(at) >= window {
			return ""
		}
		newer = at
	}
	return "normal finding needs continuous below-threshold samples with post-incident measurement windows"
}

func metricValue(raw string) (float64, bool) {
	value, err := strconv.ParseFloat(raw, 64)
	return value, err == nil && !math.IsNaN(value) && !math.IsInf(value, 0)
}

func validMeasurementValue(signal string, value float64) bool {
	return value >= 0 && ((signal != diagnosis.ServerErrors && signal != diagnosis.DependencyErrors) || value <= 1)
}
