package diagnosis

import (
	"fmt"
	"slices"
)

const (
	CheckoutService  = "checkout-api"
	InventoryService = "inventory-api"

	ServerLatency     = "server_latency"
	DependencyLatency = "dependency_latency"
	ServerErrors      = "server_errors"
	DependencyErrors  = "dependency_errors"
	Timeouts          = "timeouts"
	Availability      = "availability"

	Elevated    = "elevated"
	Normal      = "normal"
	Available   = "available"
	Unavailable = "unavailable"
)

func Services() []string { return []string{CheckoutService, InventoryService} }
func EvidenceTools() []string {
	return []string{"query_metrics", "query_traces", "query_logs", "inspect_service"}
}
func Signals() []string {
	return []string{ServerLatency, DependencyLatency, ServerErrors, DependencyErrors, Timeouts, Availability}
}
func Findings() []string { return []string{Elevated, Normal, Available, Unavailable} }

// Claim identifies a typed observation, independent of how it was collected.
type Claim struct {
	Service string `json:"service" yaml:"service"`
	Signal  string `json:"signal" yaml:"signal"`
	Finding string `json:"finding" yaml:"finding"`
}

func (c Claim) Validate() error {
	if !slices.Contains(Services(), c.Service) {
		return fmt.Errorf("unknown service %q", c.Service)
	}
	if !slices.Contains(Signals(), c.Signal) {
		return fmt.Errorf("unknown signal %q", c.Signal)
	}
	if c.Signal == Availability {
		if c.Finding == Available || c.Finding == Unavailable {
			return nil
		}
	} else if c.Finding == Elevated || c.Finding == Normal {
		return nil
	}
	return fmt.Errorf("finding %q is incompatible with signal %q", c.Finding, c.Signal)
}

// Citation selects a returned observation using zero-based array indices.
type Citation struct {
	ToolCallSeq int    `json:"tool_call_seq"`
	ItemIndex   *int   `json:"item_index,omitempty"`
	SampleIndex *int   `json:"sample_index,omitempty"`
	TraceIndex  *int   `json:"trace_index,omitempty"`
	Field       string `json:"field,omitempty"`
}

func (e Evidence) validate() error {
	if e.Source == "" || e.Observation == "" {
		return fmt.Errorf("source and observation are required")
	}
	if err := e.Claim.Validate(); err != nil {
		return err
	}
	if !slices.Contains(EvidenceTools(), e.Tool) {
		return fmt.Errorf("unknown evidence tool %q", e.Tool)
	}
	c := e.Citation
	if c.ToolCallSeq < 1 {
		return fmt.Errorf("citation.tool_call_seq must be positive")
	}
	for _, i := range []*int{c.ItemIndex, c.SampleIndex, c.TraceIndex} {
		if i != nil && *i < 0 {
			return fmt.Errorf("citation indices must be nonnegative")
		}
	}
	var valid bool
	switch e.Tool {
	case "query_metrics":
		valid = c.ItemIndex != nil && c.SampleIndex != nil && c.TraceIndex == nil && c.Field == ""
	case "query_traces":
		valid = c.ItemIndex != nil && c.SampleIndex == nil && c.Field == ""
	case "query_logs":
		valid = c.ItemIndex != nil && c.SampleIndex == nil && c.TraceIndex == nil && c.Field == ""
	case "inspect_service":
		valid = c.Field == "status" && c.ItemIndex == nil && c.SampleIndex == nil && c.TraceIndex == nil
	}
	if !valid {
		return fmt.Errorf("citation selector does not match %s", e.Tool)
	}
	return nil
}
