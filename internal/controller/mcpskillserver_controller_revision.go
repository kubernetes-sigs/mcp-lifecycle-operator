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

package controller

import (
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

// skillServerRevision identifies the desired publication. Kubernetes generation
// tracks declared serving configuration; collection revisions track content.
func skillServerRevision(server *mcpv1alpha1.MCPSkillServer, image string, composition *skillComposition) string {
	parts := []string{
		"skill-server-v1",
		string(server.UID),
		strconv.FormatInt(server.Generation, 10),
		image,
		strconv.Itoa(len(composition.applied)),
	}

	// Composition has already sorted collections, selected skills, and pull Secrets.
	for _, collection := range composition.applied {
		parts = append(parts, collection.Name, collection.Revision, strconv.Itoa(len(collection.Skills)))
		parts = append(parts, collection.Skills...)
	}

	parts = append(parts, strconv.Itoa(len(composition.pullSecrets)))
	for _, secret := range composition.pullSecrets {
		parts = append(parts, secret.Name)
	}

	// Length prefixes distinguish fields even when their contents contain separators.
	var input strings.Builder
	for _, part := range parts {
		input.WriteString(strconv.Itoa(len(part)))
		input.WriteByte(':')
		input.WriteString(part)
	}

	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(input.String())))
}
