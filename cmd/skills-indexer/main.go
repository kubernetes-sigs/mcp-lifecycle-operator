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
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/skillcollection"
)

func main() {
	var contentDir, collectionPath string
	flag.StringVar(&contentDir, "content-dir", "/content", "Mounted image filesystem")
	flag.StringVar(&collectionPath, "collection-path", ".", "Collection root relative to the image filesystem")
	flag.Parse()

	if err := run(contentDir, collectionPath, os.Stdout); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		_ = os.WriteFile("/dev/termination-log", []byte(err.Error()), 0o600)
		if errors.Is(err, skillcollection.ErrInvalidContent) {
			os.Exit(skillcollection.InvalidContentExitCode)
		}
		os.Exit(1)
	}
}

func run(contentDir, collectionPath string, output io.Writer) error {
	root, err := os.OpenRoot(contentDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	inventory, err := skillcollection.Inspect(root.FS(), collectionPath)
	if err != nil {
		return err
	}
	data, err := json.Marshal(inventory)
	if err != nil {
		return err
	}
	if len(data)+1 > skillcollection.MaxInventoryBytes {
		return fmt.Errorf("%w: inventory exceeds %d bytes", skillcollection.ErrInvalidContent, skillcollection.MaxInventoryBytes)
	}
	_, err = output.Write(append(data, '\n'))
	return err
}
