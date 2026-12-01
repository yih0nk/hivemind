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
	"testing"

	incidentsv1alpha1 "github.com/yih0nk/hivemind/api/v1alpha1"
)

func TestNoEvidence(t *testing.T) {
	const (
		finding     = `{"likelyCause":"memory leak","confidence":0.8}`
		noEvidence  = `{"agent":"logtriage","status":"no_evidence","summary":"no pods matched"}`
		softError   = `{"agent":"logtriage","status":"error","summary":"llm returned malformed JSON"}`
		promDown    = `{"error":"querying prometheus for cpu: connection refused"}`
		metricsOK   = `{"cpuTrend":"flat","memoryTrend":"rising","confidence":0.7}`
		runbookOnly = `{"matches":[{"name":"OOMKill","score":2}]}`
	)
	tests := []struct {
		name    string
		outputs map[string]string
		want    bool
	}{
		{"nothing at all", map[string]string{}, true},
		{"no pods and Prometheus down", map[string]string{logTriageName: noEvidence, metricsCorrelatorName: promDown}, true},
		{"a runbook match alone is not evidence", map[string]string{
			logTriageName: noEvidence, metricsCorrelatorName: promDown, runbookLookupName: runbookOnly}, true},
		{"malformed LLM output is not evidence", map[string]string{logTriageName: softError}, true},
		{"a log finding is evidence", map[string]string{logTriageName: finding, metricsCorrelatorName: promDown}, false},
		{"a metrics finding is evidence", map[string]string{logTriageName: noEvidence, metricsCorrelatorName: metricsOK}, false},
		{"unrecognized output counts as evidence", map[string]string{logTriageName: "plain text report"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NoEvidence(tt.outputs); got != tt.want {
				t.Errorf("NoEvidence() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNoEvidenceSynthesis(t *testing.T) {
	triage := &incidentsv1alpha1.IncidentTriage{Spec: incidentsv1alpha1.IncidentTriageSpec{
		Severity:          incidentsv1alpha1.SeverityCritical,
		AffectedNamespace: "payments",
	}}

	var report struct {
		Status     string  `json:"status"`
		RootCause  string  `json:"rootCause"`
		Confidence float64 `json:"confidence"`
		Severity   string  `json:"severity"`
	}
	if err := json.Unmarshal([]byte(NoEvidenceSynthesis(triage)), &report); err != nil {
		t.Fatalf("report is not valid JSON: %v", err)
	}
	if report.Status != StatusNoEvidence || report.RootCause != "" || report.Confidence != 0 {
		t.Errorf("report = %+v, want no_evidence with no root cause and zero confidence", report)
	}
	if report.Severity != "critical" {
		t.Errorf("severity = %q, want critical", report.Severity)
	}
}
