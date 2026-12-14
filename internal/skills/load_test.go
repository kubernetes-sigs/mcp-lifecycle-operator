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

package skills_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	mcpskills "github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/skills"
)

const (
	fixtureCollection = "testdata/collection"
	fixtureSkillPath  = "directory-name/SKILL.md"
)

func TestLoadSnapshot(t *testing.T) {
	directory := copyCollection(t)

	collection, err := skills.Load(os.DirFS(directory))
	require.NoError(t, err)
	require.Len(t, collection.Skills, 1)
	require.Len(t, collection.Resources, 4)
	assert.Equal(t, "directory-name", collection.Paths["diagnose-pods"])

	entry := collection.Skills[0]
	assert.Equal(t, "skill://diagnose-pods/SKILL.md", entry.URI)
	assert.Equal(t, "diagnose-pods", entry.Frontmatter.Name())

	// Mutating the source must not change served content or invalidate its digest.
	scriptPath := filepath.Join(directory, "directory-name", "scripts", "diagnose.sh")
	require.NoError(t, os.WriteFile(scriptPath, []byte("changed"), 0o600))

	for _, resource := range collection.Resources {
		content := resource.Contents
		data := []byte(content.Text)
		if content.Blob != nil {
			data = content.Blob
		}

		require.NoError(t, mcpskills.VerifyResource(entry, content.URI, data))
		assert.NotEmpty(t, resource.Metadata.MIMEType)

		if content.URI == entry.URI {
			require.NoError(t, mcpskills.VerifySkillMD(entry, data))
			assert.Equal(t, "Diagnose pod failures.", resource.Metadata.Description)
		}
	}
}

func TestFrontmatterCompatibility(t *testing.T) {
	content, err := os.ReadFile(filepath.Join(fixtureCollection, fixtureSkillPath))
	require.NoError(t, err)

	header, _, found := bytes.Cut(content, []byte("\n---\n"))
	require.True(t, found)

	for name, data := range map[string][]byte{
		"LF":            content,
		"CRLF":          bytes.ReplaceAll(content, []byte("\n"), []byte("\r\n")),
		"delimiter EOF": append(bytes.Clone(header), []byte("\n---")...),
	} {
		t.Run(name, func(t *testing.T) {
			directory := copyCollection(t)
			require.NoError(t, os.WriteFile(filepath.Join(directory, fixtureSkillPath), data, 0o600))

			collection, err := skills.Load(os.DirFS(directory))
			require.NoError(t, err)
			require.Len(t, collection.Skills, 1)

			entry := collection.Skills[0]
			assert.Equal(t, "2026-12-01", entry.Frontmatter["released"])
			require.NoError(t, mcpskills.VerifySkillMD(entry, data))
		})
	}
}

func TestLoadReportsSkillDirectory(t *testing.T) {
	_, err := skills.Load(os.DirFS("testdata/invalid"))
	require.ErrorContains(t, err, `skill directory "broken"`)
	assert.ErrorContains(t, err, "frontmatter")
}

func copyCollection(t *testing.T) string {
	t.Helper()

	directory := t.TempDir()
	require.NoError(t, os.CopyFS(directory, os.DirFS(fixtureCollection)))

	return directory
}
