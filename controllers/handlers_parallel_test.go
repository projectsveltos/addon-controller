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
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2/textlogger"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clustercache"
	"github.com/projectsveltos/libsveltos/lib/deployer"
)

type concurrencyTrackingRT struct {
	base        http.RoundTripper
	inFlight    atomic.Int64
	maxInFlight atomic.Int64
	delay       time.Duration
}

func (c *concurrencyTrackingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/configmaps/") {
		cur := c.inFlight.Add(1)
		for {
			prev := c.maxInFlight.Load()
			if cur <= prev || c.maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(c.delay)
		defer c.inFlight.Add(-1)
	}
	return c.base.RoundTrip(req)
}

const testPolicyKeyAll = "all"

var _ = Describe("Parallel policy wave deployment", func() {
	It("splits same-GVK runs with CRDs isolated and splits duplicate namespaced objects into sub-waves", func() {
		mk := func(apiVersion, kind, ns, name string) *unstructured.Unstructured {
			u := &unstructured.Unstructured{}
			u.SetAPIVersion(apiVersion)
			u.SetKind(kind)
			u.SetNamespace(ns)
			u.SetName(name)
			return u
		}

		crdAPI := apiextensionsv1.SchemeGroupVersion.String()
		policies := []*unstructured.Unstructured{
			mk(crdAPI, "CustomResourceDefinition", "", "crd-1"),
			mk(crdAPI, "CustomResourceDefinition", "", "crd-2"),
			mk(testV1APIVersion, "Namespace", "", "ns-1"),
			mk(testV1APIVersion, testKindConfigMap, "ns-1", "cm-1"),
			mk(testV1APIVersion, testKindConfigMap, "ns-1", "cm-2"),
			mk(testV1APIVersion, "Service", "ns-1", "svc-1"),
		}

		runs := controllers.SplitSameGVKRuns(policies)
		Expect(runs).To(HaveLen(5))
		Expect(runs[0]).To(HaveLen(1))
		Expect(runs[1]).To(HaveLen(1))
		Expect(runs[2]).To(HaveLen(1))
		Expect(runs[3]).To(HaveLen(2))
		Expect(runs[4]).To(HaveLen(1))

		sameGVK := []*unstructured.Unstructured{
			mk(testV1APIVersion, testKindConfigMap, "ns-1", "cm-a"),
			mk(testV1APIVersion, testKindConfigMap, "ns-2", "cm-a"),
			mk(testV1APIVersion, testKindConfigMap, "ns-1", "cm-a"),
			mk(testV1APIVersion, testKindConfigMap, "ns-1", "cm-b"),
		}
		waves := controllers.SplitUniquePolicyWaves(sameGVK)
		Expect(waves).To(HaveLen(2))
		Expect(waves[0]).To(HaveLen(2))
		Expect(waves[1]).To(HaveLen(2))
	})

	It("applies same-kind ConfigMaps concurrently after a leading Namespace wave", func() {
		ctx := context.TODO()
		logger := textlogger.NewLogger(textlogger.NewConfig())

		clusterNS := randomString()
		clusterName := randomString()
		targetNS := "par-" + randomString()

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: clusterNS}}
		Expect(testEnv.Create(ctx, ns)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, ns)).To(Succeed())

		cp := &configv1beta1.ClusterProfile{ObjectMeta: metav1.ObjectMeta{Name: "cp-" + randomString()}}
		Expect(testEnv.Create(ctx, cp)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, cp)).To(Succeed())

		cs := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: clusterNS,
				Name:      "cs-" + randomString(),
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: configv1beta1.GroupVersion.String(),
						Kind:       configv1beta1.ClusterProfileKind,
						Name:       cp.Name,
						UID:        cp.UID,
					},
				},
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: clusterNS,
				ClusterName:      clusterName,
				ClusterType:      libsveltosv1beta1.ClusterTypeSveltos,
			},
		}

		tracker := &concurrencyTrackingRT{delay: 25 * time.Millisecond}
		wrappedCfg := rest.CopyConfig(testEnv.Config)
		wrappedCfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
			tracker.base = rt
			return tracker
		}

		cacheMgr := clustercache.GetManager()
		cacheMgr.StoreRestConfig(clusterNS, clusterName, libsveltosv1beta1.ClusterTypeSveltos, wrappedCfg)
		defer cacheMgr.RemoveCluster(clusterNS, clusterName, libsveltosv1beta1.ClusterTypeSveltos)

		const cmCount = 12
		var sb strings.Builder
		fmt.Fprintf(&sb, "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n", targetNS)
		for i := range cmCount {
			fmt.Fprintf(&sb, "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-%02d\n  namespace: %s\ndata:\n  idx: \"%d\"\n",
				i, targetNS, i)
		}

		refObj := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: clusterNS,
				Name:      "src-" + randomString(),
			},
		}

		dCtx := controllers.NewDeploymentContext(cs, nil, nil)
		reports, err := controllers.DeployContent(ctx, false, wrappedCfg, testEnv.Client,
			refObj, map[string]string{testPolicyKeyAll: sb.String()}, 100, false, false, dCtx, logger)
		Expect(err).To(BeNil())
		Expect(reports).To(HaveLen(cmCount + 1))
		Expect(tracker.maxInFlight.Load()).To(BeNumerically(">", 1))

		for i := range cmCount {
			cm := &corev1.ConfigMap{}
			Expect(testEnv.GetAPIReader().Get(ctx, types.NamespacedName{
				Namespace: targetNS, Name: fmt.Sprintf("cm-%02d", i),
			}, cm)).To(Succeed())
			Expect(cm.Data["idx"]).To(Equal(fmt.Sprintf("%d", i)))
		}
	})

	It("returns reports for applied siblings when a same-wave object conflicts", func() {
		ctx := context.TODO()
		logger := textlogger.NewLogger(textlogger.NewConfig())

		targetNS := "conf-" + randomString()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: targetNS}}
		Expect(testEnv.Create(ctx, ns)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, ns)).To(Succeed())

		// Higher-priority profile already owns cm-conflict.
		ownerCP := &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{Name: "owner-" + randomString()},
			Spec:       configv1beta1.Spec{Tier: 10},
		}
		Expect(testEnv.Create(ctx, ownerCP)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, ownerCP)).To(Succeed())

		existing := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: targetNS,
				Name:      "cm-conflict",
				Annotations: map[string]string{
					deployer.OwnerName:  ownerCP.Name,
					deployer.OwnerKind:  configv1beta1.ClusterProfileKind,
					deployer.OwnerTier:  "10",
					deployer.PolicyHash: "existing",
				},
			},
			Data: map[string]string{"k": "v"},
		}
		Expect(testEnv.Create(ctx, existing)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, existing)).To(Succeed())

		// Lower-priority profile tries to deploy [cm-conflict, cm-ok-1, cm-ok-2] in one wave.
		challengerCP := &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{Name: "challenger-" + randomString()},
			Spec:       configv1beta1.Spec{Tier: 100},
		}
		Expect(testEnv.Create(ctx, challengerCP)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, challengerCP)).To(Succeed())

		cs := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: targetNS,
				Name:      "cs-" + randomString(),
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: configv1beta1.GroupVersion.String(),
						Kind:       configv1beta1.ClusterProfileKind,
						Name:       challengerCP.Name,
						UID:        challengerCP.UID,
					},
				},
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: targetNS,
				ClusterName:      "cluster-" + randomString(),
				ClusterType:      libsveltosv1beta1.ClusterTypeSveltos,
			},
		}

		cacheMgr := clustercache.GetManager()
		cacheMgr.StoreRestConfig(targetNS, cs.Spec.ClusterName, libsveltosv1beta1.ClusterTypeSveltos, testEnv.Config)
		defer cacheMgr.RemoveCluster(targetNS, cs.Spec.ClusterName, libsveltosv1beta1.ClusterTypeSveltos)

		yamlDocs := fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: cm-conflict
  namespace: %s
data:
  k: new
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: cm-ok-1
  namespace: %s
data:
  k: ok
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: cm-ok-2
  namespace: %s
data:
  k: ok
`, targetNS, targetNS, targetNS)

		refObj := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: targetNS,
				Name:      "src-" + randomString(),
			},
		}

		dCtx := controllers.NewDeploymentContext(cs, nil, nil)
		reports, err := controllers.DeployContent(ctx, false, testEnv.Config, testEnv.Client,
			refObj, map[string]string{testPolicyKeyAll: yamlDocs}, 100, false, false, dCtx, logger)

		var conflictErr *deployer.ConflictError
		Expect(errors.As(err, &conflictErr)).To(BeTrue())

		// Every sibling ConfigMap created before stopLaunching tripped MUST be in reports
		// so it is recorded in DeployedGVKs/ClusterConfiguration and never orphaned.
		reportedSet := make(map[string]struct{}, len(reports))
		for i := range reports {
			reportedSet[reports[i].Resource.Name] = struct{}{}
		}
		Expect(reportedSet).NotTo(HaveKey("cm-conflict"))

		for _, name := range []string{"cm-ok-1", "cm-ok-2"} {
			cm := &corev1.ConfigMap{}
			getErr := testEnv.GetAPIReader().Get(ctx, types.NamespacedName{Namespace: targetNS, Name: name}, cm)
			if getErr == nil {
				Expect(reportedSet).To(HaveKey(name))
			} else {
				Expect(reportedSet).NotTo(HaveKey(name))
			}
		}
	})

	It("takes over multiple resources from the same lower-priority owner without 409 conflicts", func() {
		ctx := context.TODO()
		logger := textlogger.NewLogger(textlogger.NewConfig())

		targetNS := "takeover-" + randomString()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: targetNS}}
		Expect(testEnv.Create(ctx, ns)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, ns)).To(Succeed())

		clusterName := "cluster-" + randomString()
		oldCP := &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{Name: "old-" + randomString()},
			Spec:       configv1beta1.Spec{Tier: 100},
		}
		Expect(testEnv.Create(ctx, oldCP)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, oldCP)).To(Succeed())

		oldCS := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: targetNS,
				Name:      "old-cs-" + randomString(),
				Labels: map[string]string{
					clusterops.ClusterProfileLabelName: oldCP.Name,
				},
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: configv1beta1.GroupVersion.String(),
						Kind:       configv1beta1.ClusterProfileKind,
						Name:       oldCP.Name,
						UID:        oldCP.UID,
					},
				},
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: targetNS,
				ClusterName:      clusterName,
				ClusterType:      libsveltosv1beta1.ClusterTypeSveltos,
			},
		}
		Expect(testEnv.Create(ctx, oldCS)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, oldCS)).To(Succeed())

		const cmCount = 10
		var sb strings.Builder
		for i := range cmCount {
			name := fmt.Sprintf("cm-takeover-%02d", i)
			existing := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: targetNS,
					Name:      name,
					Annotations: map[string]string{
						deployer.OwnerName:  oldCP.Name,
						deployer.OwnerKind:  configv1beta1.ClusterProfileKind,
						deployer.OwnerTier:  "100",
						deployer.PolicyHash: "old-hash",
					},
				},
				Data: map[string]string{"owner": "old"},
			}
			Expect(testEnv.Create(ctx, existing)).To(Succeed())
			if i > 0 {
				sb.WriteString("---\n")
			}
			fmt.Fprintf(&sb, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\n  namespace: %s\ndata:\n  owner: new\n",
				name, targetNS)
		}

		newCP := &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{Name: "new-" + randomString()},
			Spec:       configv1beta1.Spec{Tier: 10},
		}
		Expect(testEnv.Create(ctx, newCP)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, newCP)).To(Succeed())

		newCS := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: targetNS,
				Name:      "new-cs-" + randomString(),
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: configv1beta1.GroupVersion.String(),
						Kind:       configv1beta1.ClusterProfileKind,
						Name:       newCP.Name,
						UID:        newCP.UID,
					},
				},
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: targetNS,
				ClusterName:      clusterName,
				ClusterType:      libsveltosv1beta1.ClusterTypeSveltos,
			},
		}

		cacheMgr := clustercache.GetManager()
		cacheMgr.StoreRestConfig(targetNS, clusterName, libsveltosv1beta1.ClusterTypeSveltos, testEnv.Config)
		defer cacheMgr.RemoveCluster(targetNS, clusterName, libsveltosv1beta1.ClusterTypeSveltos)

		refObj := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: targetNS, Name: "src-" + randomString()},
		}
		dCtx := controllers.NewDeploymentContext(newCS, nil, nil)
		reports, err := controllers.DeployContent(ctx, false, testEnv.Config, testEnv.Client,
			refObj, map[string]string{testPolicyKeyAll: sb.String()}, 10, false, false, dCtx, logger)
		Expect(err).To(BeNil())
		Expect(reports).To(HaveLen(cmCount))

		for i := range cmCount {
			cm := &corev1.ConfigMap{}
			Expect(testEnv.GetAPIReader().Get(ctx, types.NamespacedName{
				Namespace: targetNS, Name: fmt.Sprintf("cm-takeover-%02d", i),
			}, cm)).To(Succeed())
			Expect(cm.Data["owner"]).To(Equal("new"))
		}
	})

	It("preserves reports from earlier waves when a later wave fails Profile namespace validation", func() {
		ctx := context.TODO()
		logger := textlogger.NewLogger(textlogger.NewConfig())

		profileNS := "prof-" + randomString()
		otherNS := "other-" + randomString()
		for _, n := range []string{profileNS, otherNS} {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: n}}
			Expect(testEnv.Create(ctx, ns)).To(Succeed())
			Expect(waitForObject(ctx, testEnv.Client, ns)).To(Succeed())
		}

		prof := &configv1beta1.Profile{
			ObjectMeta: metav1.ObjectMeta{Namespace: profileNS, Name: "p-" + randomString()},
		}
		Expect(testEnv.Create(ctx, prof)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, prof)).To(Succeed())

		cs := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: profileNS,
				Name:      "cs-" + randomString(),
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: configv1beta1.GroupVersion.String(),
						Kind:       configv1beta1.ProfileKind,
						Name:       prof.Name,
						UID:        prof.UID,
					},
				},
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: profileNS,
				ClusterName:      "cluster-" + randomString(),
				ClusterType:      libsveltosv1beta1.ClusterTypeSveltos,
			},
		}

		yamlDocs := fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: valid-cm
  namespace: %s
data:
  k: v
---
apiVersion: v1
kind: Secret
metadata:
  name: invalid-secret
  namespace: %s
stringData:
  k: v
`, profileNS, otherNS)

		refObj := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: profileNS, Name: "src-" + randomString()},
		}
		dCtx := controllers.NewDeploymentContext(cs, nil, nil)
		reports, err := controllers.DeployContent(ctx, true, testEnv.Config, testEnv.Client,
			refObj, map[string]string{testPolicyKeyAll: yamlDocs}, 100, false, false, dCtx, logger)

		var nonRetriable *configv1beta1.NonRetriableError
		Expect(errors.As(err, &nonRetriable)).To(BeTrue())
		Expect(reports).To(HaveLen(1))
		Expect(reports[0].Resource.Name).To(Equal("valid-cm"))
	})

	It("installs a CRD wave before validating and applying its custom resource wave", func() {
		ctx := context.TODO()
		logger := textlogger.NewLogger(textlogger.NewConfig())

		targetNS := "crd-" + randomString()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: targetNS}}
		Expect(testEnv.Create(ctx, ns)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, ns)).To(Succeed())

		cp := &configv1beta1.ClusterProfile{ObjectMeta: metav1.ObjectMeta{Name: "cp-" + randomString()}}
		Expect(testEnv.Create(ctx, cp)).To(Succeed())
		Expect(waitForObject(ctx, testEnv.Client, cp)).To(Succeed())

		cs := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: targetNS,
				Name:      "cs-" + randomString(),
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: configv1beta1.GroupVersion.String(),
						Kind:       configv1beta1.ClusterProfileKind,
						Name:       cp.Name,
						UID:        cp.UID,
					},
				},
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: targetNS,
				ClusterName:      "cluster-" + randomString(),
				ClusterType:      libsveltosv1beta1.ClusterTypeSveltos,
			},
		}

		cacheMgr := clustercache.GetManager()
		cacheMgr.StoreRestConfig(targetNS, cs.Spec.ClusterName, libsveltosv1beta1.ClusterTypeSveltos, testEnv.Config)
		defer cacheMgr.RemoveCluster(targetNS, cs.Spec.ClusterName, libsveltosv1beta1.ClusterTypeSveltos)

		group := "par" + randomString() + ".example.com"
		yamlDocs := fmt.Sprintf(`apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: gadgets.%s
spec:
  group: %s
  scope: Namespaced
  names:
    kind: Gadget
    listKind: GadgetList
    plural: gadgets
    singular: gadget
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        x-kubernetes-preserve-unknown-fields: true
---
apiVersion: %s/v1
kind: Gadget
metadata:
  name: gadget-1
  namespace: %s
spec:
  color: blue
`, group, group, group, targetNS)

		refObj := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: targetNS,
				Name:      "src-" + randomString(),
			},
		}

		dCtx := controllers.NewDeploymentContext(cs, nil, nil)
		Eventually(func() error {
			reports, err := controllers.DeployContent(ctx, false, testEnv.Config, testEnv.Client,
				refObj, map[string]string{testPolicyKeyAll: yamlDocs}, 100, false, false, dCtx, logger)
			if err != nil {
				return err
			}
			if len(reports) != 2 {
				return fmt.Errorf("expected 2 reports, got %d", len(reports))
			}
			return nil
		}, timeout, pollingInterval).Should(Succeed())

		gadget := &unstructured.Unstructured{}
		gadget.SetGroupVersionKind(schema.GroupVersionKind{Group: group, Version: testV1APIVersion, Kind: "Gadget"})
		Expect(testEnv.GetAPIReader().Get(ctx, types.NamespacedName{Namespace: targetNS, Name: "gadget-1"}, gadget)).To(Succeed())
	})
})
