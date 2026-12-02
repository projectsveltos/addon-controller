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
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/projectsveltos/addon-controller/controllers"
)

var _ = Describe("newConfinedKustomizeFileSystem", func() {
	var (
		root       string
		outside    string
		secretFile string
	)

	BeforeEach(func() {
		var err error
		root, err = os.MkdirTemp("", "confined-root")
		Expect(err).To(BeNil())
		// Canonicalize, exactly as deployKustomizeRef does on tmpDir, so paths this test
		// builds from root agree with the confined filesystem's own notion of root (an
		// ancestor of a system temp dir can itself be a symlink, e.g. /var on macOS).
		root, err = filepath.EvalSymlinks(root)
		Expect(err).To(BeNil())

		outside, err = os.MkdirTemp("", "confined-outside")
		Expect(err).To(BeNil())

		secretFile = filepath.Join(outside, "secret.txt")
		Expect(os.WriteFile(secretFile, []byte("top-secret"), 0600)).To(Succeed())
	})

	AfterEach(func() {
		os.RemoveAll(root)
		os.RemoveAll(outside)
	})

	It("reads a file within root", func() {
		inRoot := filepath.Join(root, "overlay", "foo.txt")
		Expect(os.MkdirAll(filepath.Dir(inRoot), 0755)).To(Succeed())
		Expect(os.WriteFile(inRoot, []byte("fine"), 0600)).To(Succeed())

		fs, err := controllers.NewConfinedKustomizeFileSystem(root)
		Expect(err).To(BeNil())

		content, err := fs.ReadFile(inRoot)
		Expect(err).To(BeNil())
		Expect(string(content)).To(Equal("fine"))
	})

	It("refuses to read an absolute path outside root", func() {
		fs, err := controllers.NewConfinedKustomizeFileSystem(root)
		Expect(err).To(BeNil())

		_, err = fs.ReadFile(secretFile)
		Expect(err).ToNot(BeNil())
	})

	It("refuses to read a relative path that climbs out of root via ..", func() {
		fs, err := controllers.NewConfinedKustomizeFileSystem(root)
		Expect(err).To(BeNil())

		rel, err := filepath.Rel(root, secretFile)
		Expect(err).To(BeNil())

		_, err = fs.ReadFile(rel)
		Expect(err).ToNot(BeNil())
	})

	It("refuses CleanedAbs on a directory outside root", func() {
		// This is what kustomize itself calls to resolve a kustomization root, including a
		// "resources: /outside" or "resources: ../../outside" reference.
		fs, err := controllers.NewConfinedKustomizeFileSystem(root)
		Expect(err).To(BeNil())

		_, _, err = fs.CleanedAbs(outside)
		Expect(err).ToNot(BeNil())
	})

	It("still resolves CleanedAbs on root itself", func() {
		fs, err := controllers.NewConfinedKustomizeFileSystem(root)
		Expect(err).To(BeNil())

		dir, file, err := fs.CleanedAbs(root)
		Expect(err).To(BeNil())
		Expect(file).To(Equal(""))
		Expect(string(dir)).ToNot(BeEmpty())
	})
})

var _ = Describe("rejectSymlinksUnder", func() {
	var root string

	BeforeEach(func() {
		var err error
		root, err = os.MkdirTemp("", "symlink-root")
		Expect(err).To(BeNil())
	})

	AfterEach(func() {
		os.RemoveAll(root)
	})

	It("passes when the content has no symlink", func() {
		Expect(os.WriteFile(filepath.Join(root, "file.txt"), []byte("ok"), 0600)).To(Succeed())
		Expect(controllers.RejectSymlinksUnder(root)).To(Succeed())
	})

	It("fails when the content contains a symlink", func() {
		target := filepath.Join(root, "target.txt")
		Expect(os.WriteFile(target, []byte("ok"), 0600)).To(Succeed())

		link := filepath.Join(root, "link.txt")
		Expect(os.Symlink(target, link)).To(Succeed())

		Expect(controllers.RejectSymlinksUnder(root)).ToNot(Succeed())
	})
})

var _ = Describe("buildKustomization with a confined filesystem", func() {
	var (
		root    string
		outside string
	)

	BeforeEach(func() {
		var err error
		root, err = os.MkdirTemp("", "kustomize-root")
		Expect(err).To(BeNil())
		// See the equivalent comment in the newConfinedKustomizeFileSystem tests above.
		root, err = filepath.EvalSymlinks(root)
		Expect(err).To(BeNil())

		outside, err = os.MkdirTemp("", "kustomize-outside")
		Expect(err).To(BeNil())

		// A file that would be exfiltrated if kustomize could read outside of root, mirroring
		// a real cluster's /var/run/secrets/kubernetes.io/serviceaccount/token.
		Expect(os.WriteFile(filepath.Join(outside, "token"), []byte("super-secret-token"), 0600)).To(Succeed())
	})

	AfterEach(func() {
		os.RemoveAll(root)
		os.RemoveAll(outside)
	})

	It("refuses to build a kustomization whose secretGenerator reads an absolute path outside root", func() {
		kustomization := `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
secretGenerator:
- name: stolen
  files:
  - token=` + filepath.Join(outside, "token") + `
generatorOptions:
  disableNameSuffixHash: true
`
		Expect(os.WriteFile(filepath.Join(root, "kustomization.yaml"), []byte(kustomization), 0600)).To(Succeed())

		fs, err := controllers.NewConfinedKustomizeFileSystem(root)
		Expect(err).To(BeNil())

		_, err = controllers.BuildKustomization(fs, root)
		Expect(err).ToNot(BeNil())
	})

	It("still builds a kustomization referencing a sibling directory within root", func() {
		baseDir := filepath.Join(root, "base")
		Expect(os.MkdirAll(baseDir, 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(baseDir, "kustomization.yaml"), []byte(`apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
- configmap.yaml
`), 0600)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(baseDir, "configmap.yaml"), []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: from-base
data:
  key: value
`), 0600)).To(Succeed())

		overlayDir := filepath.Join(root, "overlay")
		Expect(os.MkdirAll(overlayDir, 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(overlayDir, "kustomization.yaml"), []byte(`apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
- ../base
`), 0600)).To(Succeed())

		fs, err := controllers.NewConfinedKustomizeFileSystem(root)
		Expect(err).To(BeNil())

		resMap, err := controllers.BuildKustomization(fs, overlayDir)
		Expect(err).To(BeNil())
		Expect(resMap.Size()).To(Equal(1))
	})
})
