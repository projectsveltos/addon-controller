/*
Copyright 2023. projectsveltos.io. All rights reserved.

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
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2/textlogger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/projectsveltos/addon-controller/controllers"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clustercache"
	"github.com/projectsveltos/libsveltos/lib/deployer"
	"github.com/projectsveltos/libsveltos/lib/sveltos_upgrade"
)

var _ = Describe("ResourceSummary Deployer", func() {
	var logger logr.Logger

	BeforeEach(func() {
		logger = textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))
	})

	It("deployDebuggingConfigurationCRD deploys DebuggingConfiguration CRD", func() {
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeSveltos
		clustercache.GetManager().StoreRestConfig(clusterNamespace, clusterName, clusterType, testEnv.Config)
		defer clustercache.GetManager().RemoveCluster(clusterNamespace, clusterName, clusterType)

		Expect(controllers.DeployDebuggingConfigurationCRD(context.TODO(), clusterNamespace, clusterName, "", "",
			clusterType, false, textlogger.NewLogger(textlogger.NewConfig()))).To(Succeed())

		// Eventual loop so testEnv Cache is synced
		Eventually(func() error {
			classifierCRD := &apiextensionsv1.CustomResourceDefinition{}
			return testEnv.Get(context.TODO(),
				types.NamespacedName{Name: "debuggingconfigurations.lib.projectsveltos.io"}, classifierCRD)
		}, timeout, pollingInterval).Should(BeNil())
	})

	It("deployResourceSummaryCRD deploys ResourceSummary CRD", func() {
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeSveltos
		clustercache.GetManager().StoreRestConfig(clusterNamespace, clusterName, clusterType, testEnv.Config)
		defer clustercache.GetManager().RemoveCluster(clusterNamespace, clusterName, clusterType)

		Expect(controllers.DeployResourceSummaryCRD(context.TODO(), clusterNamespace, clusterName, "", "",
			clusterType, false, textlogger.NewLogger(textlogger.NewConfig()))).To(Succeed())

		// Eventual loop so testEnv Cache is synced
		Eventually(func() error {
			classifierCRD := &apiextensionsv1.CustomResourceDefinition{}
			return testEnv.Get(context.TODO(),
				types.NamespacedName{Name: testResourceSummaryCRDName}, classifierCRD)
		}, timeout, pollingInterval).Should(BeNil())
	})

	It("deployDriftDetectionCRDs does not repeat the discovery of the managed cluster at every call", func() {
		counting := &discoveryCountingRT{}
		wrappedCfg := rest.CopyConfig(testEnv.Config)
		wrappedCfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
			counting.base = rt
			return counting
		}

		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeSveltos
		clustercache.GetManager().StoreRestConfig(clusterNamespace, clusterName, clusterType, wrappedCfg)
		defer clustercache.GetManager().RemoveCluster(clusterNamespace, clusterName, clusterType)

		deployCRDs := func() error {
			return controllers.DeployDriftDetectionCRDs(context.TODO(), clusterNamespace, clusterName,
				"cs-"+randomString(), string(libsveltosv1beta1.FeatureResources), clusterType,
				false, false, logger)
		}

		Expect(deployCRDs()).To(Succeed())
		afterFirst := counting.discoveryCalls.Load()
		Expect(afterFirst).To(BeNumerically(">", 0))

		for range 3 {
			Expect(deployCRDs()).To(Succeed())
		}
		Expect(counting.discoveryCalls.Load()).To(Equal(afterFirst))
	})

	It("deployDriftDetectionManagerInCluster deploys CRDs in cluster", func() {
		cluster := prepareCluster()
		clusterSummaryName := randomString()

		// Just verify result is success (testEnv is used to simulate both management and workload cluster and because
		// classifier is expected in the management cluster, above line is required
		Expect(controllers.DeployDriftDetectionManagerInCluster(context.TODO(), testEnv.Client, cluster.Namespace,
			cluster.Name, clusterSummaryName, string(libsveltosv1beta1.FeatureHelm), libsveltosv1beta1.ClusterTypeCapi,
			false, false, textlogger.NewLogger(textlogger.NewConfig()))).To(Succeed())

		// Eventual loop so testEnv Cache is synced
		Eventually(func() error {
			resourceSummaryCRD := &apiextensionsv1.CustomResourceDefinition{}
			return testEnv.Get(context.TODO(),
				types.NamespacedName{Name: testResourceSummaryCRDName}, resourceSummaryCRD)
		}, timeout, pollingInterval).Should(BeNil())
	})

	It("deploy/remove DriftDetectionManager resources to/from management cluster", func() {
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeSveltos

		// The version ConfigMap is created in clusterNamespace itself (matching a real CAPI/Sveltos
		// cluster's namespace), so it needs to actually exist for that Create to pass namespace
		// admission.
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterNamespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		Expect(controllers.DeployDriftDetectionManagerInManagementCluster(context.TODO(), testEnv.Config,
			clusterNamespace, clusterName, "", clusterType, nil, nil,
			textlogger.NewLogger(textlogger.NewConfig()))).To(Succeed())

		expectedLabels := controllers.GetDriftDetectionManagerLabels(clusterNamespace, clusterName, clusterType)

		listOptions := []client.ListOption{
			client.InNamespace(controllers.GetDriftDetectionNamespaceInMgmtCluster(sveltosNamespace)),
		}
		Eventually(func() bool {
			deployments := &appsv1.DeploymentList{}
			err := testEnv.List(context.TODO(), deployments, listOptions...)
			if err != nil {
				return false
			}

			if len(deployments.Items) == 0 {
				return false
			}

			for i := range deployments.Items {
				d := &deployments.Items[i]
				if verifyLabels(d.Labels, expectedLabels) {
					return true
				}
			}
			return false
		}, timeout, pollingInterval).Should(BeTrue())

		Expect(sveltos_upgrade.StoreDriftDetectionVersion(context.TODO(), testEnv.Client, sveltosNamespace, "v1.0.0",
			clusterNamespace, clusterName, clusterType, true,
			textlogger.NewLogger(textlogger.NewConfig()))).To(Succeed())

		var versionConfigMap corev1.ConfigMap
		Eventually(func() bool {
			versionConfigMaps := &corev1.ConfigMapList{}
			err := testEnv.List(context.TODO(), versionConfigMaps, client.InNamespace(clusterNamespace), client.MatchingLabels{
				sveltos_upgrade.ClusterNameLabel: clusterName,
				sveltos_upgrade.ClusterTypeLabel: strings.ToLower(string(clusterType)),
			})
			if err != nil || len(versionConfigMaps.Items) != 1 {
				return false
			}
			versionConfigMap = versionConfigMaps.Items[0]
			return true
		}, timeout, pollingInterval).Should(BeTrue())

		Expect(controllers.RemoveDriftDetectionManagerFromManagementCluster(context.TODO(), clusterNamespace, clusterName,
			clusterType, textlogger.NewLogger(textlogger.NewConfig()))).To(Succeed())

		// Verify resources are gone
		Eventually(func() bool {
			deployments := &appsv1.DeploymentList{}
			err := testEnv.List(context.TODO(), deployments, listOptions...)
			if err != nil {
				return false
			}
			for i := range deployments.Items {
				d := &deployments.Items[i]
				if verifyLabels(d.Labels, expectedLabels) {
					return false
				}
			}
			return true
		}, timeout, pollingInterval).Should(BeTrue())

		// Verify the version ConfigMap is gone too - it isn't owned by the Deployment,
		// so nothing else would ever remove it
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: versionConfigMap.Namespace, Name: versionConfigMap.Name},
				&corev1.ConfigMap{})
			return apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("deployDriftDetectionManagerInManagementCluster keeps the oldest drift-detection-manager when duplicates exist",
		func() {
			clusterNamespace, clusterName := randomString(), randomString()
			clusterType := libsveltosv1beta1.ClusterTypeSveltos
			lbls := controllers.GetDriftDetectionManagerLabels(clusterNamespace, clusterName, clusterType)

			oldest := "z-" + randomString()
			createDriftDetectionManager(lbls, oldest)
			// creationTimestamp has second resolution
			time.Sleep(time.Second)
			createDriftDetectionManager(lbls, "a-"+randomString())

			Expect(controllers.DeployDriftDetectionManagerInManagementCluster(context.TODO(), testEnv.Config,
				clusterNamespace, clusterName, "", clusterType, nil, nil, logger)).To(Succeed())
			Expect(listDriftDetectionManagers(lbls)).To(ConsistOf(oldest))
		})

	It("deployDriftDetectionManagerInManagementCluster breaks a creation time tie between duplicates by name", func() {
		clusterNamespace, clusterName := randomString(), randomString()
		clusterType := libsveltosv1beta1.ClusterTypeSveltos
		lbls := controllers.GetDriftDetectionManagerLabels(clusterNamespace, clusterName, clusterType)

		first := "a-" + randomString()
		createDriftDetectionManager(lbls, first)
		createDriftDetectionManager(lbls, "z-"+randomString())

		Expect(controllers.DeployDriftDetectionManagerInManagementCluster(context.TODO(), testEnv.Config,
			clusterNamespace, clusterName, "", clusterType, nil, nil, logger)).To(Succeed())
		Expect(listDriftDetectionManagers(lbls)).To(ConsistOf(first))
	})

	It("deployDriftDetectionManagerInManagementCluster does not keep a drift-detection-manager being deleted", func() {
		clusterNamespace, clusterName := randomString(), randomString()
		clusterType := libsveltosv1beta1.ClusterTypeSveltos
		lbls := controllers.GetDriftDetectionManagerLabels(clusterNamespace, clusterName, clusterType)
		const finalizer = "test.projectsveltos.io/finalizer"

		deleting := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: controllers.GetDriftDetectionNamespaceInMgmtCluster(sveltosNamespace),
				Name:      "a-" + randomString(),
			},
		}
		createDriftDetectionManager(lbls, deleting.Name, finalizer)
		Expect(testEnv.Delete(context.TODO(), deleting)).To(Succeed())
		other := "z-" + randomString()
		createDriftDetectionManager(lbls, other)

		Expect(controllers.DeployDriftDetectionManagerInManagementCluster(context.TODO(), testEnv.Config,
			clusterNamespace, clusterName, "", clusterType, nil, nil, logger)).To(Succeed())
		Expect(listDriftDetectionManagers(lbls)).To(ConsistOf(other))

		Expect(testEnv.GetAPIReader().Get(context.TODO(), client.ObjectKeyFromObject(deleting), deleting)).To(Succeed())
		deleting.Finalizers = nil
		Expect(testEnv.Update(context.TODO(), deleting)).To(Succeed())
	})

	It("removeDriftDetectionManagerFromManagementCluster removes every duplicate drift-detection-manager", func() {
		clusterNamespace, clusterName := randomString(), randomString()
		clusterType := libsveltosv1beta1.ClusterTypeSveltos
		lbls := controllers.GetDriftDetectionManagerLabels(clusterNamespace, clusterName, clusterType)

		createDriftDetectionManager(lbls, randomString())
		createDriftDetectionManager(lbls, randomString())

		Expect(controllers.RemoveDriftDetectionManagerFromManagementCluster(context.TODO(), clusterNamespace, clusterName,
			clusterType, logger)).To(Succeed())
		Expect(listDriftDetectionManagers(lbls)).To(BeEmpty())
	})

	It("removeDuplicateDriftDetectionManagers logs only the duplicates it deleted", func() {
		clusterNamespace, clusterName := randomString(), randomString()
		lbls := controllers.GetDriftDetectionManagerLabels(clusterNamespace, clusterName,
			libsveltosv1beta1.ClusterTypeSveltos)
		namespace := controllers.GetDriftDetectionNamespaceInMgmtCluster(sveltosNamespace)

		existing := "existing-" + randomString()
		createDriftDetectionManager(lbls, existing)
		// Already deleted by another caller racing on the same duplicates.
		alreadyDeleted := "deleted-" + randomString()

		duplicates := []appsv1.Deployment{
			{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: alreadyDeleted}},
			{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: existing}},
		}

		var output strings.Builder
		capturingLogger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Output(&output)))

		Expect(controllers.RemoveDuplicateDriftDetectionManagers(context.TODO(), testEnv.Config, duplicates,
			"kept", capturingLogger)).To(Succeed())

		Expect(listDriftDetectionManagers(lbls)).To(BeEmpty())
		Expect(output.String()).To(ContainSubstring("deleted duplicate drift-detection-manager " + existing))
		Expect(output.String()).ToNot(ContainSubstring(alreadyDeleted))
	})

	It("deployDriftDetectionManagerInManagementCluster creates a single drift-detection-manager "+
		"when called concurrently for the same cluster", func() {

		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeSveltos
		lbls := controllers.GetDriftDetectionManagerLabels(clusterNamespace, clusterName, clusterType)

		// Every ClusterSummary of a cluster deploys the drift-detection-manager from its own worker.
		const callers = 10
		start := make(chan struct{})
		errs := make(chan error, callers)
		var wg sync.WaitGroup
		for range callers {
			wg.Add(1)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				<-start
				errs <- controllers.DeployDriftDetectionManagerInManagementCluster(context.TODO(), testEnv.Config,
					clusterNamespace, clusterName, "", clusterType, nil, nil,
					textlogger.NewLogger(textlogger.NewConfig()))
			}()
		}
		close(start)
		wg.Wait()
		close(errs)

		for err := range errs {
			Expect(err).To(BeNil())
		}
		Expect(listDriftDetectionManagers(lbls)).To(HaveLen(1))

		Expect(controllers.RemoveDriftDetectionManagerFromManagementCluster(context.TODO(), clusterNamespace, clusterName,
			clusterType, textlogger.NewLogger(textlogger.NewConfig()))).To(Succeed())
	})

	It("deployDriftDetectionManagerInManagementCluster passes --watch-namespaces through when configured", func() {
		clusterNamespace := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeSveltos
		watchNamespace1 := randomString()
		watchNamespace2 := randomString()
		watchNamespaces := []string{watchNamespace1, watchNamespace2}

		Expect(controllers.DeployDriftDetectionManagerInManagementCluster(context.TODO(), testEnv.Config,
			clusterNamespace, clusterName, "", clusterType, nil, watchNamespaces,
			textlogger.NewLogger(textlogger.NewConfig()))).To(Succeed())

		expectedLabels := controllers.GetDriftDetectionManagerLabels(clusterNamespace, clusterName, clusterType)
		listOptions := []client.ListOption{
			client.InNamespace(controllers.GetDriftDetectionNamespaceInMgmtCluster(sveltosNamespace)),
		}

		Eventually(func() bool {
			deployments := &appsv1.DeploymentList{}
			err := testEnv.List(context.TODO(), deployments, listOptions...)
			if err != nil {
				return false
			}

			for i := range deployments.Items {
				d := &deployments.Items[i]
				if !verifyLabels(d.Labels, expectedLabels) {
					continue
				}
				expectedArg := fmt.Sprintf("--watch-namespaces=%s,%s", watchNamespace1, watchNamespace2)
				for _, arg := range d.Spec.Template.Spec.Containers[0].Args {
					if arg == expectedArg {
						return true
					}
				}
			}
			return false
		}, timeout, pollingInterval).Should(BeTrue())

		Expect(controllers.RemoveDriftDetectionManagerFromManagementCluster(context.TODO(), clusterNamespace, clusterName,
			clusterType, textlogger.NewLogger(textlogger.NewConfig()))).To(Succeed())
	})

	It("deployDriftDetectionManagerInCluster succeeds for a push-mode cluster with the watch-namespaces annotation set", func() {
		cluster := prepareCluster()
		clusterSummaryName := randomString()

		cluster.Annotations = map[string]string{
			controllers.AgentWatchNamespacesAnnotation: fmt.Sprintf("%s,%s", randomString(), randomString()),
		}
		Expect(testEnv.Update(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())

		// Succeeding at all is the assertion: the annotation is now relayed to
		// deployDriftDetectionManagerInManagedCluster for push mode too (isPullMode=false,
		// startInMgmtCluster=false here), same as classifier already does for sveltos-agent.
		// drift-detection-manager itself is the one that decides not to apply it in plain push
		// mode (see prepareDriftDetectionManagerYAML/resolveScopedNamespaces in that repo), so a
		// push-mode deploy with the annotation set must still succeed, not fail or behave
		// differently.
		Expect(controllers.DeployDriftDetectionManagerInCluster(context.TODO(), testEnv.Client, cluster.Namespace,
			cluster.Name, clusterSummaryName, string(libsveltosv1beta1.FeatureHelm), libsveltosv1beta1.ClusterTypeCapi,
			false, false, textlogger.NewLogger(textlogger.NewConfig()))).To(Succeed())
	})

	It("deployDriftDetectionManagerInManagedCluster passes --watch-namespaces through when configured", func() {
		// This is the deploy path used by drift-detection-manager.projectsveltos.io/pull-mode as
		// well as plain push mode: deployDriftDetectionManagerInCluster now relays the
		// agent.projectsveltos.io/watch-namespaces annotation to it unconditionally (see the
		// preceding push-mode test), same as classifier already does for sveltos-agent.
		// drift-detection-manager itself decides, at runtime, whether it's actually running in
		// pull mode and should honor the flag.
		cluster := prepareCluster()
		clusterSummaryName := randomString()
		watchNamespace1 := randomString()
		watchNamespace2 := randomString()

		Expect(controllers.DeployDriftDetectionManagerInManagedCluster(context.TODO(), cluster.Namespace,
			cluster.Name, clusterSummaryName, string(libsveltosv1beta1.FeatureHelm), "do-not-send-updates",
			libsveltosv1beta1.ClusterTypeCapi, nil, []string{watchNamespace1, watchNamespace2},
			textlogger.NewLogger(textlogger.NewConfig()))).To(Succeed())

		// The managed-cluster drift-detection-manager YAML's own hardcoded namespace is
		// rewritten to getSveltosNamespace() (see updateResourceNamespace in
		// deployDriftDetectionManagerResources), and its Deployment name is fixed (see
		// pkg/drift-detection/drift-detection-manager.go), regardless of the cluster's own
		// namespace/name.
		expectedArg := fmt.Sprintf("--watch-namespaces=%s,%s", watchNamespace1, watchNamespace2)
		Eventually(func() bool {
			depl := &appsv1.Deployment{}
			if err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: sveltosNamespace, Name: "drift-detection-manager"}, depl); err != nil {
				return false
			}

			for _, arg := range depl.Spec.Template.Spec.Containers[0].Args {
				if arg == expectedArg {
					return true
				}
			}
			return false
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("getGlobalDriftDetectionManagerPatches reads old post render patches from ConfigMap", func() {
		cmYAML := fmt.Sprintf(`apiVersion: v1
data:
  deployment-patch: |-
            image-patch: |-
              - op: replace
                path: /spec/template/spec/containers/0/image
                value: registry.ciroos.ai/samay/third-party-images/projectsveltos/drift-detection-manager:f2d27fef1-251024102029-amd64
              - op: add
                path: /spec/template/spec/imagePullSecrets
                value:
                  - name: regcred
              - op: replace
                path: /spec/template/spec/containers/0/resources/requests/cpu
                value: 500m
              - op: replace
                path: /spec/template/spec/containers/0/resources/requests/memory
                value: 512Mi
kind: ConfigMap
metadata:
  name: drift-detection-config-old
  namespace: %s`, sveltosNamespace)

		cm, err := deployer.GetUnstructured([]byte(cmYAML), logger)
		Expect(err).To(BeNil())

		initObjects := []client.Object{}
		for i := range cm {
			initObjects = append(initObjects, cm[i])
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()

		controllers.SetDriftdetectionConfigMap("drift-detection-config-old")
		patches, err := controllers.GetGlobalDriftDetectionManagerPatches(context.TODO(), c, logger)
		Expect(err).To(BeNil())
		Expect(len(patches)).To(Equal(1))
		controllers.SetDriftdetectionConfigMap("")
	})

	It("getDriftDetectionManagerPatches reads post render patches from ConfigMap", func() {
		cmYAML := fmt.Sprintf(`apiVersion: v1
data:
  deployment-patch: |-
      patch: |-
        - op: replace
          path: /spec/template/spec/containers/0/image
          value: registry.ciroos.ai/samay/third-party-images/projectsveltos/drift-detection-manager:f2d27fef1-251024102029-amd64
        - op: add
          path: /spec/template/spec/imagePullSecrets
          value:
            - name: regcred
        - op: replace
          path: /spec/template/spec/containers/0/resources/requests/cpu
          value: 500m
        - op: replace
          path: /spec/template/spec/containers/0/resources/requests/memory
          value: 512Mi
      target:
        kind: Deployment
        name: drift-detection-manager
        namespace: projectsveltos
  clusterrole-patch: |-
      patch: |-
        - op: remove
          path: /rules
      target:
        kind: ClusterRole
        name: drift-detection-manager-role
kind: ConfigMap
metadata:
  name: drift-detection-config
  namespace: %s`, sveltosNamespace)

		cm, err := deployer.GetUnstructured([]byte(cmYAML), logger)
		Expect(err).To(BeNil())

		initObjects := []client.Object{}
		for i := range cm {
			initObjects = append(initObjects, cm[i])
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()

		controllers.SetDriftdetectionConfigMap("drift-detection-config")
		patches, err := controllers.GetGlobalDriftDetectionManagerPatches(context.TODO(), c, logger)
		Expect(err).To(BeNil())
		Expect(len(patches)).To(Equal(2))
		controllers.SetDriftdetectionConfigMap("")

		found := false
		for i := range patches {
			if patches[i].Target.Kind == "ClusterRole" {
				found = true
			}
		}
		Expect(found).To(BeTrue())

		found = false
		for i := range patches {
			if patches[i].Target.Kind == testKindDeployment {
				found = true
			}
		}
		Expect(found).To(BeTrue())
	})

	It("getGlobalDriftDetectionManagerPatches supports mixing legacy and structured patches in the same ConfigMap", func() {
		cmYAML := fmt.Sprintf(`apiVersion: v1
data:
  legacy-patch: |-
    apiVersion: apps/v1
    kind: Deployment
    metadata:
      name: drift-detection-manager
  structured-patch: |-
    patch: |-
      - op: add
        path: /spec/template/spec/imagePullSecrets
        value:
        - name: registry-pull-secret
kind: ConfigMap
metadata:
  name: drift-detection-config-mixed
  namespace: %s`, sveltosNamespace)

		cm, err := deployer.GetUnstructured([]byte(cmYAML), logger)
		Expect(err).To(BeNil())

		initObjects := []client.Object{}
		for i := range cm {
			initObjects = append(initObjects, cm[i])
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()

		controllers.SetDriftdetectionConfigMap("drift-detection-config-mixed")
		patches, err := controllers.GetGlobalDriftDetectionManagerPatches(context.TODO(), c, logger)
		Expect(err).To(BeNil())
		Expect(len(patches)).To(Equal(2))
		controllers.SetDriftdetectionConfigMap("")

		// Both entries default to targeting Deployment/apps since neither ConfigMap key
		// specifies a target.
		for i := range patches {
			Expect(patches[i].Target).ToNot(BeNil())
			Expect(patches[i].Target.Kind).To(Equal(testKindDeployment))
		}

		// The structured entry must remain structured: its Patch field is the JSON6902
		// document as-is, not re-wrapped in another "patch:" key.
		foundStructured := false
		for i := range patches {
			if strings.Contains(patches[i].Patch, "op: add") {
				foundStructured = true
				Expect(patches[i].Patch).ToNot(ContainSubstring("patch: |-"))
			}
		}
		Expect(foundStructured).To(BeTrue())

		// The legacy entry must still be carried verbatim as the raw patch content.
		foundLegacy := false
		for i := range patches {
			if strings.Contains(patches[i].Patch, "kind: Deployment") {
				foundLegacy = true
			}
		}
		Expect(foundLegacy).To(BeTrue())
	})
})

const driftDetectionManagerTestYAML = `apiVersion: apps/v1
kind: Deployment
spec:
  template:
    spec:
      containers:
      - args:
        - --cluster-namespace=
        - --cluster-name=
        - --cluster-type=
        - --watch-namespaces=
        command:
        - /manager`

var _ = Describe("keyedLock", func() {
	It("makes a second caller of the same key wait until the first one unlocks", func() {
		l := controllers.NewKeyedLock()
		key := randomString()

		unlock, err := l.Lock(context.TODO(), key)
		Expect(err).To(BeNil())

		acquired := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			unlockSecond, err := l.Lock(context.TODO(), key)
			Expect(err).To(BeNil())
			close(acquired)
			unlockSecond()
		}()

		Consistently(acquired, time.Second, 100*time.Millisecond).ShouldNot(BeClosed())
		unlock()
		Eventually(acquired, timeout, pollingInterval).Should(BeClosed())
	})

	It("does not make callers of different keys wait for each other", func() {
		l := controllers.NewKeyedLock()

		unlock, err := l.Lock(context.TODO(), randomString())
		Expect(err).To(BeNil())
		defer unlock()

		ctx, cancel := context.WithTimeout(context.TODO(), timeout)
		defer cancel()
		unlockOther, err := l.Lock(ctx, randomString())
		Expect(err).To(BeNil())
		unlockOther()
	})

	It("stops waiting when the context is done", func() {
		l := controllers.NewKeyedLock()
		key := randomString()

		unlock, err := l.Lock(context.TODO(), key)
		Expect(err).To(BeNil())
		defer unlock()

		ctx, cancel := context.WithTimeout(context.TODO(), 200*time.Millisecond)
		defer cancel()
		_, err = l.Lock(ctx, key)
		Expect(err).To(MatchError(context.DeadlineExceeded))
	})
})

var _ = Describe("prepareDriftDetectionManagerYAML", func() {
	It("leaves the watch-namespaces flag empty when watchNamespaces is nil", func() {
		clusterType := libsveltosv1beta1.ClusterTypeCapi
		result := controllers.PrepareDriftDetectionManagerYAML(driftDetectionManagerTestYAML,
			randomString(), randomString(), "do-not-send-updates", clusterType, nil)
		Expect(result).To(ContainSubstring("--watch-namespaces=\n"))
	})

	It("sets the watch-namespaces flag when watchNamespaces is non-empty", func() {
		clusterType := libsveltosv1beta1.ClusterTypeCapi
		watchNamespace1 := randomString()
		watchNamespace2 := randomString()
		result := controllers.PrepareDriftDetectionManagerYAML(driftDetectionManagerTestYAML,
			randomString(), randomString(), "do-not-send-updates", clusterType,
			[]string{watchNamespace1, watchNamespace2})
		Expect(result).To(ContainSubstring(
			fmt.Sprintf("--watch-namespaces=%s,%s", watchNamespace1, watchNamespace2)))
	})
})

var _ = Describe("getAgentWatchNamespaces", func() {
	It("returns nil when the Cluster has no watch-namespaces annotation", func() {
		namespace := randomString()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		sveltosCluster := &libsveltosv1beta1.SveltosCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: namespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), sveltosCluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, sveltosCluster)).To(Succeed())

		watchNamespaces, err := controllers.GetAgentWatchNamespaces(context.TODO(), testEnv.Client,
			sveltosCluster.Namespace, sveltosCluster.Name, libsveltosv1beta1.ClusterTypeSveltos,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(watchNamespaces).To(BeNil())
	})

	It("parses the comma-separated annotation, trimming whitespace", func() {
		namespace := randomString()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		sveltosCluster := &libsveltosv1beta1.SveltosCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: namespace,
				Annotations: map[string]string{
					controllers.AgentWatchNamespacesAnnotation: "ns-a, ns-b ,ns-c",
				},
			},
		}
		Expect(testEnv.Create(context.TODO(), sveltosCluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, sveltosCluster)).To(Succeed())

		watchNamespaces, err := controllers.GetAgentWatchNamespaces(context.TODO(), testEnv.Client,
			sveltosCluster.Namespace, sveltosCluster.Name, libsveltosv1beta1.ClusterTypeSveltos,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(watchNamespaces).To(Equal([]string{"ns-a", "ns-b", "ns-c"}))
	})

	It("returns nil, not an error, when the Cluster instance does not exist", func() {
		watchNamespaces, err := controllers.GetAgentWatchNamespaces(context.TODO(), testEnv.Client,
			randomString(), randomString(), libsveltosv1beta1.ClusterTypeSveltos,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(watchNamespaces).To(BeNil())
	})
})

func prepareCluster() *clusterv1.Cluster {
	namespace := randomString()
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: namespace,
		},
	}
	Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
	Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

	cluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      randomString(),
		},
	}

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      randomString(),
			Labels: map[string]string{
				clusterv1.ClusterNameLabel:         cluster.Name,
				clusterv1.MachineControlPlaneLabel: testOkValue,
			},
		},
	}

	Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
	Expect(testEnv.Create(context.TODO(), machine)).To(Succeed())
	Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())
	Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())
	Expect(waitForObject(context.TODO(), testEnv.Client, machine)).To(Succeed())

	initialized := true
	cluster.Status.Initialization.ControlPlaneInitialized = &initialized
	Expect(testEnv.Status().Update(context.TODO(), cluster)).To(Succeed())

	machine.Status = clusterv1.MachineStatus{
		Phase: string(clusterv1.MachinePhaseRunning),
	}
	Expect(testEnv.Status().Update(context.TODO(), machine)).To(Succeed())

	// Create a secret with cluster kubeconfig

	By("Create the secret with cluster kubeconfig")
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: cluster.Namespace,
			Name:      cluster.Name + kubeconfigPostfix,
		},
		Data: map[string][]byte{
			testValueKey: testEnv.Kubeconfig,
		},
	}
	Expect(testEnv.Create(context.TODO(), secret)).To(Succeed())
	Expect(waitForObject(context.TODO(), testEnv.Client, secret)).To(Succeed())

	By("Create the ConfigMap with drift-detection version")
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: sveltosNamespace,
			Name:      "drift-detection-version",
		},
		Data: map[string]string{
			testVersionKey: version,
		},
	}
	err := testEnv.Create(context.TODO(), cm)
	if err != nil {
		Expect(apierrors.IsAlreadyExists(err)).To(BeTrue())
	}
	Expect(waitForObject(context.TODO(), testEnv.Client, cm)).To(Succeed())

	Expect(addTypeInformationToObject(scheme, cluster)).To(Succeed())

	return cluster
}

// verifyLabels verifies that all labels in expectedLabels are also present
// in currentLabels with same value
func verifyLabels(currentLabels, expectedLabels map[string]string) bool {
	if currentLabels == nil {
		return false
	}

	for k := range expectedLabels {
		v, ok := currentLabels[k]
		if !ok {
			return false
		}
		if v != expectedLabels[k] {
			return false
		}
	}

	return true
}

// createDriftDetectionManager creates a drift-detection-manager Deployment with the labels lbls, and
// the selector of the real manifest so that deploying the manifest onto it succeeds.
func createDriftDetectionManager(lbls map[string]string, name string, finalizers ...string) {
	selector := map[string]string{"control-plane": name}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  controllers.GetDriftDetectionNamespaceInMgmtCluster(sveltosNamespace),
			Name:       name,
			Labels:     lbls,
			Finalizers: finalizers,
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: selector},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: selector},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "manager", Image: testDriftDetectionManagerName}}},
			},
		},
	}
	Expect(testEnv.Create(context.TODO(), deployment)).To(Succeed())
}

// listDriftDetectionManagers returns the names of the drift-detection-manager Deployments with the labels
// lbls that are not being deleted, read from the API server rather than the cache.
func listDriftDetectionManagers(lbls map[string]string) []string {
	deployments := &appsv1.DeploymentList{}
	Expect(testEnv.GetAPIReader().List(context.TODO(), deployments,
		client.InNamespace(controllers.GetDriftDetectionNamespaceInMgmtCluster(sveltosNamespace)),
		client.MatchingLabels(lbls),
	)).To(Succeed())

	var names []string
	for i := range deployments.Items {
		if deployments.Items[i].DeletionTimestamp == nil {
			names = append(names, deployments.Items[i].Name)
		}
	}
	return names
}
