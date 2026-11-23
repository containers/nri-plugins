// Copyright The NRI Plugins Authors. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package leases

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// TestContainerDone checks which exited containers keep their leases. A
// container that the kubelet restarts keeps its leases. The container's
// restart policy decides, and without one, the pod's policy decides.
func TestContainerDone(t *testing.T) {
	always, onFailure, never := corev1.ContainerRestartPolicyAlways, corev1.ContainerRestartPolicyOnFailure, corev1.ContainerRestartPolicyNever
	exited := func(code int32) corev1.ContainerState {
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code}}
	}
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	waiting := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	rule := corev1.ContainerRestartRule{Action: corev1.ContainerRestartRuleActionRestart,
		ExitCodes: &corev1.ContainerRestartRuleOnExitCodes{Operator: corev1.ContainerRestartRuleOnExitCodesOpIn, Values: []int32{42}}}
	for _, tc := range []struct {
		name  string
		pod   corev1.RestartPolicy
		ctr   corev1.Container
		init  bool
		state corev1.ContainerState
		done  bool
	}{
		{"always, exited", corev1.RestartPolicyAlways, corev1.Container{}, false, exited(0), false},
		{"never, exited", corev1.RestartPolicyNever, corev1.Container{}, false, exited(1), true},
		{"never, running", corev1.RestartPolicyNever, corev1.Container{}, false, running, false},
		{"never, waiting", corev1.RestartPolicyNever, corev1.Container{}, false, waiting, false},
		{"on failure, succeeded", corev1.RestartPolicyOnFailure, corev1.Container{}, false, exited(0), true},
		{"on failure, failed", corev1.RestartPolicyOnFailure, corev1.Container{}, false, exited(2), false},
		// the container's policy comes before the pod's
		{"pod never, container always", corev1.RestartPolicyNever, corev1.Container{RestartPolicy: &always}, false, exited(0), false},
		{"pod always, container never", corev1.RestartPolicyAlways, corev1.Container{RestartPolicy: &never}, false, exited(0), true},
		{"pod never, container on failure, failed", corev1.RestartPolicyNever, corev1.Container{RestartPolicy: &onFailure}, false, exited(1), false},
		{"rule matches", corev1.RestartPolicyNever, corev1.Container{RestartPolicy: &never, RestartPolicyRules: []corev1.ContainerRestartRule{rule}}, false, exited(42), false},
		{"rule does not match", corev1.RestartPolicyNever, corev1.Container{RestartPolicy: &never, RestartPolicyRules: []corev1.ContainerRestartRule{rule}}, false, exited(1), true},
		// an init container runs once and is retried after a failure, and a
		// sidecar always restarts
		{"init succeeded, pod always", corev1.RestartPolicyAlways, corev1.Container{}, true, exited(0), true},
		{"init failed, pod always", corev1.RestartPolicyAlways, corev1.Container{}, true, exited(1), false},
		{"init failed, pod never", corev1.RestartPolicyNever, corev1.Container{}, true, exited(1), true},
		{"sidecar, pod never", corev1.RestartPolicyNever, corev1.Container{RestartPolicy: &always}, true, exited(0), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.ctr.Name = "app"
			pod := &corev1.Pod{Spec: corev1.PodSpec{RestartPolicy: tc.pod}}
			status := []corev1.ContainerStatus{{Name: "app", State: tc.state}, {Name: "other", State: exited(0)}}
			if tc.init {
				pod.Spec.InitContainers = []corev1.Container{tc.ctr}
				pod.Status.InitContainerStatuses = status
			} else {
				// another container that keeps the pod running
				pod.Spec.Containers = []corev1.Container{tc.ctr, {Name: "other"}}
				pod.Status.ContainerStatuses = status
			}
			if got := containerDone(pod, "app"); got != tc.done {
				t.Errorf("containerDone %v, expected %v", got, tc.done)
			}
		})
	}
	// for a container that the pod does not list, the pod's policy decides
	pod := &corev1.Pod{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever}}
	if !containerDone(pod, "app") {
		t.Error("an unlisted container of a pod that never restarts is not done")
	}
}
