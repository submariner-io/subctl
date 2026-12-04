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
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
)

var _ = Describe("OVN resources", func() {
	var (
		k8sClient   *k8sfake.Clientset
		clusterInfo *cluster.Info
		options     gather.Options
	)

	BeforeEach(func() {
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

	When("the OVN pods can't be listed", func() {
		BeforeEach(func() {
			fake.FailOnAction(&k8sClient.Fake, "pods", "list", nil, false)
		})

		It("should still gather the remaining resources", func(ctx SpecContext) {
			Expect(gather.Data(ctx, clusterInfo, options)).To(Succeed())
		})
	})
})
