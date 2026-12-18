package tools

import (
	"fmt"
	"slices"
	"time"

	"github.com/ipekutku/ai-sre-agent/internal/diagnosis"
)

// MeasurementWindow is the lookback used by standard latency and error queries.
const MeasurementWindow = 30 * time.Second

// Measurement describes a standard, service-labelled Prometheus observation.
// A measurement describes the query and units, without interpreting the values.
type Measurement struct {
	Service string `json:"service"`
	Signal  string `json:"signal"`
}

var measurementSignals = []string{
	diagnosis.ServerLatency, diagnosis.DependencyLatency, diagnosis.ServerErrors,
	diagnosis.DependencyErrors, diagnosis.Availability,
}

func (m Measurement) query() (string, error) {
	if !slices.Contains(diagnosis.Services(), m.Service) {
		return "", InvalidInput("measurement.service must be a catalog service")
	}
	switch m.Signal {
	case diagnosis.ServerLatency:
		return latencyQuery("server", m.Service), nil
	case diagnosis.DependencyLatency:
		return latencyQuery("client", m.Service), nil
	case diagnosis.ServerErrors:
		return errorRatioQuery("server", m.Service, "5.."), nil
	case diagnosis.DependencyErrors:
		return errorRatioQuery("client", m.Service, "5..|error"), nil
	case diagnosis.Availability:
		return fmt.Sprintf(`up{job=%q}`, m.Service), nil
	default:
		return "", InvalidInput("measurement.signal is unsupported")
	}
}

func latencyQuery(role, service string) string {
	return fmt.Sprintf(`histogram_quantile(0.95, sum by (job, le) (rate(http_%s_request_duration_seconds_bucket{job=%q}[%s])))`, role, service, MeasurementWindow)
}

func errorRatioQuery(role, service, statuses string) string {
	all := fmt.Sprintf(`sum by (job) (rate(http_%s_request_duration_seconds_count{job=%q}[%s]))`, role, service, MeasurementWindow)
	failed := fmt.Sprintf(`sum by (job) (rate(http_%s_request_duration_seconds_count{job=%q,status=~%q}[%s]))`, role, service, statuses, MeasurementWindow)
	// Preserve zero when traffic exists but no errors have been recorded.
	return fmt.Sprintf(`(%s or 0 * %s) / %s`, failed, all, all)
}
