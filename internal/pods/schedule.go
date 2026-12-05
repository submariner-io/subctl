/*
SPDX-License-Identifier: Apache-2.0

Copyright Contributors to the Submariner project.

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

package pods

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pkg/errors"
	"github.com/submariner-io/shipyard/test/e2e/framework"
	"github.com/submariner-io/subctl/internal/cli"
	"github.com/submariner-io/subctl/internal/constants"
	"github.com/submariner-io/subctl/pkg/image"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	podsecurity "k8s.io/pod-security-admission/api"
)

type schedulingType int

const (
	InvalidScheduling schedulingType = iota
	GatewayNode
	NonGatewayNode
	CustomNode
)

type networkingType bool

const (
	HostNetworking networkingType = true
	PodNetworking  networkingType = false
)

type Scheduling struct {
	ScheduleOn schedulingType
	NodeName   string
	Networking networkingType
}

type Config struct {
	Name                string
	ClientSet           kubernetes.Interface
	Scheduling          Scheduling
	Namespace           string
	Command             string
	Timeout             uint
	ImageRepositoryInfo image.RepositoryInfo
}

type Scheduled struct {
	Pod       *v1.Pod
	Config    *Config
	PodOutput string
}

func Schedule(ctx context.Context, config *Config) (*Scheduled, error) {
	if config.Scheduling.ScheduleOn == InvalidScheduling {
		config.Scheduling.ScheduleOn = GatewayNode
	}

	if config.Namespace == "" {
		config.Namespace = constants.OperatorNamespace
	}

	if err := checkNSLabels(ctx, config); err != nil {
		return nil, err
	}

	np := &Scheduled{Config: config}
	if err := np.schedule(ctx); err != nil {
		return nil, err
	}

	return np, nil
}

func (np *Scheduled) schedule(ctx context.Context) error {
	if np.Config.Scheduling.ScheduleOn == CustomNode && np.Config.Scheduling.NodeName == "" {
		return errors.New("CustomNode is specified for scheduling, but nodeName is missing")
	}

	networkPod := v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: np.Config.Name,
			Labels: map[string]string{
				"app":                    np.Config.Name,
				constants.TransientLabel: constants.TrueLabel,
			},
		},
		Spec: v1.PodSpec{
			RestartPolicy: v1.RestartPolicyNever,
			HostNetwork:   bool(np.Config.Scheduling.Networking),
			Containers: []v1.Container{
				{
					Name:    np.Config.Name,
					Image:   np.Config.ImageRepositoryInfo.GetNettestImage(),
					Command: []string{"sh", "-c", "$(COMMAND) >/dev/termination-log 2>&1 || exit 0"},
					Env: []v1.EnvVar{
						{Name: "COMMAND", Value: np.Config.Command},
					},
				},
			},
			Tolerations: []v1.Toleration{{Operator: v1.TolerationOpExists}},
		},
	}

	if np.Config.Scheduling.Networking == HostNetworking {
		networkPod.Spec.Containers[0].SecurityContext = &v1.SecurityContext{
			Capabilities: &v1.Capabilities{
				Add:  []v1.Capability{"NET_ADMIN", "NET_RAW"},
				Drop: []v1.Capability{"all"},
			},
			// Some containers which run os like rhel/fedora runs tcpdump
			// as specific user id "72". So it needs pods to be privileged
			// Also setting the runAsUser prevent the pods from starting with
			// random user id
			Privileged: new(true),
			RunAsUser:  new(int64(0)),
		}
	}

	if np.Config.Scheduling.ScheduleOn == CustomNode {
		networkPod.Spec.NodeName = np.Config.Scheduling.NodeName
	} else {
		networkPod.Spec.Affinity = nodeAffinity(np.Config.Scheduling.ScheduleOn)
	}

	pc := np.Config.ClientSet.CoreV1().Pods(np.Config.Namespace)

	var err error

	np.Pod, err = pc.Create(ctx, &networkPod, metav1.CreateOptions{})
	if err != nil {
		return errors.Wrap(err, "error creating Pod")
	}

	err = np.awaitUntilScheduled(ctx)
	if err != nil {
		np.Delete(ctx)
		return err
	}

	return nil
}

func (np *Scheduled) Delete(ctx context.Context) {
	pc := np.Config.ClientSet.CoreV1().Pods(np.Config.Namespace)
	_ = pc.Delete(ctx, np.Pod.Name, metav1.DeleteOptions{})
}

//nolint:wrapcheck // No need to wrap errors here.
func (np *Scheduled) awaitUntilScheduled(ctx context.Context) error {
	pods := np.Config.ClientSet.CoreV1().Pods(np.Config.Namespace)

	pod, errmsg, err := framework.AwaitResultOrError(ctx, "await pod ready",
		func(ctx context.Context) (any, error) {
			return pods.Get(ctx, np.Pod.Name, metav1.GetOptions{})
		}, func(result any) (bool, string, error) {
			pod := result.(*v1.Pod)
			if pod.Status.Phase != v1.PodRunning && pod.Status.Phase != v1.PodSucceeded {
				statusStr, _ := json.MarshalIndent(pod.Status, "", "  ")
				if pod.Status.Phase != v1.PodPending {
					return false, "", fmt.Errorf("expected pod phase %v or %v. Actual pod status: %s",
						v1.PodPending, v1.PodRunning, statusStr)
				}

				return false, fmt.Sprintf("Pod %q is still pending: Pod status: %s", pod.Name, statusStr), nil
			}

			return true, "", nil // pod is either running or has completed its execution
		})
	if wait.Interrupted(err) {
		return errors.New(errmsg)
	}

	if err != nil {
		return err
	}

	np.Pod = pod.(*v1.Pod)

	return nil
}

func (np *Scheduled) AwaitCompletion(ctx context.Context) error {
	pods := np.Config.ClientSet.CoreV1().Pods(np.Config.Namespace)

	_, errorMsg, err := framework.AwaitResultOrError(ctx,
		fmt.Sprintf("await pod %q finished", np.Pod.Name), func(ctx context.Context) (any, error) {
			return pods.Get(ctx, np.Pod.Name, metav1.GetOptions{})
		}, func(result any) (bool, string, error) {
			np.Pod = result.(*v1.Pod)

			switch np.Pod.Status.Phase { //nolint:exhaustive // 'missing cases in switch' - OK
			case v1.PodSucceeded:
				return true, "", nil
			case v1.PodFailed:
				return true, "", nil
			default:
				return false, fmt.Sprintf("Pod status is %v", np.Pod.Status.Phase), nil
			}
		})
	if err != nil {
		return errors.Wrap(err, errorMsg)
	}

	finished := np.Pod.Status.Phase == v1.PodSucceeded || np.Pod.Status.Phase == v1.PodFailed
	if !finished {
		return nil
	}

	if len(np.Pod.Status.ContainerStatuses) > 0 && np.Pod.Status.ContainerStatuses[0].State.Terminated != nil {
		np.PodOutput = np.Pod.Status.ContainerStatuses[0].State.Terminated.Message
		return nil
	}

	// The container never ran to completion (e.g. the pod was evicted or its node was lost), so there's no output to read.
	return errors.Errorf("pod %q finished (phase: %s) without a container termination status (reason: %q, message: %q)",
		np.Pod.Name, np.Pod.Status.Phase, np.Pod.Status.Reason, np.Pod.Status.Message)
}

func nodeAffinity(scheduling schedulingType) *v1.Affinity {
	var nodeSelTerms []v1.NodeSelectorTerm

	switch scheduling {
	case GatewayNode:
		nodeSelTerms = addNodeSelectorTerm(nodeSelTerms, framework.GatewayLabel,
			v1.NodeSelectorOpIn, []string{"true"})

	case NonGatewayNode:
		nodeSelTerms = addNodeSelectorTerm(nodeSelTerms, framework.GatewayLabel,
			v1.NodeSelectorOpDoesNotExist, nil)
		nodeSelTerms = addNodeSelectorTerm(nodeSelTerms, framework.GatewayLabel,
			v1.NodeSelectorOpNotIn, []string{"true"})
	case InvalidScheduling:
	case CustomNode:
	}

	return &v1.Affinity{
		NodeAffinity: &v1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{
				NodeSelectorTerms: nodeSelTerms,
			},
		},
	}
}

func addNodeSelectorTerm(nodeSelTerms []v1.NodeSelectorTerm, label string,
	op v1.NodeSelectorOperator, values []string,
) []v1.NodeSelectorTerm {
	return append(nodeSelTerms, v1.NodeSelectorTerm{MatchExpressions: []v1.NodeSelectorRequirement{
		{
			Key:      label,
			Operator: op,
			Values:   values,
		},
	}})
}

func checkNSLabels(ctx context.Context, config *Config) error {
	if config.Namespace == constants.OperatorNamespace {
		// The default operator namespace has the proper pod security set up via OCP SCC so no need to check for a
		// pod-security label. Also this avoids a warning with OCP 4.10.x which doesn't automatically set the pod-security
		// label as later versions do.
		return nil
	}

	ns, err := config.ClientSet.CoreV1().Namespaces().Get(ctx, config.Namespace, metav1.GetOptions{})
	if err != nil {
		return errors.Wrap(err, fmt.Sprintf("error fetching %s namespace", config.Namespace))
	}

	expectedLabels := map[string]string{
		podsecurity.EnforceLevelLabel: string(podsecurity.LevelPrivileged),
		podsecurity.AuditLevelLabel:   string(podsecurity.LevelPrivileged),
		podsecurity.WarnLevelLabel:    string(podsecurity.LevelPrivileged),
	}

	foundOne := false

	for key, expectedLabel := range expectedLabels {
		actualLabel, found := ns.Labels[key]
		if found && actualLabel == expectedLabel {
			foundOne = true
			break
		}
	}

	if foundOne {
		return nil
	}

	var labels strings.Builder
	for key, val := range expectedLabels {
		fmt.Fprintf(&labels, "  %s=%s\n", key, val)
	}

	status := cli.NewReporter()
	status.Warning("Starting with Kubernetes 1.23, the Pod Security admission controller expects namespaces to have security labels."+
		" Without these, you will see warnings in subctl's output. subctl should work fine, but you can avoid the warnings and ensure "+
		"correct behavior by adding at least one of these labels to the namespace %q:\n%s", config.Namespace, labels.String())

	return nil
}
