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
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"github.com/containerd/containerd/api/types"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"go.ate.dev/substrate/internal/imagecache"
	"go.ate.dev/substrate/internal/roottest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type eroxStub struct {
	snapshots.UnimplementedSnapshotsServer
	views atomic.Int32
	mount *types.Mount
}

func (s *eroxStub) Mounts(_ context.Context, r *snapshots.MountsRequest) (*snapshots.MountsResponse, error) {
	if r.Key != "poc" || r.Snapshotter != "erox" {
		return nil, status.Error(codes.InvalidArgument, "bad key")
	}
	if s.views.Load() == 0 {
		return nil, status.Error(codes.NotFound, "cold")
	}
	return &snapshots.MountsResponse{Mounts: []*types.Mount{s.mount}}, nil
}
func (s *eroxStub) View(_ context.Context, r *snapshots.ViewSnapshotRequest) (*snapshots.ViewSnapshotResponse, error) {
	if r.Key != "poc" || r.Parent != "" || r.Snapshotter != "erox" || r.Labels["io.anycache/backend"] != "oci" || r.Labels["io.anycache/artifact"] != "oci://fixture" {
		return nil, status.Error(codes.InvalidArgument, "bad view")
	}
	s.views.Add(1)
	return &snapshots.ViewSnapshotResponse{Mounts: []*types.Mount{s.mount}}, nil
}

func TestEroxView(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "s")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte("poc"))
	id := fmt.Sprintf("%x", hash[:8])
	path := filepath.Join(eroxMounts, id)
	stub := &eroxStub{mount: &types.Mount{Type: "bind", Source: path, Options: []string{"bind", "ro"}}}
	server := grpc.NewServer()
	snapshots.RegisterSnapshotsServer(server, stub)
	go func() { _ = server.Serve(l) }()
	t.Cleanup(server.Stop)
	for range 2 {
		got, err := eroxView(t.Context(), socket, "poc", "oci://fixture")
		if err != nil || got != id {
			t.Fatalf("mount %q, err %v", got, err)
		}
	}
	if stub.views.Load() != 1 {
		t.Fatal("did not reuse view")
	}
	for _, m := range []*types.Mount{
		{Type: "overlay", Source: path, Options: []string{"ro"}},
		{Type: "bind", Source: path, Options: []string{"rw"}},
		{Type: "bind", Source: "/tmp", Options: []string{"ro"}},
	} {
		if _, err := eroxMount("poc", []*types.Mount{m}); err == nil {
			t.Fatalf("accepted %v", m)
		}
	}
	if checkErofs(t.TempDir()) == nil {
		t.Fatal("accepted ordinary directory")
	}
}

func TestEroxSourceAndLayer(t *testing.T) {
	host := imageVolumeTestRegistry(t)
	ref := pushTestImageWithConfig(t, host+"/poc:v1", v1.Config{User: "demo", Cmd: []string{"hello"}}, singleFileLayer(t, "original", "tar"))
	cache := newImageVolumeStore(t)
	img, err := cache.ImageMetadata(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(ref, "@"+img.Digest.String()) || img.Config.User != "demo" || len(img.LayerDirs) != 0 {
		t.Fatalf("bad metadata: %+v", img)
	}
	if _, err := cache.ImageMetadata(t.Context(), host+"/poc:v1"); err == nil {
		t.Fatal("accepted mutable tag")
	}
	layer, target := filepath.Join(t.TempDir(), "layer"), t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "marker"), []byte("merged"), 0644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := linkLower(layer, target); err != nil {
			t.Fatal(err)
		}
	}
	if err := linkLower(layer, t.TempDir()); err == nil {
		t.Fatal("changed live target")
	}
	if err := imagecache.FinalizeLayer(layer); err != nil {
		t.Fatal(err)
	}
	img.LayerDirs = []string{layer}
	if b, err := img.ReadFile("marker"); err != nil || string(b) != "merged" {
		t.Fatalf("read: %s, %v", b, err)
	}
	t.Setenv("ATE_EROX_SOURCE", ref)
	t.Setenv("ATE_EROX_BLOB", "bad")
	if _, err := ensureActorImage(t.Context(), cache, ref); err == nil {
		t.Fatal("silently fell back")
	}
	t.Setenv("ATE_EROX_SOURCE", ref+"-other")
	native, err := ensureActorImage(t.Context(), cache, ref)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := native.ReadFile("original"); err != nil || string(b) != "tar" {
		t.Fatalf("native: %s, %v", b, err)
	}
}

// Exercise the actual worker mount path with an ordinary directory standing
// in for the node's propagated EROFS mount.
func TestEroxSharedLower(t *testing.T) {
	roottest.Require(t, "overlay mount")
	layer, target := filepath.Join(t.TempDir(), "layer"), t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "marker"), []byte("base"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := linkLower(layer, target); err != nil {
		t.Fatal(err)
	}
	actor := func() string {
		bundle := t.TempDir()
		if err := imagecache.WriteSpec(bundle, &imagecache.OverlaySpec{Layers: []string{layer}}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := imagecache.UnmountAllUnder(bundle); err != nil {
				t.Error(err)
			}
		})
		if err := imagecache.SetupBundleRootfs(bundle); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(bundle, "rootfs", "marker")
	}
	a, b := actor(), actor()
	if err := os.WriteFile(a, []byte("private"), 0644); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{a: "private", b: "base", filepath.Join(target, "marker"): "base"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s: %s, %v", path, got, err)
		}
	}
}
