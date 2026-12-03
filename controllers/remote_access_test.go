/*
Copyright 2026. projectsveltos.io. All rights reserved.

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

package controllers_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/klog/v2/textlogger"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	"github.com/projectsveltos/addon-controller/controllers/chartmanager"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

const gitRepositoryKind = "GitRepository"

var _ = Describe("Remote access of a ClusterSummary", func() {
	var clusterSummary *configv1beta1.ClusterSummary

	localPolicyRef := func() configv1beta1.PolicyRef {
		return configv1beta1.PolicyRef{
			Kind:           string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			Namespace:      randomString(),
			Name:           randomString(),
			DeploymentType: configv1beta1.DeploymentTypeLocal,
		}
	}

	remotePolicyRef := func() configv1beta1.PolicyRef {
		ref := localPolicyRef()
		ref.DeploymentType = configv1beta1.DeploymentTypeRemote
		return ref
	}

	makeTenant := func() {
		clusterSummary.Labels = map[string]string{
			libsveltosv1beta1.ServiceAccountNamespaceLabel: randomString(),
			libsveltosv1beta1.ServiceAccountNameLabel:      randomString(),
		}
	}

	BeforeEach(func() {
		clusterSummary = &configv1beta1.ClusterSummary{}
		clusterSummary.Name = randomString()
		clusterSummary.Namespace = randomString()
		clusterSummary.Spec.ClusterNamespace = randomString()
		clusterSummary.Spec.ClusterName = randomString()
		clusterSummary.Spec.ClusterType = libsveltosv1beta1.ClusterTypeCapi
	})

	Context("needsRemoteAccess", func() {
		It("is true for helm charts, which are always deployed in the managed cluster", func() {
			Expect(controllers.NeedsRemoteAccess(clusterSummary, libsveltosv1beta1.FeatureHelm)).To(BeTrue())
		})

		It("is false for policyRefs that are all deployed in the management cluster", func() {
			clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{localPolicyRef(), localPolicyRef()}
			Expect(controllers.NeedsRemoteAccess(clusterSummary, libsveltosv1beta1.FeatureResources)).To(BeFalse())
		})

		It("is true when at least one policyRef is deployed in the managed cluster", func() {
			clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{localPolicyRef(), remotePolicyRef()}
			Expect(controllers.NeedsRemoteAccess(clusterSummary, libsveltosv1beta1.FeatureResources)).To(BeTrue())
		})

		It("is true when a policyRef does not set the deployment type (defaults to Remote)", func() {
			ref := localPolicyRef()
			ref.DeploymentType = ""
			clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{ref}
			Expect(controllers.NeedsRemoteAccess(clusterSummary, libsveltosv1beta1.FeatureResources)).To(BeTrue())
		})

		It("is false for kustomizationRefs that are all deployed in the management cluster", func() {
			clusterSummary.Spec.ClusterProfileSpec.KustomizationRefs = []configv1beta1.KustomizationRef{
				{Kind: gitRepositoryKind, Namespace: randomString(), Name: randomString(),
					DeploymentType: configv1beta1.DeploymentTypeLocal},
			}
			Expect(controllers.NeedsRemoteAccess(clusterSummary, libsveltosv1beta1.FeatureKustomize)).To(BeFalse())
		})

		It("is true when at least one kustomizationRef is deployed in the managed cluster", func() {
			clusterSummary.Spec.ClusterProfileSpec.KustomizationRefs = []configv1beta1.KustomizationRef{
				{Kind: gitRepositoryKind, Namespace: randomString(), Name: randomString(),
					DeploymentType: configv1beta1.DeploymentTypeLocal},
				{Kind: gitRepositoryKind, Namespace: randomString(), Name: randomString(),
					DeploymentType: configv1beta1.DeploymentTypeRemote},
			}
			Expect(controllers.NeedsRemoteAccess(clusterSummary, libsveltosv1beta1.FeatureKustomize)).To(BeTrue())
		})

		It("only looks at the refs of the feature", func() {
			clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{localPolicyRef()}
			clusterSummary.Spec.ClusterProfileSpec.KustomizationRefs = []configv1beta1.KustomizationRef{
				{Kind: gitRepositoryKind, Namespace: randomString(), Name: randomString(),
					DeploymentType: configv1beta1.DeploymentTypeRemote},
			}
			Expect(controllers.NeedsRemoteAccess(clusterSummary, libsveltosv1beta1.FeatureResources)).To(BeFalse())
			Expect(controllers.NeedsRemoteAccess(clusterSummary, libsveltosv1beta1.FeatureKustomize)).To(BeTrue())
		})

		It("is true when checks must run against the managed cluster", func() {
			clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{localPolicyRef()}

			clusterSummary.Spec.ClusterProfileSpec.PreDeployChecks = []libsveltosv1beta1.ValidateHealth{
				{Name: randomString(), FeatureID: libsveltosv1beta1.FeatureResources},
			}
			Expect(controllers.NeedsRemoteAccess(clusterSummary, libsveltosv1beta1.FeatureResources)).To(BeTrue())

			clusterSummary.Spec.ClusterProfileSpec.PreDeployChecks = nil
			clusterSummary.Spec.ClusterProfileSpec.ValidateHealths = []libsveltosv1beta1.ValidateHealth{
				{Name: randomString(), FeatureID: libsveltosv1beta1.FeatureResources},
			}
			Expect(controllers.NeedsRemoteAccess(clusterSummary, libsveltosv1beta1.FeatureResources)).To(BeTrue())
		})
	})

	Context("skipRemoteAccess", func() {
		It("is true for a tenant deploying only in the management cluster", func() {
			makeTenant()
			clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{localPolicyRef()}
			Expect(controllers.SkipRemoteAccess(clusterSummary, libsveltosv1beta1.FeatureResources)).To(BeTrue())
		})

		It("is false for a tenant deploying in the managed cluster", func() {
			makeTenant()
			clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{remotePolicyRef()}
			Expect(controllers.SkipRemoteAccess(clusterSummary, libsveltosv1beta1.FeatureResources)).To(BeFalse())
		})

		It("is false for a tenant deploying helm charts", func() {
			makeTenant()
			Expect(controllers.SkipRemoteAccess(clusterSummary, libsveltosv1beta1.FeatureHelm)).To(BeFalse())
		})

		It("is false for a platform admin, even when deploying only in the management cluster", func() {
			clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{localPolicyRef()}
			Expect(controllers.SkipRemoteAccess(clusterSummary, libsveltosv1beta1.FeatureResources)).To(BeFalse())
		})
	})

	Context("skipRemoteAccessToUndeployHelm", func() {
		newHelmChart := func() configv1beta1.HelmChart {
			return configv1beta1.HelmChart{
				RepositoryURL: randomString(), ReleaseName: randomString(), ReleaseNamespace: randomString(),
			}
		}

		It("is true for a tenant that never deployed a helm chart", func() {
			makeTenant()

			skip, err := controllers.SkipRemoteAccessToUndeployHelm(context.TODO(), testEnv.Client, clusterSummary)
			Expect(err).To(BeNil())
			Expect(skip).To(BeTrue())
		})

		It("is false for a tenant referencing helm charts", func() {
			makeTenant()
			clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{newHelmChart()}

			skip, err := controllers.SkipRemoteAccessToUndeployHelm(context.TODO(), testEnv.Client, clusterSummary)
			Expect(err).To(BeNil())
			Expect(skip).To(BeFalse())
		})

		It("is false for a tenant with helm releases still listed in the status", func() {
			makeTenant()
			clusterSummary.Status.HelmReleaseSummaries = []configv1beta1.HelmChartSummary{
				{ReleaseName: randomString(), ReleaseNamespace: randomString()},
			}

			skip, err := controllers.SkipRemoteAccessToUndeployHelm(context.TODO(), testEnv.Client, clusterSummary)
			Expect(err).To(BeNil())
			Expect(skip).To(BeFalse())
		})

		It("is false for a tenant whose helm chart was removed from the spec after being deployed", func() {
			makeTenant()
			clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{newHelmChart()}

			// The chart was deployed: the ClusterSummary is registered as the manager of the release
			manager, err := chartmanager.GetChartManagerInstance(context.TODO(), testEnv.Client)
			Expect(err).To(BeNil())
			manager.RegisterClusterSummaryForCharts(clusterSummary)

			// The chart is removed from the spec and the status does not list it anymore. The release is
			// still in the managed cluster: it must be found and uninstalled using the tenant identity.
			clusterSummary.Spec.ClusterProfileSpec.HelmCharts = nil
			clusterSummary.Status.HelmReleaseSummaries = nil

			skip, err := controllers.SkipRemoteAccessToUndeployHelm(context.TODO(), testEnv.Client, clusterSummary)
			Expect(err).To(BeNil())
			Expect(skip).To(BeFalse())
		})

		It("is false for a platform admin", func() {
			skip, err := controllers.SkipRemoteAccessToUndeployHelm(context.TODO(), testEnv.Client, clusterSummary)
			Expect(err).To(BeNil())
			Expect(skip).To(BeFalse())
		})
	})

	Context("getRestConfig", func() {
		It("returns no restConfig, and no error, for a tenant deploying only in the management cluster", func() {
			makeTenant()
			clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{localPolicyRef()}

			config, _, err := controllers.GetRestConfig(context.TODO(), clusterSummary,
				libsveltosv1beta1.FeatureResources, textlogger.NewLogger(textlogger.NewConfig()))
			Expect(err).To(BeNil())
			Expect(config).To(BeNil())
		})
	})
})
