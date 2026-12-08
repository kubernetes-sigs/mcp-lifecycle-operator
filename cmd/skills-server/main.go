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

package main

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/skillsserver"
)

var setupLog = log.Log.WithName("skills-server")

const (
	defaultListenAddress = ":8080"
	defaultSkillsDir     = "/skills"
	defaultServerName    = "mcp-skills-server"
	defaultServerVersion = "0.0.0"

	// Bound header reads without imposing a deadline on MCP streaming responses.
	readHeaderTimeout = 10 * time.Second

	// Allow in-flight requests to finish within the usual pod termination grace period.
	shutdownTimeout = 25 * time.Second
)

func main() {
	var config skillsserver.Config
	var listen string

	flag.StringVar(&listen, "listen", defaultListenAddress, "HTTP listen address")
	flag.StringVar(&config.Name, "name", defaultServerName, "MCP implementation name")
	flag.StringVar(&config.Version, "server-version", defaultServerVersion, "MCP implementation version")
	flag.StringVar(&config.Instructions, "instructions", "", "Instructions advertised to MCP clients")
	flag.Func("skills-dir", "Mounted collection root (repeat for multiple collections)", func(directory string) error {
		config.Directories = append(config.Directories, directory)
		return nil
	})

	logOptions := zap.Options{}
	logOptions.BindFlags(flag.CommandLine)
	flag.Parse()
	log.SetLogger(zap.New(zap.UseFlagOptions(&logOptions)))

	if len(config.Directories) == 0 {
		config.Directories = []string{defaultSkillsDir}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, listen, config); err != nil {
		setupLog.Error(err, "Skills server failed")
		os.Exit(1)
	}
}

func run(ctx context.Context, listen string, config skillsserver.Config) error {
	handler, err := skillsserver.New(config)
	if err != nil {
		return err
	}

	server := &http.Server{
		Addr:              listen,
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
	}

	setupLog.Info("Serving skills over MCP", "address", listen, "name", config.Name, "version", config.Version)

	return serve(ctx, server)
}

func serve(ctx context.Context, server *http.Server) error {
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		return shutdown(server, serveErr)
	}
}

func shutdown(server *http.Server, serveErr <-chan error) error {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	if err := server.Shutdown(ctx); err != nil {
		return errors.Join(err, server.Close())
	}

	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return err
	}

	return nil
}
