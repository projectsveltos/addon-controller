/*
Copyright 2025. projectsveltos.io. All rights reserved.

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
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-logr/logr"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	orasremote "oras.land/oras-go/v2/registry/remote"
	orasauth "oras.land/oras-go/v2/registry/remote/auth"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	libsveltostemplate "github.com/projectsveltos/libsveltos/lib/template"
)

const (
	urlSourceKind      = "URL"
	urlFetchTimeout    = 30 * time.Second
	defaultURLInterval = 5 * time.Minute

	// yamlDocumentSeparator is written between manifests read from different files or layers.
	yamlDocumentSeparator = "\n---\n"
)

// remoteFetchOptions groups the options shared by every function that fetches
// content from a RemoteURL/RemoteKustomizeURL source.
type remoteFetchOptions struct {
	// secretRef references a Secret containing optional auth credentials
	// (keys: "token", "username"+"password", "caFile").
	secretRef *corev1.SecretReference
	// insecureSkipTLSVerify disables server certificate verification. Ignored
	// if secretRef provides a "caFile".
	insecureSkipTLSVerify bool
	// plainHTTP uses an insecure HTTP connection instead of HTTPS when
	// fetching from an OCI registry ("oci://" scheme). Ignored otherwise.
	plainHTTP bool
	// secretReader reads secretRef. It is the client returned by getReferenceClient: it reads as the
	// ServiceAccount of a tenant. When nil, the management cluster client is used.
	secretReader client.Client
}

// reader returns the client to read secretRef.
func (o *remoteFetchOptions) reader() client.Client {
	if o.secretReader != nil {
		return o.secretReader
	}

	return getManagementClusterClient()
}

// instantiateRemoteURL instantiates rawURL for the target cluster. The URL of a RemoteURL
// PolicyRef can be expressed as a Go template and instantiated using any cluster field,
// with the same template data (.Cluster, .ClusterNamespace, .ClusterName) and functions
// used for the SecretRef Name/Namespace and for ConfigMap/Secret PolicyRef names.
// RenderClusterTemplateText (text/template) is used rather than GetReferenceResourceName/
// Namespace (html/template) so that characters valid in a URL (e.g. '&' or '+') are not
// HTML-escaped.
func instantiateRemoteURL(ctx context.Context, rawURL, clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType) (string, error) {

	return libsveltostemplate.RenderClusterTemplateText(ctx, getManagementClusterClient(),
		clusterNamespace, clusterName, rawURL, clusterType)
}

// newTransportWithTLS returns a copy of http.DefaultTransport that uses tlsConfig.
// A bare http.Transport would ignore the proxy environment variables and never close
// its idle connections.
func newTransportWithTLS(tlsConfig *tls.Config) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tlsConfig
	return transport
}

// fetchURL retrieves the raw content from rawURL.
// If opts.secretRef is non-nil, the referenced Secret is read for optional auth
// credentials (keys: "token", "username"+"password", "caFile").
// The secretRef Name and Namespace support Go templating against the target cluster.
// When Namespace is empty it defaults to clusterNamespace.
func fetchURL(ctx context.Context, rawURL string, opts remoteFetchOptions,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) ([]byte, error) {

	transport := http.DefaultTransport
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("failed to build HTTP request for %s: %w", rawURL, err)
	}

	var caPool *x509.CertPool
	if secretRef := opts.secretRef; secretRef != nil {
		ns, err := libsveltostemplate.GetReferenceResourceNamespace(ctx, getManagementClusterClient(),
			clusterNamespace, clusterName, secretRef.Namespace, clusterType)
		if err != nil {
			return nil, fmt.Errorf("failed to instantiate secret namespace for URL %s: %w", rawURL, err)
		}
		name, err := libsveltostemplate.GetReferenceResourceName(ctx, getManagementClusterClient(),
			clusterNamespace, clusterName, secretRef.Name, clusterType)
		if err != nil {
			return nil, fmt.Errorf("failed to instantiate secret name for URL %s: %w", rawURL, err)
		}
		secret, err := getSecret(ctx, opts.reader(),
			types.NamespacedName{Namespace: ns, Name: name})
		if err != nil {
			return nil, fmt.Errorf("failed to get auth secret %s/%s for URL %s: %w",
				ns, name, rawURL, err)
		}

		if token, ok := secret.Data["token"]; ok {
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		} else if username, ok := secret.Data["username"]; ok {
			if password, ok := secret.Data["password"]; ok {
				req.SetBasicAuth(strings.TrimSpace(string(username)), strings.TrimSpace(string(password)))
			}
		}

		if caFile, ok := secret.Data["caFile"]; ok {
			caPool = x509.NewCertPool()
			if !caPool.AppendCertsFromPEM(caFile) {
				return nil, fmt.Errorf("failed to parse caFile from secret %s/%s",
					ns, name)
			}
		}
	}

	switch {
	case caPool != nil:
		transport = newTransportWithTLS(&tls.Config{RootCAs: caPool})
	case opts.insecureSkipTLSVerify:
		transport = newTransportWithTLS(
			&tls.Config{InsecureSkipVerify: true}) //nolint:gosec // explicit opt-in via RemoteURL.InsecureSkipTLSVerify
	}

	httpClient := &http.Client{
		Timeout:   urlFetchTimeout,
		Transport: transport,
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("fetching URL %s", rawURL))
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch %s: %w", rawURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %d fetching %s", resp.StatusCode, rawURL)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body from %s: %w", rawURL, err)
	}

	return body, nil
}

// fetchContent retrieves raw manifest bytes from a remote source.
// It dispatches on the URL scheme: "oci://" routes to fetchOCI; everything else is
// fetched via fetchURL. Either way, the fetched bytes are normalized through
// extractYAMLFromLayer, so an http(s) endpoint may return a raw YAML/JSON document
// (the original contract), a gzip-compressed YAML/JSON document, an uncompressed tar,
// or a gzip-compressed tar of multiple .yaml/.yml/.json files — the same set of shapes
// already accepted per-layer for oci://.
// The secretRef Name and Namespace are treated as Go templates and instantiated
// against the target cluster, following the same convention as PolicyRef ConfigMap/Secret
// references. When Namespace is empty it defaults to clusterNamespace.
func fetchContent(ctx context.Context, rawURL string, opts remoteFetchOptions,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) ([]byte, error) {

	if strings.HasPrefix(rawURL, "oci://") {
		return fetchOCI(ctx, rawURL, opts, clusterNamespace, clusterName, clusterType, logger)
	}

	body, err := fetchURL(ctx, rawURL, opts, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return nil, err
	}
	return extractYAMLFromLayer(body, rawURL, logger)
}

// fetchOCI pulls an OCI artifact and returns its YAML content.
// Each layer may be a gzip-compressed tar (e.g. the layout produced by
// `flux push artifact`), an uncompressed tar, or a raw YAML/JSON blob;
// gzip-compressed layers are decompressed before the tar is read. All
// .yaml/.yml/.json files found across all layers (or the raw blob itself)
// are concatenated, as separate YAML documents, and returned.
// Supported Secret keys: "token" (pre-obtained bearer token), "username"+"password" (basic auth
// exchanged for a registry token), "caFile" (PEM CA for TLS verification).
// The secretRef Name and Namespace support Go templating against the target cluster.
// When Namespace is empty it defaults to clusterNamespace.
func fetchOCI(ctx context.Context, rawURL string, opts remoteFetchOptions,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) ([]byte, error) {

	layers, err := pullOCIArtifactLayers(ctx, rawURL, opts, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	for _, raw := range layers {
		content, err := extractYAMLFromLayer(raw, rawURL, logger)
		if err != nil {
			return nil, err
		}
		if len(content) == 0 {
			continue
		}
		if buf.Len() > 0 && !bytes.HasSuffix(buf.Bytes(), []byte(yamlDocumentSeparator)) {
			// Unlike the content of a tar layer, a raw layer does not end with a document
			// separator, and possibly not even with a newline. Without one, its last document
			// and the first document of this layer would be read as a single document.
			buf.WriteString(yamlDocumentSeparator)
		}
		buf.Write(content)
	}

	return buf.Bytes(), nil
}

// buildOCIAuthClient resolves opts.secretRef (if set) into an oras auth client carrying
// registry credentials and, if the Secret provides a "caFile", a custom CA pool. When no
// caFile is present, opts.insecureSkipTLSVerify is applied as a fallback so the caller can
// still connect to a registry with a self-signed certificate.
// Supported Secret keys: "token" (pre-obtained bearer token), "username"+"password" (basic auth
// exchanged for a registry token), "caFile" (PEM CA for TLS verification).
// The secretRef Name and Namespace support Go templating against the target cluster.
// When Namespace is empty it defaults to clusterNamespace. registryHost scopes the resolved
// credential, matching the OCI reference's registry (e.g. repo.Reference.Registry).
func buildOCIAuthClient(ctx context.Context, rawURL, registryHost string, opts remoteFetchOptions,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType) (*orasauth.Client, error) {

	authClient := &orasauth.Client{}

	var caPool *x509.CertPool
	if secretRef := opts.secretRef; secretRef != nil {
		ns, err := libsveltostemplate.GetReferenceResourceNamespace(ctx, getManagementClusterClient(),
			clusterNamespace, clusterName, secretRef.Namespace, clusterType)
		if err != nil {
			return nil, fmt.Errorf("failed to instantiate secret namespace for OCI %s: %w", rawURL, err)
		}
		name, err := libsveltostemplate.GetReferenceResourceName(ctx, getManagementClusterClient(),
			clusterNamespace, clusterName, secretRef.Name, clusterType)
		if err != nil {
			return nil, fmt.Errorf("failed to instantiate secret name for OCI %s: %w", rawURL, err)
		}
		secret, err := getSecret(ctx, opts.reader(),
			types.NamespacedName{Namespace: ns, Name: name})
		if err != nil {
			return nil, fmt.Errorf("failed to get auth secret %s/%s for OCI %s: %w",
				ns, name, rawURL, err)
		}

		var cred orasauth.Credential
		if token, ok := secret.Data["token"]; ok {
			cred = orasauth.Credential{AccessToken: strings.TrimSpace(string(token))}
		} else if username, ok := secret.Data["username"]; ok {
			if password, ok := secret.Data["password"]; ok {
				cred = orasauth.Credential{
					Username: strings.TrimSpace(string(username)),
					Password: strings.TrimSpace(string(password)),
				}
			}
		}
		authClient.Credential = orasauth.StaticCredential(registryHost, cred)

		if caFile, ok := secret.Data["caFile"]; ok {
			caPool = x509.NewCertPool()
			if !caPool.AppendCertsFromPEM(caFile) {
				return nil, fmt.Errorf("failed to parse caFile from secret %s/%s", ns, name)
			}
		}
	}

	switch {
	case caPool != nil:
		authClient.Client = &http.Client{
			Transport: newTransportWithTLS(&tls.Config{RootCAs: caPool}),
		}
	case opts.insecureSkipTLSVerify:
		authClient.Client = &http.Client{
			Transport: newTransportWithTLS(
				&tls.Config{InsecureSkipVerify: true}), //nolint:gosec // explicit opt-in via RemoteURL.InsecureSkipTLSVerify
		}
	}

	return authClient, nil
}

// pullOCIArtifactLayers connects to the OCI registry referenced by rawURL (scheme "oci://")
// and returns the raw bytes of every layer in the artifact's manifest, in order.
// Supported Secret keys: "token" (pre-obtained bearer token), "username"+"password" (basic auth
// exchanged for a registry token), "caFile" (PEM CA for TLS verification).
// The secretRef Name and Namespace support Go templating against the target cluster.
// When Namespace is empty it defaults to clusterNamespace.
// opts.plainHTTP connects to the registry over plain HTTP instead of HTTPS, and
// opts.insecureSkipTLSVerify disables server certificate verification (ignored if
// the referenced Secret provides a "caFile"); oras-go otherwise requires HTTPS with
// a verified certificate.
func pullOCIArtifactLayers(ctx context.Context, rawURL string, opts remoteFetchOptions,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) ([][]byte, error) {

	ref := strings.TrimPrefix(rawURL, "oci://")

	repo, err := orasremote.NewRepository(ref)
	if err != nil {
		return nil, fmt.Errorf("failed to parse OCI reference %s: %w", rawURL, err)
	}
	repo.PlainHTTP = opts.plainHTTP

	repo.Client, err = buildOCIAuthClient(ctx, rawURL, repo.Reference.Registry, opts,
		clusterNamespace, clusterName, clusterType)
	if err != nil {
		return nil, err
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("pulling OCI artifact %s", rawURL))

	_, manifestRC, err := repo.FetchReference(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("failed to pull OCI artifact %s: %w", rawURL, err)
	}
	defer manifestRC.Close()

	manifestBytes, err := io.ReadAll(manifestRC)
	if err != nil {
		return nil, fmt.Errorf("failed to read OCI manifest %s: %w", rawURL, err)
	}

	var manifest struct {
		Layers []ocispec.Descriptor `json:"layers"`
	}
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return nil, fmt.Errorf("failed to parse OCI manifest %s: %w", rawURL, err)
	}

	layers := make([][]byte, 0, len(manifest.Layers))
	for _, layer := range manifest.Layers {
		rc, err := repo.Fetch(ctx, layer)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch OCI layer from %s: %w", rawURL, err)
		}
		raw, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return nil, fmt.Errorf("failed to read OCI layer from %s: %w", rawURL, err)
		}
		layers = append(layers, raw)
	}

	return layers, nil
}

// extractYAMLFromLayer extracts YAML/JSON manifest bytes from a single OCI layer.
// If the layer is gzip-compressed, it is decompressed first. It then attempts
// to parse the (possibly decompressed) bytes as a tar archive and concatenates
// all .yaml/.yml/.json files found inside, skipping AppleDouble sidecar files
// and PAX header entries (see isYAMLManifestEntry). If the bytes are not a
// valid tar archive (e.g. a raw YAML blob), they are returned as-is.
func extractYAMLFromLayer(raw []byte, rawURL string, logger logr.Logger) ([]byte, error) {
	content := raw
	if isGzip(raw) {
		decompressed, err := gunzipBytes(raw)
		if err != nil {
			// Magic bytes matched but the stream isn't valid gzip — fall back
			// to treating the original bytes as raw content, consistent with
			// how a non-tar layer is handled below.
			logger.V(logs.LogDebug).Info(fmt.Sprintf(
				"OCI layer from %s has a gzip header but failed to decompress, using as raw content: %v",
				rawURL, err))
			return raw, nil
		}
		content = decompressed
	}

	tr := tar.NewReader(bytes.NewReader(content))
	hdr, err := tr.Next()
	if err == io.EOF {
		// Valid tar archive with no entries.
		return []byte{}, nil
	}
	if err != nil {
		// Not a tar archive — treat the bytes as YAML/JSON content directly.
		logger.V(logs.LogDebug).Info(fmt.Sprintf(
			"OCI layer from %s is not a tar archive, using as raw content", rawURL))
		return content, nil
	}

	var buf bytes.Buffer
	for {
		if hdr.Typeflag == tar.TypeReg && isYAMLManifestEntry(hdr.Name) {
			content, err := io.ReadAll(tr)
			if err != nil {
				return nil, fmt.Errorf("failed to read %s from OCI artifact %s: %w",
					hdr.Name, rawURL, err)
			}
			buf.Write(content)
			buf.WriteString(yamlDocumentSeparator)
		}
		hdr, err = tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read tar from OCI artifact %s: %w", rawURL, err)
		}
	}
	return buf.Bytes(), nil
}

var (
	// gzipMagicBytes is the two-byte header identifying a gzip stream (RFC 1952).
	gzipMagicBytes = []byte{0x1f, 0x8b}
)

// isGzip reports whether raw starts with the gzip magic bytes.
func isGzip(raw []byte) bool {
	return bytes.HasPrefix(raw, gzipMagicBytes)
}

// isTarArchive reports whether raw looks like a tar archive, gzip-compressed or not.
// A gzip stream is assumed to hold a tar: if it does not, extraction reports the problem.
// An archive without entries is a valid tar.
func isTarArchive(raw []byte) bool {
	if isGzip(raw) {
		return true
	}
	_, err := tar.NewReader(bytes.NewReader(raw)).Next()
	return err == nil || errors.Is(err, io.EOF)
}

// isSkippableTarEntry reports whether a tar entry is not real archive
// content and should never be extracted or read, regardless of its name's
// extension:
//   - macOS AppleDouble sidecar files (e.g. "._ns.yaml"), written alongside
//     the real file by bsdtar's default extended-attribute handling; they
//     can carry the same extension as the real file but their content is
//     binary AppleDouble data.
//   - PAX extended header entries some tar implementations materialize as
//     ordinary path entries (e.g. under a "PaxHeader/" prefix) instead of
//     merging them into the following entry.
func isSkippableTarEntry(name string) bool {
	if strings.HasPrefix(filepath.Base(name), "._") {
		return true
	}
	return strings.Contains(name, "PaxHeader")
}

// isYAMLManifestEntry reports whether a tar entry name is a genuine
// YAML/JSON manifest file, filtering out skippable entries (see
// isSkippableTarEntry) that happen to share the extension but aren't
// manifest content.
func isYAMLManifestEntry(name string) bool {
	if isSkippableTarEntry(name) {
		return false
	}

	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".yaml" || ext == ".yml" || ext == ".json"
}

// gunzipBytes decompresses a gzip-compressed byte slice in full.
func gunzipBytes(raw []byte) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer gr.Close()

	return io.ReadAll(gr)
}

// deployContentOfURL fetches YAML/JSON content from a remote source and deploys it
// to the destination cluster using the same pipeline as ConfigMap/Secret sources.
// The URL can be expressed as a template and is instantiated for the destination
// cluster before being fetched.
func deployContentOfURL(ctx context.Context, deployingToMgmtCluster bool, destConfig *rest.Config,
	destClient client.Client, ref *referencedObject, dCtx *deploymentContext,
	logger logr.Logger) ([]libsveltosv1beta1.ResourceReport, error) {

	instantiatedURL, err := instantiateRemoteURL(ctx, ref.URL, dCtx.clusterSummary.Spec.ClusterNamespace,
		dCtx.clusterSummary.Spec.ClusterName, dCtx.clusterSummary.Spec.ClusterType)
	if err != nil {
		msg := fmt.Sprintf("failed to instantiate URL %s: %v", ref.URL, err)
		logger.V(logs.LogInfo).Info(msg)
		return nil, &configv1beta1.TemplateInstantiationError{Message: msg}
	}

	secretReader, err := getReferenceClient(getManagementClusterClient(), dCtx.clusterSummary)
	if err != nil {
		return nil, err
	}
	opts := remoteFetchOptions{
		secretRef:             ref.SecretRef,
		insecureSkipTLSVerify: ref.InsecureSkipTLSVerify,
		plainHTTP:             ref.PlainHTTP,
		secretReader:          secretReader,
	}
	body, err := fetchContent(ctx, instantiatedURL, opts,
		dCtx.clusterSummary.Spec.ClusterNamespace, dCtx.clusterSummary.Spec.ClusterName,
		dCtx.clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		if ref.Optional {
			logger.V(logs.LogInfo).Info(fmt.Sprintf(
				"optional URL source %s could not be fetched, ignoring: %v", instantiatedURL, err))
			return nil, nil
		}
		return nil, err
	}

	// Build a synthetic source object so that deployContent can read annotations
	// the same way it does for ConfigMap/Secret references.
	syntheticSource := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: instantiatedURL,
		},
	}
	if ref.IsTemplate {
		syntheticSource.Annotations = map[string]string{
			libsveltosv1beta1.PolicyTemplateAnnotation: annotationValueOk,
		}
	}

	data := map[string]string{"content.yaml": string(body)}
	l := logger.WithValues("url", instantiatedURL)
	l.V(logs.LogDebug).Info("deploying URL content")

	return deployContent(ctx, deployingToMgmtCluster, destConfig, destClient, syntheticSource,
		data, ref.Tier, ref.SkipNamespaceCreation, ref.Force, dCtx, l)
}

// minURLInterval returns the shortest polling interval across all URL-based PolicyRefs,
// using defaultURLInterval for any entry that does not specify an explicit interval.
// Returns 0 if no URL-based PolicyRefs are present.
func minURLInterval(refs []configv1beta1.PolicyRef) time.Duration {
	result := time.Duration(0)
	for i := range refs {
		if refs[i].RemoteURL == nil {
			continue
		}
		interval := defaultURLInterval
		if refs[i].RemoteURL.Interval != nil && refs[i].RemoteURL.Interval.Duration > 0 {
			interval = refs[i].RemoteURL.Interval.Duration
		}
		if result == 0 || interval < result {
			result = interval
		}
	}
	return result
}

// minKustomizeURLInterval returns the shortest polling interval across all URL-based
// KustomizationRefs, using defaultURLInterval for any entry that does not specify an
// explicit interval. Returns 0 if no URL-based KustomizationRefs are present.
func minKustomizeURLInterval(refs []configv1beta1.KustomizationRef) time.Duration {
	result := time.Duration(0)
	for i := range refs {
		if refs[i].RemoteURL == nil {
			continue
		}
		interval := defaultURLInterval
		if refs[i].RemoteURL.Interval != nil && refs[i].RemoteURL.Interval.Duration > 0 {
			interval = refs[i].RemoteURL.Interval.Duration
		}
		if result == 0 || interval < result {
			result = interval
		}
	}
	return result
}

// fetchContentToDir retrieves a Kustomize directory tree from a remote source and
// extracts it into destDir, preserving the relative paths of every file so that
// kustomize build can resolve files referenced by relative path (bases, resources,
// patches, generator files, and so on).
// It dispatches on the URL scheme: "oci://" pulls and concatenates every OCI layer;
// everything else is fetched via fetchURL as a single archive. Either a gzip-compressed
// or an uncompressed tar is accepted (see extractTarGz).
func fetchContentToDir(ctx context.Context, rawURL string, opts remoteFetchOptions,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	destDir string, logger logr.Logger) error {

	if strings.HasPrefix(rawURL, "oci://") {
		layers, err := pullOCIArtifactLayers(ctx, rawURL, opts, clusterNamespace, clusterName, clusterType, logger)
		if err != nil {
			return err
		}
		for i, raw := range layers {
			if !isTarArchive(raw) {
				return fmt.Errorf("layer %d of %s is not a tar or tar.gz archive: kustomizationRefs need the "+
					"Kustomize directory packaged as an archive, for example with \"flux push artifact\" or by "+
					"running \"oras push\" on a directory. A layer holding a single file is not supported",
					i+1, rawURL)
			}
			if err := extractTarGzBytes(raw, destDir, i); err != nil {
				return fmt.Errorf("failed to extract OCI layer from %s: %w", rawURL, err)
			}
		}
		return nil
	}

	body, err := fetchURL(ctx, rawURL, opts, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return err
	}
	return extractTarGzBytes(body, destDir, 0)
}

// fetchContentForHash retrieves the same raw bytes that fetchContentToDir would extract
// for rawURL — every OCI layer concatenated in manifest order, or the single HTTP/HTTPS
// response body — without extracting anything to disk. Hashing these bytes (rather than
// re-deriving a separate representation of the content) keeps drift-detection hashes for
// KustomizationRef.RemoteURL in sync with exactly what fetchContentToDir will deploy.
func fetchContentForHash(ctx context.Context, rawURL string, opts remoteFetchOptions,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) ([]byte, error) {

	if strings.HasPrefix(rawURL, "oci://") {
		layers, err := pullOCIArtifactLayers(ctx, rawURL, opts, clusterNamespace, clusterName, clusterType, logger)
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		for _, raw := range layers {
			buf.Write(raw)
		}
		return buf.Bytes(), nil
	}

	return fetchURL(ctx, rawURL, opts, clusterNamespace, clusterName, clusterType, logger)
}

// extractTarGzBytes writes a gzipped tarball's raw bytes to a temporary file inside
// destDir and extracts it in place using extractTarGz, preserving the archive's
// directory structure. index disambiguates the temp file name when extracting
// multiple archives (e.g. multiple OCI layers) into the same destDir.
func extractTarGzBytes(raw []byte, destDir string, index int) error {
	filePath := filepath.Join(destDir, fmt.Sprintf("remote-%d.tar.gz", index))
	if err := os.WriteFile(filePath, raw, permission0600); err != nil {
		return fmt.Errorf("failed to write archive to %s: %w", filePath, err)
	}
	defer os.Remove(filePath)

	return extractTarGz(filePath, destDir)
}
