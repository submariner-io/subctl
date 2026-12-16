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

package gather_test

import (
	"bytes"
	"errors"
	"io"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/submariner-io/admiral/pkg/fake"
	"github.com/submariner-io/subctl/internal/component"
	"github.com/submariner-io/subctl/internal/gather"
	"github.com/submariner-io/subctl/pkg/client"
	"github.com/submariner-io/subctl/pkg/cluster"
	"github.com/submariner-io/submariner-operator/api/v1alpha1"
	submarinerv1 "github.com/submariner-io/submariner/pkg/apis/submariner.io/v1"
	"github.com/submariner-io/submariner/pkg/cni"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
)

// The label selectors tried in turn by getOVNCmdsPod.
const (
	ovnMasterPodLabelOCP = "app=ovnkube-master"
	ovnKubePodLabel      = "app=ovnkube-node"
)

var errListPods = errors.New("no permission to list pods")

var _ = Describe("OVN resources", func() {
	var (
		k8sClient    *k8sfake.Clientset
		clusterInfo  *cluster.Info
		options      gather.Options
		outputReader io.Reader
	)

	BeforeEach(func() {
		oldStderr := os.Stderr
		DeferCleanup(func() {
			os.Stderr = oldStderr
		})

		var err error

		outputReader, os.Stderr, err = os.Pipe()
		Expect(err).NotTo(HaveOccurred())

		k8sClient = k8sfake.NewClientset()

		clusterInfo = &cluster.Info{
			Name: "test-cluster",
			ClientProducer: &client.DefaultProducer{
				KubeClient: k8sClient,
				DynamicClient: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme.Scheme,
					// The default guess for the Gateway kind is "gatewaies".
					map[schema.GroupVersionResource]string{
						submarinerv1.SchemeGroupVersion.WithResource("gateways"): "GatewayList",
					}),
			},
			Submariner: &v1alpha1.Submariner{
				Status: v1alpha1.SubmarinerStatus{NetworkPlugin: cni.OVNKubernetes},
			},
		}

		options = gather.Options{
			Directory: GinkgoT().TempDir(),
			Modules:   []string{component.Connectivity},
			Types:     []string{gather.Resources},
		}
	})

	// failPodListFor fails only the pod list calls made with the given label selector, leaving the
	// other selectors to return an empty list.
	failPodListFor := func(labelSelector string) {
		k8sClient.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			listAction, ok := action.(k8stesting.ListAction)
			if !ok || listAction.GetListRestrictions().Labels.String() != labelSelector {
				return false, nil, nil
			}

			return true, nil, errListPods
		})
	}

	gatherOutput := func(ctx SpecContext) string {
		Expect(gather.Data(ctx, clusterInfo, options)).To(Succeed())
		Expect(os.Stderr.Close()).To(Succeed())

		var buf bytes.Buffer

		_, err := io.Copy(&buf, outputReader)
		Expect(err).NotTo(HaveOccurred())

		return buf.String()
	}

	When("the OVN pods can't be listed", func() {
		BeforeEach(func() {
			fake.FailOnAction(&k8sClient.Fake, "pods", "list", nil, false)
		})

		It("should still gather the remaining resources and report the failure", func(ctx SpecContext) {
			Expect(gatherOutput(ctx)).To(ContainSubstring("Failed to gather any OVN Kube pods"))
		})
	})

	When("only the first OVN pod lookup fails and the others find no pods", func() {
		BeforeEach(func() {
			failPodListFor(ovnMasterPodLabelOCP)
		})

		It("should report the lookup error and not that no pods were found", func(ctx SpecContext) {
			output := gatherOutput(ctx)
			Expect(output).To(ContainSubstring("Failed to gather any OVN Kube pods"))
			Expect(output).To(ContainSubstring(errListPods.Error()))
			Expect(output).NotTo(ContainSubstring("No OVN kube pods found"))
		})
	})

	When("only the last OVN pod lookup fails and the others find no pods", func() {
		BeforeEach(func() {
			failPodListFor(ovnKubePodLabel)
		})

		It("should report the lookup error and not that no pods were found", func(ctx SpecContext) {
			output := gatherOutput(ctx)
			Expect(output).To(ContainSubstring("Failed to gather any OVN Kube pods"))
			Expect(output).To(ContainSubstring(errListPods.Error()))
			Expect(output).NotTo(ContainSubstring("No OVN kube pods found"))
		})
	})

	When("there are no OVN pods", func() {
		It("should report that no pods were found and not a failure", func(ctx SpecContext) {
			output := gatherOutput(ctx)
			Expect(output).To(ContainSubstring("No OVN kube pods found"))
			Expect(output).NotTo(ContainSubstring("Failed to gather any OVN Kube pods"))
		})
	})
})
