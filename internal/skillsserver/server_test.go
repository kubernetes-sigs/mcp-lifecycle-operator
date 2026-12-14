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

package skillsserver_test

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/skillsserver"
)

const fixtureDirectory = "../skills/testdata/collection"

func TestSkillsOverHTTP(t *testing.T) {
	config := skillsserver.Config{
		Name:         "sre-skills",
		Version:      "preview-build",
		Instructions: "Use these skills to diagnose pod failures.",
		Directories:  []string{fixtureDirectory, "testdata/collection"},
	}

	server, session := connect(t, config)
	info := session.InitializeResult()
	assert.Equal(t, config.Name, info.ServerInfo.Name)
	assert.Equal(t, config.Version, info.ServerInfo.Version)
	assert.Equal(t, config.Instructions, info.Instructions)

	var names []string
	for entry, err := range skills.List(t.Context(), session, nil, nil) {
		require.NoError(t, err)
		names = append(names, entry.Frontmatter.Name())

		result, err := skills.Get(t.Context(), session, &skills.GetSkillParams{URI: entry.URI})
		require.NoError(t, err)
		assert.Equal(t, entry, result.Skill)

		verifyResources(t, session, entry)
	}
	assert.ElementsMatch(t, []string{"diagnose-pods", "incident-response"}, names)

	_, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "skill://diagnose-pods/../README.md"})
	require.Error(t, err)

	for _, endpoint := range []string{"/healthz", "/readyz"} {
		response, err := server.Client().Get(server.URL + endpoint)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, response.StatusCode)
		require.NoError(t, response.Body.Close())
	}
}

func TestLoadFailurePreventsServing(t *testing.T) {
	for name, directories := range map[string][]string{
		"missing mount": {filepath.Join(t.TempDir(), "missing")},
		"broken skill":  {"../skills/testdata/invalid"},
		"duplicate URI": {fixtureDirectory, fixtureDirectory},
	} {
		t.Run(name, func(t *testing.T) {
			handler, err := skillsserver.New(skillsserver.Config{Directories: directories})

			require.Error(t, err)
			assert.Nil(t, handler)
		})
	}
}

func connect(t *testing.T, config skillsserver.Config) (*httptest.Server, *mcp.ClientSession) {
	t.Helper()

	handler, err := skillsserver.New(config)
	require.NoError(t, err)

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil)
	require.NoError(t, skills.AddMethods(client))

	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: server.URL + "/mcp"}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, session.Close()) })

	return server, session
}

func verifyResources(t *testing.T, session *mcp.ClientSession, entry *skills.Skill) {
	t.Helper()

	manifest, static := entry.Resources.List()
	require.True(t, static)

	for _, file := range manifest {
		result, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: file.URI})
		require.NoError(t, err)
		require.Len(t, result.Contents, 1)

		content := result.Contents[0]
		data := []byte(content.Text)
		if content.Blob != nil {
			data = content.Blob
		}

		require.NoError(t, skills.VerifyResource(entry, file.URI, data))
		if file.URI == entry.URI {
			require.NoError(t, skills.VerifySkillMD(entry, data))
		}
	}
}
