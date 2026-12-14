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
	"bytes"
	"fmt"

	mcpskills "github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"go.yaml.in/yaml/v3"
)

const (
	// Frontmatter delimiters must occupy their own lines.
	frontmatterOpening = "---\n"
	frontmatterClosing = "\n---"

	// YAML timestamps must remain strings in the extension's JSON frontmatter.
	yamlTimestampTag = "!!timestamp"
	yamlStringTag    = "!!str"
)

func parseFrontmatter(content []byte) (mcpskills.Frontmatter, error) {
	header, err := frontmatterHeader(content)
	if err != nil {
		return nil, err
	}

	var document yaml.Node
	if err := yaml.Unmarshal(header, &document); err != nil {
		return nil, err
	}

	preserveTimestamps(&document)

	var frontmatter mcpskills.Frontmatter
	if err := document.Decode(&frontmatter); err != nil {
		return nil, err
	}

	return frontmatter, nil
}

func frontmatterHeader(content []byte) ([]byte, error) {
	normalized := bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n"))
	rest, ok := bytes.CutPrefix(normalized, []byte(frontmatterOpening))
	if !ok {
		return nil, fmt.Errorf("%s must begin with YAML frontmatter", skillFilename)
	}

	if header, _, ok := bytes.Cut(rest, []byte(frontmatterClosing+"\n")); ok {
		return header, nil
	}

	if header, ok := bytes.CutSuffix(rest, []byte(frontmatterClosing)); ok {
		return header, nil
	}

	return nil, fmt.Errorf("%s frontmatter has no closing delimiter", skillFilename)
}

func preserveTimestamps(node *yaml.Node) {
	if node.Kind == yaml.ScalarNode && node.ShortTag() == yamlTimestampTag {
		node.Tag = yamlStringTag
	}

	for _, child := range node.Content {
		preserveTimestamps(child)
	}
}
