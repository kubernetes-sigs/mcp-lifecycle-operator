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
	"context"
	"fmt"

	"github.com/google/go-containerregistry/pkg/authn"
	registrykubernetes "github.com/google/go-containerregistry/pkg/authn/kubernetes"
	corev1 "k8s.io/api/core/v1"
)

// Only explicit pull Secrets are used. Never consult the manager host's Docker
// configuration or execute credential helpers named by an untrusted Secret.
func pullCredentials(ctx context.Context, secrets []corev1.Secret) (authn.Keychain, error) {
	for _, secret := range secrets {
		var key string
		switch secret.Type {
		case corev1.SecretTypeDockerConfigJson:
			key = corev1.DockerConfigJsonKey
		case corev1.SecretTypeDockercfg:
			key = corev1.DockerConfigKey
		default:
			return nil, fmt.Errorf("%w: Secret %s/%s is not a Docker credential Secret", ErrInvalidCredentials, secret.Namespace, secret.Name)
		}
		if len(secret.Data[key]) == 0 {
			return nil, fmt.Errorf("%w: Secret %s/%s has no %s", ErrInvalidCredentials, secret.Namespace, secret.Name, key)
		}
	}

	credentials, err := registrykubernetes.NewFromPullSecrets(ctx, secrets)
	if err != nil {
		// Library errors may describe input data; keep credential data out of status.
		return nil, fmt.Errorf("%w: cannot parse pull Secrets", ErrInvalidCredentials)
	}
	return credentials, nil
}
