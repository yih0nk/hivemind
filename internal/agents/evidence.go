/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package agents

import (
	"encoding/json"
	"fmt"

	incidentsv1alpha1 "github.com/yih0nk/hivemind/api/v1alpha1"
)

// Report statuses an agent uses instead of a finding. Both mean "this
// output carries nothing to reason over".
const (
	// StatusNoEvidence marks a report from an agent that found nothing to
	// look at (no pods, no readable logs).
	StatusNoEvidence = "no_evidence"
	// statusSoftError marks a report degraded by a malformed LLM response.
	statusSoftError = "error"
)

// evidenceAgents are the agents whose reports describe the incident itself.
// The runbook agent is deliberately absent: a matching runbook is advice,
// not evidence that anything in particular went wrong.
var evidenceAgents = []string{logTriageName, metricsCorrelatorName}

// statusReport renders the {agent, status, summary} shape shared by
// every non-finding report.
func statusReport(agentName, status, summary string) (string, error) {
	out, err := json.Marshal(map[string]string{
		"agent":   agentName,
		"status":  status,
		"summary": summary,
	})
	if err != nil {
		return "", fmt.Errorf("marshaling %s report: %w", status, err)
	}
	return string(out), nil
}

// hasFinding reports whether an agent output carries a usable finding:
// present, and neither a no-evidence/soft-error report nor the metrics
// agent's {"error": ...} report for an unreachable Prometheus.
func hasFinding(out string) bool {
	if out == "" {
		return false
	}
	var probe struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal([]byte(out), &probe); err != nil {
		// Not JSON we recognize as a non-finding: treat as evidence.
		return true
	}
	return probe.Status != StatusNoEvidence && probe.Status != statusSoftError && probe.Error == ""
}

// NoEvidence reports whether none of the evidence agents produced a usable
// finding. The reconciler uses it to skip synthesis: a root cause inferred
// from nothing is worse than no root cause.
func NoEvidence(outputs map[string]string) bool {
	for _, name := range evidenceAgents {
		if hasFinding(outputs[name]) {
			return false
		}
	}
	return true
}

// NoEvidenceSynthesis is the synthesis report recorded when there is no
// evidence: the synthesizer schema with an explicit status, zero confidence
// and no root cause.
func NoEvidenceSynthesis(triage *incidentsv1alpha1.IncidentTriage) string {
	out, err := json.Marshal(map[string]any{
		"status":    StatusNoEvidence,
		"rootCause": "",
		"recommendedFix": fmt.Sprintf(
			"No pod logs or metrics were available for namespace %q. Check the affectedPodSelector "+
				"and that Prometheus is reachable, then file the triage again.",
			triage.Spec.AffectedNamespace),
		"confidence":      0,
		"severity":        string(triage.Spec.Severity),
		"estimatedImpact": "",
	})
	if err != nil {
		// Only strings and numbers above; Marshal cannot fail on them.
		return `{"status":"no_evidence"}`
	}
	return string(out)
}
