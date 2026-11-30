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

package controller

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	incidentsv1alpha1 "github.com/yih0nk/hivemind/api/v1alpha1"
	"github.com/yih0nk/hivemind/internal/agents"
	"github.com/yih0nk/hivemind/internal/github"
	"github.com/yih0nk/hivemind/internal/reasoner"
)

// status.agentOutputs keys the suite asserts on.
const (
	logKey   = "logtriage"
	synthKey = reasoner.SynthesizerKey
)

// stubAgent stands in for real agents: the controller suite verifies the
// phase machine and dispatcher wiring, not agent internals, which have
// their own tests in internal/agents.
type stubAgent struct {
	name   string
	output string
	err    error
}

func (s stubAgent) Name() string { return s.name }

func (s stubAgent) Run(context.Context, *incidentsv1alpha1.IncidentTriage) (string, error) {
	return s.output, s.err
}

// completingReasoner finishes without ever pausing, whatever the spec asks:
// the shape of a reasoner (or an older brain) that ignores the approval gate.
type completingReasoner struct{}

func (completingReasoner) Name() string { return reasoner.SynthesizerKey }

func (completingReasoner) Synthesize(context.Context, *incidentsv1alpha1.IncidentTriage) (reasoner.Result, error) {
	return reasoner.Result{Status: reasoner.StatusCompleted, Report: `{"rootCause":"unreviewed"}`}, nil
}

func (completingReasoner) Resume(context.Context, string, bool, string) (reasoner.Result, error) {
	return reasoner.Result{}, fmt.Errorf("never paused")
}

// failingReasoner stands in for a brain that is down.
type failingReasoner struct{}

func (failingReasoner) Name() string { return reasoner.SynthesizerKey }

func (failingReasoner) Synthesize(context.Context, *incidentsv1alpha1.IncidentTriage) (reasoner.Result, error) {
	return reasoner.Result{}, fmt.Errorf("calling brain: connection refused")
}

func (failingReasoner) Resume(context.Context, string, bool, string) (reasoner.Result, error) {
	return reasoner.Result{}, fmt.Errorf("calling brain: connection refused")
}

// calledAgent records whether it ran at all.
type calledAgent struct{ called *bool }

func (calledAgent) Name() string { return reasoner.SynthesizerKey }

func (c calledAgent) Run(context.Context, *incidentsv1alpha1.IncidentTriage) (string, error) {
	*c.called = true
	return `{"rootCause":"invented"}`, nil
}

// stubReasoner drives the approval-gate paths: Synthesize pauses, Resume
// completes. It records the last resume decision for assertions.
type stubReasoner struct {
	resumed *bool
}

func (s stubReasoner) Name() string { return reasoner.SynthesizerKey }

func (s stubReasoner) Synthesize(context.Context, *incidentsv1alpha1.IncidentTriage) (reasoner.Result, error) {
	return reasoner.Result{
		Status:   reasoner.StatusAwaitingApproval,
		ThreadID: "thread-1",
		Proposal: "root cause: stub",
	}, nil
}

func (s stubReasoner) Resume(_ context.Context, _ string, approve bool, _ string) (reasoner.Result, error) {
	if s.resumed != nil {
		*s.resumed = approve
	}
	return reasoner.Result{Status: reasoner.StatusCompleted, Report: `{"rootCause":"resumed"}`}, nil
}

var _ = Describe("IncidentTriage Controller", func() {
	Context("When reconciling a resource", func() {
		const (
			resourceName      = "test-resource"
			resourceNamespace = "default"
		)

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: resourceNamespace,
		}
		incidenttriage := &incidentsv1alpha1.IncidentTriage{}

		controllerReconciler := &IncidentTriageReconciler{}

		BeforeEach(func() {
			*controllerReconciler = IncidentTriageReconciler{
				Client:   k8sClient,
				Scheme:   k8sClient.Scheme(),
				Recorder: events.NewFakeRecorder(32),
				Dispatcher: &agents.Dispatcher{
					Agents: []agents.Agent{
						stubAgent{name: logKey, output: `{"likelyCause":"stub"}`},
					},
				},
				Reasoner: reasoner.NewInProcess(
					stubAgent{name: synthKey, output: `{"rootCause":"stub"}`},
				),
				PRClient: &github.FakePRClient{PRURL: "https://github.com/acme/runbooks/pull/1"},
			}
			By("creating the custom resource for the Kind IncidentTriage")
			err := k8sClient.Get(ctx, typeNamespacedName, incidenttriage)
			if err != nil && errors.IsNotFound(err) {
				resource := &incidentsv1alpha1.IncidentTriage{
					ObjectMeta: metav1.ObjectMeta{
						Name:      resourceName,
						Namespace: resourceNamespace,
					},
					Spec: incidentsv1alpha1.IncidentTriageSpec{
						AlertName:         "TestAlertFiring",
						Severity:          incidentsv1alpha1.SeverityCritical,
						AffectedNamespace: "default",
						GithubRepo:        "acme/runbooks",
					},
				}
				Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			}
		})

		AfterEach(func() {
			resource := &incidentsv1alpha1.IncidentTriage{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			Expect(err).NotTo(HaveOccurred())

			By("Cleanup the specific resource instance IncidentTriage")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())

			// The delete only completes once the reconciler releases the finalizer.
			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
			err = k8sClient.Get(ctx, typeNamespacedName, resource)
			Expect(errors.IsNotFound(err)).To(BeTrue())
		})
		It("should drive the resource through the phase state machine", func() {
			By("Reconciling until the terminal phase is reached")
			// finalizer -> Pending -> Triaging (evidence, synthesis, PR
			// passes) -> Remediated -> completion stamp
			for range 8 {
				_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: typeNamespacedName,
				})
				Expect(err).NotTo(HaveOccurred())
			}

			updated := &incidentsv1alpha1.IncidentTriage{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			Expect(updated.Finalizers).To(ContainElement(cleanupFinalizer))
			Expect(updated.Status.Phase).To(Equal(incidentsv1alpha1.PhaseRemediated))
			Expect(updated.Status.AgentOutputs).To(HaveKeyWithValue(logKey, `{"likelyCause":"stub"}`))
			Expect(updated.Status.AgentOutputs).To(HaveKeyWithValue(synthKey, `{"rootCause":"stub"}`))
			Expect(updated.Status.PRURL).To(Equal("https://github.com/acme/runbooks/pull/1"))
			Expect(updated.Status.StartTime).NotTo(BeNil())
			Expect(updated.Status.CompletionTime).NotTo(BeNil())
			Expect(updated.Status.Message).To(Equal("triage complete"))
		})

		It("should publish a partial report when synthesis fails", func() {
			controllerReconciler.Reasoner = reasoner.NewInProcess(stubAgent{
				name: synthKey,
				err:  fmt.Errorf("ollama unreachable"),
			})

			for range 8 {
				_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: typeNamespacedName,
				})
				Expect(err).NotTo(HaveOccurred())
			}

			updated := &incidentsv1alpha1.IncidentTriage{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
			Expect(updated.Status.Phase).To(Equal(incidentsv1alpha1.PhaseRemediated))
			Expect(updated.Status.AgentOutputs).To(HaveKey(logKey))
			Expect(updated.Status.AgentOutputs).NotTo(HaveKey(synthKey))
			Expect(updated.Status.PRURL).To(Equal("https://github.com/acme/runbooks/pull/1"))
		})

		reconcileN := func(n int) {
			for range n {
				_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: typeNamespacedName,
				})
				Expect(err).NotTo(HaveOccurred())
			}
		}

		annotate := func(key, value string) {
			cur := &incidentsv1alpha1.IncidentTriage{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, cur)).To(Succeed())
			cur.Annotations = map[string]string{key: value}
			Expect(k8sClient.Update(ctx, cur)).To(Succeed())
		}

		It("should pause at AwaitingApproval, then open a PR once approved", func() {
			controllerReconciler.Reasoner = stubReasoner{}

			// finalizer -> Pending -> Triaging(evidence) -> Triaging(synth pauses)
			reconcileN(6)
			paused := &incidentsv1alpha1.IncidentTriage{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, paused)).To(Succeed())
			Expect(paused.Status.Phase).To(Equal(incidentsv1alpha1.PhaseAwaitingApproval))
			Expect(paused.Status.ReasonerThreadID).To(Equal("thread-1"))
			Expect(paused.Status.PendingProposal).To(ContainSubstring("stub"))
			Expect(paused.Status.PRURL).To(BeEmpty())

			annotate(approvalAnnotation, "approve")
			reconcileN(6)

			done := &incidentsv1alpha1.IncidentTriage{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, done)).To(Succeed())
			Expect(done.Status.Phase).To(Equal(incidentsv1alpha1.PhaseRemediated))
			Expect(done.Status.AgentOutputs).To(HaveKeyWithValue(synthKey, `{"rootCause":"resumed"}`))
			Expect(done.Status.PRURL).To(Equal("https://github.com/acme/runbooks/pull/1"))
			Expect(done.Status.ReasonerThreadID).To(BeEmpty())
			Expect(done.Status.Approval).To(Equal(incidentsv1alpha1.ApprovalApproved))
		})

		requireApproval := func() {
			cur := &incidentsv1alpha1.IncidentTriage{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, cur)).To(Succeed())
			cur.Spec.RequireApproval = true
			Expect(k8sClient.Update(ctx, cur)).To(Succeed())
		}

		// expectGateClosed asserts a gated run ended without publishing
		// anything: Failed, no PR URL, and not one call to the code host.
		expectGateClosed := func() *incidentsv1alpha1.IncidentTriage {
			done := &incidentsv1alpha1.IncidentTriage{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, done)).To(Succeed())
			Expect(done.Status.Phase).To(Equal(incidentsv1alpha1.PhaseFailed))
			Expect(done.Status.Message).To(ContainSubstring("approval required but not obtained"))
			Expect(done.Status.Message).To(ContainSubstring("no PR opened"))
			Expect(done.Status.PRURL).To(BeEmpty())
			Expect(done.Status.Approval).To(BeEmpty())
			Expect(done.Status.CompletionTime).NotTo(BeNil())

			fake := controllerReconciler.PRClient.(*github.FakePRClient)
			Expect(fake.Branches()).To(BeEmpty())
			Expect(fake.Commits()).To(BeEmpty())
			Expect(fake.PRs()).To(BeEmpty())
			return done
		}

		It("should fail closed when approval is required but no brain is configured", func() {
			// The default in-process reasoner cannot pause. Before the fix
			// this run opened a PR that claimed a human had approved it.
			requireApproval()
			reconcileN(8)

			done := expectGateClosed()
			Expect(done.Status.AgentOutputs).To(HaveKey(logKey))
			Expect(done.Status.AgentOutputs).NotTo(HaveKey(synthKey))
		})

		It("should fail closed when approval is required and the brain errors", func() {
			controllerReconciler.Reasoner = failingReasoner{}
			requireApproval()
			reconcileN(8)

			done := expectGateClosed()
			Expect(done.Status.Message).To(ContainSubstring("connection refused"))
		})

		It("should fail closed when the reasoner completes without pausing", func() {
			controllerReconciler.Reasoner = completingReasoner{}
			requireApproval()
			reconcileN(8)

			done := expectGateClosed()
			// The unreviewed report is kept for inspection, just not published.
			Expect(done.Status.AgentOutputs).To(HaveKeyWithValue(synthKey, `{"rootCause":"unreviewed"}`))
		})

		It("should not publish a gated run that reaches the PR pass without a recorded approval", func() {
			// Force the state the gate must never allow: a gated run sitting
			// in Triaging with a synthesis already stored and no approval.
			requireApproval()
			reconcileN(3) // finalizer -> Pending -> Triaging
			cur := &incidentsv1alpha1.IncidentTriage{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, cur)).To(Succeed())
			Expect(cur.Status.Phase).To(Equal(incidentsv1alpha1.PhaseTriaging))
			cur.Status.AgentOutputs = map[string]string{
				logKey:   `{"likelyCause":"stub"}`,
				synthKey: `{"rootCause":"smuggled"}`,
			}
			Expect(k8sClient.Status().Update(ctx, cur)).To(Succeed())

			reconcileN(4)
			expectGateClosed()
		})

		It("should record a no-evidence report instead of a root cause", func() {
			called := false
			controllerReconciler.Dispatcher = &agents.Dispatcher{Agents: []agents.Agent{
				stubAgent{name: logKey, output: `{"agent":"logtriage","status":"no_evidence","summary":"no pods matched"}`},
				stubAgent{name: "metricscorrelator", output: `{"error":"prometheus unreachable"}`},
				stubAgent{name: "runbooklookup", output: `{"matches":[{"name":"OOMKill","score":1}]}`},
			}}
			controllerReconciler.Reasoner = reasoner.NewInProcess(calledAgent{called: &called})
			reconcileN(8)

			done := &incidentsv1alpha1.IncidentTriage{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, done)).To(Succeed())
			Expect(called).To(BeFalse(), "the reasoner must not be asked to explain nothing")
			Expect(done.Status.Phase).To(Equal(incidentsv1alpha1.PhaseFailed))
			Expect(done.Status.Message).To(ContainSubstring("no evidence gathered"))
			Expect(done.Status.AgentOutputs[synthKey]).To(ContainSubstring(`"status":"no_evidence"`))
			Expect(done.Status.AgentOutputs[synthKey]).To(ContainSubstring(`"rootCause":""`))
			Expect(done.Status.PRURL).To(BeEmpty())
			Expect(controllerReconciler.PRClient.(*github.FakePRClient).PRs()).To(BeEmpty())
		})

		It("should record the PR as skipped when no GitHub client is configured", func() {
			controllerReconciler.PRClient = nil
			reconcileN(8)

			done := &incidentsv1alpha1.IncidentTriage{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, done)).To(Succeed())
			Expect(done.Status.Phase).To(Equal(incidentsv1alpha1.PhaseRemediated))
			Expect(done.Status.PRURL).To(BeEmpty())
			Expect(done.Status.AgentOutputs).To(HaveKey(synthKey))

			recorder := controllerReconciler.Recorder.(*events.FakeRecorder)
			Eventually(recorder.Events).Should(Receive(ContainSubstring("PRSkipped")))
		})

		It("should end without a PR when the proposal is rejected", func() {
			rejected := true // will be overwritten by Resume's approve flag
			controllerReconciler.Reasoner = stubReasoner{resumed: &rejected}

			reconcileN(6)
			paused := &incidentsv1alpha1.IncidentTriage{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, paused)).To(Succeed())
			Expect(paused.Status.Phase).To(Equal(incidentsv1alpha1.PhaseAwaitingApproval))

			annotate(approvalAnnotation, "reject")
			reconcileN(4)

			done := &incidentsv1alpha1.IncidentTriage{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, done)).To(Succeed())
			Expect(done.Status.Phase).To(Equal(incidentsv1alpha1.PhaseRemediated))
			Expect(rejected).To(BeFalse()) // Resume was called with approve=false
			Expect(done.Status.PRURL).To(BeEmpty())
		})
	})
})
