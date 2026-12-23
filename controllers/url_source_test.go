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

package controllers

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/google/go-containerregistry/pkg/registry"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"helm.sh/helm/v4/pkg/cli"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
	orasremote "oras.land/oras-go/v2/registry/remote"
	orasauth "oras.land/oras-go/v2/registry/remote/auth"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/go-logr/logr"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/deployer"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
)

// buildTar creates an uncompressed tar archive containing the given files.
func buildTar(files map[string]string) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, content := range files {
		hdr := &tar.Header{
			Name:     name,
			Typeflag: tar.TypeReg,
			Size:     int64(len(content)),
		}
		Expect(tw.WriteHeader(hdr)).To(Succeed())
		_, err := tw.Write([]byte(content))
		Expect(err).ToNot(HaveOccurred())
	}
	Expect(tw.Close()).To(Succeed())
	return buf.Bytes()
}

// gzipBytes gzip-compresses raw, mirroring the layout produced by tools such
// as `flux push artifact`.
func gzipBytes(raw []byte) []byte {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, err := gw.Write(raw)
	Expect(err).ToNot(HaveOccurred())
	Expect(gw.Close()).To(Succeed())
	return buf.Bytes()
}

var _ = Describe("extractYAMLFromLayer", func() {
	var logger logr.Logger
	const rawURL = "oci://example.com/unit/space/slug:head"

	BeforeEach(func() {
		logger = logr.Discard()
	})

	It("returns raw bytes unchanged when the layer is not a tar archive", func() {
		raw := []byte("apiVersion: v1\nkind: ConfigMap\n")
		got, err := extractYAMLFromLayer(raw, rawURL, logger)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(Equal(raw))
	})

	It("extracts .yaml and .yml files from a tar archive", func() {
		cm := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test\n"
		dep := "apiVersion: apps/v1\nkind: Deployment\n"
		raw := buildTar(map[string]string{
			"cm.yaml":    cm,
			"deploy.yml": dep,
			"README.txt": "should be ignored",
		})

		got, err := extractYAMLFromLayer(raw, rawURL, logger)
		Expect(err).ToNot(HaveOccurred())
		s := string(got)
		Expect(s).To(ContainSubstring(cm))
		Expect(s).To(ContainSubstring(dep))
		Expect(s).NotTo(ContainSubstring("README"))
	})

	It("extracts .json files from a tar archive", func() {
		json := `{"apiVersion":"v1","kind":"ConfigMap"}`
		raw := buildTar(map[string]string{"resource.json": json})

		got, err := extractYAMLFromLayer(raw, rawURL, logger)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(got)).To(ContainSubstring(json))
	})

	It("returns empty bytes when the tar contains no YAML or JSON files", func() {
		raw := buildTar(map[string]string{
			"README.md": "no manifests here",
			"notes.txt": "nothing",
		})

		got, err := extractYAMLFromLayer(raw, rawURL, logger)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(BeEmpty())
	})

	It("returns empty bytes for an empty tar archive", func() {
		raw := buildTar(map[string]string{})

		got, err := extractYAMLFromLayer(raw, rawURL, logger)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(BeEmpty())
	})

	It("extracts .yaml files from a gzip-compressed tar archive", func() {
		svc := "apiVersion: v1\nkind: Service\nmetadata:\n  name: gzipped\n"
		raw := gzipBytes(buildTar(map[string]string{
			"svc.yaml": svc,
			"notes.md": "not a manifest",
		}))

		got, err := extractYAMLFromLayer(raw, rawURL, logger)
		Expect(err).ToNot(HaveOccurred())
		s := string(got)
		Expect(s).To(ContainSubstring(svc))
		Expect(s).NotTo(ContainSubstring("notes"))
	})

	It("returns the decompressed bytes unchanged when a gzip layer is not a tar archive", func() {
		raw := gzipBytes([]byte("apiVersion: v1\nkind: ConfigMap\n"))

		got, err := extractYAMLFromLayer(raw, rawURL, logger)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(Equal([]byte("apiVersion: v1\nkind: ConfigMap\n")))
	})

	It("returns raw bytes unchanged when the gzip header is present but the stream is invalid", func() {
		raw := append([]byte{0x1f, 0x8b}, []byte("not actually gzip")...)

		got, err := extractYAMLFromLayer(raw, rawURL, logger)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(Equal(raw))
	})

	It("skips macOS AppleDouble sidecar entries", func() {
		ns := "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: sidecar-test\n"
		raw := buildTar(map[string]string{
			"ns.yaml":   ns,
			"._ns.yaml": "\x00\x05\x16\x07\x00\x02\x00\x00AppleDouble binary junk",
		})

		got, err := extractYAMLFromLayer(raw, rawURL, logger)
		Expect(err).ToNot(HaveOccurred())
		s := string(got)
		Expect(s).To(ContainSubstring(ns))
		Expect(s).NotTo(ContainSubstring("AppleDouble"))
	})

	It("skips PAX header entries", func() {
		crb := "apiVersion: v1\nkind: ClusterRoleBinding\nmetadata:\n  name: pax-test\n"
		raw := buildTar(map[string]string{
			"crb.yaml":            crb,
			"PaxHeader/crb2.yaml": "not a real manifest",
		})

		got, err := extractYAMLFromLayer(raw, rawURL, logger)
		Expect(err).ToNot(HaveOccurred())
		s := string(got)
		Expect(s).To(ContainSubstring(crb))
		Expect(s).NotTo(ContainSubstring("not a real manifest"))
	})
})

var _ = Describe("fetchContent (http/https)", func() {
	var logger logr.Logger

	BeforeEach(func() {
		logger = logr.Discard()
	})

	// serve starts an httptest server returning body for every request, and
	// returns its URL alongside a cleanup func.
	serve := func(body []byte) (string, func()) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, err := w.Write(body)
			Expect(err).ToNot(HaveOccurred())
		}))
		return server.URL, server.Close
	}

	It("returns a raw YAML document unchanged", func() {
		raw := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: http-raw\n")
		url, cleanup := serve(raw)
		defer cleanup()

		got, err := fetchContent(context.TODO(), url, remoteFetchOptions{}, "", "", libsveltosv1beta1.ClusterTypeCapi, logger)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(Equal(raw))
	})

	It("decompresses a gzip-compressed YAML document", func() {
		raw := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: http-gzip\n")
		url, cleanup := serve(gzipBytes(raw))
		defer cleanup()

		got, err := fetchContent(context.TODO(), url, remoteFetchOptions{}, "", "", libsveltosv1beta1.ClusterTypeCapi, logger)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(Equal(raw))
	})

	It("extracts .yaml files from a gzip-compressed tar archive (tar.gz)", func() {
		dep := "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: http-targz\n"
		archive := gzipBytes(buildTar(map[string]string{
			"deploy.yaml": dep,
			"CHANGELOG":   "irrelevant changelog entry",
		}))
		url, cleanup := serve(archive)
		defer cleanup()

		got, err := fetchContent(context.TODO(), url, remoteFetchOptions{}, "", "", libsveltosv1beta1.ClusterTypeCapi, logger)
		Expect(err).ToNot(HaveOccurred())
		s := string(got)
		Expect(s).To(ContainSubstring(dep))
		Expect(s).NotTo(ContainSubstring("changelog"))
	})

	It("extracts .yaml files from an uncompressed tar archive", func() {
		svc := "apiVersion: v1\nkind: Service\nmetadata:\n  name: http-tar\n"
		archive := buildTar(map[string]string{"endpoints.yaml": svc})
		url, cleanup := serve(archive)
		defer cleanup()

		got, err := fetchContent(context.TODO(), url, remoteFetchOptions{}, "", "", libsveltosv1beta1.ClusterTypeCapi, logger)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(got)).To(ContainSubstring(svc))
	})
})

var _ = Describe("pullOCIArtifactLayers (plain HTTP)", func() {
	const (
		kustomizationFileName = "kustomization.yaml"
		kustomizationContent  = "resources:\n- configmap.yaml\n"
	)

	var logger logr.Logger

	BeforeEach(func() {
		logger = logr.Discard()
	})

	// servePlainOCIRegistry starts an in-process, plain-HTTP OCI registry
	// (github.com/google/go-containerregistry/pkg/registry) seeded with a
	// artifact tagged tag, with one layer per layerContents entry, and returns
	// the "oci://" reference to pull it back alongside a cleanup func.
	servePlainOCIRegistry := func(tag string, layerContents ...[]byte) (string, func()) {
		server := httptest.NewServer(registry.New())

		store := memory.New()
		layers := make([]ocispec.Descriptor, 0, len(layerContents))
		for _, layerContent := range layerContents {
			layerDesc := content.NewDescriptorFromBytes("application/vnd.projectsveltos.yaml", layerContent)
			Expect(store.Push(context.TODO(), layerDesc, bytes.NewReader(layerContent))).To(Succeed())
			layers = append(layers, layerDesc)
		}

		manifestDesc, err := oras.PackManifest(context.TODO(), store, oras.PackManifestVersion1_1,
			"application/vnd.projectsveltos.manifest", oras.PackManifestOptions{Layers: layers})
		Expect(err).ToNot(HaveOccurred())
		Expect(store.Tag(context.TODO(), manifestDesc, tag)).To(Succeed())

		host := strings.TrimPrefix(server.URL, "http://")
		repoRef := fmt.Sprintf("%s/unit/plainhttp:%s", host, tag)

		remoteRepo, err := orasremote.NewRepository(repoRef)
		Expect(err).ToNot(HaveOccurred())
		remoteRepo.PlainHTTP = true

		_, err = oras.Copy(context.TODO(), store, tag, remoteRepo, tag, oras.CopyOptions{})
		Expect(err).ToNot(HaveOccurred())

		return "oci://" + repoRef, server.Close
	}

	It("pulls layers when PlainHTTP is set", func() {
		layerContent := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: oci-plain-http\n")
		ociURL, cleanup := servePlainOCIRegistry("v1", layerContent)
		defer cleanup()

		got, err := fetchOCI(context.TODO(), ociURL, remoteFetchOptions{plainHTTP: true},
			"", "", libsveltosv1beta1.ClusterTypeCapi, logger)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(Equal(layerContent))
	})

	DescribeTable("keeps the manifests of different layers apart", func(layers ...string) {
		layerContents := make([][]byte, len(layers))
		for i := range layers {
			layerContents[i] = []byte(layers[i])
		}
		ociURL, cleanup := servePlainOCIRegistry("v1", layerContents...)
		defer cleanup()

		got, err := fetchOCI(context.TODO(), ociURL, remoteFetchOptions{plainHTTP: true},
			"", "", libsveltosv1beta1.ClusterTypeCapi, logger)
		Expect(err).ToNot(HaveOccurred())

		documents, err := deployer.CustomSplit(string(got))
		Expect(err).ToNot(HaveOccurred())
		names := make([]string, len(documents))
		for i := range documents {
			resource, err := k8s_utils.GetUnstructured([]byte(documents[i]))
			Expect(err).ToNot(HaveOccurred())
			names[i] = resource.GetName()
		}
		Expect(names).To(Equal([]string{"first", "second"}))
	},
		Entry("raw YAML",
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: first\n",
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: second\n"),
		Entry("raw YAML without a final newline",
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: first",
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: second"),
		Entry("raw JSON",
			`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"first"}}`,
			`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"second"}}`),
		Entry("a tar archive and raw YAML",
			string(buildTar(map[string]string{
				"first.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: first\n"})),
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: second\n"),
		Entry("raw YAML and a tar archive, around one without manifests",
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: first\n",
			string(buildTar(map[string]string{"LICENSE": "Apache"})),
			string(buildTar(map[string]string{
				"second.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: second\n"}))),
	)

	It("fetchContentToDir extracts every tar and tar.gz layer into the same directory", func() {
		ociURL, cleanup := servePlainOCIRegistry("tar-layers",
			buildTar(map[string]string{kustomizationFileName: kustomizationContent}),
			gzipBytes(buildTar(map[string]string{"configmap.yaml": "kind: ConfigMap\n"})))
		defer cleanup()

		destDir := GinkgoT().TempDir()
		Expect(fetchContentToDir(context.TODO(), ociURL, remoteFetchOptions{plainHTTP: true},
			"", "", libsveltosv1beta1.ClusterTypeCapi, destDir, logger)).To(Succeed())

		Expect(filepath.Join(destDir, kustomizationFileName)).To(BeARegularFile())
		Expect(filepath.Join(destDir, "configmap.yaml")).To(BeARegularFile())
	})

	It("fetchContentToDir tells that a layer holding a single file is not supported", func() {
		ociURL, cleanup := servePlainOCIRegistry("raw-layer",
			buildTar(map[string]string{kustomizationFileName: kustomizationContent}),
			[]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: raw\n"))
		defer cleanup()

		err := fetchContentToDir(context.TODO(), ociURL, remoteFetchOptions{plainHTTP: true},
			"", "", libsveltosv1beta1.ClusterTypeCapi, GinkgoT().TempDir(), logger)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("layer 2 of " + ociURL + " is not a tar or tar.gz archive"))
		Expect(err.Error()).To(ContainSubstring("flux push artifact"))
		Expect(err.Error()).To(ContainSubstring("oras push"))
	})

	It("fails without PlainHTTP against a plain-HTTP registry", func() {
		layerContent := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: oci-plain-http\n")
		ociURL, cleanup := servePlainOCIRegistry("v1", layerContent)
		defer cleanup()

		_, err := fetchOCI(context.TODO(), ociURL, remoteFetchOptions{},
			"", "", libsveltosv1beta1.ClusterTypeCapi, logger)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("pullOCIArtifactLayers (self-signed TLS)", func() {
	var logger logr.Logger

	BeforeEach(func() {
		logger = logr.Discard()
	})

	// serveSelfSignedOCIRegistry starts an in-process OCI registry behind a
	// self-signed TLS certificate (httptest.NewTLSServer) seeded with a
	// single-layer artifact tagged tag, and returns the "oci://" reference to
	// pull it back alongside a cleanup func. Seeding itself skips certificate
	// verification, same as a caFile-less client with InsecureSkipTLSVerify set
	// would need to, since the server's cert is not signed by a known CA.
	serveSelfSignedOCIRegistry := func(tag string, layerContent []byte) (string, func()) {
		server := httptest.NewTLSServer(registry.New())

		store := memory.New()
		layerDesc := content.NewDescriptorFromBytes("application/vnd.projectsveltos.yaml", layerContent)
		Expect(store.Push(context.TODO(), layerDesc, bytes.NewReader(layerContent))).To(Succeed())

		manifestDesc, err := oras.PackManifest(context.TODO(), store, oras.PackManifestVersion1_1,
			"application/vnd.projectsveltos.manifest", oras.PackManifestOptions{Layers: []ocispec.Descriptor{layerDesc}})
		Expect(err).ToNot(HaveOccurred())
		Expect(store.Tag(context.TODO(), manifestDesc, tag)).To(Succeed())

		host := strings.TrimPrefix(server.URL, "https://")
		repoRef := fmt.Sprintf("%s/unit/selfsigned:%s", host, tag)

		remoteRepo, err := orasremote.NewRepository(repoRef)
		Expect(err).ToNot(HaveOccurred())
		remoteRepo.Client = &orasauth.Client{
			Client: &http.Client{
				Transport: &http.Transport{
					TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test-only, seeding a self-signed test registry
				},
			},
		}

		_, err = oras.Copy(context.TODO(), store, tag, remoteRepo, tag, oras.CopyOptions{})
		Expect(err).ToNot(HaveOccurred())

		return "oci://" + repoRef, server.Close
	}

	It("pulls layers when InsecureSkipTLSVerify is set and no caFile is provided", func() {
		layerContent := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: oci-self-signed\n")
		ociURL, cleanup := serveSelfSignedOCIRegistry("v1", layerContent)
		defer cleanup()

		got, err := fetchOCI(context.TODO(), ociURL, remoteFetchOptions{insecureSkipTLSVerify: true},
			"", "", libsveltosv1beta1.ClusterTypeCapi, logger)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(Equal(layerContent))
	})

	It("fails without InsecureSkipTLSVerify against a self-signed TLS registry", func() {
		layerContent := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: oci-self-signed\n")
		ociURL, cleanup := serveSelfSignedOCIRegistry("v1", layerContent)
		defer cleanup()

		_, err := fetchOCI(context.TODO(), ociURL, remoteFetchOptions{},
			"", "", libsveltosv1beta1.ClusterTypeCapi, logger)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("remote sources behind a proxy", Serial, func() {
	// The certificate of an httptest server is valid for example.com.
	const host = "example.com"
	manifest := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: proxied\n")

	var (
		proxied    atomic.Int32
		cluster    *clusterv1.Cluster
		caPEM      []byte
		withCAFile remoteFetchOptions
		skipVerify = remoteFetchOptions{insecureSkipTLSVerify: true}
	)

	BeforeEach(func() {
		proxied.Store(0)

		mux := http.NewServeMux()
		mux.Handle("/v2/", registry.New())
		mux.HandleFunc("/manifest.yaml", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(manifest)
		})
		server := httptest.NewTLSServer(mux)
		DeferCleanup(server.Close)

		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			Expect(r.Method).To(Equal(http.MethodConnect))
			Expect(r.Host).To(Equal(host + ":443"))
			proxied.Add(1)

			upstream, err := net.Dial("tcp", server.Listener.Addr().String())
			Expect(err).ToNot(HaveOccurred())
			w.WriteHeader(http.StatusOK)
			downstream, _, err := http.NewResponseController(w).Hijack()
			Expect(err).ToNot(HaveOccurred())
			go func() {
				_, _ = io.Copy(upstream, downstream)
				upstream.Close()
			}()
			_, _ = io.Copy(downstream, upstream)
			downstream.Close()
		}))
		DeferCleanup(proxy.Close)

		// The proxy environment variables are read only once per process.
		proxyURL, err := url.Parse(proxy.URL)
		Expect(err).ToNot(HaveOccurred())
		original := http.DefaultTransport
		transport := original.(*http.Transport).Clone()
		transport.Proxy = http.ProxyURL(proxyURL)
		http.DefaultTransport = transport
		DeferCleanup(func() { http.DefaultTransport = original })

		c := getManagementClusterClient()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "proxy-" + util.RandomString(8)}}
		Expect(c.Create(context.TODO(), ns)).To(Succeed())
		cluster = &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "workload"}}
		Expect(c.Create(context.TODO(), cluster)).To(Succeed())
		// Wait for the cluster to be visible through the (cached) management cluster client
		Eventually(func() error {
			return c.Get(context.TODO(), client.ObjectKeyFromObject(cluster), &clusterv1.Cluster{})
		}, "10s", "100ms").Should(Succeed())

		caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "ca"},
			Type:       libsveltosv1beta1.ClusterProfileSecretType,
			Data:       map[string][]byte{"caFile": caPEM},
		}
		withCAFile = remoteFetchOptions{
			secretRef:    &corev1.SecretReference{Name: secret.Name},
			secretReader: fake.NewClientBuilder().WithObjects(secret).Build(),
		}

		remoteRepo, err := orasremote.NewRepository(host + "/unit/proxied:v1")
		Expect(err).ToNot(HaveOccurred())
		remoteRepo.Client = server.Client()
		pushOCIArtifact(remoteRepo, "v1", manifest)
	})

	DescribeTable("fetches the content through the proxy",
		func(rawURL string, opts *remoteFetchOptions) {
			got, err := fetchContent(context.TODO(), rawURL, *opts, cluster.Namespace, cluster.Name,
				libsveltosv1beta1.ClusterTypeCapi, logr.Discard())
			Expect(err).ToNot(HaveOccurred())
			Expect(got).To(Equal(manifest))
			Expect(proxied.Load()).To(BeNumerically(">", 0))
		},
		Entry("https URL with a caFile", "https://"+host+"/manifest.yaml", &withCAFile),
		Entry("https URL with InsecureSkipTLSVerify", "https://"+host+"/manifest.yaml", &skipVerify),
		Entry("oci URL with a caFile", "oci://"+host+"/unit/proxied:v1", &withCAFile),
		Entry("oci URL with InsecureSkipTLSVerify", "oci://"+host+"/unit/proxied:v1", &skipVerify),
	)

	It("connects to the Helm registry through the proxy", func() {
		caFile := filepath.Join(GinkgoT().TempDir(), "ca.crt")
		Expect(os.WriteFile(caFile, caPEM, 0o600)).To(Succeed())

		registryClient, err := newRegistryClientWithTLS("", "", caFile, false, cli.New())
		Expect(err).ToNot(HaveOccurred())
		_, err = registryClient.Resolve(host + "/unit/proxied:v1")
		Expect(err).ToNot(HaveOccurred())
		Expect(proxied.Load()).To(BeNumerically(">", 0))
	})

	It("closes idle connections", func() {
		Expect(newTransportWithTLS(&tls.Config{}).IdleConnTimeout).To(BeNumerically(">", 0))
	})
})

// pushPlainOCIArtifact pushes a single-layer artifact holding layerContent to
// host/repository:tag on a plain-HTTP OCI registry.
func pushPlainOCIArtifact(host, repository, tag string, layerContent []byte) {
	remoteRepo, err := orasremote.NewRepository(fmt.Sprintf("%s/%s:%s", host, repository, tag))
	Expect(err).ToNot(HaveOccurred())
	remoteRepo.PlainHTTP = true
	pushOCIArtifact(remoteRepo, tag, layerContent)
}

// pushOCIArtifact pushes a single-layer artifact holding layerContent to remoteRepo.
func pushOCIArtifact(remoteRepo *orasremote.Repository, tag string, layerContent []byte) {
	store := memory.New()
	layerDesc := content.NewDescriptorFromBytes("application/vnd.projectsveltos.yaml", layerContent)
	Expect(store.Push(context.TODO(), layerDesc, bytes.NewReader(layerContent))).To(Succeed())

	manifestDesc, err := oras.PackManifest(context.TODO(), store, oras.PackManifestVersion1_1,
		"application/vnd.projectsveltos.manifest", oras.PackManifestOptions{Layers: []ocispec.Descriptor{layerDesc}})
	Expect(err).ToNot(HaveOccurred())
	Expect(store.Tag(context.TODO(), manifestDesc, tag)).To(Succeed())

	_, err = oras.Copy(context.TODO(), store, tag, remoteRepo, tag, oras.CopyOptions{})
	Expect(err).ToNot(HaveOccurred())
}

var _ = Describe("RemoteURL templating", func() {
	var logger logr.Logger
	var cluster *clusterv1.Cluster
	var clusterSummary *configv1beta1.ClusterSummary

	const tier = int32(100)

	// expectedURLHash mirrors what urlPolicyRefsHash computes for a single PolicyRef.
	expectedURLHash := func(body []byte) string {
		h := sha256.Sum256(body)
		return hex.EncodeToString(h[:]) + fmt.Sprintf("%d", tier) + fmt.Sprintf("%t", false)
	}

	BeforeEach(func() {
		logger = logr.Discard()
		c := getManagementClusterClient()

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: "url-" + util.RandomString(8),
			},
		}
		Expect(c.Create(context.TODO(), ns)).To(Succeed())

		cluster = &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   ns.Name,
				Name:        "w-" + util.RandomString(8),
				Labels:      map[string]string{"env": "test"},
				Annotations: map[string]string{"version": "1.2.3+build"},
			},
		}
		Expect(c.Create(context.TODO(), cluster)).To(Succeed())
		// Wait for the cluster to be visible through the (cached) management cluster client
		Eventually(func() error {
			return c.Get(context.TODO(), client.ObjectKeyFromObject(cluster), &clusterv1.Cluster{})
		}, "10s", "100ms").Should(Succeed())

		clusterSummary = &configv1beta1.ClusterSummary{
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: cluster.Namespace,
				ClusterName:      cluster.Name,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
			},
		}
	})

	It("instantiates a templated OCI URL and fetches the artifact of the matching cluster", func() {
		server := httptest.NewServer(registry.New())
		defer server.Close()
		host := strings.TrimPrefix(server.URL, "http://")

		layerContent := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + cluster.Name + "\n")
		pushPlainOCIArtifact(host, "unit/demo-"+cluster.Name, "v1", layerContent)

		rawURL := fmt.Sprintf("oci://%s/unit/demo-{{ .Cluster.metadata.name }}:v1", host)
		instantiatedURL, err := instantiateRemoteURL(context.TODO(), rawURL,
			cluster.Namespace, cluster.Name, libsveltosv1beta1.ClusterTypeCapi)
		Expect(err).ToNot(HaveOccurred())
		Expect(instantiatedURL).To(Equal(fmt.Sprintf("oci://%s/unit/demo-%s:v1", host, cluster.Name)))

		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{RemoteURL: &configv1beta1.RemoteURL{URL: rawURL, PlainHTTP: true}, Tier: tier},
		}
		hash, err := urlPolicyRefsHash(context.TODO(), clusterSummary, logger)
		Expect(err).ToNot(HaveOccurred())
		Expect(hash).To(Equal(expectedURLHash(layerContent)))
	})

	It("instantiates a templated HTTP URL without HTML-escaping cluster fields", func() {
		body := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: http-templated\n")
		expectedPath := fmt.Sprintf("/%s/test.yaml", cluster.Namespace)
		expectedQuery := fmt.Sprintf("cluster=%s&version=1.2.3+build", cluster.Name)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != expectedPath || r.URL.RawQuery != expectedQuery {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(body)
		}))
		defer server.Close()

		rawURL := server.URL + `/{{ .ClusterNamespace }}/{{ index .Cluster.metadata.labels "env" }}.yaml` +
			`?cluster={{ .ClusterName }}&version={{ index .Cluster.metadata.annotations "version" }}`
		instantiatedURL, err := instantiateRemoteURL(context.TODO(), rawURL,
			cluster.Namespace, cluster.Name, libsveltosv1beta1.ClusterTypeCapi)
		Expect(err).ToNot(HaveOccurred())
		Expect(instantiatedURL).To(Equal(server.URL + expectedPath + "?" + expectedQuery))

		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{RemoteURL: &configv1beta1.RemoteURL{URL: rawURL}, Tier: tier},
		}
		hash, err := urlPolicyRefsHash(context.TODO(), clusterSummary, logger)
		Expect(err).ToNot(HaveOccurred())
		Expect(hash).To(Equal(expectedURLHash(body)))
	})

	It("returns a URL with no template directives unchanged", func() {
		for _, rawURL := range []string{
			"oci://registry.example/space/demo:latest",
			"https://example.com/manifest.yaml?a=1&b=2",
		} {
			instantiatedURL, err := instantiateRemoteURL(context.TODO(), rawURL,
				cluster.Namespace, cluster.Name, libsveltosv1beta1.ClusterTypeCapi)
			Expect(err).ToNot(HaveOccurred())
			Expect(instantiatedURL).To(Equal(rawURL))
		}
	})

	It("reports a template instantiation error when the URL references a missing cluster field", func() {
		rawURL := "oci://registry.example/space/demo-{{ .Cluster.metadata.labels.region }}:latest"

		_, err := instantiateRemoteURL(context.TODO(), rawURL,
			cluster.Namespace, cluster.Name, libsveltosv1beta1.ClusterTypeCapi)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(`map has no entry for key "region"`))

		// Deployment reports it as a TemplateInstantiationError, even for an optional PolicyRef
		ref := &referencedObject{URL: rawURL, Optional: true}
		_, err = deployContentOfURL(context.TODO(), false, nil, nil, ref,
			&deploymentContext{clusterSummary: clusterSummary}, logger)
		Expect(err).To(HaveOccurred())
		var templateError *configv1beta1.TemplateInstantiationError
		Expect(errors.As(err, &templateError)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring(`map has no entry for key "region"`))

		// Hash evaluation skips the URL, same as for ConfigMap/Secret names that cannot be instantiated
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{RemoteURL: &configv1beta1.RemoteURL{URL: rawURL}, Tier: tier},
		}
		hash, err := urlPolicyRefsHash(context.TODO(), clusterSummary, logger)
		Expect(err).ToNot(HaveOccurred())
		Expect(hash).To(BeEmpty())
	})
})

var _ = Describe("isTarArchive", func() {
	tarArchive := buildTar(map[string]string{"manifest.yaml": "a: b\n"})

	DescribeTable("tells a tar archive from other content", func(raw []byte, expected bool) {
		Expect(isTarArchive(raw)).To(Equal(expected))
	},
		Entry("a tar archive", tarArchive, true),
		Entry("a gzip-compressed tar archive", gzipBytes(tarArchive), true),
		Entry("a tar archive without entries", buildTar(map[string]string{}), true),
		Entry("a YAML file", []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n"), false),
		Entry("a YAML file without a final newline", []byte("a: b"), false),
		Entry("a JSON file", []byte(`{"apiVersion":"v1","kind":"ConfigMap"}`), false),
	)
})
