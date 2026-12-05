/*
Copyright 2022. projectsveltos.io. All rights reserved.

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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2/textlogger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clustercache"
	"github.com/projectsveltos/libsveltos/lib/deployer"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
	"github.com/projectsveltos/libsveltos/lib/pullmode"
)

const (
	serviceTemplate = `apiVersion: v1
kind: Service
metadata:
  name: service0
  namespace: %s
spec:
  selector:
    app.kubernetes.io/name: service0
  ports:
    - protocol: TCP
      port: 80
      targetPort: 9376
---
apiVersion: v1
kind: Service
metadata:
  name: service1
  namespace: %s
spec:
  selector:
    app.kubernetes.io/name: service1
  ports:
  - name: name-of-service-port
    protocol: TCP
    port: 80
    targetPort: http-web-svc
`

	serviceAccountTemplate = `apiVersion: v1
kind: ServiceAccount
metadata:
  name: service0
  namespace: %s
  labels:
    %s: %s`

	deplTemplate = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: nginx
  namespace: %s
spec:
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app: nginx
  replicas: 3
  template:
    metadata:
      labels:
        app: nginx
    spec:
      containers:
      - name: nginx
        image: nginx
        ports:
        - containerPort: 80`

	statefulSetTemplate = `apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: %s
  namespace: %s
spec:
  serviceName: %s
  replicas: 1
  selector:
    matchLabels:
      app: %s
  template:
    metadata:
      labels:
        app: %s
    spec:
      containers:
      - name: main
        image: nginx:latest`

	deplTemplateWithStatus = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: nginx
  namespace: %s
spec:
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app: nginx
  replicas: 3
  template:
    metadata:
      labels:
        app: nginx
    spec:
      containers:
      - name: nginx
        image: nginx
        ports:
        - containerPort: 80
status:
  replicas: %d
  unavailableReplicas: %d
  readyReplicas: %d
  availableReplicas: %d`
)

var _ = Describe("HandlersUtils", func() {
	const defaultTier = int32(100)

	var clusterSummary *configv1beta1.ClusterSummary
	var clusterProfile *configv1beta1.ClusterProfile
	var namespace string

	BeforeEach(func() {
		namespace = randomString()

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      upstreamClusterNamePrefix + randomString(),
				Namespace: namespace,
				Labels: map[string]string{
					randomString(): randomString(),
				},
			},
		}

		clusterProfile = &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterProfileNamePrefix + randomString(),
			},
			Spec: configv1beta1.Spec{
				ClusterSelector: libsveltosv1beta1.Selector{
					LabelSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{
							randomString(): randomString(),
						},
					},
				},
			},
		}

		clusterSummaryName := clusterops.GetClusterSummaryName(configv1beta1.ClusterProfileKind,
			clusterProfile.Name, cluster.Name, false)
		clusterSummary = &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterSummaryName,
				Namespace: cluster.Namespace,
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: cluster.Namespace,
				ClusterName:      cluster.Name,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
			},
		}

		prepareForDeployment(clusterProfile, clusterSummary, cluster)

		// Get ClusterSummary so OwnerReference is set
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name}, clusterSummary)).To(Succeed())
	})

	AfterEach(func() {
		deleteResources(namespace, clusterProfile, clusterSummary)
	})

	It("getClusterSummaryAdmin returns the admin for a given ClusterSummary", func() {
		Expect(controllers.GetClusterSummaryAdmin(clusterSummary)).To(BeEmpty())
		adminName := randomString()
		adminNamespace := randomString()
		clusterSummary.Labels[libsveltosv1beta1.ServiceAccountNameLabel] = adminName
		clusterSummary.Labels[libsveltosv1beta1.ServiceAccountNamespaceLabel] = adminNamespace
		saNamespace, saName := controllers.GetClusterSummaryAdmin(clusterSummary)
		Expect(saNamespace).To(Equal(adminNamespace))
		Expect(saName).To(Equal(adminName))
	})

	Context("getManagedClusterServiceAccountNamespace", func() {
		var adminNamespace, adminName string

		BeforeEach(func() {
			adminNamespace = randomString()
			adminName = randomString()
		})

		// createRoleRequest creates a RoleRequest for the admin, with the given status in cluster
		createRoleRequest := func(saNamespace, saName, managedClusterNamespace string,
			clusterName string, status libsveltosv1beta1.SveltosFeatureStatus) *libsveltosv1beta1.RoleRequest {

			roleRequest := &libsveltosv1beta1.RoleRequest{
				ObjectMeta: metav1.ObjectMeta{Name: randomString()},
				Spec: libsveltosv1beta1.RoleRequestSpec{
					ServiceAccountNamespace:               saNamespace,
					ServiceAccountName:                    saName,
					ManagedClusterServiceAccountNamespace: managedClusterNamespace,
				},
			}
			Expect(testEnv.Create(context.TODO(), roleRequest)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(testEnv.Delete(context.TODO(), roleRequest))).To(Succeed())
			})

			roleRequest.Status.ClusterInfo = []libsveltosv1beta1.ClusterInfo{
				{
					Cluster: corev1.ObjectReference{
						Namespace:  clusterSummary.Spec.ClusterNamespace,
						Name:       clusterName,
						Kind:       clusterv1.ClusterKind,
						APIVersion: clusterv1.GroupVersion.String(),
					},
					Status: status,
					// hash is a required field
					Hash: []byte(randomString()),
				},
			}
			Expect(testEnv.Status().Update(context.TODO(), roleRequest)).To(Succeed())

			Eventually(func() bool {
				current := &libsveltosv1beta1.RoleRequest{}
				err := testEnv.Get(context.TODO(), types.NamespacedName{Name: roleRequest.Name}, current)
				return err == nil && len(current.Status.ClusterInfo) == 1
			}, timeout, pollingInterval).Should(BeTrue())

			return roleRequest
		}

		It("returns an empty namespace when no RoleRequest is deployed for the admin in the cluster", func() {
			namespace, err := controllers.GetManagedClusterServiceAccountNamespace(context.TODO(), clusterSummary,
				adminNamespace, adminName)
			Expect(err).To(BeNil())
			Expect(namespace).To(BeEmpty())
		})

		It("returns the namespace asked by the RoleRequest deployed for the admin in the cluster", func() {
			managedClusterNamespace := randomString()
			createRoleRequest(adminNamespace, adminName, managedClusterNamespace, clusterSummary.Spec.ClusterName,
				libsveltosv1beta1.SveltosStatusProvisioned)

			Eventually(func() string {
				namespace, err := controllers.GetManagedClusterServiceAccountNamespace(context.TODO(), clusterSummary,
					adminNamespace, adminName)
				Expect(err).To(BeNil())
				return namespace
			}, timeout, pollingInterval).Should(Equal(managedClusterNamespace))
		})

		It("returns an empty namespace when the RoleRequest does not ask for one", func() {
			createRoleRequest(adminNamespace, adminName, "", clusterSummary.Spec.ClusterName,
				libsveltosv1beta1.SveltosStatusProvisioned)

			namespace, err := controllers.GetManagedClusterServiceAccountNamespace(context.TODO(), clusterSummary,
				adminNamespace, adminName)
			Expect(err).To(BeNil())
			Expect(namespace).To(BeEmpty())
		})

		It("ignores RoleRequests failing in the cluster, for another cluster or for another admin", func() {
			// Not deployed in the cluster: e.g. its namespace conflicts with the one already in use
			createRoleRequest(adminNamespace, adminName, randomString(), clusterSummary.Spec.ClusterName,
				libsveltosv1beta1.SveltosStatusFailed)
			// Deployed in another cluster
			createRoleRequest(adminNamespace, adminName, randomString(), randomString(),
				libsveltosv1beta1.SveltosStatusProvisioned)
			// Deployed in the cluster for another admin
			createRoleRequest(adminNamespace, randomString(), randomString(), clusterSummary.Spec.ClusterName,
				libsveltosv1beta1.SveltosStatusProvisioned)

			// RoleRequests are read from a cache: wait until all of them are seen before verifying none matters
			Consistently(func() string {
				namespace, err := controllers.GetManagedClusterServiceAccountNamespace(context.TODO(), clusterSummary,
					adminNamespace, adminName)
				Expect(err).To(BeNil())
				return namespace
			}, 5*time.Second, time.Second).Should(BeEmpty())
		})
	})

	It("validateClusterSummaryAdmin accepts no tenant labels or both labels set", func() {
		Expect(controllers.ValidateClusterSummaryAdmin(clusterSummary)).To(Succeed())

		clusterSummary.Labels[libsveltosv1beta1.ServiceAccountNameLabel] = randomString()
		clusterSummary.Labels[libsveltosv1beta1.ServiceAccountNamespaceLabel] = randomString()
		Expect(controllers.ValidateClusterSummaryAdmin(clusterSummary)).To(Succeed())
	})

	It("validateClusterSummaryAdmin rejects a tenant label that is empty or alone", func() {
		nameLabel := libsveltosv1beta1.ServiceAccountNameLabel
		namespaceLabel := libsveltosv1beta1.ServiceAccountNamespaceLabel

		for _, labels := range []map[string]string{
			{nameLabel: "", namespaceLabel: ""},
			{nameLabel: "", namespaceLabel: randomString()},
			{nameLabel: randomString(), namespaceLabel: ""},
			{nameLabel: ""},
			{namespaceLabel: ""},
			{nameLabel: randomString()},
			{namespaceLabel: randomString()},
		} {
			delete(clusterSummary.Labels, nameLabel)
			delete(clusterSummary.Labels, namespaceLabel)
			for k, v := range labels {
				clusterSummary.Labels[k] = v
			}
			err := controllers.ValidateClusterSummaryAdmin(clusterSummary)
			Expect(err).To(HaveOccurred(), fmt.Sprintf("labels: %v", labels))
			var nonRetriableError *configv1beta1.NonRetriableError
			Expect(errors.As(err, &nonRetriableError)).To(BeTrue(), fmt.Sprintf("labels: %v", labels))
			Expect(err.Error()).To(ContainSubstring(nameLabel))
			Expect(err.Error()).To(ContainSubstring(namespaceLabel))
		}
	})

	It("validateClusterSummaryAdmin requires the ServiceAccount of a Profile to be in the Profile namespace", func() {
		clusterSummary.Namespace = randomString()
		clusterSummary.Labels[libsveltosv1beta1.ServiceAccountNameLabel] = randomString()
		clusterSummary.Labels[libsveltosv1beta1.ServiceAccountNamespaceLabel] = randomString()

		clusterSummary.OwnerReferences = []metav1.OwnerReference{
			{
				APIVersion: configv1beta1.GroupVersion.String(), Kind: configv1beta1.ProfileKind,
				Name: randomString(), UID: types.UID(randomString()),
			},
		}
		err := controllers.ValidateClusterSummaryAdmin(clusterSummary)
		Expect(err).To(HaveOccurred())
		var nonRetriableError *configv1beta1.NonRetriableError
		Expect(errors.As(err, &nonRetriableError)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring(clusterSummary.Namespace))

		clusterSummary.Labels[libsveltosv1beta1.ServiceAccountNamespaceLabel] = clusterSummary.Namespace
		Expect(controllers.ValidateClusterSummaryAdmin(clusterSummary)).To(Succeed())
	})

	It("validateClusterSummaryAdmin accepts a ServiceAccount of any namespace for a ClusterProfile", func() {
		clusterSummary.Labels[libsveltosv1beta1.ServiceAccountNameLabel] = randomString()
		clusterSummary.Labels[libsveltosv1beta1.ServiceAccountNamespaceLabel] = randomString()
		clusterSummary.OwnerReferences = []metav1.OwnerReference{
			{
				APIVersion: configv1beta1.GroupVersion.String(), Kind: configv1beta1.ClusterProfileKind,
				Name: randomString(), UID: types.UID(randomString()),
			},
		}

		Expect(controllers.ValidateClusterSummaryAdmin(clusterSummary)).To(Succeed())
	})

	It("addClusterSummaryLabel adds label with clusterSummary name", func() {
		role := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      randomString(),
			},
		}

		deployer.AddLabel(role, clusterops.ClusterSummaryLabelName, clusterSummary.Name)
		Expect(role.Labels).ToNot(BeNil())
		Expect(len(role.Labels)).To(Equal(1))
		for k := range role.Labels {
			Expect(role.Labels[k]).To(Equal(clusterSummary.Name))
		}

		role.Labels = map[string]string{"reader": testOkValue}
		deployer.AddLabel(role, clusterops.ClusterSummaryLabelName, clusterSummary.Name)
		Expect(role.Labels).ToNot(BeNil())
		Expect(len(role.Labels)).To(Equal(2))
		found := false
		for k := range role.Labels {
			if role.Labels[k] == clusterSummary.Name {
				found = true
				break
			}
		}
		Expect(found).To(BeTrue())
	})

	It("createNamespace creates namespace", func() {
		initObjects := []client.Object{}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		isDryRun := clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun
		Expect(deployer.CreateNamespace(context.TODO(), c, isDryRun, namespace)).To(BeNil())

		currentNs := &corev1.Namespace{}
		Expect(c.Get(context.TODO(), types.NamespacedName{Name: namespace}, currentNs)).To(Succeed())
	})

	It("createNamespace does not namespace in DryRun mode", func() {
		initObjects := []client.Object{}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		isDryRun := true
		Expect(deployer.CreateNamespace(context.TODO(), c, isDryRun, namespace)).To(BeNil())

		currentNs := &corev1.Namespace{}
		err := c.Get(context.TODO(), types.NamespacedName{Name: namespace}, currentNs)
		Expect(err).ToNot(BeNil())
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("createNamespace returns no error if namespace already exists", func() {
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}
		initObjects := []client.Object{ns}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		Expect(deployer.CreateNamespace(context.TODO(), c, false, namespace)).To(BeNil())

		currentNs := &corev1.Namespace{}
		Expect(c.Get(context.TODO(), types.NamespacedName{Name: namespace}, currentNs)).To(Succeed())
	})

	It("updateResource does not reset paths in DriftExclusions", func() {
		depl := fmt.Sprintf(deplTemplate, namespace)
		u, err := k8s_utils.GetUnstructured([]byte(depl))
		Expect(err).To(BeNil())

		dr, err := k8s_utils.GetDynamicResourceInterface(testEnv.Config, u.GroupVersionKind(), u.GetNamespace())
		Expect(err).To(BeNil())

		isDryRun := clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun
		isDriftDetection := clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection
		// following will successfully create deployment
		_, err = deployer.UpdateResource(context.TODO(), dr, isDriftDetection, isDryRun, false, clusterSummary.Spec.ClusterProfileSpec.DriftExclusions,
			u, nil, textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		currentDeployment := &appsv1.Deployment{}
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: u.GetNamespace(), Name: u.GetName()},
				currentDeployment)
			return err == nil
		}, timeout, pollingInterval).Should(BeTrue())

		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeContinuousWithDriftDetection
		clusterSummary.Spec.ClusterProfileSpec.DriftExclusions = []libsveltosv1beta1.DriftExclusion{
			{
				Target: &libsveltosv1beta1.PatchSelector{
					Kind:    testKindDeployment,
					Group:   testAppsGroup,
					Version: testV1APIVersion,
				},
				Paths: []string{testSpecReplicasPath},
			},
		}

		// Update deployment.spec.replicas
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: u.GetNamespace(), Name: u.GetName()},
			currentDeployment)).To(Succeed())
		newReplicas := int32(5)
		currentDeployment.Spec.Replicas = &newReplicas
		Expect(testEnv.Update(context.TODO(), currentDeployment)).To(Succeed())

		// Wait cache to sync
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: u.GetNamespace(), Name: u.GetName()},
				currentDeployment)
			return err == nil &&
				*currentDeployment.Spec.Replicas == newReplicas
		}, timeout, pollingInterval).Should(BeTrue())

		isDryRun = clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun
		isDriftDetection = clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection
		// New deploy will not override replicas
		_, err = deployer.UpdateResource(context.TODO(), dr, isDriftDetection, isDryRun, false, clusterSummary.Spec.ClusterProfileSpec.DriftExclusions,
			u, nil, textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		Consistently(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: u.GetNamespace(), Name: u.GetName()},
				currentDeployment)
			return err == nil &&
				*currentDeployment.Spec.Replicas == newReplicas
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("updateResource and DriftExclusions with non matching targets", func() {
		key := randomString()
		value := randomString()
		serviceAccount := fmt.Sprintf(serviceAccountTemplate, namespace, key, value)
		u, err := k8s_utils.GetUnstructured([]byte(serviceAccount))
		Expect(err).To(BeNil())

		dr, err := k8s_utils.GetDynamicResourceInterface(testEnv.Config, u.GroupVersionKind(), u.GetNamespace())
		Expect(err).To(BeNil())

		isDryRun := false
		isDriftDetection := true
		_, err = deployer.UpdateResource(context.TODO(), dr, isDriftDetection, isDryRun, false, clusterSummary.Spec.ClusterProfileSpec.DriftExclusions,
			u, nil, textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		currentServiceAccount := &corev1.ServiceAccount{}
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: u.GetNamespace(), Name: u.GetName()},
				currentServiceAccount)
			return err == nil && currentServiceAccount.Labels != nil &&
				currentServiceAccount.Labels[key] == value
		}, timeout, pollingInterval).Should(BeTrue())

		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeContinuousWithDriftDetection
		clusterSummary.Spec.ClusterProfileSpec.DriftExclusions = []libsveltosv1beta1.DriftExclusion{
			{
				Target: &libsveltosv1beta1.PatchSelector{
					Kind:    testKindDeployment,
					Group:   testAppsGroup,
					Version: testV1APIVersion,
				},
				Paths: []string{testSpecReplicasPath},
			},
		}

		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: u.GetNamespace(), Name: u.GetName()},
			currentServiceAccount)).To(Succeed())
		currentServiceAccount.Labels = map[string]string{
			randomString(): randomString(),
			randomString(): randomString(),
			randomString(): randomString(),
		}
		Expect(testEnv.Update(context.TODO(), currentServiceAccount)).To(Succeed())

		// Wait cache to sync
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: u.GetNamespace(), Name: u.GetName()},
				currentServiceAccount)
			return err == nil && len(currentServiceAccount.Labels) == 3
		}, timeout, pollingInterval).Should(BeTrue())

		// New deploy will override labels
		_, err = deployer.UpdateResource(context.TODO(), dr, isDriftDetection, isDryRun, false, clusterSummary.Spec.ClusterProfileSpec.DriftExclusions,
			u, nil, textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: u.GetNamespace(), Name: u.GetName()},
				currentServiceAccount)
			return err == nil && currentServiceAccount.Labels != nil &&
				currentServiceAccount.Labels[key] == value
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("updateResource: subresources and driftExclusions", func() {
		depl := fmt.Sprintf(deplTemplate, namespace)
		u, err := k8s_utils.GetUnstructured([]byte(depl))
		Expect(err).To(BeNil())

		dr, err := k8s_utils.GetDynamicResourceInterface(testEnv.Config, u.GroupVersionKind(), u.GetNamespace())
		Expect(err).To(BeNil())

		isDryRun := clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun
		isDriftDetection := clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection
		// following will successfully create deployment
		_, err = deployer.UpdateResource(context.TODO(), dr, isDriftDetection, isDryRun, false, clusterSummary.Spec.ClusterProfileSpec.DriftExclusions,
			u, nil, textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		currentDeployment := &appsv1.Deployment{}
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: u.GetNamespace(), Name: u.GetName()},
				currentDeployment)
			return err == nil
		}, timeout, pollingInterval).Should(BeTrue())

		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeContinuousWithDriftDetection
		clusterSummary.Spec.ClusterProfileSpec.DriftExclusions = []libsveltosv1beta1.DriftExclusion{
			{
				Target: &libsveltosv1beta1.PatchSelector{
					Kind:    testKindDeployment,
					Group:   testAppsGroup,
					Version: testV1APIVersion,
				},
				Paths: []string{testSpecReplicasPath},
			},
		}

		// Update deployment.spec.replicas
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: u.GetNamespace(), Name: u.GetName()},
			currentDeployment)).To(Succeed())
		newReplicas := int32(5)
		currentDeployment.Spec.Replicas = &newReplicas
		Expect(testEnv.Update(context.TODO(), currentDeployment)).To(Succeed())

		// Wait cache to sync
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: u.GetNamespace(), Name: u.GetName()},
				currentDeployment)
			return err == nil &&
				*currentDeployment.Spec.Replicas == newReplicas
		}, timeout, pollingInterval).Should(BeTrue())

		readyReplicas := 3
		availableReplicas := 3
		unavailableReplicas := 2
		depl = fmt.Sprintf(deplTemplateWithStatus, namespace, newReplicas,
			unavailableReplicas, readyReplicas, availableReplicas)
		u, err = k8s_utils.GetUnstructured([]byte(depl))
		Expect(err).To(BeNil())

		isDryRun = clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun
		isDriftDetection = clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection
		// New deploy will not override replicas
		_, err = deployer.UpdateResource(context.TODO(), dr, isDriftDetection, isDryRun, false, clusterSummary.Spec.ClusterProfileSpec.DriftExclusions,
			u, []string{testStatusField}, textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: u.GetNamespace(), Name: u.GetName()},
				currentDeployment)
			return err == nil &&
				currentDeployment.Status.AvailableReplicas == int32(availableReplicas) &&
				currentDeployment.Status.UnavailableReplicas == int32(unavailableReplicas)
		}, timeout, pollingInterval).Should(BeTrue())

		Consistently(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: u.GetNamespace(), Name: u.GetName()},
				currentDeployment)
			return err == nil &&
				*currentDeployment.Spec.Replicas == newReplicas &&
				currentDeployment.Status.AvailableReplicas == int32(availableReplicas) &&
				currentDeployment.Status.UnavailableReplicas == int32(unavailableReplicas)
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("getSecret returns an error when type is different than ClusterProfileSecretType", func() {
		wrongSecretType := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      randomString(),
			},
			Data: map[string][]byte{
				randomString(): []byte(randomString()),
			},
		}

		Expect(testEnv.Create(context.TODO(), wrongSecretType)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, wrongSecretType)).To(Succeed())

		secretName := types.NamespacedName{Namespace: wrongSecretType.Namespace, Name: wrongSecretType.Name}
		_, err := controllers.GetSecret(context.TODO(), testEnv.Client, secretName)
		Expect(err).ToNot(BeNil())
		Expect(err.Error()).To(Equal(libsveltosv1beta1.ErrSecretTypeNotSupported.Error()))

		services := fmt.Sprintf(serviceTemplate, namespace, namespace)
		depl := fmt.Sprintf(deplTemplate, namespace)

		// Create a secret containing two services.
		secret := createSecretWithPolicy(namespace, randomString(), depl, services)
		Expect(testEnv.Create(context.TODO(), secret)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, secret)).To(Succeed())

		secretName = types.NamespacedName{Namespace: secret.Namespace, Name: secret.Name}
		_, err = controllers.GetSecret(context.TODO(), testEnv.Client, secretName)
		Expect(err).To(BeNil())
	})

	It("deployContent in DryRun mode returns policies which will be created, updated, no action", func() {
		services := fmt.Sprintf(serviceTemplate, namespace, namespace)
		depl := fmt.Sprintf(deplTemplate, namespace)

		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeDryRun

		// Create a secret containing two services.
		secret := createSecretWithPolicy(namespace, randomString(), depl, services)
		Expect(testEnv.Create(context.TODO(), secret)).To(Succeed())

		Expect(waitForObject(ctx, testEnv.Client, secret)).To(Succeed())
		Expect(addTypeInformationToObject(testEnv.Scheme(), secret)).To(Succeed())
		Expect(addTypeInformationToObject(testEnv.Scheme(), clusterSummary)).To(Succeed())

		clusterObjects, err := controllers.FetchClusterObjects(context.TODO(), testEnv.Config, testEnv.Client,
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, libsveltosv1beta1.ClusterTypeCapi,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		// Because those services do not exist in the workload cluster yet, both will be reported
		// as created (if the ClusterProfile were to be changed from DryRun, both services would be
		// created)
		resourceReports, err := controllers.DeployContent(context.TODO(), false,
			testEnv.Config, testEnv.Client, secret, map[string]string{testServiceKey: services},
			defaultTier, false, false, controllers.NewDeploymentContext(clusterSummary, clusterObjects, nil),
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		By("Validating action for all resourceReports is Create")
		validateResourceReports(resourceReports, 2, 0, 0, 0, 0)

		// Create services in the workload cluster and have their content exactly match
		// the content contained in the secret referenced by ClusterProfile.
		elements := strings.Split(services, "---")
		for i := range elements {
			var policy *unstructured.Unstructured
			policy, err = k8s_utils.GetUnstructured([]byte(elements[i]))
			Expect(err).To(BeNil())
			var policyHash string
			policyHash, err = deployer.ComputePolicyHash(policy)
			Expect(err).To(BeNil())
			deployer.AddAnnotation(policy, deployer.ReferenceKindAnnotation, secret.Kind)
			deployer.AddAnnotation(policy, deployer.ReferenceNameAnnotation, secret.Name)
			deployer.AddAnnotation(policy, deployer.ReferenceNamespaceAnnotation, secret.Namespace)
			deployer.AddAnnotation(policy, deployer.PolicyHash, policyHash)
			deployer.AddAnnotation(policy, deployer.OwnerTier, "100")
			deployer.AddAnnotation(policy, deployer.OwnerName, clusterProfile.Name)
			deployer.AddAnnotation(policy, deployer.OwnerKind, configv1beta1.ClusterProfileKind)
			Expect(testEnv.Create(context.TODO(), policy))
			Expect(waitForObject(ctx, testEnv.Client, policy)).To(Succeed())
		}

		// Because services are now existing in the workload cluster and match the content in
		// the secret referenced by ClusterProfile, both obejcts will be reported as no action
		// ( if the ClusterProfile were to be changed from DryRun, nothing would happen).
		resourceReports, err = controllers.DeployContent(context.TODO(), false,
			testEnv.Config, testEnv.Client, secret, map[string]string{testServiceKey: services},
			defaultTier, false, false, controllers.NewDeploymentContext(clusterSummary, clusterObjects, nil),
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		By("Validating action for all resourceReports is NoAction")
		validateResourceReports(resourceReports, 0, 0, 2, 0, 0)

		// Update the secret referenced by ClusterProfile by changing the content of the
		// two services by adding extra label
		newContent := ""
		for i := range elements {
			var policy *unstructured.Unstructured
			policy, err = k8s_utils.GetUnstructured([]byte(elements[i]))
			Expect(err).To(BeNil())
			Expect(addTypeInformationToObject(scheme, policy)).To(Succeed())
			labels := policy.GetLabels()
			if labels == nil {
				labels = make(map[string]string)
			}
			labels[randomString()] = randomString()
			policy.SetLabels(labels)
			var b []byte
			b, err = policy.MarshalJSON()
			Expect(err).To(BeNil())
			newContent += fmt.Sprintf("%s\n---\n", string(b))
		}

		newValue := []string{depl}
		splitValue, err := deployer.CustomSplit(newContent)
		Expect(err).To(BeNil())
		newValue = append(newValue, splitValue...)
		secret = createSecretWithPolicy(namespace, secret.Name, newValue...)
		Expect(testEnv.Update(context.TODO(), secret)).To(Succeed())

		// Because objects are now existing in the workload cluster but don't match the content
		// in the secret referenced by ClusterProfile, both services will be reported as updated
		// (if the ClusterProfile were to be changed from DryRun, both service would be updated).
		resourceReports, err = controllers.DeployContent(context.TODO(), false,
			testEnv.Config, testEnv.Client, secret, map[string]string{testServiceKey: newContent},
			defaultTier, false, false, controllers.NewDeploymentContext(clusterSummary, clusterObjects, nil),
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		By("Validating action for all resourceReports is Update")
		validateResourceReports(resourceReports, 0, 2, 0, 0, 0)

		// Pass a different secret to DeployContent, which means the services are contained in a different Secret
		// and that is the one referenced by ClusterSummary. DeployContent will report conflicts in this case.
		tmpSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: randomString(), Name: randomString()}}
		resourceReports, err = controllers.DeployContent(context.TODO(), false,
			testEnv.Config, testEnv.Client, tmpSecret, map[string]string{testServiceKey: services},
			defaultTier, false, false, controllers.NewDeploymentContext(clusterSummary, clusterObjects, nil),
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		By("Validating action for all resourceReports is Conflict")
		validateResourceReports(resourceReports, 0, 0, 0, 2, 0)
		for i := range resourceReports {
			rr := &resourceReports[i]

			Expect(rr.Message).To(ContainSubstring(fmt.Sprintf("A conflict was detected while deploying resource Service:%s/service%d."+
				" The Sveltos profile currently deploying this resource is ClusterProfile %s;\n"+
				"This resource is currently deployed because of %s %s/%s.",
				namespace, i, clusterProfile.Name, secret.Kind, secret.Namespace, secret.Name)))
		}
	})

	It("deployContent in DryRun mode reports a resource whose dry-run apply is rejected as Error", func() {
		statefulSetName := randomString()
		serviceName := randomString()

		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeDryRun

		// Create the StatefulSet directly (outside of Sveltos), so a later DryRun apply attempting to
		// change its (immutable) selector is rejected by the API server, exactly like a real StatefulSet
		// spec update Sveltos did not create would be.
		initialStatefulSet := fmt.Sprintf(statefulSetTemplate, statefulSetName, namespace, serviceName, "original", "original")
		initialPolicy, err := k8s_utils.GetUnstructured([]byte(initialStatefulSet))
		Expect(err).To(BeNil())
		Expect(testEnv.Create(context.TODO(), initialPolicy)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, initialPolicy)).To(Succeed())

		changedStatefulSet := fmt.Sprintf(statefulSetTemplate, statefulSetName, namespace, serviceName, "changed", "changed")
		secret := createSecretWithPolicy(namespace, randomString(), changedStatefulSet)

		Expect(addTypeInformationToObject(testEnv.Scheme(), secret)).To(Succeed())
		Expect(addTypeInformationToObject(testEnv.Scheme(), clusterSummary)).To(Succeed())

		clusterObjects, err := controllers.FetchClusterObjects(context.TODO(), testEnv.Config, testEnv.Client,
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, libsveltosv1beta1.ClusterTypeCapi,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		resourceReports, err := controllers.DeployContent(context.TODO(), false,
			testEnv.Config, testEnv.Client, secret, map[string]string{"statefulset": changedStatefulSet},
			defaultTier, false, false, controllers.NewDeploymentContext(clusterSummary, clusterObjects, nil),
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).ToNot(BeNil())
		Expect(err.Error()).To(ContainSubstring("field is immutable"))

		By("Validating the failing resource is still reported, with action Error")
		validateResourceReports(resourceReports, 0, 0, 0, 0, 1)
		Expect(resourceReports[0].Message).To(ContainSubstring("field is immutable"))
	})

	It("deployContentOfSecret deploys all policies contained in a ConfigMap", func() {
		services := fmt.Sprintf(serviceTemplate, namespace, namespace)
		depl := fmt.Sprintf(deplTemplate, namespace)

		secret := createSecretWithPolicy(namespace, randomString(), depl, services)

		Expect(testEnv.Create(context.TODO(), secret)).To(Succeed())

		Expect(waitForObject(ctx, testEnv.Client, secret)).To(Succeed())

		Expect(addTypeInformationToObject(testEnv.Scheme(), clusterSummary)).To(Succeed())

		clusterObjects, err := controllers.FetchClusterObjects(context.TODO(), testEnv.Config, testEnv.Client,
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, libsveltosv1beta1.ClusterTypeCapi,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		reference := &controllers.ReferencedObject{Tier: defaultTier, SkipNamespaceCreation: false}
		resourceReports, err := controllers.DeployContentOfSecret(context.TODO(), false,
			testEnv.Config, testEnv.Client, secret, reference,
			controllers.NewDeploymentContext(clusterSummary, clusterObjects, nil),
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(len(resourceReports)).To(Equal(3))
	})

	It("deployContentOfConfigMap deploys all policies contained in a ConfigMap", func() {
		ns := randomString()
		services := fmt.Sprintf(serviceTemplate, ns, namespace)
		depl := fmt.Sprintf(deplTemplate, ns)

		configMap := createConfigMapWithPolicy(namespace, randomString(), depl, services)
		Expect(testEnv.Create(context.TODO(), configMap)).To(Succeed())

		Expect(waitForObject(ctx, testEnv.Client, configMap)).To(Succeed())

		Expect(addTypeInformationToObject(testEnv.Scheme(), clusterSummary)).To(Succeed())

		clusterObjects, err := controllers.FetchClusterObjects(context.TODO(), testEnv.Config, testEnv.Client,
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, libsveltosv1beta1.ClusterTypeCapi,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		reference := &controllers.ReferencedObject{Tier: defaultTier, SkipNamespaceCreation: true}
		_, err = controllers.DeployContentOfConfigMap(context.TODO(), false,
			testEnv.Config, testEnv.Client, configMap, reference,
			controllers.NewDeploymentContext(clusterSummary, clusterObjects, nil),
			textlogger.NewLogger(textlogger.NewConfig()))
		// SkipNamespaceCreation is set to true. Since Service namespace is missing this will fail
		Expect(err).ToNot(BeNil())
		Expect(err.Error()).To(ContainSubstring(fmt.Sprintf("namespaces %q not found", ns)))

		reference.SkipNamespaceCreation = false
		resourceReports, err := controllers.DeployContentOfConfigMap(context.TODO(), false,
			testEnv.Config, testEnv.Client, configMap, reference,
			controllers.NewDeploymentContext(clusterSummary, clusterObjects, nil),
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(len(resourceReports)).To(Equal(3))
	})

	It("undeployStaleResources does not remove resources in dryRun mode", func() {
		// Set ClusterSummary to be DryRun
		currentClusterSummary := &configv1beta1.ClusterSummary{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
			currentClusterSummary)).To(Succeed())
		currentClusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeDryRun
		Expect(testEnv.Update(context.TODO(), currentClusterSummary)).To(Succeed())

		// Add list of GroupVersionKind this ClusterSummary has deployed in the CAPI Cluster
		// because of the PolicyRefs feature. This is used by UndeployStaleResources.
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
				currentClusterSummary)
			if err != nil {
				return err
			}
			currentClusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
				{
					FeatureID: libsveltosv1beta1.FeatureResources,
					Status:    libsveltosv1beta1.FeatureStatusProvisioned,
				},
			}
			currentClusterSummary.Status.DeployedGVKs = []libsveltosv1beta1.FeatureDeploymentInfo{
				{
					FeatureID: libsveltosv1beta1.FeatureResources,
					DeployedGroupVersionKind: []string{
						testClusterRoleKindV1,
					},
				},
			}
			return testEnv.Status().Update(context.TODO(), currentClusterSummary)
		})
		Expect(err).To(BeNil())

		configMapNs := randomString()
		viewClusterRoleName := randomString()
		configMap := createConfigMapWithPolicy(configMapNs, randomString(), fmt.Sprintf(viewClusterRole, viewClusterRoleName))
		Expect(configMap).ToNot(BeNil())

		// Create ClusterRole policy in the cluster, pretending it was created because of this ConfigMap and because
		// of this ClusterSummary (owner is ClusterProfile owning the ClusterSummary)
		clusterRole, err := k8s_utils.GetUnstructured([]byte(fmt.Sprintf(viewClusterRole, viewClusterRoleName)))
		Expect(err).To(BeNil())
		clusterRole.SetLabels(map[string]string{
			deployer.ReasonLabel: string(libsveltosv1beta1.FeatureResources),
		})
		clusterRole.SetAnnotations(map[string]string{
			deployer.ReferenceKindAnnotation:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			deployer.ReferenceNameAnnotation:      configMap.Name,
			deployer.ReferenceNamespaceAnnotation: configMap.Namespace,
		})
		clusterRole.SetOwnerReferences([]metav1.OwnerReference{
			{Kind: configv1beta1.ClusterProfileKind, Name: clusterProfile.Name,
				UID: clusterProfile.UID, APIVersion: testConfigAPIVersion},
		})
		Expect(testEnv.Create(context.TODO(), clusterRole)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, clusterRole)).To(Succeed())

		deployedGKVs := controllers.GetDeployedGroupVersionKinds(currentClusterSummary, libsveltosv1beta1.FeatureResources)
		Expect(deployedGKVs).ToNot(BeEmpty())

		// Because ClusterSummary is not referencing any ConfigMap/Resource and because test created a ClusterRole
		// pretending it was created by this ClusterSummary instance, UndeployStaleResources will remove no instance as
		// syncMode is dryRun and will report one instance (ClusterRole created above) would be undeployed
		undeploy, err := controllers.UndeployStaleResources(context.TODO(), false, testEnv.Config, testEnv.Client,
			libsveltosv1beta1.FeatureResources, currentClusterSummary, deployedGKVs, nil, textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(len(undeploy)).To(Equal(1))

		// Verify clusterRole is still present
		currentClusterRole := &rbacv1.ClusterRole{}
		Expect(testEnv.Get(context.TODO(), types.NamespacedName{Name: clusterRole.GetName()}, currentClusterRole)).To(BeNil())
	})

	It(`undeployStaleResources removes all policies created by ClusterSummary due to ConfigMaps not referenced anymore`, func() {
		configMapNs := randomString()
		viewClusterRoleName := randomString()
		configMap1 := createConfigMapWithPolicy(configMapNs, randomString(), fmt.Sprintf(viewClusterRole, viewClusterRoleName))
		editClusterRoleName := randomString()
		configMap2 := createConfigMapWithPolicy(configMapNs, randomString(), fmt.Sprintf(editClusterRole, editClusterRoleName))

		currentClusterSummary := &configv1beta1.ClusterSummary{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
			currentClusterSummary)).To(Succeed())
		currentClusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{
				Namespace: configMapNs, Name: configMap1.Name,
				Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			},
			{
				Namespace: configMapNs, Name: configMap2.Name,
				Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			},
		}
		Expect(testEnv.Update(context.TODO(), currentClusterSummary)).To(Succeed())

		// Wait for cache to be updated
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
				currentClusterSummary)
			return err == nil &&
				currentClusterSummary.Spec.ClusterProfileSpec.PolicyRefs != nil
		}, timeout, pollingInterval).Should(BeTrue())

		Expect(addTypeInformationToObject(testEnv.Scheme(), currentClusterSummary)).To(Succeed())

		clusterRoleName1 := viewClusterRoleName
		clusterRole1 := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterRoleName1,
				Labels: map[string]string{
					deployer.ReasonLabel: string(libsveltosv1beta1.FeatureResources),
				},
				Annotations: map[string]string{
					deployer.ReferenceKindAnnotation:      configMap1.Kind,
					deployer.ReferenceNamespaceAnnotation: configMap1.Namespace,
					deployer.ReferenceNameAnnotation:      configMap1.Name,
				},
			},
		}

		clusterRoleName2 := editClusterRoleName
		clusterRole2 := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterRoleName2,
				Namespace: defaultNamespace,
				Labels: map[string]string{
					deployer.ReasonLabel: string(libsveltosv1beta1.FeatureResources),
				},
				Annotations: map[string]string{
					deployer.ReferenceKindAnnotation:      configMap2.Kind,
					deployer.ReferenceNamespaceAnnotation: configMap2.Namespace,
					deployer.ReferenceNameAnnotation:      configMap2.Name,
				},
			},
		}

		// Add list of GroupVersionKind this ClusterSummary has deployed in the CAPI Cluster
		// because of the PolicyRefs feature. This is used by UndeployStaleResources.
		currentClusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{
				FeatureID: libsveltosv1beta1.FeatureResources,
				Status:    libsveltosv1beta1.FeatureStatusProvisioned,
			},
		}
		currentClusterSummary.Status.DeployedGVKs = []libsveltosv1beta1.FeatureDeploymentInfo{
			{
				FeatureID: libsveltosv1beta1.FeatureResources,
				DeployedGroupVersionKind: []string{
					testClusterRoleKindV1,
				},
			},
		}

		Expect(testEnv.Status().Update(context.TODO(), currentClusterSummary)).To(Succeed())
		Expect(testEnv.Create(context.TODO(), clusterRole1)).To(Succeed())
		Expect(testEnv.Create(context.TODO(), clusterRole2)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, clusterRole2)).To(Succeed())

		currentClusterProfile := &configv1beta1.ClusterProfile{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Name: clusterProfile.Name},
			currentClusterProfile)).To(Succeed())

		addOwnerReference(context.TODO(), testEnv.Client, clusterRole1, currentClusterProfile)
		addOwnerReference(context.TODO(), testEnv.Client, clusterRole2, currentClusterProfile)

		Expect(addTypeInformationToObject(testEnv.Scheme(), clusterRole1)).To(Succeed())
		Expect(addTypeInformationToObject(testEnv.Scheme(), clusterRole2)).To(Succeed())

		currentClusterRoles := map[string]libsveltosv1beta1.Resource{}
		clusterRoleResource1 := &libsveltosv1beta1.Resource{
			Name:  clusterRole1.Name,
			Kind:  clusterRole1.GroupVersionKind().Kind,
			Group: clusterRole1.GetObjectKind().GroupVersionKind().Group,
		}
		currentClusterRoles[deployer.GetPolicyInfo(clusterRoleResource1)] = *clusterRoleResource1
		clusterRoleResource2 := &libsveltosv1beta1.Resource{
			Name:  clusterRole2.Name,
			Kind:  clusterRole2.GroupVersionKind().Kind,
			Group: clusterRole2.GetObjectKind().GroupVersionKind().Group,
		}
		currentClusterRoles[deployer.GetPolicyInfo(clusterRoleResource2)] = *clusterRoleResource2

		deployedGKVs := controllers.GetDeployedGroupVersionKinds(currentClusterSummary, libsveltosv1beta1.FeatureResources)
		Expect(deployedGKVs).ToNot(BeEmpty())
		// undeployStaleResources finds all instances of policies deployed because of clusterSummary and
		// removes the stale ones.
		_, err := controllers.UndeployStaleResources(context.TODO(), false, testEnv.Config, testEnv.Client,
			libsveltosv1beta1.FeatureResources, currentClusterSummary, deployedGKVs, currentClusterRoles,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		// Consistently loop so testEnv Cache is synced
		Consistently(func() error {
			// Since ClusterSummary is referencing configMap, expect ClusterRole to not be deleted
			currentClusterRole := &rbacv1.ClusterRole{}
			return testEnv.Get(context.TODO(),
				types.NamespacedName{Name: clusterRoleName1}, currentClusterRole)
		}, timeout, pollingInterval).Should(BeNil())

		// Consistently loop so testEnv Cache is synced
		Consistently(func() error {
			// Since ClusterSummary is referencing configMap, expect Policy to not be deleted
			currentClusterRole := &rbacv1.ClusterRole{}
			return testEnv.Get(context.TODO(),
				types.NamespacedName{Name: clusterRoleName2}, currentClusterRole)
		}, timeout, pollingInterval).Should(BeNil())

		currentClusterSummary.Spec.ClusterProfileSpec.PolicyRefs = nil
		delete(currentClusterRoles, deployer.GetPolicyInfo(clusterRoleResource1))
		delete(currentClusterRoles, deployer.GetPolicyInfo(clusterRoleResource2))

		_, err = controllers.UndeployStaleResources(context.TODO(), false, testEnv.Config, testEnv.Client,
			libsveltosv1beta1.FeatureResources, currentClusterSummary, deployedGKVs, currentClusterRoles,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		// Eventual loop so testEnv Cache is synced
		Eventually(func() bool {
			// Since ClusterSummary is not referencing configMap with ClusterRole, expect ClusterRole to be deleted
			currentClusterRole := &rbacv1.ClusterRole{}
			err = testEnv.Get(context.TODO(),
				types.NamespacedName{Name: clusterRoleName1}, currentClusterRole)
			return err != nil && apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())

		// Eventual loop so testEnv Cache is synced
		Eventually(func() bool {
			// Since ClusterSummary is not referencing configMap with ClusterRole, expect ClusterRole to be deleted
			currentClusterRole := &rbacv1.ClusterRole{}
			err = testEnv.Get(context.TODO(),
				types.NamespacedName{Name: clusterRoleName2}, currentClusterRole)
			return err != nil && apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It(`undeployStaleResources scopes deletion to resources annotated for this ClusterSummary, even when isMgmtCluster is false`, func() {
		// This reproduces the scenario of a self-managed SveltosCluster: this ClusterSummary's
		// "remote" cluster is physically the same cluster other ClusterSummaries deploy Local
		// resources into. The remote-cluster cleanup pass (isMgmtCluster=false) must still only
		// ever touch resources this exact ClusterSummary created, identified via the
		// clustersummary annotation, and must leave other ClusterSummaries' resources alone.
		ownClusterRoleName := randomString()
		ownClusterRole := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{
				Name: ownClusterRoleName,
				Labels: map[string]string{
					deployer.ReasonLabel: string(libsveltosv1beta1.FeatureResources),
				},
				Annotations: map[string]string{
					deployer.ReferenceKindAnnotation:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
					deployer.ReferenceNamespaceAnnotation: randomString(),
					deployer.ReferenceNameAnnotation:      randomString(),
					controllers.ClusterSummaryAnnotation:  controllers.GetClusterSummaryAnnotationValue(clusterSummary),
				},
			},
		}

		otherClusterRoleName := randomString()
		otherClusterRole := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{
				Name: otherClusterRoleName,
				Labels: map[string]string{
					deployer.ReasonLabel: string(libsveltosv1beta1.FeatureResources),
				},
				Annotations: map[string]string{
					deployer.ReferenceKindAnnotation:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
					deployer.ReferenceNamespaceAnnotation: randomString(),
					deployer.ReferenceNameAnnotation:      randomString(),
					// Deployed (Local) by a different ClusterSummary for a different managed cluster.
					controllers.ClusterSummaryAnnotation: randomString(),
				},
			},
		}

		// Simulates a resource deployed by an older addon-controller version, before the
		// clustersummary annotation was set on every deploy. It must still be detected as
		// stale and removed by this same ClusterSummary; otherwise upgrading would leave such
		// resources undeletable forever.
		legacyClusterRoleName := randomString()
		legacyClusterRole := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{
				Name: legacyClusterRoleName,
				Labels: map[string]string{
					deployer.ReasonLabel: string(libsveltosv1beta1.FeatureResources),
				},
				Annotations: map[string]string{
					deployer.ReferenceKindAnnotation:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
					deployer.ReferenceNamespaceAnnotation: randomString(),
					deployer.ReferenceNameAnnotation:      randomString(),
				},
			},
		}

		Expect(testEnv.Create(context.TODO(), ownClusterRole)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, ownClusterRole)).To(Succeed())
		Expect(testEnv.Create(context.TODO(), otherClusterRole)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, otherClusterRole)).To(Succeed())
		Expect(testEnv.Create(context.TODO(), legacyClusterRole)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, legacyClusterRole)).To(Succeed())

		currentClusterProfile := &configv1beta1.ClusterProfile{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Name: clusterProfile.Name},
			currentClusterProfile)).To(Succeed())

		addOwnerReference(context.TODO(), testEnv.Client, ownClusterRole, currentClusterProfile)
		addOwnerReference(context.TODO(), testEnv.Client, otherClusterRole, currentClusterProfile)
		addOwnerReference(context.TODO(), testEnv.Client, legacyClusterRole, currentClusterProfile)

		currentClusterSummary := &configv1beta1.ClusterSummary{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
			currentClusterSummary)).To(Succeed())
		currentClusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{
				FeatureID: libsveltosv1beta1.FeatureResources,
				Status:    libsveltosv1beta1.FeatureStatusProvisioned,
			},
		}
		currentClusterSummary.Status.DeployedGVKs = []libsveltosv1beta1.FeatureDeploymentInfo{
			{
				FeatureID: libsveltosv1beta1.FeatureResources,
				DeployedGroupVersionKind: []string{
					testClusterRoleKindV1,
				},
			},
		}
		Expect(testEnv.Status().Update(context.TODO(), currentClusterSummary)).To(Succeed())

		deployedGKVs := controllers.GetDeployedGroupVersionKinds(currentClusterSummary, libsveltosv1beta1.FeatureResources)
		Expect(deployedGKVs).ToNot(BeEmpty())

		// None of the ClusterRoles is in currentPolicies (nil), so all are candidates for
		// deletion were it not for the clustersummary-annotation scoping.
		_, err := controllers.UndeployStaleResources(context.TODO(), false, testEnv.Config, testEnv.Client,
			libsveltosv1beta1.FeatureResources, currentClusterSummary, deployedGKVs, nil,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		// Own resource is no longer referenced: it must be removed.
		Eventually(func() bool {
			currentClusterRole := &rbacv1.ClusterRole{}
			err = testEnv.Get(context.TODO(), types.NamespacedName{Name: ownClusterRoleName}, currentClusterRole)
			return err != nil && apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())

		// Legacy (pre-annotation) resource is no longer referenced either: it must still be
		// detected as stale and removed.
		Eventually(func() bool {
			currentClusterRole := &rbacv1.ClusterRole{}
			err = testEnv.Get(context.TODO(), types.NamespacedName{Name: legacyClusterRoleName}, currentClusterRole)
			return err != nil && apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())

		// Other ClusterSummary's resource must never be touched.
		Consistently(func() error {
			currentClusterRole := &rbacv1.ClusterRole{}
			return testEnv.Get(context.TODO(), types.NamespacedName{Name: otherClusterRoleName}, currentClusterRole)
		}, timeout, pollingInterval).Should(BeNil())
	})

	It(`undeployStaleResources scopes deletion with the cluster annotation, and still honors the clustersummary one`, func() {
		newClusterRole := func(annotations map[string]string) *rbacv1.ClusterRole {
			base := map[string]string{
				deployer.ReferenceKindAnnotation:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
				deployer.ReferenceNamespaceAnnotation: randomString(),
				deployer.ReferenceNameAnnotation:      randomString(),
			}
			for k, v := range annotations {
				base[k] = v
			}
			return &rbacv1.ClusterRole{
				ObjectMeta: metav1.ObjectMeta{
					Name: randomString(),
					Labels: map[string]string{
						deployer.ReasonLabel: string(libsveltosv1beta1.FeatureResources),
					},
					Annotations: base,
				},
			}
		}

		// Deployed for this managed cluster by a version which sets the cluster annotation
		ownClusterRole := newClusterRole(map[string]string{
			controllers.ClusterAnnotation: controllers.GetClusterAnnotationValue(clusterSummary),
		})
		// Deployed (Local) by the same profile for another managed cluster, with the cluster annotation
		otherClusterRole := newClusterRole(map[string]string{
			controllers.ClusterAnnotation: randomString(),
		})
		// Deployed for this managed cluster by an older version, which only sets the clustersummary annotation
		legacyOwnClusterRole := newClusterRole(map[string]string{
			controllers.ClusterSummaryAnnotation: controllers.GetClusterSummaryAnnotationValue(clusterSummary),
		})
		// Deployed for another managed cluster by an older version
		legacyOtherClusterRole := newClusterRole(map[string]string{
			controllers.ClusterSummaryAnnotation: randomString(),
		})

		clusterRoles := []*rbacv1.ClusterRole{ownClusterRole, otherClusterRole, legacyOwnClusterRole, legacyOtherClusterRole}

		currentClusterProfile := &configv1beta1.ClusterProfile{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Name: clusterProfile.Name},
			currentClusterProfile)).To(Succeed())

		for _, clusterRole := range clusterRoles {
			Expect(testEnv.Create(context.TODO(), clusterRole)).To(Succeed())
			Expect(waitForObject(ctx, testEnv.Client, clusterRole)).To(Succeed())
			addOwnerReference(context.TODO(), testEnv.Client, clusterRole, currentClusterProfile)
		}

		currentClusterSummary := &configv1beta1.ClusterSummary{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
			currentClusterSummary)).To(Succeed())
		currentClusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{
				FeatureID: libsveltosv1beta1.FeatureResources,
				Status:    libsveltosv1beta1.FeatureStatusProvisioned,
			},
		}
		currentClusterSummary.Status.DeployedGVKs = []libsveltosv1beta1.FeatureDeploymentInfo{
			{
				FeatureID: libsveltosv1beta1.FeatureResources,
				DeployedGroupVersionKind: []string{
					testClusterRoleKindV1,
				},
			},
		}
		Expect(testEnv.Status().Update(context.TODO(), currentClusterSummary)).To(Succeed())

		deployedGKVs := controllers.GetDeployedGroupVersionKinds(currentClusterSummary, libsveltosv1beta1.FeatureResources)
		Expect(deployedGKVs).ToNot(BeEmpty())

		// Management cluster pass: none of the ClusterRoles is in currentPolicies (nil), so all are candidates
		// for deletion were it not for the annotations scoping.
		_, err := controllers.UndeployStaleResources(context.TODO(), true, testEnv.Config, testEnv.Client,
			libsveltosv1beta1.FeatureResources, currentClusterSummary, deployedGKVs, nil,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		for _, clusterRole := range []*rbacv1.ClusterRole{ownClusterRole, legacyOwnClusterRole} {
			Eventually(func() bool {
				currentClusterRole := &rbacv1.ClusterRole{}
				err = testEnv.Get(context.TODO(), types.NamespacedName{Name: clusterRole.Name}, currentClusterRole)
				return err != nil && apierrors.IsNotFound(err)
			}, timeout, pollingInterval).Should(BeTrue())
		}

		// Resources deployed for another managed cluster must never be touched.
		for _, clusterRole := range []*rbacv1.ClusterRole{otherClusterRole, legacyOtherClusterRole} {
			Consistently(func() error {
				currentClusterRole := &rbacv1.ClusterRole{}
				return testEnv.Get(context.TODO(), types.NamespacedName{Name: clusterRole.Name}, currentClusterRole)
			}, timeout, pollingInterval).Should(BeNil())
		}
	})

	It(`undeployStaleResources honors agent.projectsveltos.io/watch-namespaces, ignoring stale resources outside the configured namespaces`, func() {
		watchedNamespace := randomString()
		otherNamespace := randomString()
		for _, ns := range []string{watchedNamespace, otherNamespace} {
			Expect(testEnv.Create(context.TODO(), &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: ns},
			})).To(Succeed())
			Expect(waitForObject(ctx, testEnv.Client, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		}

		// Restrict this Cluster to watchedNamespace only.
		currentCluster := &clusterv1.Cluster{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Spec.ClusterNamespace, Name: clusterSummary.Spec.ClusterName},
			currentCluster)).To(Succeed())
		if currentCluster.Annotations == nil {
			currentCluster.Annotations = map[string]string{}
		}
		currentCluster.Annotations[controllers.AgentWatchNamespacesAnnotation] = watchedNamespace
		Expect(testEnv.Update(context.TODO(), currentCluster)).To(Succeed())

		// Neither ServiceAccount is in currentPolicies (nil), so both are candidates for
		// deletion were it not for the namespace scoping.
		watchedServiceAccount := &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: watchedNamespace,
				Name:      randomString(),
				Labels: map[string]string{
					deployer.ReasonLabel: string(libsveltosv1beta1.FeatureResources),
				},
				Annotations: map[string]string{
					deployer.ReferenceKindAnnotation:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
					deployer.ReferenceNamespaceAnnotation: randomString(),
					deployer.ReferenceNameAnnotation:      randomString(),
				},
			},
		}
		otherServiceAccount := &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: otherNamespace,
				Name:      randomString(),
				Labels: map[string]string{
					deployer.ReasonLabel: string(libsveltosv1beta1.FeatureResources),
				},
				Annotations: map[string]string{
					deployer.ReferenceKindAnnotation:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
					deployer.ReferenceNamespaceAnnotation: randomString(),
					deployer.ReferenceNameAnnotation:      randomString(),
				},
			},
		}
		Expect(testEnv.Create(context.TODO(), watchedServiceAccount)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, watchedServiceAccount)).To(Succeed())
		Expect(testEnv.Create(context.TODO(), otherServiceAccount)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, otherServiceAccount)).To(Succeed())

		currentClusterProfile := &configv1beta1.ClusterProfile{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Name: clusterProfile.Name}, currentClusterProfile)).To(Succeed())
		addOwnerReference(context.TODO(), testEnv.Client, watchedServiceAccount, currentClusterProfile)
		addOwnerReference(context.TODO(), testEnv.Client, otherServiceAccount, currentClusterProfile)

		currentClusterSummary := &configv1beta1.ClusterSummary{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
			currentClusterSummary)).To(Succeed())
		currentClusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{
				FeatureID: libsveltosv1beta1.FeatureResources,
				Status:    libsveltosv1beta1.FeatureStatusProvisioned,
			},
		}
		currentClusterSummary.Status.DeployedGVKs = []libsveltosv1beta1.FeatureDeploymentInfo{
			{
				FeatureID: libsveltosv1beta1.FeatureResources,
				DeployedGroupVersionKind: []string{
					testServiceAccountKindV1,
				},
			},
		}
		Expect(testEnv.Status().Update(context.TODO(), currentClusterSummary)).To(Succeed())

		deployedGKVs := controllers.GetDeployedGroupVersionKinds(currentClusterSummary, libsveltosv1beta1.FeatureResources)
		Expect(deployedGKVs).ToNot(BeEmpty())

		_, err := controllers.UndeployStaleResources(context.TODO(), false, testEnv.Config, testEnv.Client,
			libsveltosv1beta1.FeatureResources, currentClusterSummary, deployedGKVs, nil,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		// Stale and inside the configured namespace: found and removed.
		Eventually(func() bool {
			currentServiceAccount := &corev1.ServiceAccount{}
			err = testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: watchedNamespace, Name: watchedServiceAccount.Name},
				currentServiceAccount)
			return err != nil && apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())

		// Also stale, but outside the configured namespace: the scoped search never reaches
		// it, so it must never be touched.
		Consistently(func() error {
			currentServiceAccount := &corev1.ServiceAccount{}
			return testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: otherNamespace, Name: otherServiceAccount.Name},
				currentServiceAccount)
		}, timeout, pollingInterval).Should(BeNil())
	})

	It(`undeployStaleResources does not remove resources deployed by the other deployment type of the same ClusterSummary`, func() {
		// Further self-managed SveltosCluster scenario: this time both resources were deployed
		// by the SAME ClusterSummary, one via deploymentType Local and one via deploymentType
		// Remote. Because it is the same ClusterSummary, the clustersummary annotation alone
		// cannot tell the two apart once the remote cluster is physically the management
		// cluster. The deploymenttype annotation must protect the Local resource from the
		// Remote cleanup pass, and the Remote resource from the Local cleanup pass.
		localClusterRoleName := randomString()
		localClusterRole := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{
				Name: localClusterRoleName,
				Labels: map[string]string{
					deployer.ReasonLabel: string(libsveltosv1beta1.FeatureResources),
				},
				Annotations: map[string]string{
					deployer.ReferenceKindAnnotation:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
					deployer.ReferenceNamespaceAnnotation: randomString(),
					deployer.ReferenceNameAnnotation:      randomString(),
					controllers.ClusterSummaryAnnotation:  controllers.GetClusterSummaryAnnotationValue(clusterSummary),
					controllers.DeploymentTypeAnnotation:  string(configv1beta1.DeploymentTypeLocal),
				},
			},
		}

		remoteClusterRoleName := randomString()
		remoteClusterRole := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{
				Name: remoteClusterRoleName,
				Labels: map[string]string{
					deployer.ReasonLabel: string(libsveltosv1beta1.FeatureResources),
				},
				Annotations: map[string]string{
					deployer.ReferenceKindAnnotation:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
					deployer.ReferenceNamespaceAnnotation: randomString(),
					deployer.ReferenceNameAnnotation:      randomString(),
					controllers.ClusterSummaryAnnotation:  controllers.GetClusterSummaryAnnotationValue(clusterSummary),
					controllers.DeploymentTypeAnnotation:  string(configv1beta1.DeploymentTypeRemote),
				},
			},
		}

		Expect(testEnv.Create(context.TODO(), localClusterRole)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, localClusterRole)).To(Succeed())
		Expect(testEnv.Create(context.TODO(), remoteClusterRole)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, remoteClusterRole)).To(Succeed())

		currentClusterProfile := &configv1beta1.ClusterProfile{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Name: clusterProfile.Name},
			currentClusterProfile)).To(Succeed())

		addOwnerReference(context.TODO(), testEnv.Client, localClusterRole, currentClusterProfile)
		addOwnerReference(context.TODO(), testEnv.Client, remoteClusterRole, currentClusterProfile)

		currentClusterSummary := &configv1beta1.ClusterSummary{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
			currentClusterSummary)).To(Succeed())
		currentClusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{
				FeatureID: libsveltosv1beta1.FeatureResources,
				Status:    libsveltosv1beta1.FeatureStatusProvisioned,
			},
		}
		currentClusterSummary.Status.DeployedGVKs = []libsveltosv1beta1.FeatureDeploymentInfo{
			{
				FeatureID: libsveltosv1beta1.FeatureResources,
				DeployedGroupVersionKind: []string{
					testClusterRoleKindV1,
				},
			},
		}
		Expect(testEnv.Status().Update(context.TODO(), currentClusterSummary)).To(Succeed())

		deployedGKVs := controllers.GetDeployedGroupVersionKinds(currentClusterSummary, libsveltosv1beta1.FeatureResources)
		Expect(deployedGKVs).ToNot(BeEmpty())

		// Neither ClusterRole is in currentPolicies (nil), so both are candidates for deletion
		// were it not for the deploymenttype-annotation scoping.

		// isMgmtCluster=false simulates the Remote cleanup pass: it must remove the
		// Remote-deployed resource, but leave the Local-deployed one alone.
		_, err := controllers.UndeployStaleResources(context.TODO(), false, testEnv.Config, testEnv.Client,
			libsveltosv1beta1.FeatureResources, currentClusterSummary, deployedGKVs, nil,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		Eventually(func() bool {
			currentClusterRole := &rbacv1.ClusterRole{}
			err = testEnv.Get(context.TODO(), types.NamespacedName{Name: remoteClusterRoleName}, currentClusterRole)
			return err != nil && apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())

		Consistently(func() error {
			currentClusterRole := &rbacv1.ClusterRole{}
			return testEnv.Get(context.TODO(), types.NamespacedName{Name: localClusterRoleName}, currentClusterRole)
		}, timeout, pollingInterval).Should(BeNil())

		// isMgmtCluster=true simulates the Local cleanup pass: it must now remove the
		// Local-deployed resource.
		_, err = controllers.UndeployStaleResources(context.TODO(), true, testEnv.Config, testEnv.Client,
			libsveltosv1beta1.FeatureResources, currentClusterSummary, deployedGKVs, nil,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		Eventually(func() bool {
			currentClusterRole := &rbacv1.ClusterRole{}
			err = testEnv.Get(context.TODO(), types.NamespacedName{Name: localClusterRoleName}, currentClusterRole)
			return err != nil && apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It(`undeployStaleResources in the management cluster only removes resources annotated for this ClusterSummary`, func() {
		// The management cluster can itself be a managed cluster of another Sveltos instance. That
		// instance deployed resources owned by a (Cluster)Profile with the same name as the one this
		// ClusterSummary belongs to, but without the clustersummary annotation (for instance deployed
		// by a release that did not set it on managed cluster deploys). The management cluster pass
		// (isMgmtCluster=true) must not consider those stale: this ClusterSummary never deployed them.
		newClusterRole := func(annotations map[string]string) *rbacv1.ClusterRole {
			annotations[deployer.ReferenceKindAnnotation] = string(libsveltosv1beta1.ConfigMapReferencedResourceKind)
			annotations[deployer.ReferenceNamespaceAnnotation] = randomString()
			annotations[deployer.ReferenceNameAnnotation] = randomString()

			return &rbacv1.ClusterRole{
				ObjectMeta: metav1.ObjectMeta{
					Name: randomString(),
					Labels: map[string]string{
						deployer.ReasonLabel: string(libsveltosv1beta1.FeatureResources),
					},
					Annotations: annotations,
				},
			}
		}

		// Deployed by this ClusterSummary via deploymentType: Local
		ownClusterRole := newClusterRole(map[string]string{
			controllers.ClusterSummaryAnnotation: controllers.GetClusterSummaryAnnotationValue(clusterSummary),
			controllers.DeploymentTypeAnnotation: string(configv1beta1.DeploymentTypeLocal),
		})
		// Deployed by a different ClusterSummary
		otherClusterRole := newClusterRole(map[string]string{
			controllers.ClusterSummaryAnnotation: randomString(),
		})
		// No clustersummary annotation at all
		unannotatedClusterRole := newClusterRole(map[string]string{})

		clusterRoles := []*rbacv1.ClusterRole{ownClusterRole, otherClusterRole, unannotatedClusterRole}
		for _, clusterRole := range clusterRoles {
			Expect(testEnv.Create(context.TODO(), clusterRole)).To(Succeed())
			Expect(waitForObject(ctx, testEnv.Client, clusterRole)).To(Succeed())
		}

		currentClusterProfile := &configv1beta1.ClusterProfile{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Name: clusterProfile.Name},
			currentClusterProfile)).To(Succeed())
		for _, clusterRole := range clusterRoles {
			addOwnerReference(context.TODO(), testEnv.Client, clusterRole, currentClusterProfile)
		}

		currentClusterSummary := &configv1beta1.ClusterSummary{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
			currentClusterSummary)).To(Succeed())
		currentClusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{
				FeatureID: libsveltosv1beta1.FeatureResources,
				Status:    libsveltosv1beta1.FeatureStatusProvisioned,
			},
		}
		currentClusterSummary.Status.DeployedGVKs = []libsveltosv1beta1.FeatureDeploymentInfo{
			{
				FeatureID: libsveltosv1beta1.FeatureResources,
				DeployedGroupVersionKind: []string{
					testClusterRoleKindV1,
				},
			},
		}
		Expect(testEnv.Status().Update(context.TODO(), currentClusterSummary)).To(Succeed())

		deployedGKVs := controllers.GetDeployedGroupVersionKinds(currentClusterSummary, libsveltosv1beta1.FeatureResources)
		Expect(deployedGKVs).ToNot(BeEmpty())

		// None of the ClusterRoles is in currentPolicies (nil): all are candidates for deletion
		// were it not for the clustersummary annotation scoping.
		_, err := controllers.UndeployStaleResources(context.TODO(), true, testEnv.Config, testEnv.Client,
			libsveltosv1beta1.FeatureResources, currentClusterSummary, deployedGKVs, nil,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		// What this ClusterSummary deployed locally and is not referenced anymore is removed
		Eventually(func() bool {
			currentClusterRole := &rbacv1.ClusterRole{}
			err = testEnv.Get(context.TODO(), types.NamespacedName{Name: ownClusterRole.Name}, currentClusterRole)
			return err != nil && apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())

		// Anything not annotated for this ClusterSummary is never touched
		Consistently(func() error {
			for _, clusterRole := range []*rbacv1.ClusterRole{otherClusterRole, unannotatedClusterRole} {
				currentClusterRole := &rbacv1.ClusterRole{}
				if err := testEnv.Get(context.TODO(), types.NamespacedName{Name: clusterRole.Name},
					currentClusterRole); err != nil {

					return err
				}
			}
			return nil
		}, timeout, pollingInterval).Should(BeNil())
	})

	It(`undeployStaleResources in the management cluster does not remove resources deployed by a parent Sveltos instance`, func() {
		// The management cluster can itself be a managed cluster of a parent Sveltos instance. The parent
		// instance deployed a resource in this cluster (so deploymenttype is Remote and clustersummary is
		// the identity of this cluster as seen by the parent). The (Cluster)Profile in the parent has the
		// same name as the one this ClusterSummary belongs to, so the owner annotations match as well.
		// The management cluster pass (isMgmtCluster=true) must not consider that resource stale, even
		// though it has the reason label and is not part of currentPolicies.
		newClusterRole := func(clusterSummaryValue, deploymentType string) *rbacv1.ClusterRole {
			return &rbacv1.ClusterRole{
				ObjectMeta: metav1.ObjectMeta{
					Name: randomString(),
					Labels: map[string]string{
						deployer.ReasonLabel: string(libsveltosv1beta1.FeatureResources),
					},
					Annotations: map[string]string{
						deployer.ReferenceKindAnnotation:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
						deployer.ReferenceNamespaceAnnotation: randomString(),
						deployer.ReferenceNameAnnotation:      randomString(),
						deployer.OwnerKind:                    configv1beta1.ClusterProfileKind,
						deployer.OwnerName:                    clusterProfile.Name,
						controllers.ClusterSummaryAnnotation:  clusterSummaryValue,
						controllers.DeploymentTypeAnnotation:  deploymentType,
					},
				},
			}
		}

		// Deployed by this ClusterSummary via deploymentType: Local
		ownClusterRole := newClusterRole(controllers.GetClusterSummaryAnnotationValue(clusterSummary),
			string(configv1beta1.DeploymentTypeLocal))
		// Deployed by the parent Sveltos instance
		parentClusterRole := newClusterRole(fmt.Sprintf("capi-%s-%s", randomString(), randomString()),
			string(configv1beta1.DeploymentTypeRemote))

		clusterRoles := []*rbacv1.ClusterRole{ownClusterRole, parentClusterRole}
		for _, clusterRole := range clusterRoles {
			Expect(testEnv.Create(context.TODO(), clusterRole)).To(Succeed())
			Expect(waitForObject(ctx, testEnv.Client, clusterRole)).To(Succeed())
		}

		currentClusterSummary := &configv1beta1.ClusterSummary{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
			currentClusterSummary)).To(Succeed())
		currentClusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{
				FeatureID: libsveltosv1beta1.FeatureResources,
				Status:    libsveltosv1beta1.FeatureStatusProvisioned,
			},
		}
		currentClusterSummary.Status.DeployedGVKs = []libsveltosv1beta1.FeatureDeploymentInfo{
			{
				FeatureID: libsveltosv1beta1.FeatureResources,
				DeployedGroupVersionKind: []string{
					testClusterRoleKindV1,
				},
			},
		}
		Expect(testEnv.Status().Update(context.TODO(), currentClusterSummary)).To(Succeed())

		deployedGKVs := controllers.GetDeployedGroupVersionKinds(currentClusterSummary, libsveltosv1beta1.FeatureResources)
		Expect(deployedGKVs).ToNot(BeEmpty())

		// Neither ClusterRole is in currentPolicies (nil): both are candidates for deletion
		// were it not for the deploymenttype and clustersummary annotations scoping.
		_, err := controllers.UndeployStaleResources(context.TODO(), true, testEnv.Config, testEnv.Client,
			libsveltosv1beta1.FeatureResources, currentClusterSummary, deployedGKVs, nil,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		// What this ClusterSummary deployed locally and is not referenced anymore is removed
		Eventually(func() bool {
			currentClusterRole := &rbacv1.ClusterRole{}
			err = testEnv.Get(context.TODO(), types.NamespacedName{Name: ownClusterRole.Name}, currentClusterRole)
			return err != nil && apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())

		// What the parent Sveltos instance deployed is never touched
		Consistently(func() error {
			currentClusterRole := &rbacv1.ClusterRole{}
			return testEnv.Get(context.TODO(), types.NamespacedName{Name: parentClusterRole.Name}, currentClusterRole)
		}, timeout, pollingInterval).Should(BeNil())
	})

	It("adjustNamespace adjusts namespace for both namespaced and cluster wide resources", func() {
		logger := textlogger.NewLogger(textlogger.NewConfig())

		clusterName := randomString()

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: defaultNamespace,
				Name:      clusterName,
			},
		}
		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, cluster)).To(Succeed())

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: defaultNamespace,
				Name:      clusterName + kubeconfigPostfix,
			},
			Data: map[string][]byte{
				testValueKey: testEnv.Kubeconfig,
			},
		}
		Expect(testEnv.Create(context.TODO(), secret)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, secret)).To(Succeed())

		cacheMgr := clustercache.GetManager()
		_, err := cacheMgr.GetKubernetesRestConfig(context.TODO(), testEnv, defaultNamespace,
			clusterName, "", "", libsveltosv1beta1.ClusterTypeCapi, logger)
		Expect(err).To(BeNil())

		deployment := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: test`

		u, err := k8s_utils.GetUnstructured([]byte(deployment))
		Expect(err).To(BeNil())

		Expect(controllers.AdjustNamespace(context.TODO(), u, defaultNamespace, clusterName,
			libsveltosv1beta1.ClusterTypeCapi, false,
			textlogger.NewLogger(textlogger.NewConfig()))).To(BeNil())
		// For namespaced resources if namespace is not set, namespace gets set to default
		Expect(u.GetNamespace()).To(Equal(defaultNamespace))

		clusterIssuer := `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: view
  namespace: cert-manager`

		u, err = k8s_utils.GetUnstructured([]byte(clusterIssuer))
		Expect(err).To(BeNil())

		Expect(controllers.AdjustNamespace(context.TODO(), u, defaultNamespace, clusterName,
			libsveltosv1beta1.ClusterTypeCapi, false,
			textlogger.NewLogger(textlogger.NewConfig()))).To(BeNil())
		// For cluster wide resources if namespace is set, namespace gets reset
		Expect(u.GetNamespace()).To(Equal(""))
	})

	It("readFiles loads content of all files in a directory", func() {
		dir, err := os.MkdirTemp("", "my-temp-dir")
		Expect(err).To(BeNil())
		defer os.RemoveAll(dir)

		const permission0600 = 0600
		err = os.WriteFile(filepath.Join(dir, "file1.txt"), []byte(serviceTemplate), permission0600)
		Expect(err).To(BeNil())

		// Create a subdirectory
		const subdir = "subdir"
		err = os.MkdirAll(filepath.Join(dir, subdir), 0755)
		Expect(err).To(BeNil())

		err = os.WriteFile(filepath.Join(dir, subdir, "file2.txt"), []byte(deplTemplate), permission0600)
		Expect(err).To(BeNil())

		result, err := controllers.ReadFiles(dir)
		Expect(err).To(BeNil())

		Expect(result).ToNot(BeEmpty())

		v, ok := result["file1.txt"]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(serviceTemplate))

		v, ok = result[filepath.Join(subdir, "file2.txt")]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(deplTemplate))
	})

	It("collectContent collect contents with no error even when there are section with just comments", func() {
		content := `# This file is generated from the individual YAML files by generate-provisioner-deployment.sh. Do not
# edit this file directly but instead edit the source files and re-render.
#
# Generated from:
#       examples/contour/01-crds.yaml
#       examples/gateway/00-crds.yaml
#       examples/gateway/00-namespace.yaml
#       examples/gateway/01-admission_webhook.yaml
#       examples/gateway/02-certificate_config.yaml
#       examples/gateway-provisioner/00-common.yaml
#       examples/gateway-provisioner/01-roles.yaml
#       examples/gateway-provisioner/02-rolebindings.yaml
#       examples/gateway-provisioner/03-gateway-provisioner.yaml

---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: contour-gateway-provisioner
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: contour-gateway-provisioner
subjects:
- kind: ServiceAccount
  name: contour-gateway-provisioner
  namespace: projectcontour
`

		data := map[string]string{"policy.yaml": content}
		u, err := controllers.CollectContent(context.TODO(), clusterSummary, nil, nil,
			data, false, false, textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(len(u)).To(Equal(1))
		Expect(u[0].GetName()).To(Equal("contour-gateway-provisioner"))
	})

	It("collectContent collect contents with no error even when there are section with multiple resources", func() {
		service := `apiVersion: v1
kind: Service
metadata:
  name: sample-app
  namespace: staging
  labels:
    environment: staging
spec:
  selector:
    app: sample-app
  ports:
  - protocol: TCP
    port: 80
    targetPort: 8080`

		deployment := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: sample-app
  namespace: staging
  labels:
    environment: staging
spec:
  replicas: 1
  selector:
    matchLabels:
      environment: staging
  template:
    metadata:
      labels:
        environment: staging
    spec:
      containers:
      - name: sample-app
        image: nginx:latest
        imagePullPolicy: IfNotPresent
        ports:
        - containerPort: 8080`

		//nolint: gosec // this is a kubernetes secret in a test
		secret := `apiVersion: v1
kind: Secret
metadata:
  name: application-settings
  namespace: staging
stringData:
  app_mode: staging
  certificates: /etc/ssl/staging
  db_user: staging-user
  db_password: staging-password`

		policies := []string{service, deployment, secret}
		configMap := createConfigMapWithPolicy(randomString(), randomString(), policies...)
		u, err := controllers.CollectContent(context.TODO(), clusterSummary, nil, nil,
			configMap.Data, false, false, textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(len(u)).To(Equal(3))
	})

	It("partitionCRDsFirst moves CustomResourceDefinitions before other resources, preserving relative order", func() {
		deployment := newTestUnstructured("apps/v1", "Deployment", "sample-app")
		clusterPolicy := newTestUnstructured("nvidia.com/v1", "ClusterPolicy", "cluster-policy")
		service := newTestUnstructured("v1", "Service", "sample-app")
		crd := newTestUnstructured("apiextensions.k8s.io/v1", "CustomResourceDefinition", "clusterpolicies.nvidia.com")

		resources := []*unstructured.Unstructured{deployment, clusterPolicy, service, crd}

		result := controllers.PartitionCRDsFirst(resources)
		Expect(result).To(HaveLen(4))
		Expect(result[0]).To(Equal(crd))
		Expect(result[1]).To(Equal(deployment))
		Expect(result[2]).To(Equal(clusterPolicy))
		Expect(result[3]).To(Equal(service))
	})

	It("partitionCRDsFirst leaves order unchanged when no CustomResourceDefinition is present", func() {
		deployment := newTestUnstructured("apps/v1", "Deployment", "sample-app")
		service := newTestUnstructured("v1", "Service", "sample-app")

		resources := []*unstructured.Unstructured{deployment, service}

		result := controllers.PartitionCRDsFirst(resources)
		Expect(result).To(Equal(resources))
	})

	It("patchRessource with subresources correctly update instance", func() {
		namespace := randomString()
		serviceName := randomString()
		key := randomString()
		value := randomString()
		servicePatch := `apiVersion: v1
kind: Service
metadata:
  name: %s
  namespace: %s
  labels:
    %s: %s
spec:
  selector:
    %s: %s
status:
  loadBalancer:
    ingress:
    - ip: 1.1.1.1`

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, ns)).To(Succeed())

		service := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      serviceName,
				Namespace: namespace,
			},
			Spec: corev1.ServiceSpec{
				Type: corev1.ServiceTypeLoadBalancer,
				Selector: map[string]string{
					"app.kubernetes.io/name": "service0",
				},
				Ports: []corev1.ServicePort{
					{
						Protocol:   "TCP",
						Port:       80,
						TargetPort: intstr.FromInt(1234),
					},
				},
			},
		}

		Expect(testEnv.Create(context.TODO(), service)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, service)).To(Succeed())
		Expect(addTypeInformationToObject(testEnv.Scheme(), clusterSummary)).To(Succeed())

		configMap := createConfigMapWithPolicy(namespace, randomString(), fmt.Sprintf(servicePatch,
			serviceName, namespace, key, value, key, value))
		configMap.Annotations = map[string]string{
			"projectsveltos.io/subresources": testStatusField}

		reference := &controllers.ReferencedObject{Tier: defaultTier, SkipNamespaceCreation: false}
		_, err := controllers.DeployContentOfConfigMap(context.TODO(), false, testEnv.Config, testEnv.Client,
			configMap, reference, controllers.NewDeploymentContext(clusterSummary, nil, nil),
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		serviceOut := corev1.Service{}
		// wait for cache to sync
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: namespace, Name: serviceName},
				&serviceOut)
			return err == nil &&
				serviceOut.Status.LoadBalancer.Ingress != nil
		}, timeout, pollingInterval).Should(BeTrue())

		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: namespace, Name: serviceName}, &serviceOut)).To(Succeed())

		// verify status has been updated
		Expect(serviceOut.Status.LoadBalancer.Ingress).ToNot(BeNil())
		Expect(serviceOut.Status.LoadBalancer.Ingress[0].IP).To(Equal("1.1.1.1"))
		// verify metadata has been updated
		Expect(serviceOut.Labels).To(Not(BeNil()))
		Expect(serviceOut.Labels[key]).To(Equal(value))
		// verify spec has been updated
		Expect(serviceOut.Spec.Selector).To(Not(BeNil()))
		Expect(serviceOut.Spec.Selector[key]).To(Equal(value))
	})

	It("getTemplateResourceRefHash sorts the resources referenced in TemplateResourceRefs", func() {
		clusterSummary.Spec.ClusterProfileSpec.TemplateResourceRefs = []configv1beta1.TemplateResourceRef{}
		for i := 0; i < 50; i++ {
			name := "trs-" + randomString()
			namespace := "trs-" + randomString()

			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: namespace,
				},
			}
			Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

			key := randomString()
			value := randomString()
			var replicas int32 = 3
			depl := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: namespace,
					Labels: map[string]string{
						key: value,
					},
				},
				Spec: appsv1.DeploymentSpec{
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							key: value,
						},
					},
					Replicas: &replicas,
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{
								key: value,
							},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:            randomString(),
									Image:           randomString(),
									ImagePullPolicy: corev1.PullAlways,
								},
							},
							ServiceAccountName: randomString(),
						},
					},
				},
			}

			Expect(testEnv.Create(context.TODO(), depl)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, depl)).To(Succeed())

			templateResourceRef := configv1beta1.TemplateResourceRef{
				Resource: corev1.ObjectReference{
					APIVersion: "apps/v1",
					Kind:       testKindDeployment,
					Namespace:  namespace,
					Name:       name,
				},
				Identifier: randomString(),
			}

			clusterSummary.Spec.ClusterProfileSpec.TemplateResourceRefs = append(
				clusterSummary.Spec.ClusterProfileSpec.TemplateResourceRefs,
				templateResourceRef)
		}
		hash, err := controllers.GetTemplateResourceRefHash(context.TODO(), clusterSummary)
		Expect(err).To(BeNil())
		Expect(hash).ToNot(BeEmpty())

		for i := 0; i < 10; i++ {
			tmpHash, err := controllers.GetTemplateResourceRefHash(context.TODO(), clusterSummary)
			Expect(err).To(BeNil())
			Expect(reflect.DeepEqual(tmpHash, hash))
		}
	})

	It("WatchFields: hash is stable when a non-watched field changes", func() {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "trs-" + randomString(),
				Namespace: namespace,
			},
			Data: map[string]string{
				testWatchedKey: testValue1,
				"unwatched":    testValue2,
			},
		}
		Expect(testEnv.Create(context.TODO(), cm)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cm)).To(Succeed())

		clusterSummary.Spec.ClusterProfileSpec.TemplateResourceRefs = []configv1beta1.TemplateResourceRef{
			{
				Resource: corev1.ObjectReference{
					APIVersion: testV1APIVersion,
					Kind:       testKindConfigMap,
					Namespace:  namespace,
					Name:       cm.Name,
				},
				Identifier:  randomString(),
				WatchFields: []string{testDataWatchedField},
			},
		}

		hash1, err := controllers.GetTemplateResourceRefHash(context.TODO(), clusterSummary)
		Expect(err).ToNot(HaveOccurred())
		Expect(hash1).ToNot(BeEmpty())

		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := testEnv.Client.Get(context.TODO(),
				types.NamespacedName{Namespace: namespace, Name: cm.Name}, cm); err != nil {
				return err
			}
			cm.Data["unwatched"] = randomString()
			return testEnv.Client.Update(context.TODO(), cm)
		})).To(Succeed())

		hash2, err := controllers.GetTemplateResourceRefHash(context.TODO(), clusterSummary)
		Expect(err).ToNot(HaveOccurred())
		Expect(hash2).To(Equal(hash1))
	})

	It("WatchFields: hash changes when a watched field changes", func() {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "trs-" + randomString(),
				Namespace: namespace,
			},
			Data: map[string]string{
				testWatchedKey: testValue1,
			},
		}
		Expect(testEnv.Create(context.TODO(), cm)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cm)).To(Succeed())

		clusterSummary.Spec.ClusterProfileSpec.TemplateResourceRefs = []configv1beta1.TemplateResourceRef{
			{
				Resource: corev1.ObjectReference{
					APIVersion: testV1APIVersion,
					Kind:       testKindConfigMap,
					Namespace:  namespace,
					Name:       cm.Name,
				},
				Identifier:  randomString(),
				WatchFields: []string{testDataWatchedField},
			},
		}

		hash1, err := controllers.GetTemplateResourceRefHash(context.TODO(), clusterSummary)
		Expect(err).ToNot(HaveOccurred())
		Expect(hash1).ToNot(BeEmpty())

		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := testEnv.Client.Get(context.TODO(),
				types.NamespacedName{Namespace: namespace, Name: cm.Name}, cm); err != nil {
				return err
			}
			cm.Data[testWatchedKey] = randomString()
			return testEnv.Client.Update(context.TODO(), cm)
		})).To(Succeed())

		hash2, err := controllers.GetTemplateResourceRefHash(context.TODO(), clusterSummary)
		Expect(err).ToNot(HaveOccurred())
		Expect(hash2).ToNot(Equal(hash1))
	})

	It("WatchFields takes precedence over IgnoreStatusChanges", func() {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "trs-" + randomString(),
				Namespace: namespace,
			},
			Data: map[string]string{
				testWatchedKey: testValue1,
				"other":        testValue2,
			},
		}
		Expect(testEnv.Create(context.TODO(), cm)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cm)).To(Succeed())

		ref := corev1.ObjectReference{
			APIVersion: testV1APIVersion,
			Kind:       testKindConfigMap,
			Namespace:  namespace,
			Name:       cm.Name,
		}

		// Hash with WatchFields only considers data.watched
		clusterSummary.Spec.ClusterProfileSpec.TemplateResourceRefs = []configv1beta1.TemplateResourceRef{
			{
				Resource:            ref,
				Identifier:          randomString(),
				WatchFields:         []string{testDataWatchedField},
				IgnoreStatusChanges: true,
			},
		}
		hashWithWatchFields, err := controllers.GetTemplateResourceRefHash(context.TODO(), clusterSummary)
		Expect(err).ToNot(HaveOccurred())

		// Hash with IgnoreStatusChanges only considers the full object minus status fields
		clusterSummary.Spec.ClusterProfileSpec.TemplateResourceRefs = []configv1beta1.TemplateResourceRef{
			{
				Resource:            ref,
				Identifier:          randomString(),
				IgnoreStatusChanges: true,
			},
		}
		hashIgnoreStatus, err := controllers.GetTemplateResourceRefHash(context.TODO(), clusterSummary)
		Expect(err).ToNot(HaveOccurred())

		// WatchFields produces a different (more restrictive) hash than IgnoreStatusChanges alone
		Expect(hashWithWatchFields).ToNot(Equal(hashIgnoreStatus))
	})
})

var _ = Describe("collectReferencedObjects", func() {
	It("copies Force from PolicyRef onto the referencedObject for every supported Kind", func() {
		references := []configv1beta1.PolicyRef{
			{
				Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
				Namespace: randomString(), Name: randomString(),
				DeploymentType: configv1beta1.DeploymentTypeRemote,
				Force:          true,
			},
			{
				Kind:      string(libsveltosv1beta1.SecretReferencedResourceKind),
				Namespace: randomString(), Name: randomString(),
				DeploymentType: configv1beta1.DeploymentTypeRemote,
				Force:          false,
			},
		}

		_, remote := controllers.CollectReferencedObjects(references)
		Expect(len(remote)).To(Equal(2))
		Expect(remote[0].Force).To(BeTrue())
		Expect(remote[1].Force).To(BeFalse())
	})

	It("copies Force from a RemoteURL PolicyRef onto the referencedObject", func() {
		references := []configv1beta1.PolicyRef{
			{
				RemoteURL: &configv1beta1.RemoteURL{
					URL: "https://example.com/manifest.yaml",
				},
				DeploymentType: configv1beta1.DeploymentTypeRemote,
				Force:          true,
			},
		}

		_, remote := controllers.CollectReferencedObjects(references)
		Expect(len(remote)).To(Equal(1))
		Expect(remote[0].Force).To(BeTrue())
	})
})

var _ = Describe("prepareBundleSettersWithResourceInfo", func() {
	It("threads force onto the ConfigurationBundle options", func() {
		kind := randomString()
		namespace := randomString()
		name := randomString()
		var tier int32 = 100

		setters := controllers.PrepareBundleSettersWithResourceInfo(kind, namespace, name, tier, true, true)
		Expect(len(setters)).To(Equal(1))

		bundleOptions := &pullmode.BundleOptions{}
		setters[0](bundleOptions)

		Expect(bundleOptions.ReferencedObjectKind).To(Equal(kind))
		Expect(bundleOptions.ReferencedObjectNamespace).To(Equal(namespace))
		Expect(bundleOptions.ReferencedObjectName).To(Equal(name))
		Expect(bundleOptions.ReferencedTier).To(Equal(tier))
		Expect(bundleOptions.SkipNamespaceCreation).To(BeTrue())
		Expect(bundleOptions.Force).To(BeTrue())
	})
})

// validateResourceReports validates that number of resourceResources with certain actions
// match the expected number per action
func validateResourceReports(resourceReports []libsveltosv1beta1.ResourceReport,
	created, updated, noAction, conflict, errored int) {

	var foundCreated, foundUpdated, foundNoAction, foundConflict, foundErrored int
	for i := range resourceReports {
		rr := &resourceReports[i]
		if rr.Action == string(libsveltosv1beta1.CreateResourceAction) {
			foundCreated++
		} else if rr.Action == string(libsveltosv1beta1.UpdateResourceAction) {
			foundUpdated++
		} else if rr.Action == string(libsveltosv1beta1.NoResourceAction) {
			foundNoAction++
		} else if rr.Action == string(libsveltosv1beta1.ConflictResourceAction) {
			foundConflict++
		} else if rr.Action == string(libsveltosv1beta1.ErrorResourceAction) {
			foundErrored++
		}
	}

	Expect(foundCreated).To(Equal(created))
	Expect(foundUpdated).To(Equal(updated))
	Expect(foundNoAction).To(Equal(noAction))
	Expect(foundConflict).To(Equal(conflict))
	Expect(foundErrored).To(Equal(errored))
}

var _ = Describe("Annotations scoping stale resources to a managed cluster", func() {
	var clusterSummary *configv1beta1.ClusterSummary

	newResource := func(annotations map[string]string) *unstructured.Unstructured {
		resource := &unstructured.Unstructured{}
		resource.SetAnnotations(annotations)
		return resource
	}

	newClusterSummary := func(clusterNamespace, clusterName string) *configv1beta1.ClusterSummary {
		return &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{Namespace: clusterNamespace, Name: randomString()},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: clusterNamespace,
				ClusterName:      clusterName,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
			},
		}
	}

	BeforeEach(func() {
		clusterSummary = newClusterSummary(randomString(), randomString())
	})

	It("addStaleResourceScopingAnnotations sets the cluster annotation and not the clustersummary one", func() {
		resource := newResource(nil)
		controllers.AddStaleResourceScopingAnnotations(resource, true, clusterSummary)

		annotations := resource.GetAnnotations()
		Expect(annotations).To(HaveKeyWithValue(controllers.ClusterAnnotation,
			"capi/"+clusterSummary.Spec.ClusterNamespace+"/"+clusterSummary.Spec.ClusterName))
		Expect(annotations).To(HaveKeyWithValue(controllers.DeploymentTypeAnnotation,
			string(configv1beta1.DeploymentTypeLocal)))
		Expect(annotations).ToNot(HaveKey(controllers.ClusterSummaryAnnotation))
	})

	It("the cluster annotation is different for clusters whose namespace and name make the same legacy value", func() {
		// Namespace "a-b" with cluster "c" and namespace "a" with cluster "b-c" gave the same
		// clustersummary annotation value
		first := newClusterSummary("a-b", "c")
		second := newClusterSummary("a", "b-c")

		Expect(controllers.GetClusterSummaryAnnotationValue(first)).To(
			Equal(controllers.GetClusterSummaryAnnotationValue(second)))
		Expect(controllers.GetClusterAnnotationValue(first)).ToNot(
			Equal(controllers.GetClusterAnnotationValue(second)))
	})

	It("getClusterScopingAnnotation compares the cluster annotation when the resource has it", func() {
		resource := newResource(map[string]string{
			controllers.ClusterAnnotation: controllers.GetClusterAnnotationValue(clusterSummary),
		})

		for _, isMgmtCluster := range []bool{true, false} {
			key, value := controllers.GetClusterScopingAnnotation(resource, isMgmtCluster, clusterSummary)
			Expect(key).To(Equal(controllers.ClusterAnnotation))
			Expect(value).To(Equal(controllers.GetClusterAnnotationValue(clusterSummary)))
		}
	})

	It("getClusterScopingAnnotation prefers the cluster annotation over the clustersummary one", func() {
		resource := newResource(map[string]string{
			controllers.ClusterAnnotation:        controllers.GetClusterAnnotationValue(clusterSummary),
			controllers.ClusterSummaryAnnotation: randomString(),
		})

		key, value := controllers.GetClusterScopingAnnotation(resource, true, clusterSummary)
		Expect(key).To(Equal(controllers.ClusterAnnotation))
		Expect(value).To(Equal(controllers.GetClusterAnnotationValue(clusterSummary)))
	})

	It("getClusterScopingAnnotation falls back to the clustersummary annotation of a resource deployed by an older version", func() {
		resource := newResource(map[string]string{
			controllers.ClusterSummaryAnnotation: controllers.GetClusterSummaryAnnotationValue(clusterSummary),
		})

		for _, isMgmtCluster := range []bool{true, false} {
			key, value := controllers.GetClusterScopingAnnotation(resource, isMgmtCluster, clusterSummary)
			Expect(key).To(Equal(controllers.ClusterSummaryAnnotation))
			Expect(value).To(Equal(controllers.GetClusterSummaryAnnotationValue(clusterSummary)))
		}
	})

	It("getClusterScopingAnnotation skips a resource with no annotation in the management cluster pass only", func() {
		resource := newResource(nil)

		// Management cluster pass: a resource which does not say it was deployed for this cluster is never removed.
		// The key is the legacy one, which the resource does not have: UndeployStaleResource skips it.
		key, value := controllers.GetClusterScopingAnnotation(resource, true, clusterSummary)
		Expect(key).To(Equal(controllers.ClusterSummaryAnnotation))
		Expect(value).To(Equal(controllers.GetClusterSummaryAnnotationValue(clusterSummary)))

		// Managed cluster pass is lenient: nothing to compare, the ownership checks decide
		key, value = controllers.GetClusterScopingAnnotation(resource, false, clusterSummary)
		Expect(key).To(BeEmpty())
		Expect(value).To(BeEmpty())
	})
})
