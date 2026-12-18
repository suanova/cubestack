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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	testEndpointRole = "router"
	testOtherRole    = "prefill"
	testLineFrom     = "0.5.12"
	testLineTo       = "0.5.13"
	testLineThird    = "0.5.14"
)

func lineChangeISVC(applied string, rollout *aiv1alpha1.RolloutStatus) *aiv1alpha1.InferenceService {
	return &aiv1alpha1.InferenceService{
		Status: aiv1alpha1.InferenceServiceStatus{
			AppliedEngineVersion: applied,
			Rollout:              rollout,
		},
	}
}

func lineChangeRoleStatus(name string, replicas, ready int64) aiv1alpha1.RoleStatus {
	return aiv1alpha1.RoleStatus{Name: name, Replicas: replicas, ReadyReplicas: ready, Ready: true}
}

func targetReadyFor(names ...string) map[string]bool {
	ready := make(map[string]bool, len(names))
	for _, name := range names {
		ready[name] = true
	}
	return ready
}

var _ = Describe("PD line-change helpers", func() {
	Describe("nextLineChange", func() {
		It("does not trigger for a non-PD profile", func() {
			Expect(nextLineChange(lineChangeISVC(testLineFrom, nil), false, testLineTo, lineBaseline{})).To(BeNil())
		})

		It("does not trigger without a resolved line", func() {
			Expect(nextLineChange(lineChangeISVC(testLineFrom, nil), true, "", lineBaseline{})).To(BeNil())
		})

		It("does not trigger before the first successful apply when no workloads exist", func() {
			Expect(nextLineChange(lineChangeISVC("", nil), true, testLineTo, lineBaseline{})).To(BeNil())
		})

		It("accepts a matching live line as the baseline for an empty applied line", func() {
			live := lineBaseline{present: true, line: testLineTo}
			Expect(nextLineChange(lineChangeISVC("", nil), true, testLineTo, live)).To(BeNil())
		})

		It("drains an empty applied line when the live workloads run another line", func() {
			live := lineBaseline{present: true, line: testLineFrom}
			got := nextLineChange(lineChangeISVC("", nil), true, testLineTo, live)
			Expect(got).NotTo(BeNil())
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseDraining))
			Expect(got.TargetLine).To(Equal(testLineTo))
		})

		It("drains an empty applied line when the live line is mixed or unresolvable", func() {
			live := lineBaseline{present: true, line: ""}
			got := nextLineChange(lineChangeISVC("", nil), true, testLineTo, live)
			Expect(got).NotTo(BeNil())
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseDraining))
		})

		It("does not trigger when the line is unchanged", func() {
			Expect(nextLineChange(lineChangeISVC(testLineFrom, nil), true, testLineFrom, lineBaseline{})).To(BeNil())
		})

		It("enters Draining when the resolved line differs", func() {
			got := nextLineChange(lineChangeISVC(testLineFrom, nil), true, testLineTo, lineBaseline{})
			Expect(got).NotTo(BeNil())
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseDraining))
			Expect(got.TargetLine).To(Equal(testLineTo))
			Expect(got.StartedAt.IsZero()).To(BeFalse())
		})

		It("keeps an active sequence when the PD classification disappears", func() {
			current := &aiv1alpha1.RolloutStatus{
				Phase: aiv1alpha1.RolloutPhaseUpgrading, TargetLine: testLineTo,
				StartedAt: metav1.Now(),
			}
			got := nextLineChange(lineChangeISVC(testLineFrom, current), false, "", lineBaseline{})
			Expect(got).NotTo(BeNil())
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseUpgrading))
			Expect(got.TargetLine).To(Equal(testLineTo))
		})

		It("restarts at Draining when the line changes again during Restoring", func() {
			current := &aiv1alpha1.RolloutStatus{
				Phase: aiv1alpha1.RolloutPhaseRestoring, TargetLine: testLineTo,
				StartedAt: metav1.Now(),
			}
			got := nextLineChange(lineChangeISVC(testLineFrom, current), true, testLineThird, lineBaseline{})
			Expect(got).NotTo(BeNil())
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseDraining))
			Expect(got.TargetLine).To(Equal(testLineThird))
		})

		It("keeps Restoring when the line is unchanged", func() {
			current := &aiv1alpha1.RolloutStatus{
				Phase: aiv1alpha1.RolloutPhaseRestoring, TargetLine: testLineTo,
				StartedAt: metav1.Now(),
			}
			got := nextLineChange(lineChangeISVC(testLineFrom, current), true, testLineTo, lineBaseline{})
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseRestoring))
		})

		It("follows the current resolution while a sequence is active", func() {
			current := &aiv1alpha1.RolloutStatus{
				Phase: aiv1alpha1.RolloutPhaseUpgrading, TargetLine: testLineTo,
				StartedAt: metav1.Now(),
			}
			got := nextLineChange(lineChangeISVC(testLineFrom, current), true, testLineThird, lineBaseline{})
			Expect(got).NotTo(BeNil())
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseUpgrading))
			Expect(got.TargetLine).To(Equal(testLineThird))
			Expect(got.StartedAt).To(Equal(current.StartedAt))
			Expect(got).NotTo(BeIdenticalTo(current), "the persisted status must not be mutated in place")
		})
	})

	Describe("advanceLineChange", func() {
		draining := func() *aiv1alpha1.RolloutStatus {
			return &aiv1alpha1.RolloutStatus{Phase: aiv1alpha1.RolloutPhaseDraining, TargetLine: testLineTo}
		}
		upgrading := func() *aiv1alpha1.RolloutStatus {
			return &aiv1alpha1.RolloutStatus{Phase: aiv1alpha1.RolloutPhaseUpgrading, TargetLine: testLineTo}
		}
		restoring := func() *aiv1alpha1.RolloutStatus {
			return &aiv1alpha1.RolloutStatus{Phase: aiv1alpha1.RolloutPhaseRestoring, TargetLine: testLineTo}
		}

		It("keeps Draining until the endpoint is scaled out", func() {
			roles := []aiv1alpha1.RoleStatus{
				lineChangeRoleStatus(testEndpointRole, 1, 1),
				lineChangeRoleStatus(testOtherRole, 1, 1),
			}
			got := advanceLineChange(draining(), roles, nil, nil, 0, true, 0, testEndpointRole)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseDraining))

			// The workload controller has not acknowledged the zero scale yet.
			got = advanceLineChange(draining(), []aiv1alpha1.RoleStatus{
				lineChangeRoleStatus(testEndpointRole, 0, 0),
				lineChangeRoleStatus(testOtherRole, 1, 1),
			}, nil, nil, 0, false, 0, testEndpointRole)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseDraining))
		})

		It("keeps Draining while endpoint or retired-role Pods remain", func() {
			roles := []aiv1alpha1.RoleStatus{
				lineChangeRoleStatus(testEndpointRole, 0, 0),
				lineChangeRoleStatus(testOtherRole, 1, 1),
			}
			got := advanceLineChange(draining(), roles, nil, nil, 1, true, 0, testEndpointRole)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseDraining))

			got = advanceLineChange(draining(), roles, nil, nil, 0, true, 1, testEndpointRole)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseDraining))

			got = advanceLineChange(draining(), roles, nil, nil, 0, true, 0, testEndpointRole)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseUpgrading))
		})

		It("keeps Upgrading while a backend role has not adopted its target or was updated", func() {
			roles := []aiv1alpha1.RoleStatus{
				lineChangeRoleStatus(testEndpointRole, 0, 0),
				lineChangeRoleStatus(testOtherRole, 1, 1),
			}
			got := advanceLineChange(upgrading(), roles, map[string]bool{testOtherRole: true}, targetReadyFor(testOtherRole), 0, true, 0, testEndpointRole)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseUpgrading))

			got = advanceLineChange(upgrading(), roles, nil, targetReadyFor(), 0, true, 0, testEndpointRole)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseUpgrading))
		})

		It("keeps Upgrading while a late endpoint or retired-role Pod appears", func() {
			roles := []aiv1alpha1.RoleStatus{
				lineChangeRoleStatus(testEndpointRole, 0, 0),
				lineChangeRoleStatus(testOtherRole, 1, 1),
			}
			got := advanceLineChange(upgrading(), roles, nil, targetReadyFor(testOtherRole), 1, true, 0, testEndpointRole)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseUpgrading))

			got = advanceLineChange(upgrading(), roles, nil, targetReadyFor(testOtherRole), 0, true, 1, testEndpointRole)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseUpgrading))
		})

		It("advances to Restoring when every backend role has adopted its target and is ready", func() {
			roles := []aiv1alpha1.RoleStatus{
				lineChangeRoleStatus(testEndpointRole, 0, 0),
				lineChangeRoleStatus(testOtherRole, 1, 1),
			}
			got := advanceLineChange(upgrading(), roles, map[string]bool{testEndpointRole: true}, targetReadyFor(testOtherRole), 0, true, 0, testEndpointRole)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseRestoring))
		})

		It("completes the sequence once every role adopted its target and the endpoint settled", func() {
			roles := []aiv1alpha1.RoleStatus{
				lineChangeRoleStatus(testEndpointRole, 1, 1),
				lineChangeRoleStatus(testOtherRole, 1, 1),
			}
			Expect(advanceLineChange(restoring(), roles, nil, targetReadyFor(testEndpointRole, testOtherRole), 0, true, 0, testEndpointRole)).To(BeNil())

			// The endpoint was just scaled back this pass: wait for its
			// readiness before clearing the sequence.
			got := advanceLineChange(restoring(), roles, map[string]bool{testEndpointRole: true}, targetReadyFor(testEndpointRole, testOtherRole), 0, true, 0, testEndpointRole)
			Expect(got).NotTo(BeNil())
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseRestoring))

			// The endpoint template is still rolling: wait for adoption too.
			got = advanceLineChange(restoring(), roles, nil, targetReadyFor(testOtherRole), 0, true, 0, testEndpointRole)
			Expect(got).NotTo(BeNil())
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseRestoring))

			// A retired-role Pod keeps the sequence in Restoring.
			got = advanceLineChange(restoring(), roles, nil, targetReadyFor(testEndpointRole, testOtherRole), 0, true, 1, testEndpointRole)
			Expect(got).NotTo(BeNil())
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseRestoring))
		})
	})

	Describe("lineChangeGate", func() {
		It("returns no gate without a sequence", func() {
			Expect(lineChangeGate(nil, testEndpointRole)).To(BeNil())
		})

		It("gates Draining to the endpoint at zero replicas", func() {
			gate := lineChangeGate(&aiv1alpha1.RolloutStatus{Phase: aiv1alpha1.RolloutPhaseDraining}, testEndpointRole)
			Expect(gate).NotTo(BeNil())
			Expect(gate.onlyRole).To(Equal(testEndpointRole))
			Expect(gate.replicas).To(HaveKeyWithValue(testEndpointRole, int64(0)))
		})

		It("applies every role during Upgrading but holds the endpoint at zero", func() {
			gate := lineChangeGate(&aiv1alpha1.RolloutStatus{Phase: aiv1alpha1.RolloutPhaseUpgrading}, testEndpointRole)
			Expect(gate).NotTo(BeNil())
			Expect(gate.onlyRole).To(BeEmpty())
			Expect(gate.replicas).To(HaveKeyWithValue(testEndpointRole, int64(0)))
		})

		It("returns no gate while Restoring", func() {
			Expect(lineChangeGate(&aiv1alpha1.RolloutStatus{Phase: aiv1alpha1.RolloutPhaseRestoring}, testEndpointRole)).To(BeNil())
		})
	})
})

var _ = Describe("finishLineChange", func() {
	It("clears the applied line after a completed transition to a non-PD profile", func() {
		profile := validRenderProfile("finish-nonpd-prof")
		desired := lineChangeISVC(testLineFrom, nil)
		resolved := &resolveResult{profile: profile}

		err := (&InferenceServiceReconciler{}).finishLineChange(context.Background(), nil, desired, resolved, nil, nil, nil, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.AppliedEngineVersion).To(BeEmpty())
	})
})

var _ = Describe("workload adoption", func() {
	deployment := func(observed int64, replicas, ready int32) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Generation: 2},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: observed,
				Replicas:           replicas,
				UpdatedReplicas:    1,
				ReadyReplicas:      ready,
			},
		}
	}

	It("is not adopted while surge replicas keep the total above the desired count", func() {
		// maxSurge=1: the new pod is ready while the old one still runs.
		Expect(workloadAdopted(deployment(2, 2, 2), 1)).To(BeFalse())
	})

	It("is not adopted while old-generation Pods are still terminating", func() {
		dep := deployment(2, 1, 1)
		dep.Status.TerminatingReplicas = ptrTo(int32(1))
		Expect(workloadAdopted(dep, 1)).To(BeFalse())
	})

	It("is adopted only when the old generation has exited", func() {
		Expect(workloadAdopted(deployment(2, 1, 1), 1)).To(BeTrue())
	})

	It("is not adopted before the new generation is observed", func() {
		Expect(workloadAdopted(deployment(1, 1, 1), 1)).To(BeFalse())
	})
})
