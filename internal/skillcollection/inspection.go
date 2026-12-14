/*
Copyright 2026 The Kubernetes Authors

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

package skillcollection

import (
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/skills"
)

const (
	maxCollectionBytes = 64 << 20
	maxFileBytes       = 4 << 20
	maxEntries         = 4096
	maxPathBytes       = 4096
	// MaxInventoryBytes bounds both indexer output and controller log reads.
	MaxInventoryBytes = 256 << 10
	// InvalidContentExitCode distinguishes content errors from execution failures.
	InvalidContentExitCode = 2
)

// Inspect validates a mounted collection using the same loader as the data
// plane. The caller supplies a filesystem rooted at the image volume.
func Inspect(files fs.FS, directory string) ([]mcpv1alpha1.SkillInventoryEntry, error) {
	if directory == "" {
		directory = "."
	}
	files, err := fs.Sub(files, path.Clean(directory))
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidContent, err)
	}
	if err := validateFilesystem(files); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidContent, err)
	}
	collection, err := skills.Load(files)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidContent, err)
	}

	inventory := make([]mcpv1alpha1.SkillInventoryEntry, 0, len(collection.Skills))
	for _, skill := range collection.Skills {
		inventory = append(inventory, mcpv1alpha1.SkillInventoryEntry{
			Name:        skill.Frontmatter.Name(),
			Path:        collection.Paths[skill.Frontmatter.Name()],
			Description: skill.Frontmatter.Description(),
		})
	}
	slices.SortFunc(inventory, func(a, b mcpv1alpha1.SkillInventoryEntry) int {
		return strings.Compare(a.Name, b.Name)
	})
	return inventory, nil
}

// The image volume is immutable. Check its entry types and sizes before loading
// file contents, so symlinks and special files never reach the skill parser.
func validateFilesystem(files fs.FS) error {
	var entries int
	var totalBytes int64
	return fs.WalkDir(files, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		entries++
		if entries > maxEntries || len(name) > maxPathBytes {
			return fmt.Errorf("collection exceeds filesystem limits")
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("collection entry %q must be a regular file or directory", name)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		totalBytes += info.Size()
		if info.Size() > maxFileBytes || totalBytes > maxCollectionBytes {
			return fmt.Errorf("collection exceeds content size limits")
		}
		return nil
	})
}
