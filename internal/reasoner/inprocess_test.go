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

package reasoner

import (
	"context"
	"errors"
	"testing"

	incidentsv1alpha1 "github.com/yih0nk/hivemind/api/v1alpha1"
)

// neverAgent fails the test if the in-process synthesizer is run.
type neverAgent struct{ t *testing.T }

func (neverAgent) Name() string { return SynthesizerKey }

func (n neverAgent) Run(context.Context, *incidentsv1alpha1.IncidentTriage) (string, error) {
	n.t.Error("synthesizer ran for a run that requires approval")
	return "", nil
}

func TestInProcess_RefusesRunsThatRequireApproval(t *testing.T) {
	triage := &incidentsv1alpha1.IncidentTriage{
		Spec: incidentsv1alpha1.IncidentTriageSpec{RequireApproval: true},
	}

	_, err := NewInProcess(neverAgent{t: t}).Synthesize(t.Context(), triage)
	if !errors.Is(err, ErrApprovalUnsupported) {
		t.Fatalf("Synthesize() err = %v, want ErrApprovalUnsupported", err)
	}
}
