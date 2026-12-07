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

var _ = Describe("PD line-change helpers", func() {
	Describe("nextLineChange", func() {
		It("does not trigger for a non-PD profile", func() {
			Expect(nextLineChange(lineChangeISVC(testLineFrom, nil), false, testLineTo)).To(BeNil())
		})

		It("does not trigger without a resolved line", func() {
			Expect(nextLineChange(lineChangeISVC(testLineFrom, nil), true, "")).To(BeNil())
		})

		It("does not trigger before the first successful apply", func() {
			Expect(nextLineChange(lineChangeISVC("", nil), true, testLineTo)).To(BeNil())
		})

		It("does not trigger when the line is unchanged", func() {
			Expect(nextLineChange(lineChangeISVC(testLineFrom, nil), true, testLineFrom)).To(BeNil())
		})

		It("enters Draining when the resolved line differs", func() {
			got := nextLineChange(lineChangeISVC(testLineFrom, nil), true, testLineTo)
			Expect(got).NotTo(BeNil())
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseDraining))
			Expect(got.TargetLine).To(Equal(testLineTo))
			Expect(got.StartedAt.IsZero()).To(BeFalse())
		})

		It("restarts at Draining when the line changes again during Restoring", func() {
			current := &aiv1alpha1.RolloutStatus{
				Phase: aiv1alpha1.RolloutPhaseRestoring, TargetLine: testLineTo,
				StartedAt: metav1.Now(),
			}
			got := nextLineChange(lineChangeISVC(testLineFrom, current), true, testLineThird)
			Expect(got).NotTo(BeNil())
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseDraining))
			Expect(got.TargetLine).To(Equal(testLineThird))
		})

		It("keeps Restoring when the line is unchanged", func() {
			current := &aiv1alpha1.RolloutStatus{
				Phase: aiv1alpha1.RolloutPhaseRestoring, TargetLine: testLineTo,
				StartedAt: metav1.Now(),
			}
			got := nextLineChange(lineChangeISVC(testLineFrom, current), true, testLineTo)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseRestoring))
		})

		It("follows the current resolution while a sequence is active", func() {
			current := &aiv1alpha1.RolloutStatus{
				Phase: aiv1alpha1.RolloutPhaseUpgrading, TargetLine: testLineTo,
				StartedAt: metav1.Now(),
			}
			got := nextLineChange(lineChangeISVC(testLineFrom, current), true, testLineThird)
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
			got := advanceLineChange(draining(), roles, nil, testEndpointRole)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseDraining))
		})

		It("advances to Upgrading once the endpoint has no replicas left", func() {
			roles := []aiv1alpha1.RoleStatus{
				lineChangeRoleStatus(testEndpointRole, 0, 0),
				lineChangeRoleStatus(testOtherRole, 1, 1),
			}
			got := advanceLineChange(draining(), roles, nil, testEndpointRole)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseUpgrading))
		})

		It("keeps Upgrading while a backend role is still rolling or unready", func() {
			roles := []aiv1alpha1.RoleStatus{
				lineChangeRoleStatus(testEndpointRole, 0, 0),
				lineChangeRoleStatus(testOtherRole, 1, 1),
			}
			got := advanceLineChange(upgrading(), roles, map[string]bool{testOtherRole: true}, testEndpointRole)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseUpgrading))

			roles[1].Ready = false
			got = advanceLineChange(upgrading(), roles, nil, testEndpointRole)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseUpgrading))
		})

		It("advances to Restoring when every backend role has adopted and is ready", func() {
			roles := []aiv1alpha1.RoleStatus{
				lineChangeRoleStatus(testEndpointRole, 0, 0),
				lineChangeRoleStatus(testOtherRole, 1, 1),
			}
			got := advanceLineChange(upgrading(), roles, map[string]bool{testEndpointRole: true}, testEndpointRole)
			Expect(got.Phase).To(Equal(aiv1alpha1.RolloutPhaseRestoring))
		})

		It("completes the sequence once every role is ready and the endpoint settled", func() {
			roles := []aiv1alpha1.RoleStatus{
				lineChangeRoleStatus(testEndpointRole, 1, 1),
				lineChangeRoleStatus(testOtherRole, 1, 1),
			}
			Expect(advanceLineChange(restoring(), roles, nil, testEndpointRole)).To(BeNil())

			// The endpoint was just scaled back this pass: wait for its
			// readiness before clearing the sequence.
			got := advanceLineChange(restoring(), roles, map[string]bool{testEndpointRole: true}, testEndpointRole)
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

var _ = Describe("workload adoption", func() {
	deployment := func(observed, generation int64, replicas, updated, ready int32) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Generation: generation},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: observed,
				Replicas:           replicas,
				UpdatedReplicas:    updated,
				ReadyReplicas:      ready,
			},
		}
	}

	It("is not adopted while surge replicas keep the total above the desired count", func() {
		// maxSurge=1: the new pod is ready while the old one still runs.
		Expect(workloadAdopted(deployment(2, 2, 2, 1, 2), 1)).To(BeFalse())
	})

	It("is adopted only when the old generation has exited", func() {
		Expect(workloadAdopted(deployment(2, 2, 1, 1, 1), 1)).To(BeTrue())
	})

	It("is not adopted before the new generation is observed", func() {
		Expect(workloadAdopted(deployment(1, 2, 1, 1, 1), 1)).To(BeFalse())
	})
})
