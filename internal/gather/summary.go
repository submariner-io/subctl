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

package gather

import (
	"context"
	_ "embed"
	"fmt"
	"html/template"
	"io"
	"os"
	"path/filepath"

	"github.com/pkg/errors"
	subctlversion "github.com/submariner-io/subctl/pkg/version"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

// Embed the file content as string.
//
//go:embed layout.gohtml
var layout string

func gatherClusterSummary(ctx context.Context, info *Info) {
	dataGathered := getClusterInfo(ctx, info)
	file := createFile(info.DirName)
	writeToHTML(file, &dataGathered)
}

func getClusterInfo(ctx context.Context, info *Info) data {
	versions := getVersions(ctx, info)
	config := getClusterConfig(ctx, info)

	nConfig, err := getNodeConfig(ctx, info)
	if err != nil {
		fmt.Println(err)
	}

	d := data{
		ClusterName:   info.ClusterName,
		Versions:      versions,
		ClusterConfig: config,
		NodeConfig:    nConfig,
		PodLogs:       info.Summary.PodLogs,
		ResourceInfo:  info.Summary.Resources,
	}

	return d
}

func getClusterConfig(ctx context.Context, info *Info) clusterConfig {
	gwNodes, err := getGWNodes(ctx, info)
	if err != nil {
		fmt.Println(err)
	}

	mNodes, err := getMasterNodes(ctx, info)
	if err != nil {
		fmt.Println(err)
	}

	totalNodes := 0

	allNodes, err := listNodes(ctx, info, metav1.ListOptions{})
	if err != nil {
		fmt.Println(err)
	} else {
		totalNodes = len(allNodes.Items)
	}

	config := clusterConfig{
		TotalNode:        totalNodes,
		GatewayNode:      gwNodes,
		GWNodeNumber:     len(gwNodes),
		MasterNode:       mNodes,
		MasterNodeNumber: len(mNodes),
	}

	config.CNIPlugin = "Not found"
	config.GlobalCIDR = "N/A"
	config.CloudProvider = "N/A" // Broker clusters won't have Submariner to gather information from

	if info.Submariner != nil {
		config.CNIPlugin = info.Submariner.Status.NetworkPlugin
		config.ClusterCIDR = info.Submariner.Status.ClusterCIDR
		config.ServiceCIDR = info.Submariner.Status.ServiceCIDR

		if info.Submariner.Status.GlobalCIDR != "" {
			config.GlobalCIDR = info.Submariner.Status.GlobalCIDR
		}
	}

	return config
}

func getVersions(ctx context.Context, info *Info) version {
	Versions := version{
		Subctl: subctlversion.Version,
	}

	k8sServerVersion, err := info.ClientProducer.ForKubernetes().Discovery().ServerVersionWithContext(ctx)
	if err != nil {
		fmt.Println("error in getting k8s server version", err)
		Versions.K8sServer = err.Error()
	} else {
		Versions.K8sServer = k8sServerVersion.String()
	}

	Versions.Subm = "Not installed"
	if info.Submariner != nil {
		Versions.Subm = info.Submariner.Status.Version
	}

	return Versions
}

func getSpecificNode(ctx context.Context, info *Info, selector string) (map[string]types.UID, error) {
	nodes, err := listNodes(ctx, info, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}

	node := make(map[string]types.UID, len(nodes.Items))
	for i := range nodes.Items {
		node[nodes.Items[i].GetName()] = nodes.Items[i].GetUID()
	}

	return node, nil
}

func getGWNodes(ctx context.Context, info *Info) (map[string]types.UID, error) {
	selector := labels.SelectorFromSet(labels.Set(map[string]string{"submariner.io/gateway": "true"}))

	nodes, err := getSpecificNode(ctx, info, selector.String())
	if err != nil {
		return nil, err
	}

	return nodes, nil
}

func getMasterNodes(ctx context.Context, info *Info) (map[string]types.UID, error) {
	nodes, err := listNodes(ctx, info, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}

	// Kubernetes 1.24+ only sets the control-plane label, older clusters and some distributions set master (or both).
	// Match on label presence: Kubernetes ignores the label value, so it isn't always empty.
	masters := map[string]types.UID{}

	for i := range nodes.Items {
		nodeLabels := nodes.Items[i].GetLabels()

		_, isControlPlane := nodeLabels["node-role.kubernetes.io/control-plane"]
		_, isMaster := nodeLabels["node-role.kubernetes.io/master"]

		if isControlPlane || isMaster {
			masters[nodes.Items[i].GetName()] = nodes.Items[i].GetUID()
		}
	}

	return masters, nil
}

func getNodeConfig(ctx context.Context, info *Info) ([]nodeConfig, error) {
	nodes, err := listNodes(ctx, info, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}

	nodeConfigs := make([]nodeConfig, len(nodes.Items))

	for i := range nodes.Items {
		node := &nodes.Items[i]
		nodeInfo := v1.NodeSystemInfo{
			KernelVersion:   node.Status.NodeInfo.KernelVersion,
			OSImage:         node.Status.NodeInfo.OSImage,
			OperatingSystem: node.Status.NodeInfo.OperatingSystem,
			Architecture:    node.Status.NodeInfo.Architecture,
		}
		name := node.GetName()
		config := nodeConfig{
			Name: name,
			Info: nodeInfo,
		}

		for _, addr := range node.Status.Addresses {
			if addr.Type == v1.NodeInternalIP {
				config.InternalIPs = getFormattedIP(config.InternalIPs, addr.Address)
			} else if addr.Type == v1.NodeExternalIP {
				config.ExternalIPs = getFormattedIP(config.ExternalIPs, addr.Address)
			}
		}

		if config.ExternalIPs == "" {
			config.ExternalIPs = "<none>"
		}

		nodeConfigs[i] = config
	}

	return nodeConfigs, nil
}

func getFormattedIP(ipAddrList, ipaddr string) string {
	if ipAddrList != "" {
		return fmt.Sprintf("%s, %s", ipAddrList, ipaddr)
	}

	return ipaddr
}

//nolint:gocritic // hugeParam: listOptions - match K8s API.
func listNodes(ctx context.Context, info *Info, listOptions metav1.ListOptions) (*v1.NodeList, error) {
	nodes, err := info.ClientProducer.ForKubernetes().CoreV1().Nodes().List(ctx, listOptions)
	if err != nil {
		return nil, errors.Wrap(err, "error listing Nodes")
	}

	return nodes, nil
}

func createFile(dirname string) io.Writer {
	fileName := filepath.Join(dirname, "summary.html")

	f, err := os.OpenFile(fileName, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o666)
	if err != nil {
		fmt.Printf("Error creating file %s\n", fileName)
	}

	return f
}

func writeToHTML(fileWriter io.Writer, cData *data) {
	t := template.Must(template.New("layout.html").Parse(layout))

	err := t.Execute(fileWriter, cData)
	if err != nil {
		fmt.Println(err)
	}
}
