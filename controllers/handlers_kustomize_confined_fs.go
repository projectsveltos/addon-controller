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
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"sigs.k8s.io/kustomize/kyaml/filesys"
)

// secureKustomizeContentDir prepares tmpDir - the directory a kustomization's content was
// extracted into - to be built safely: it canonicalizes tmpDir, refuses any symlink found under
// it, and returns both the canonical path (deployKustomizeRef must use this, not the original
// tmpDir, for every path it derives from it afterwards) and a filesystem confined to it, ready
// to pass to buildKustomization alongside LoadRestrictionsNone.
func secureKustomizeContentDir(tmpDir string) (canonicalDir string, fs filesys.FileSystem, err error) {
	canonicalDir, err = filepath.EvalSymlinks(tmpDir)
	if err != nil {
		return "", nil, fmt.Errorf("failed to resolve kustomization content directory: %w", err)
	}

	if err := rejectSymlinksUnder(canonicalDir); err != nil {
		return "", nil, fmt.Errorf("refusing to build kustomization: %w", err)
	}

	fs, err = newConfinedKustomizeFileSystem(canonicalDir)
	if err != nil {
		return "", nil, err
	}

	return canonicalDir, fs, nil
}

// newConfinedKustomizeFileSystem returns a filesys.FileSystem backed by the real on-disk
// filesystem, but confined to root: every path it is asked to touch, however it is spelled
// (absolute, or relative with a chain of ".."), is resolved and then refused unless it falls
// under root.
//
// kustomize is built with LoadRestrictionsNone (see buildKustomization), because a kustomization
// legitimately referencing a sibling overlay such as "../../base" needs it. Without this
// confinement, that same setting lets a tenant-controlled kustomization.yaml read (or write, via
// a generator) any path on the addon-controller container's filesystem, e.g.
// /var/run/secrets/kubernetes.io/serviceaccount/token, by spelling it as an absolute path or a
// long enough "../" chain in a resources/patches/generator file reference.
//
// This only closes the path-string route. A path that is textually under root but is actually a
// symlink to somewhere else would still let the real OS-level Open/ReadFile follow it outside of
// root: rejectSymlinksUnder must be run against root before this filesystem is used, so that by
// the time it is in use, every regular path under root genuinely stays under root.
func newConfinedKustomizeFileSystem(root string) (filesys.FileSystem, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve kustomization root %q: %w", root, err)
	}

	// fsOnDisk.CleanedAbs, which kustomize calls to establish its own notion of the
	// kustomization root, evaluates symlinks (e.g. macOS resolves /var to /private/var).
	// The confined root has to go through the same canonicalization, or every path
	// kustomize later derives from its own root would stop having this root as a prefix
	// and would be wrongly rejected as an escape. rejectSymlinksUnder must have already
	// guaranteed nothing under root itself is a symlink, so this only ever resolves
	// symlinks that sit above root, never ones a tenant controls.
	canonicalRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve kustomization root %q: %w", root, err)
	}

	return &confinedFileSystem{disk: filesys.MakeFsOnDisk(), root: filepath.Clean(canonicalRoot)}, nil
}

// rejectSymlinksUnder fails if root (or anything under it) is a symlink. It must be called
// before newConfinedKustomizeFileSystem is used to build a kustomization rooted at root: see
// that function's comment for why.
//
// None of addon-controller's own kustomize content sources (the ConfigMap/Secret tar.gz
// extraction in extractTarGz, and the flux-sourced/RemoteURL fetches which go through
// fluxcd/pkg/tar) currently materialize symlinks when extracting tenant-supplied content, so
// this is defense in depth against a future content source, or a bug in one of those, doing so.
func rejectSymlinksUnder(root string) error {
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%q is a symlink, which is not allowed in kustomization content", path)
		}
		return nil
	})
}

// confinedFileSystem implements filesys.FileSystem by forwarding every call to the real on-disk
// filesystem, after confining the path argument to root. See newConfinedKustomizeFileSystem.
type confinedFileSystem struct {
	disk filesys.FileSystem
	root string
}

// confine resolves path against fs.root (joining it if relative) and fails if the cleaned
// result does not fall under fs.root.
func (fs *confinedFileSystem) confine(path string) (string, error) {
	resolved := path
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(fs.root, resolved)
	}
	resolved = filepath.Clean(resolved)

	if resolved != fs.root && !strings.HasPrefix(resolved, fs.root+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q resolves outside of the kustomization content", path)
	}

	return resolved, nil
}

func (fs *confinedFileSystem) Create(path string) (filesys.File, error) {
	p, err := fs.confine(path)
	if err != nil {
		return nil, err
	}
	return fs.disk.Create(p)
}

func (fs *confinedFileSystem) Mkdir(path string) error {
	p, err := fs.confine(path)
	if err != nil {
		return err
	}
	return fs.disk.Mkdir(p)
}

func (fs *confinedFileSystem) MkdirAll(path string) error {
	p, err := fs.confine(path)
	if err != nil {
		return err
	}
	return fs.disk.MkdirAll(p)
}

func (fs *confinedFileSystem) RemoveAll(path string) error {
	p, err := fs.confine(path)
	if err != nil {
		return err
	}
	return fs.disk.RemoveAll(p)
}

func (fs *confinedFileSystem) Open(path string) (filesys.File, error) {
	p, err := fs.confine(path)
	if err != nil {
		return nil, err
	}
	return fs.disk.Open(p)
}

func (fs *confinedFileSystem) IsDir(path string) bool {
	p, err := fs.confine(path)
	if err != nil {
		return false
	}
	return fs.disk.IsDir(p)
}

func (fs *confinedFileSystem) ReadDir(path string) ([]string, error) {
	p, err := fs.confine(path)
	if err != nil {
		return nil, err
	}
	return fs.disk.ReadDir(p)
}

func (fs *confinedFileSystem) CleanedAbs(path string) (filesys.ConfirmedDir, string, error) {
	p, err := fs.confine(path)
	if err != nil {
		return "", "", err
	}
	return fs.disk.CleanedAbs(p)
}

func (fs *confinedFileSystem) Exists(path string) bool {
	p, err := fs.confine(path)
	if err != nil {
		return false
	}
	return fs.disk.Exists(p)
}

func (fs *confinedFileSystem) Glob(pattern string) ([]string, error) {
	p, err := fs.confine(pattern)
	if err != nil {
		return nil, err
	}
	return fs.disk.Glob(p)
}

func (fs *confinedFileSystem) ReadFile(path string) ([]byte, error) {
	p, err := fs.confine(path)
	if err != nil {
		return nil, err
	}
	return fs.disk.ReadFile(p)
}

func (fs *confinedFileSystem) WriteFile(path string, data []byte) error {
	p, err := fs.confine(path)
	if err != nil {
		return err
	}
	return fs.disk.WriteFile(p, data)
}

func (fs *confinedFileSystem) Walk(path string, walkFn filepath.WalkFunc) error {
	p, err := fs.confine(path)
	if err != nil {
		return err
	}
	return fs.disk.Walk(p, walkFn)
}
