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

// Package skills loads skill content for use by the control and data planes.
package skills

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"

	mcpskills "github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// Skill files are named by the Agent Skills format, not the mount layout.
	skillFilename  = "SKILL.md"
	collectionRoot = "."
)

// Collection is a snapshot of skill metadata and its resource content.
type Collection struct {
	Skills    []*mcpskills.Skill
	Resources []Resource
	// Paths maps declared skill names to directories relative to the collection root.
	Paths map[string]string
}

// Resource pairs an MCP resource with the bytes in its skill manifest.
type Resource struct {
	Metadata *mcp.Resource
	Contents *mcp.ResourceContents
}

type skillFile struct {
	name string
	data []byte
}

// Load discovers skills in immediate child directories of files. Supporting
// files are loaded recursively. The caller owns selection and composition policy.
// Returned content is an immutable snapshot; changing the filesystem does not
// change the bytes or digests of an already-loaded collection.
func Load(files fs.FS) (*Collection, error) {
	directories, err := fs.ReadDir(files, collectionRoot)
	if err != nil {
		return nil, err
	}

	collection := &Collection{Paths: make(map[string]string)}
	for _, directory := range directories {
		if !directory.IsDir() {
			continue
		}

		content, err := fs.ReadFile(files, path.Join(directory.Name(), skillFilename))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}

			return nil, err
		}

		entry, resources, err := loadSkill(files, directory.Name(), content)
		if err != nil {
			return nil, fmt.Errorf("skill directory %q: %w", directory.Name(), err)
		}

		name := entry.Frontmatter.Name()
		if _, exists := collection.Paths[name]; exists {
			return nil, fmt.Errorf("duplicate skill name %q", name)
		}
		collection.Paths[name] = directory.Name()

		collection.Skills = append(collection.Skills, entry)
		collection.Resources = append(collection.Resources, resources...)
	}

	if err := validateCatalog(collection.Skills); err != nil {
		return nil, err
	}

	return collection, nil
}

// The SDK applies catalog-wide rules and baseline limits when registering a
// catalog. Validate here as well so control-plane inspection uses those rules.
func validateCatalog(entries []*mcpskills.Skill) error {
	server := mcp.NewServer(&mcp.Implementation{Name: "skill-validator", Version: "0.0.0"}, nil)
	return mcpskills.Add(server, entries, &mcpskills.ServerOptions{Limits: mcpskills.BaselineLimits()})
}

func loadSkill(files fs.FS, directory string, content []byte) (*mcpskills.Skill, []Resource, error) {
	frontmatter, err := parseFrontmatter(content)
	if err != nil {
		return nil, nil, err
	}

	contents, err := loadSkillFiles(files, directory, content)
	if err != nil {
		return nil, nil, err
	}

	entry := buildSkillEntry(frontmatter, contents)
	if err := mcpskills.VerifySkillMD(entry, content); err != nil {
		return nil, nil, err
	}

	return entry, buildResources(entry, contents), nil
}

func loadSkillFiles(files fs.FS, directory string, skillMD []byte) ([]skillFile, error) {
	var contents []skillFile

	err := fs.WalkDir(files, directory, func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		// Reuse the same SKILL.md bytes used to parse frontmatter.
		data := skillMD
		if name != path.Join(directory, skillFilename) {
			data, err = fs.ReadFile(files, name)
			if err != nil {
				return err
			}
		}

		relative := strings.TrimPrefix(name, directory+"/")
		contents = append(contents, skillFile{name: relative, data: data})

		return nil
	})

	return contents, err
}
