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

// Package skillsserver exposes mounted skills through a stateless MCP endpoint.
package skillsserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"

	mcpskills "github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/skills"
)

const (
	mcpPath    = "/mcp"
	healthPath = "/healthz"
	readyPath  = "/readyz"
)

// Config contains the presentation and mounted content supplied by the control
// plane. The data plane has no Kubernetes API dependency.
type Config struct {
	Name         string
	Version      string
	Instructions string
	Directories  []string
}

// New snapshots the mounted directories before serving requests. Selection and
// composition are the control plane's responsibility; the SDK handles protocol
// validation. Restart the data plane to load changed content.
func New(config Config) (http.Handler, error) {
	server := newMCPServer(config)

	catalog, err := registerDirectories(server, config.Directories)
	if err != nil {
		return nil, err
	}

	if err := mcpskills.Add(server, catalog, &mcpskills.ServerOptions{Limits: mcpskills.BaselineLimits()}); err != nil {
		return nil, fmt.Errorf("register skills: %w", err)
	}

	return routes(server), nil
}

func newMCPServer(config Config) *mcp.Server {
	capabilities := &mcp.ServerCapabilities{Resources: &mcp.ResourceCapabilities{}}
	capabilities.AddExtension(mcpskills.ExtensionID, nil)

	return mcp.NewServer(&mcp.Implementation{Name: config.Name, Version: config.Version}, &mcp.ServerOptions{
		Capabilities: capabilities,
		Instructions: config.Instructions,
	})
}

func registerDirectories(server *mcp.Server, directories []string) ([]*mcpskills.Skill, error) {
	var catalog []*mcpskills.Skill

	for _, directory := range directories {
		collection, err := loadDirectory(directory)
		if err != nil {
			return nil, fmt.Errorf("load directory %q: %w", directory, err)
		}

		registerResources(server, collection.Resources)
		catalog = append(catalog, collection.Skills...)
	}

	return catalog, nil
}

func loadDirectory(directory string) (*skills.Collection, error) {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}

	collection, loadErr := skills.Load(root.FS())
	closeErr := root.Close()

	return collection, errors.Join(loadErr, closeErr)
}

func registerResources(server *mcp.Server, resources []skills.Resource) {
	for _, resource := range resources {
		server.AddResource(resource.Metadata, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{resource.Contents}}, nil
		})
	}
}

func routes(server *mcp.Server) http.Handler {
	mux := http.NewServeMux()

	mux.Handle(mcpPath, mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true}))

	mux.HandleFunc("GET "+healthPath, health)
	mux.HandleFunc("GET "+readyPath, health)

	return mux
}

func health(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}
