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

package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/google/go-containerregistry/pkg/name"
	"go.ate.dev/substrate/internal/imagecache"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

const (
	eroxSocket = "/run/erox-ate/snapshotter.sock"
	eroxMounts = "/var/lib/erox-ate/mounts"
	eroxShared = "/var/lib/ate/erox-poc"
)

// Only the node operator can select the source and blob. Image volumes
// still use the original cache. Keep the view until the test node is drained.
func ensureActorImage(ctx context.Context, cache *imagecache.Store, ref string) (*imagecache.Image, error) {
	if src := os.Getenv("ATE_EROX_SOURCE"); src == "" || src != ref {
		return cache.EnsureImage(ctx, ref)
	}
	start := time.Now()
	blob, err := name.NewDigest(os.Getenv("ATE_EROX_BLOB"), name.StrictValidation)
	if err != nil {
		return nil, fmt.Errorf("invalid ATE_EROX_BLOB: %w", err)
	}
	img, err := cache.ImageMetadata(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("source metadata: %w", err)
	}
	artifact := "oci://" + blob.Name()
	key := fmt.Sprintf("ate-poc-%x", sha256.Sum256([]byte(artifact)))
	mount, err := eroxView(ctx, eroxSocket, key, artifact)
	if err != nil {
		return nil, fmt.Errorf("EROX %s: %w", key, err)
	}
	target := filepath.Join(eroxShared, "mounts", mount)
	if err := checkErofs(target); err != nil {
		return nil, err
	}
	layer := filepath.Join(eroxShared, "layers", key)
	if err := linkLower(layer, target); err != nil {
		return nil, err
	}
	img.LayerDirs = []string{layer}
	slog.InfoContext(ctx, "EROX lower ready", "ref", ref, "key", key, "mount", target, "took", time.Since(start))
	return img, nil
}

func eroxView(ctx context.Context, socket, key, artifact string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return "", err
	}
	defer conn.Close()
	client := snapshots.NewSnapshotsClient(conn)
	req := &snapshots.MountsRequest{Snapshotter: "erox", Key: key}
	current, err := client.Mounts(ctx, req)
	if status.Code(err) == codes.NotFound {
		view, e := client.View(ctx, &snapshots.ViewSnapshotRequest{Snapshotter: "erox", Key: key, Labels: map[string]string{
			"io.anycache/backend": "oci", "io.anycache/artifact": artifact,
		}})
		if e == nil {
			return eroxMount(key, view.GetMounts())
		}
		if status.Code(e) != codes.AlreadyExists {
			return "", e
		}
		current, err = client.Mounts(ctx, req)
	}
	if err != nil {
		return "", err
	}
	return eroxMount(key, current.GetMounts())
}

// EROX 4eb540b names NBD and local loop mounts by the first eight bytes
// of SHA-256(key). Never accept a native overlay or an arbitrary host path.
func eroxMount(key string, mounts []*types.Mount) (string, error) {
	hash := sha256.Sum256([]byte(key))
	id := fmt.Sprintf("%x", hash[:8])
	if len(mounts) != 1 || mounts[0].GetType() != "bind" || mounts[0].GetSource() != filepath.Join(eroxMounts, id) ||
		!slices.Contains(mounts[0].GetOptions(), "ro") || slices.Contains(mounts[0].GetOptions(), "rw") {
		return "", fmt.Errorf("expected a single read-only EROX bind for %s", key)
	}
	return id, nil
}

func checkErofs(target string) error {
	var st unix.Statfs_t
	if err := unix.Statfs(target, &st); err != nil {
		return fmt.Errorf("check propagated EROX mount %s: %w", target, err)
	}
	if st.Type != unix.EROFS_SUPER_MAGIC_V1 || st.Flags&unix.ST_RDONLY == 0 {
		return fmt.Errorf("%s is not a read-only EROFS mount", target)
	}
	return nil
}

// Keep the layer metadata outside the read-only tree. FinalizeLayer sees
// no whiteouts on this pre-merged image and writes its marker beside fs.
func linkLower(layer, target string) error {
	if err := os.MkdirAll(layer, 0700); err != nil {
		return err
	}
	fs := filepath.Join(layer, "fs")
	if err := os.Symlink(target, fs); !errors.Is(err, os.ErrExist) {
		return err
	}
	got, err := os.Readlink(fs)
	if err != nil {
		return err
	}
	if got != target {
		return fmt.Errorf("unexpected EROX target for %s: %q", layer, got)
	}
	return nil
}
