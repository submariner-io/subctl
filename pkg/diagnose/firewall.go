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

package diagnose

import (
	"context"
	"fmt"
	"strings"

	"github.com/pkg/errors"
	"github.com/submariner-io/admiral/pkg/names"
	"github.com/submariner-io/admiral/pkg/reporter"
	"github.com/submariner-io/admiral/pkg/resource"
	"github.com/submariner-io/subctl/internal/constants"
	"github.com/submariner-io/subctl/internal/pods"
	"github.com/submariner-io/subctl/pkg/cluster"
	"github.com/submariner-io/subctl/pkg/image"
	"github.com/submariner-io/submariner-operator/api/v1alpha1"
	subv1 "github.com/submariner-io/submariner/pkg/apis/submariner.io/v1"
	"github.com/submariner-io/submariner/pkg/port"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/kubernetes"
	k8snet "k8s.io/utils/net"
)

type TargetPort int

const (
	TunnelPort TargetPort = iota
	NatDiscoveryPort
)

const (
	Libreswan = "libreswan"
	Wireguard = "wireguard"
	VxLAN     = "vxlan"
)

const (
	clientSourcePort           = "9898"
	LoadBalancerName           = "submariner-gateway"
	LoadBalancerEncapsPortName = "cable-encaps"
	LoadBalancerNattPortName   = "natt-discovery"
)

const (
	singleNodeMessage = "Skipping this check as it's a single node cluster"
)

type FirewallOptions struct {
	ImageOverrides    []string
	ValidationTimeout uint
	VerboseOutput     bool
}

func spawnClientPodOnNonGatewayNode(ctx context.Context, client kubernetes.Interface, namespace, podCommand string,
	imageRepInfo *image.RepositoryInfo,
) (*pods.Scheduled, error) {
	scheduling := pods.Scheduling{ScheduleOn: pods.NonGatewayNode, Networking: pods.PodNetworking}

	return spawnPod(ctx, client, scheduling, "validate-client", namespace, podCommand, imageRepInfo)
}

func spawnClientPodOnNonGatewayNodeWithHostNet(ctx context.Context, client kubernetes.Interface, namespace, podCommand string,
	imageRepInfo *image.RepositoryInfo,
) (*pods.Scheduled, error) {
	scheduling := pods.Scheduling{ScheduleOn: pods.NonGatewayNode, Networking: pods.HostNetworking}
	return spawnPod(ctx, client, scheduling, "validate-client", namespace, podCommand, imageRepInfo)
}

func spawnPod(ctx context.Context, client kubernetes.Interface, scheduling pods.Scheduling, podName, namespace,
	podCommand string, imageRepInfo *image.RepositoryInfo,
) (*pods.Scheduled, error) {
	pod, err := pods.Schedule(ctx, &pods.Config{
		Name:                podName,
		ClientSet:           client,
		Scheduling:          scheduling,
		Namespace:           namespace,
		Command:             podCommand,
		ImageRepositoryInfo: *imageRepInfo,
	})
	if err != nil {
		return nil, errors.Wrap(err, "error scheduling pod")
	}

	return pod, nil
}

func spawnSnifferPodOnNode(ctx context.Context, client kubernetes.Interface, nodeName, namespace, podCommand string,
	imageRepInfo *image.RepositoryInfo,
) (*pods.Scheduled, error) {
	scheduling := pods.Scheduling{
		ScheduleOn: pods.CustomNode, NodeName: nodeName,
		Networking: pods.HostNetworking,
	}

	return spawnPod(ctx, client, scheduling, "validate-sniffer", namespace, podCommand, imageRepInfo)
}

func getActiveGatewayNodeName(ctx context.Context, clusterInfo *cluster.Info, status reporter.Interface) (string, error) {
	gwPods, err := clusterInfo.ClientProducer.ForKubernetes().CoreV1().Pods(constants.OperatorNamespace).List(ctx,
		metav1.ListOptions{
			LabelSelector: fmt.Sprintf("app=%s,%s=%s", names.GatewayComponent, GatewayHAStatusLabel, string(subv1.HAStatusActive)),
		})
	if err != nil {
		return "", status.Error(err, "Error listing Pods in cluster %q", clusterInfo.Name)
	}

	if len(gwPods.Items) > 0 {
		nodeName := gwPods.Items[0].Labels[GatewayNodeLabel]
		if nodeName == "" {
			return "", status.Error(fmt.Errorf("the active Gateway pod %q in cluster %q is missing the %q label",
				gwPods.Items[0].Name, clusterInfo.Name, GatewayNodeLabel), "")
		}

		return nodeName, nil
	}

	return "", status.Error(fmt.Errorf("could not find the active Gateway pod in local cluster %q",
		clusterInfo.Name), "")
}

func getGatewayIP(ctx context.Context, clusterInfo *cluster.Info, localClusterID string) (string, error) {
	gateways, err := clusterInfo.GetGateways(ctx)
	if err != nil {
		return "", errors.Wrapf(err, "Error retrieving gateways from cluster %q", clusterInfo.Name)
	}

	if len(gateways) == 0 {
		return "", fmt.Errorf("there are no gateways detected on cluster %q", clusterInfo.Name)
	}

	for i := range gateways {
		gw := &gateways[i]
		if gw.Status.HAStatus != subv1.HAStatusActive {
			continue
		}

		for j := range gw.Status.Connections {
			conn := &gw.Status.Connections[j]
			if conn.Endpoint.ClusterID == localClusterID {
				if conn.UsingIP != "" {
					return conn.UsingIP, nil
				}

				// UsingIP should always be set but flag an error if not.
				return "", fmt.Errorf("the gateway on cluster %q has a connection to cluster %q but with no IP set: %s",
					clusterInfo.Name, localClusterID, resource.ToJSON(conn))
			}
		}
	}

	return "", fmt.Errorf("the gateway on cluster %q does not have an active connection to cluster %q", clusterInfo.Name, localClusterID)
}

func runIfSingleNode(ctx context.Context, clusterInfo *cluster.Info, status reporter.Interface, run func(context.Context) error) error {
	singleNode, err := clusterInfo.HasSingleNode(ctx)
	if err != nil {
		return status.Error(err, "error determining whether the cluster has a single node")
	}

	if singleNode {
		status.Success(singleNodeMessage)
		return nil
	}

	return run(ctx)
}

func verifyConnectivity(ctx context.Context, localClusterInfo, remoteClusterInfo *cluster.Info, namespace string, options FirewallOptions,
	status reporter.Interface, targetPort TargetPort, message string,
) error {
	mustHaveSubmariner(localClusterInfo)
	mustHaveSubmariner(remoteClusterInfo)

	status.Start("%s", message)
	defer status.End()

	return runIfSingleNode(ctx, remoteClusterInfo, status, func(ctx context.Context) error {
		localEndpoint, err := localClusterInfo.GetLocalEndpoint(ctx)
		if err != nil {
			return status.Error(err, "Unable to obtain the local endpoint")
		}

		gwNodeName, err := getActiveGatewayNodeName(ctx, localClusterInfo, status)
		if err != nil {
			return err
		}

		destPort, err := getTargetPort(localClusterInfo.Submariner, localEndpoint, targetPort)
		if err != nil {
			return status.Error(err, "Could not determine the target port")
		}

		portFilter, err := getPortFilter(ctx, destPort, localClusterInfo, localEndpoint, targetPort, status)
		if err != nil {
			return err
		}

		clientMessage := string(uuid.NewUUID())[0:8]
		// The following construct ensures that tcpdump will be stopped as soon as the message is seen, instead of waiting
		// for a timeout; but when the message isn't seen, it will be killed once the timeout expires
		podCommand := fmt.Sprintf(
			"(tcpdump --immediate-mode -ln -Q in -A -s 100 -i any udp and %s & pid=\"$!\"; (sleep %d; kill \"$pid\") &) | sed '/%s/q'",
			portFilter, options.ValidationTimeout, clientMessage)

		repositoryInfo, err := localClusterInfo.GetImageRepositoryInfo(options.ImageOverrides...)
		if err != nil {
			return status.Error(err, "Error determining repository information")
		}

		sPod, err := spawnSnifferPodOnNode(ctx, localClusterInfo.ClientProducer.ForKubernetes(), gwNodeName, namespace, podCommand,
			repositoryInfo)
		if err != nil {
			return status.Error(err, "Error spawning the sniffer pod on the Gateway node %q", gwNodeName)
		}

		defer sPod.Delete(ctx)

		gatewayPodIP, err := getGatewayIP(ctx, remoteClusterInfo, localClusterInfo.Submariner.Status.ClusterID)
		if err != nil {
			return status.Error(err, "Error retrieving the gateway IP of cluster %q", localClusterInfo.Name)
		}

		podCommand = fmt.Sprintf("for x in $(seq 1000); do echo %s; done | for i in $(seq 5);"+
			" do timeout 2 nc -n -p %s -u %s %d; done", clientMessage, clientSourcePort, gatewayPodIP, destPort)

		// Spawn the pod on the nonGateway node. If we spawn the pod on Gateway node, the tunnel process can
		// sometimes drop the udp traffic from client pod until the tunnels are properly setup.
		cPod, err := spawnClientPodOnNonGatewayNodeWithHostNet(ctx, remoteClusterInfo.ClientProducer.ForKubernetes(), namespace,
			podCommand, repositoryInfo)
		if err != nil {
			return status.Error(err, "Error spawning the client pod on non-Gateway node of cluster %q", remoteClusterInfo.Name)
		}

		defer cPod.Delete(ctx)

		err = awaitPodCompletion(ctx, cPod, sPod, status)
		if err != nil {
			return err
		}

		if options.VerboseOutput {
			status.Success("tcpdump output from sniffer pod on Gateway node:\n%s", sPod.PodOutput)
		}

		var espNeeded bool
		if gatewayPodIP == localEndpoint.Spec.GetPrivateIP(k8snet.IPFamilyOfString(gatewayPodIP)) &&
			localEndpoint.Spec.Backend == Libreswan {
			espNeeded = true
		}

		return validateOutput(sPod, clientMessage, localEndpoint.Spec.Hostname, destPort, espNeeded, status)
	})
}

func awaitPodCompletion(ctx context.Context, cPod, sPod *pods.Scheduled, status reporter.Interface) error {
	if err := cPod.AwaitCompletion(ctx); err != nil {
		return status.Error(err, "Error waiting for the client pod to finish its execution")
	}

	if err := sPod.AwaitCompletion(ctx); err != nil {
		return status.Error(err, "Error waiting for the sniffer pod to finish its execution")
	}

	return nil
}

func validateOutput(sPod *pods.Scheduled, clientMessage, hostname string, destPort int32,
	espNeeded bool, status reporter.Interface,
) error {
	if !strings.Contains(sPod.PodOutput, clientMessage) {
		espMsg := ""

		if espNeeded {
			espMsg = " and ESP traffic"
		}

		return status.Error(fmt.Errorf("the tcpdump output from the sniffer pod does not include the message"+
			" sent from client pod. Please check that your firewall configuration allows UDP/%d traffic"+
			"%s on the %q node. Actual pod output: \n%s", destPort, espMsg, hostname, truncate(sPod.PodOutput)), "")
	}

	return nil
}

func getPortFilter(ctx context.Context, destPort int32, clusterInfo *cluster.Info, endpoint *subv1.Endpoint, targetPort TargetPort,
	status reporter.Interface,
) (string, error) {
	portFilter := fmt.Sprintf("dst port %d", destPort)

	lbNodePort, err := getLbNodePort(ctx, clusterInfo, endpoint, targetPort)
	if err != nil {
		return "", status.Error(err, "Could not determine LB node port")
	}

	// When SM deployed using LB the encapsulated and nat discovery traffic received in some platforms on LB nodeport
	if lbNodePort != 0 {
		portFilter += fmt.Sprintf(" or dst port %d ", lbNodePort)
	}

	return portFilter, nil
}

func truncate(s string) string {
	maxLength := 500
	r := []rune(s)

	if maxLength >= len(r) {
		return s
	}

	truncatedText := "... (truncated)"

	return string(r[:maxLength]) + truncatedText
}

func getTargetPort(submariner *v1alpha1.Submariner, endpoint *subv1.Endpoint, tgtport TargetPort) (int32, error) {
	var targetPort int32
	var err error

	switch endpoint.Spec.Backend {
	case Libreswan, Wireguard, VxLAN:
		if tgtport == TunnelPort {
			//nolint:gosec // Tgnore integer overflow conversion int -> int32
			targetPort, err = endpoint.Spec.GetBackendPort(subv1.UDPPortConfig, int32(submariner.Spec.CeIPSecNATTPort))
			if err != nil {
				return 0, fmt.Errorf("error reading tunnel port: %w", err)
			}
		} else if tgtport == NatDiscoveryPort {
			targetPort, err = endpoint.Spec.GetBackendPort(subv1.NATTDiscoveryPortConfig, port.NATTDiscovery)
			if err != nil {
				return 0, fmt.Errorf("error reading nat-discovery port: %w", err)
			}
		}

		return targetPort, nil
	default:
		return 0, fmt.Errorf("could not determine the target port for cable driver %q", endpoint.Spec.Backend)
	}
}

func getLbNodePort(ctx context.Context, clusterInfo *cluster.Info, endpoint *subv1.Endpoint, tgtport TargetPort) (int32, error) {
	usingLoadBalancer, _ := endpoint.Spec.GetBackendBool(subv1.UsingLoadBalancer, false)
	if !usingLoadBalancer {
		return 0, nil
	}

	portName := LoadBalancerEncapsPortName
	if tgtport == NatDiscoveryPort {
		portName = LoadBalancerNattPortName
	}

	svc, err := clusterInfo.ClientProducer.ForKubernetes().CoreV1().Services(endpoint.GetNamespace()).Get(
		ctx, LoadBalancerName, metav1.GetOptions{})
	if err == nil {
		for _, port := range svc.Spec.Ports {
			if port.Name == portName {
				return port.NodePort, nil
			}
		}
	} else {
		return 0, fmt.Errorf("error reading the details of LB service %s: %w", LoadBalancerName, err)
	}

	return 0, fmt.Errorf("could not determine nodePort for port name %q of LB service %s", portName, LoadBalancerName)
}
