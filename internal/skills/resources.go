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

package skills

import (
	"crypto/sha256"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"unicode/utf8"

	mcpskills "github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// Skill URIs use the declared skill name as the authority.
	skillURIScheme = "skill"

	// The extension requires SHA-256 digests prefixed by the algorithm name.
	digestFormat = "sha256:%x"
)

func buildSkillEntry(frontmatter mcpskills.Frontmatter, files []skillFile) *mcpskills.Skill {
	manifest := make([]*mcpskills.Resource, 0, len(files))

	for _, file := range files {
		manifest = append(manifest, &mcpskills.Resource{
			URI:    resourceURI(frontmatter.Name(), file.name),
			Digest: fmt.Sprintf(digestFormat, sha256.Sum256(file.data)),
			Size:   int64(len(file.data)),
		})
	}

	return &mcpskills.Skill{
		URI:         resourceURI(frontmatter.Name(), skillFilename),
		Frontmatter: frontmatter,
		Resources:   mcpskills.StaticResources(manifest...),
	}
}

func buildResources(entry *mcpskills.Skill, files []skillFile) []Resource {
	resources := make([]Resource, 0, len(files))

	for _, file := range files {
		uri := resourceURI(entry.Frontmatter.Name(), file.name)
		resource := newResource(uri, file)

		if uri == entry.URI {
			resource.Metadata.Name = entry.Frontmatter.Name()
			resource.Metadata.Description = entry.Frontmatter.Description()
		}

		resources = append(resources, resource)
	}

	return resources
}

func resourceURI(skill, file string) string {
	return (&url.URL{Scheme: skillURIScheme, Host: skill, Path: "/" + file}).String()
}

func newResource(uri string, file skillFile) Resource {
	mimeType := mime.TypeByExtension(path.Ext(file.name))
	if mimeType == "" {
		mimeType = http.DetectContentType(file.data)
	}

	return Resource{
		Metadata: &mcp.Resource{URI: uri, Name: path.Base(file.name), MIMEType: mimeType},
		Contents: resourceContents(uri, mimeType, file.data),
	}
}

func resourceContents(uri, mimeType string, data []byte) *mcp.ResourceContents {
	contents := &mcp.ResourceContents{URI: uri, MIMEType: mimeType}

	if utf8.Valid(data) {
		contents.Text = string(data)
	} else {
		contents.Blob = data
	}

	return contents
}
