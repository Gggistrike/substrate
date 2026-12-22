// Copyright 2026 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package imagecache

import (
	"context"
	"fmt"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// ImageMetadata reads the pinned source manifest and config without pulling
// layers. Only single-platform refs can be mapped to the PoC's one EROFS blob.
func (s *Store) ImageMetadata(ctx context.Context, ref string) (*Image, error) {
	parsed, err := s.parseRef(ref)
	if err != nil {
		return nil, err
	}
	d, ok := parsed.(name.Digest)
	if !ok {
		return nil, fmt.Errorf("EROX requires a digest-pinned image")
	}
	var out Image
	err = s.withCredentials(ctx, parsed, func(opts []remote.Option) error {
		img, err := remote.Image(d, opts...)
		if err != nil {
			return err
		}
		digest, err := img.Digest()
		if err != nil {
			return err
		}
		if digest.String() != d.DigestStr() {
			return fmt.Errorf("pin the platform manifest %s, got %s", digest, d.DigestStr())
		}
		cf, err := img.ConfigFile()
		if err != nil {
			return err
		}
		out = Image{Digest: digest, Config: cf.Config}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
