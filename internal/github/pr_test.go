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

package github

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	incidentsv1alpha1 "github.com/yih0nk/hivemind/api/v1alpha1"
)

const testRepo = "yihan/incident-reports"

func incidentFixture(outputs map[string]string) *incidentsv1alpha1.IncidentTriage {
	created := metav1.NewTime(time.Date(2026, 7, 13, 10, 0, 0, 0, time.UTC))
	started := metav1.NewTime(time.Date(2026, 7, 13, 10, 0, 5, 0, time.UTC))
	return &incidentsv1alpha1.IncidentTriage{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "podcrashlooping-ab12cd34",
			Namespace:         "payments",
			CreationTimestamp: created,
		},
		Spec: incidentsv1alpha1.IncidentTriageSpec{
			AlertName:         "PodCrashLooping",
			Severity:          incidentsv1alpha1.SeverityCritical,
			AffectedNamespace: "payments",
			GithubRepo:        testRepo,
		},
		Status: incidentsv1alpha1.IncidentTriageStatus{
			StartTime:    &started,
			AgentOutputs: outputs,
		},
	}
}

func fullOutputs() map[string]string {
	return map[string]string{
		"logtriage":         `{"likelyCause":"OOM"}`,
		"metricscorrelator": `{"memoryTrend":"rising"}`,
		"runbooklookup":     `{"matches":[]}`,
		"synthesizer":       `{"rootCause":"memory leak"}`,
	}
}

func TestOpenIncidentPR(t *testing.T) {
	fake := &FakePRClient{PRURL: "https://github.com/yihan/incident-reports/pull/7"}
	triage := incidentFixture(fullOutputs())

	url, err := OpenIncidentPR(t.Context(), fake, testRepo, triage)
	if err != nil {
		t.Fatalf("OpenIncidentPR() unexpected error: %v", err)
	}
	if url != fake.PRURL {
		t.Errorf("url = %q, want %q", url, fake.PRURL)
	}

	branches := fake.Branches()
	if len(branches) != 1 {
		t.Fatalf("got %d CreateBranch calls, want 1", len(branches))
	}
	wantBranch := fmt.Sprintf("hivemind/incident-%s-%d", triage.Name, triage.CreationTimestamp.Unix())
	if want := testRepo + " main " + wantBranch; branches[0] != want {
		t.Errorf("branch call = %q, want %q", branches[0], want)
	}

	// The report is committed to the incident branch before the PR opens:
	// a branch with no commits beyond main cannot be turned into a PR.
	commits := fake.Commits()
	if len(commits) != 1 {
		t.Fatalf("got %d CommitFile calls, want 1", len(commits))
	}
	commit := commits[0]
	wantPath := fmt.Sprintf("incidents/%s-%d.md", triage.Name, triage.CreationTimestamp.Unix())
	if commit.Repo != testRepo || commit.Branch != wantBranch || commit.Path != wantPath {
		t.Errorf("commit = %s %s %s, want %s %s %s",
			commit.Repo, commit.Branch, commit.Path, testRepo, wantBranch, wantPath)
	}
	if !strings.HasPrefix(commit.Content, "# [Hivemind] PodCrashLooping (critical)\n") ||
		!strings.Contains(commit.Content, `"rootCause": "memory leak"`) {
		t.Errorf("committed report missing title or findings:\n%s", commit.Content)
	}
	if commit.Message != "docs(incident): add triage report for PodCrashLooping" {
		t.Errorf("commit message = %q", commit.Message)
	}

	prs := fake.PRs()
	if len(prs) != 1 {
		t.Fatalf("got %d CreatePR calls, want 1", len(prs))
	}
	pr := prs[0]
	if pr.Title != "[Hivemind] PodCrashLooping (critical)" {
		t.Errorf("title = %q", pr.Title)
	}
	if pr.Head != wantBranch || pr.Base != "main" {
		t.Errorf("head->base = %s->%s, want %s->main", pr.Head, pr.Base, wantBranch)
	}
	for _, want := range []string{
		"## Incident Summary",
		"Alert: PodCrashLooping | Severity: critical | Namespace: payments",
		"Started: 2026-07-13 10:00:05 UTC",
		"## Log Triage",
		`"likelyCause": "OOM"`, // pretty-printed
		"## Metrics Analysis",
		"## Runbook Match",
		"## Root Cause & Recommended Fix",
		`"rootCause": "memory leak"`,
	} {
		if !strings.Contains(pr.Body, want) {
			t.Errorf("body missing %q:\n%s", want, pr.Body)
		}
	}
}

func TestOpenIncidentPRNotesHumanApproval(t *testing.T) {
	fake := &FakePRClient{PRURL: "https://github.com/yihan/incident-reports/pull/8"}
	triage := incidentFixture(fullOutputs())
	triage.Spec.RequireApproval = true
	triage.Status.Approval = incidentsv1alpha1.ApprovalApproved

	if _, err := OpenIncidentPR(t.Context(), fake, testRepo, triage); err != nil {
		t.Fatalf("OpenIncidentPR() unexpected error: %v", err)
	}

	body := fake.PRs()[0].Body
	if !strings.Contains(body, "approved by a human") {
		t.Errorf("body should note human approval:\n%s", body)
	}
}

func TestOpenIncidentPRNeverClaimsApprovalThatWasNotRecorded(t *testing.T) {
	// Requiring approval is not having it: only a recorded Approved decision
	// may put the claim in a published report.
	for _, decision := range []incidentsv1alpha1.ApprovalDecision{"", incidentsv1alpha1.ApprovalRejected} {
		fake := &FakePRClient{PRURL: "https://github.com/yihan/incident-reports/pull/10"}
		triage := incidentFixture(fullOutputs())
		triage.Spec.RequireApproval = true
		triage.Status.Approval = decision

		if _, err := OpenIncidentPR(t.Context(), fake, testRepo, triage); err != nil {
			t.Fatalf("OpenIncidentPR() unexpected error: %v", err)
		}
		for _, text := range []string{fake.PRs()[0].Body, fake.Commits()[0].Content} {
			if strings.Contains(text, "approved by a human") {
				t.Errorf("approval %q: report claims human approval:\n%s", decision, text)
			}
		}
	}
}

func TestOpenIncidentPRCommitFailure(t *testing.T) {
	fake := &FakePRClient{CommitErr: errors.New("contents API down")}
	triage := incidentFixture(fullOutputs())

	if _, err := OpenIncidentPR(t.Context(), fake, testRepo, triage); err == nil || !strings.Contains(err.Error(), "contents API down") {
		t.Fatalf("err = %v, want containing %q", err, "contents API down")
	}
	if prs := fake.PRs(); len(prs) != 0 {
		t.Errorf("CreatePR called %d times after commit failure, want 0", len(prs))
	}
}

func TestOpenIncidentPROmitsApprovalNoteWhenNotGated(t *testing.T) {
	fake := &FakePRClient{PRURL: "https://github.com/yihan/incident-reports/pull/9"}
	triage := incidentFixture(fullOutputs()) // RequireApproval defaults false

	if _, err := OpenIncidentPR(t.Context(), fake, testRepo, triage); err != nil {
		t.Fatalf("OpenIncidentPR() unexpected error: %v", err)
	}

	if body := fake.PRs()[0].Body; strings.Contains(body, "approved by a human") {
		t.Errorf("ungated report should not claim human approval:\n%s", body)
	}
}

func TestOpenIncidentPRPartialOutputs(t *testing.T) {
	fake := &FakePRClient{PRURL: "https://github.com/yihan/incident-reports/pull/8"}
	outputs := fullOutputs()
	delete(outputs, "synthesizer")
	triage := incidentFixture(outputs)

	url, err := OpenIncidentPR(t.Context(), fake, testRepo, triage)
	if err != nil {
		t.Fatalf("OpenIncidentPR() unexpected error: %v", err)
	}
	if url == "" {
		t.Error("url is empty")
	}

	prs := fake.PRs()
	if len(prs) != 1 {
		t.Fatalf("got %d CreatePR calls, want 1", len(prs))
	}
	body := prs[0].Body
	if !strings.Contains(body, "## Root Cause & Recommended Fix\n_no output_") {
		t.Errorf("missing synthesizer section not marked _no output_:\n%s", body)
	}
	if !strings.Contains(body, `"likelyCause": "OOM"`) {
		t.Errorf("present sections should still render:\n%s", body)
	}
}

func TestOpenIncidentPRBranchFailure(t *testing.T) {
	fake := &FakePRClient{BranchErr: errors.New("ref locked")}
	triage := incidentFixture(fullOutputs())

	if _, err := OpenIncidentPR(t.Context(), fake, testRepo, triage); err == nil || !strings.Contains(err.Error(), "ref locked") {
		t.Fatalf("err = %v, want containing %q", err, "ref locked")
	}
	if prs := fake.PRs(); len(prs) != 0 {
		t.Errorf("CreatePR called %d times after branch failure, want 0", len(prs))
	}
}

func TestOpenIncidentPRCreateFailure(t *testing.T) {
	fake := &FakePRClient{Err: errors.New("rate limited")}
	triage := incidentFixture(fullOutputs())

	if _, err := OpenIncidentPR(t.Context(), fake, testRepo, triage); err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("err = %v, want containing %q", err, "rate limited")
	}
}
