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
	"fmt"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	incidentsv1alpha1 "github.com/yih0nk/hivemind/api/v1alpha1"
	"github.com/yih0nk/hivemind/internal/llm"
)

const (
	logTriageName = "logtriage"

	// maxPods bounds how many pods contribute logs to one report.
	maxPods = 3

	// tailLines and sinceSeconds both bound each pod's log fetch; the
	// API server applies whichever cuts off first.
	tailLines    = 200
	sinceSeconds = 3600

	// maxContextChars caps the user prompt so small local models are not
	// fed more context than they can attend to.
	maxContextChars = 8000

	// maxContainersPerPod bounds how many containers of one pod are read.
	maxContainersPerPod = 4

	// noPodsMessage is the no-evidence summary when no pod matched.
	noPodsMessage = "no pods matched selector in namespace"

	// truncatedMarker prefixes a log section whose head was dropped.
	truncatedMarker = "[... earlier lines truncated ...]\n"
)

const logTriageSystemPrompt = `You are an SRE triaging a Kubernetes production incident.
Analyze the following pod logs and return JSON only, no prose.
Identify the LAST error before each crash or restart -- that is the primary signal.
Sections marked "previous" are the log of the container instance that crashed; weigh them first.
Do not simply list every error line; earlier errors are context, not the cause.
If the logs do not show a cause, say so and return a low confidence instead of guessing.
JSON schema: {errorLines: string[], likelyCause: string, confidence: float (0-1), recommendedAction: string}`

// LogTriageReport is the JSON shape the LLM is asked to produce. Run
// uses it only to validate that the response parses; the raw JSON string
// is what lands in status.agentOutputs.
type LogTriageReport struct {
	ErrorLines        []string `json:"errorLines"`
	LikelyCause       string   `json:"likelyCause"`
	Confidence        float64  `json:"confidence"`
	RecommendedAction string   `json:"recommendedAction"`
}

// LogTriageAgent fetches recent logs from the affected pods and asks the
// LLM for a structured root-cause hypothesis.
type LogTriageAgent struct {
	// reader lists the affected pods. A plain Reader (not client.Client)
	// so main can inject the manager's uncached API reader: one list per
	// incident does not justify a cluster-wide pod informer.
	reader client.Reader
	logs   PodLogReader
	llm    llm.LLMClient
}

var _ Agent = (*LogTriageAgent)(nil)

func NewLogTriageAgent(reader client.Reader, logs PodLogReader, llmClient llm.LLMClient) *LogTriageAgent {
	return &LogTriageAgent{reader: reader, logs: logs, llm: llmClient}
}

func (a *LogTriageAgent) Name() string { return logTriageName }

func (a *LogTriageAgent) Run(ctx context.Context, triage *incidentsv1alpha1.IncidentTriage) (string, error) {
	logsContext, noEvidence, err := a.gatherLogs(ctx, triage)
	if err != nil {
		return "", err
	}
	// Nothing to analyze: say so directly. Handing the LLM an empty or
	// "no pods" prompt gets a confident root cause invented from nothing.
	if noEvidence != "" {
		return statusReport(logTriageName, StatusNoEvidence, noEvidence)
	}

	raw, err := a.llm.Complete(ctx, logTriageSystemPrompt, logsContext)
	if err != nil {
		return "", fmt.Errorf("completing log triage: %w", err)
	}

	return decodeReport[LogTriageReport](raw, logTriageName)
}

// logSection is one block of the prompt: a header naming the pod (and
// container), then that container's state or log text.
type logSection struct {
	header string
	text   string
}

// gatherLogs lists the affected pods and builds one prompt-sized context
// block from their container states and recent logs. When there is nothing
// to analyze it returns a non-empty noEvidence summary instead.
func (a *LogTriageAgent) gatherLogs(ctx context.Context, triage *incidentsv1alpha1.IncidentTriage) (logsContext, noEvidence string, err error) {
	var pods corev1.PodList
	if err := a.reader.List(ctx, &pods,
		client.InNamespace(triage.Spec.AffectedNamespace),
		client.MatchingLabels(triage.Spec.AffectedPodSelector),
	); err != nil {
		return "", "", fmt.Errorf("listing pods in %s: %w", triage.Spec.AffectedNamespace, err)
	}
	if len(pods.Items) == 0 {
		return "", fmt.Sprintf("%s %q", noPodsMessage, triage.Spec.AffectedNamespace), nil
	}

	var sections []logSection
	evidence := false
	for i := range pods.Items {
		if i >= maxPods {
			break
		}
		podSections, podEvidence := a.podSections(ctx, &pods.Items[i])
		sections = append(sections, podSections...)
		evidence = evidence || podEvidence
	}
	if !evidence {
		return "", fmt.Sprintf("%d pod(s) matched in namespace %q but none had readable logs or a recorded container failure",
			min(len(pods.Items), maxPods), triage.Spec.AffectedNamespace), nil
	}
	return renderSections(sections, maxContextChars), "", nil
}

// podSections reads one pod: for each container, its state (restarts, why
// it is waiting, how it last died), the log of the previous instance when
// it has restarted, and the current log. It reports whether any of that is
// real evidence, as opposed to empty or unreadable logs.
func (a *LogTriageAgent) podSections(ctx context.Context, pod *corev1.Pod) ([]logSection, bool) {
	statuses := make(map[string]corev1.ContainerStatus, len(pod.Status.ContainerStatuses))
	for _, cs := range pod.Status.ContainerStatuses {
		statuses[cs.Name] = cs
	}

	// A pod spec always names its containers; the empty name only occurs
	// for bare test fixtures and lets the API server pick the sole container.
	containers := []string{""}
	if len(pod.Spec.Containers) > 0 {
		containers = containers[:0]
		for i, c := range pod.Spec.Containers {
			if i >= maxContainersPerPod {
				break
			}
			containers = append(containers, c.Name)
		}
	}

	var sections []logSection
	evidence := false
	for _, container := range containers {
		label := "pod " + pod.Name
		if container != "" {
			label += " container " + container
		}

		cs, hasStatus := statuses[container]
		if state := describeContainerState(cs); hasStatus && state != "" {
			sections = append(sections, logSection{header: "=== " + label + " (state) ===", text: state})
			evidence = true
		}

		// A restarted container's current log is from an instance that has
		// not failed yet; the crash reason is in the previous instance's.
		if hasStatus && (cs.RestartCount > 0 || cs.LastTerminationState.Terminated != nil) {
			text, ok := a.containerLog(ctx, pod, container, true)
			sections = append(sections, logSection{header: "=== " + label + " (previous, crashed instance) ===", text: text})
			evidence = evidence || ok
		}

		text, ok := a.containerLog(ctx, pod, container, false)
		sections = append(sections, logSection{header: "=== " + label + " ===", text: text})
		evidence = evidence || ok
	}
	return sections, evidence
}

// containerLog fetches one container's recent log. ok is false when the
// log is unreadable or empty; text then holds a placeholder so the prompt
// still shows the container was looked at.
func (a *LogTriageAgent) containerLog(ctx context.Context, pod *corev1.Pod, container string, previous bool) (text string, ok bool) {
	text, err := a.logs.PodLogs(ctx, pod.Namespace, pod.Name, &corev1.PodLogOptions{
		Container:    container,
		Previous:     previous,
		TailLines:    ptr.To(int64(tailLines)),
		SinceSeconds: ptr.To(int64(sinceSeconds)),
	})
	if err != nil {
		// One unreadable container (still creating, just evicted, no
		// previous instance kept) must not sink the rest of the report.
		return fmt.Sprintf("<logs unavailable: %v>", err), false
	}
	if strings.TrimSpace(text) == "" {
		return "<no log output>", false
	}
	return text, true
}

// describeContainerState summarizes what the kubelet recorded about a
// container: restart count, why it is waiting, and how it last terminated.
// Empty when the container is simply running with no restarts.
func describeContainerState(cs corev1.ContainerStatus) string {
	var lines []string
	if cs.RestartCount > 0 {
		lines = append(lines, fmt.Sprintf("restarts: %d", cs.RestartCount))
	}
	if w := cs.State.Waiting; w != nil && w.Reason != "" {
		lines = append(lines, strings.TrimSpace(fmt.Sprintf("waiting: %s %s", w.Reason, w.Message)))
	}
	for _, t := range []*corev1.ContainerStateTerminated{cs.State.Terminated, cs.LastTerminationState.Terminated} {
		if t != nil {
			lines = append(lines, strings.TrimSpace(fmt.Sprintf(
				"terminated: reason=%s exitCode=%d %s", t.Reason, t.ExitCode, t.Message)))
		}
	}
	return strings.Join(lines, "\n")
}

// renderSections joins the sections into one prompt of at most budget
// bytes. The budget is split evenly and each section keeps its TAIL: the
// last lines before a crash are the signal, so the head is what gets cut.
func renderSections(sections []logSection, budget int) string {
	if len(sections) == 0 {
		return ""
	}
	overhead := 0
	for _, s := range sections {
		overhead += len(s.header) + 2 // header newline + trailing newline
	}
	perSection := max((budget-overhead)/len(sections), len(truncatedMarker)+1)

	var b strings.Builder
	for _, s := range sections {
		fmt.Fprintf(&b, "%s\n%s\n", s.header, tailString(s.text, perSection))
	}
	return b.String()
}

// tailString returns at most limit bytes from the end of s, cut at a line
// boundary where one exists and never inside a UTF-8 sequence.
func tailString(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	keep := limit - len(truncatedMarker)
	if keep <= 0 {
		return truncatedMarker
	}
	tail := s[len(s)-keep:]
	if i := strings.IndexByte(tail, '\n'); i >= 0 && i+1 < len(tail) {
		tail = tail[i+1:]
	} else {
		for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
			tail = tail[1:]
		}
	}
	return truncatedMarker + tail
}
