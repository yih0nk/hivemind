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
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	incidentsv1alpha1 "github.com/yih0nk/hivemind/api/v1alpha1"
	"github.com/yih0nk/hivemind/internal/llm"
)

const (
	testAlert     = "PodCrashLooping"
	testNamespace = "payments"
	validReport   = `{"errorLines":["OOMKilled"],"likelyCause":"memory leak","confidence":0.8,"recommendedAction":"raise limits"}`
)

// someLog is what fakeLogReader serves for pods without a canned log, so
// cases about LLM handling have evidence to send.
const someLog = "level=error msg=boom"

const (
	wantNoEvidenceStatus = `"status":"no_evidence"`
	crashLoopBackOff     = "CrashLoopBackOff"
)

// fakeLogReader serves canned logs keyed by pod name, or by
// "pod/container" and "pod/container/previous" when a case needs
// per-container or previous-instance logs. It records every request.
type fakeLogReader struct {
	logs  map[string]string
	err   error
	empty bool // serve "" instead of someLog for unknown keys

	requests []string
}

func (f *fakeLogReader) PodLogs(_ context.Context, _, pod string, opts *corev1.PodLogOptions) (string, error) {
	key := pod
	if opts.Container != "" {
		key += "/" + opts.Container
	}
	if opts.Previous {
		key += "/previous"
	}
	f.requests = append(f.requests, key)
	if f.err != nil {
		return "", f.err
	}
	if text, ok := f.logs[key]; ok {
		return text, nil
	}
	if f.empty {
		return "", nil
	}
	return someLog, nil
}

func testPod(name string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      name,
		Namespace: testNamespace,
		Labels:    map[string]string{"app": "checkout"},
	}}
}

func TestLogTriageAgentRun(t *testing.T) {
	tests := []struct {
		name        string
		pods        []client.Object
		logReader   *fakeLogReader
		llmResponse string
		llmErr      error

		wantOutput         string
		wantOutputContains []string
		wantErrContains    string
		promptContains     []string
		promptExcludes     []string
		wantNoLLM          bool
	}{
		{
			name:        "pods found and LLM returns valid JSON",
			pods:        []client.Object{testPod("checkout-1")},
			logReader:   &fakeLogReader{logs: map[string]string{"checkout-1": "panic: out of memory"}},
			llmResponse: validReport,
			wantOutput:  validReport,
			promptContains: []string{
				"=== pod checkout-1 ===",
				"panic: out of memory",
			},
		},
		{
			name:        "no pods matched is a no-evidence report, LLM never called",
			pods:        nil,
			logReader:   &fakeLogReader{},
			llmResponse: validReport,
			wantNoLLM:   true,
			wantOutputContains: []string{
				wantNoEvidenceStatus,
				`"agent":"logtriage"`,
				noPodsMessage,
			},
		},
		{
			name:        "pods with only empty logs are a no-evidence report",
			pods:        []client.Object{testPod("checkout-1")},
			logReader:   &fakeLogReader{empty: true},
			llmResponse: validReport,
			wantNoLLM:   true,
			wantOutputContains: []string{
				wantNoEvidenceStatus,
				"none had readable logs",
			},
		},
		{
			name:        "pods with only unreadable logs are a no-evidence report",
			pods:        []client.Object{testPod("checkout-1")},
			logReader:   &fakeLogReader{err: errors.New("container is creating")},
			llmResponse: validReport,
			wantNoLLM:   true,
			wantOutputContains: []string{
				wantNoEvidenceStatus,
			},
		},
		{
			name:        softErrorCaseName,
			pods:        []client.Object{testPod("checkout-1")},
			logReader:   &fakeLogReader{},
			llmResponse: "Sure! The problem is probably DNS.",
			wantOutputContains: []string{
				`"agent":"logtriage"`,
				wantSoftErrorStatus,
				wantSoftErrorSummary,
			},
		},
		{
			name:            "LLM failure propagates",
			pods:            []client.Object{testPod("checkout-1")},
			logReader:       &fakeLogReader{},
			llmErr:          errors.New("ollama unreachable"),
			wantErrContains: "ollama unreachable",
		},
		{
			name:        "code-fenced JSON is unwrapped",
			pods:        []client.Object{testPod("checkout-1")},
			logReader:   &fakeLogReader{},
			llmResponse: "```json\n" + validReport + "\n```",
			wantOutput:  validReport,
		},
		{
			name:        "two fenced JSON blocks keep only the first value",
			pods:        []client.Object{testPod("checkout-1")},
			logReader:   &fakeLogReader{},
			llmResponse: "```json\n" + validReport + "\n```\n\n```json\n{\"errorLines\":[]}\n```",
			wantOutput:  validReport,
		},
		{
			name: "only the first three pods contribute logs",
			pods: []client.Object{
				testPod("checkout-1"), testPod("checkout-2"),
				testPod("checkout-3"), testPod("checkout-4"),
			},
			logReader:      &fakeLogReader{},
			llmResponse:    validReport,
			wantOutput:     validReport,
			promptContains: []string{"checkout-3"},
			promptExcludes: []string{"checkout-4"},
		},
		{
			name: "an empty log is noted while other pods still report",
			pods: []client.Object{testPod("checkout-1"), testPod("checkout-2")},
			logReader: &fakeLogReader{
				empty: true,
				logs:  map[string]string{"checkout-2": "panic: nil map"},
			},
			llmResponse: validReport,
			wantOutput:  validReport,
			promptContains: []string{
				"=== pod checkout-1 ===\n<no log output>",
				"panic: nil map",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(tt.pods...).Build()
			fakeLLM := &llm.FakeLLMClient{Response: tt.llmResponse, Err: tt.llmErr}
			agent := NewLogTriageAgent(c, tt.logReader, fakeLLM)

			triage := &incidentsv1alpha1.IncidentTriage{
				Spec: incidentsv1alpha1.IncidentTriageSpec{
					AlertName:           testAlert,
					Severity:            incidentsv1alpha1.SeverityCritical,
					AffectedNamespace:   testNamespace,
					AffectedPodSelector: map[string]string{"app": "checkout"},
				},
			}

			out, err := agent.Run(t.Context(), triage)

			if tt.wantErrContains != "" {
				if err == nil {
					t.Fatalf("Run() = %q, want error containing %q", out, tt.wantErrContains)
				}
				if !strings.Contains(err.Error(), tt.wantErrContains) {
					t.Fatalf("error %q does not contain %q", err, tt.wantErrContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("Run() unexpected error: %v", err)
			}
			if tt.wantOutput != "" && out != tt.wantOutput {
				t.Errorf("Run() = %q, want %q", out, tt.wantOutput)
			}
			for _, want := range tt.wantOutputContains {
				if !strings.Contains(out, want) {
					t.Errorf("Run() = %q, missing %q", out, want)
				}
			}

			calls := fakeLLM.Calls()
			if tt.wantNoLLM {
				if len(calls) != 0 {
					t.Fatalf("LLM called %d times, want 0 (no evidence to analyze)", len(calls))
				}
				return
			}
			if len(calls) != 1 {
				t.Fatalf("LLM called %d times, want 1", len(calls))
			}
			if !strings.Contains(calls[0].SystemPrompt, "SRE") || !strings.Contains(calls[0].SystemPrompt, "JSON") {
				t.Errorf("system prompt missing role/format instructions: %q", calls[0].SystemPrompt)
			}
			for _, want := range tt.promptContains {
				if !strings.Contains(calls[0].UserPrompt, want) {
					t.Errorf("user prompt missing %q:\n%s", want, calls[0].UserPrompt)
				}
			}
			for _, exclude := range tt.promptExcludes {
				if strings.Contains(calls[0].UserPrompt, exclude) {
					t.Errorf("user prompt should not contain %q:\n%s", exclude, calls[0].UserPrompt)
				}
			}
		})
	}
}

// checkoutTriage targets the pods testPod builds.
func checkoutTriage() *incidentsv1alpha1.IncidentTriage {
	return &incidentsv1alpha1.IncidentTriage{Spec: incidentsv1alpha1.IncidentTriageSpec{
		AlertName:           testAlert,
		Severity:            incidentsv1alpha1.SeverityCritical,
		AffectedNamespace:   testNamespace,
		AffectedPodSelector: testPod("").Labels,
	}}
}

// crashingPod is a two-container pod whose "server" container has restarted
// after an OOM kill, next to a healthy sidecar.
func crashingPod() *corev1.Pod {
	pod := testPod("checkout-1")
	pod.Spec.Containers = []corev1.Container{{Name: "server"}, {Name: "sidecar"}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{
		{
			Name:         "server",
			RestartCount: 4,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason: crashLoopBackOff,
			}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				Reason: "OOMKilled", ExitCode: 137,
			}},
		},
		{Name: "sidecar"},
	}
	return pod
}

func TestLogTriageReadsEveryContainerAndThePreviousInstance(t *testing.T) {
	reader := &fakeLogReader{logs: map[string]string{
		"checkout-1/server/previous": "fatal: heap exhausted",
		"checkout-1/server":          "starting up",
		"checkout-1/sidecar":         "proxy ready",
	}}
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(crashingPod()).Build()
	fakeLLM := &llm.FakeLLMClient{Response: validReport}
	agent := NewLogTriageAgent(c, reader, fakeLLM)

	triage := checkoutTriage()
	if _, err := agent.Run(t.Context(), triage); err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}

	// Each container is named in its request (an unnamed request against a
	// multi-container pod is rejected by the API server), and only the
	// restarted container is asked for its previous instance.
	want := []string{"checkout-1/server/previous", "checkout-1/server", "checkout-1/sidecar"}
	if fmt.Sprint(reader.requests) != fmt.Sprint(want) {
		t.Errorf("log requests = %v, want %v", reader.requests, want)
	}

	prompt := fakeLLM.Calls()[0].UserPrompt
	for _, wantText := range []string{
		"=== pod checkout-1 container server (state) ===",
		"restarts: 4",
		"waiting: CrashLoopBackOff",
		"terminated: reason=OOMKilled exitCode=137",
		"=== pod checkout-1 container server (previous, crashed instance) ===\nfatal: heap exhausted",
		"=== pod checkout-1 container sidecar ===\nproxy ready",
	} {
		if !strings.Contains(prompt, wantText) {
			t.Errorf("prompt missing %q:\n%s", wantText, prompt)
		}
	}
	if strings.Index(prompt, "fatal: heap exhausted") > strings.Index(prompt, "starting up") {
		t.Errorf("previous instance's log should come before the current one:\n%s", prompt)
	}
}

func TestLogTriageRecordedFailureIsEvidenceWithoutLogs(t *testing.T) {
	// The kubelet says the container was OOM-killed but no log is readable:
	// that state alone is worth analyzing.
	reader := &fakeLogReader{err: errors.New("previous terminated container not found")}
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(crashingPod()).Build()
	fakeLLM := &llm.FakeLLMClient{Response: validReport}

	triage := checkoutTriage()
	out, err := NewLogTriageAgent(c, reader, fakeLLM).Run(t.Context(), triage)
	if err != nil || out != validReport {
		t.Fatalf("Run() = %q, %v; want the LLM report", out, err)
	}
	if prompt := fakeLLM.Calls()[0].UserPrompt; !strings.Contains(prompt, "reason=OOMKilled") {
		t.Errorf("prompt missing the termination reason:\n%s", prompt)
	}
}

func TestLogTriageKeepsTheTailOfLongLogs(t *testing.T) {
	var long strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&long, "line %04d ok\n", i)
	}
	long.WriteString("FATAL: connection pool exhausted é\n")

	reader := &fakeLogReader{logs: map[string]string{"checkout-1": long.String()}}
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(testPod("checkout-1")).Build()
	fakeLLM := &llm.FakeLLMClient{Response: validReport}

	triage := checkoutTriage()
	if _, err := NewLogTriageAgent(c, reader, fakeLLM).Run(t.Context(), triage); err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}

	prompt := fakeLLM.Calls()[0].UserPrompt
	if len(prompt) > maxContextChars {
		t.Errorf("prompt is %d bytes, want <= %d", len(prompt), maxContextChars)
	}
	if !strings.Contains(prompt, "FATAL: connection pool exhausted é") {
		t.Errorf("the last line before the crash was truncated away")
	}
	if strings.Contains(prompt, "line 0000 ok") {
		t.Errorf("the head of the log should be what is dropped")
	}
	if !strings.Contains(prompt, truncatedMarker) {
		t.Errorf("truncation should be marked")
	}
}

func TestTailString(t *testing.T) {
	marker := len(truncatedMarker)
	tests := []struct {
		name  string
		in    string
		limit int
		want  string
	}{
		{"short input is untouched", "abc", 10, "abc"},
		{"cuts at a line boundary", strings.Repeat("x", 100) + "\nsecond line\nthird", marker + 14, truncatedMarker + "third"},
		{"never splits a UTF-8 sequence", strings.Repeat("a", 100) + "éé", marker + 3, truncatedMarker + "é"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tailString(tt.in, tt.limit); got != tt.want {
				t.Errorf("tailString() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLogTriageAgentName(t *testing.T) {
	if got := (&LogTriageAgent{}).Name(); got != logTriageName {
		t.Errorf("Name() = %q, want logtriage", got)
	}
}
