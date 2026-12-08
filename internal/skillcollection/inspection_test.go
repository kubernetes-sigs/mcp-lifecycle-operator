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
	"io/fs"
	"os"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInspectMountedCollection(t *testing.T) {
	inventory, err := Inspect(os.DirFS("../skills/testdata"), "collection")
	require.NoError(t, err)
	require.Len(t, inventory, 1)
	assert.Equal(t, "diagnose-pods", inventory[0].Name)
	assert.Equal(t, "directory-name", inventory[0].Path)
	assert.NotEmpty(t, inventory[0].Description)
}

func TestInspectRejectsUnsafeContent(t *testing.T) {
	for _, test := range []struct {
		name  string
		files fstest.MapFS
	}{
		{"symlink", fstest.MapFS{"link": {Mode: fs.ModeSymlink, Data: []byte("/etc/passwd")}}},
		{"named pipe", fstest.MapFS{"pipe": {Mode: fs.ModeNamedPipe}}},
		{"oversized file", fstest.MapFS{"large": {Data: make([]byte, maxFileBytes+1)}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Inspect(test.files, ".")
			require.ErrorIs(t, err, ErrInvalidContent)
		})
	}
}
