package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	v1 "github.com/garethgeorge/backrest/gen/go/v1"
	"github.com/garethgeorge/backrest/internal/config"
	"github.com/garethgeorge/backrest/internal/config/migrations"
	"github.com/garethgeorge/backrest/internal/orchestrator/logging"
)

type mockRefresher struct {
	mu    sync.Mutex
	calls int
}

func (r *mockRefresher) RefreshConfig() error {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return nil
}

func (r *mockRefresher) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

type fakeDockerState struct {
	mu         sync.Mutex
	available  bool
	containers map[string]ContainerInspect
	archives   map[string][]byte
}

func newFakeDockerServer(state *fakeDockerState) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state.mu.Lock()
		avail := state.available
		state.mu.Unlock()
		if !avail {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"daemon down"}`))
			return
		}

		switch r.URL.Path {
		case "/version":
			_, _ = w.Write([]byte(`{"Version":"29.0.0"}`))
		case "/containers/json":
			state.mu.Lock()
			var list []ContainerSummary
			for _, c := range state.containers {
				list = append(list, ContainerSummary{
					ID:     c.ID,
					Names:  []string{c.Name},
					Image:  c.Config.Image,
					State:  c.State.Status,
					Status: "Up",
					Labels: c.Config.Labels,
					Mounts: c.Mounts,
				})
			}
			state.mu.Unlock()
			_ = json.NewEncoder(w).Encode(list)
		default:
			if len(r.URL.Path) > len("/containers/") {
				rest := r.URL.Path[len("/containers/"):]
				if idx := bytes.Index([]byte(rest), []byte("/archive")); idx != -1 {
					idOrName := rest[:idx]
					reqPath := r.URL.Query().Get("path")
					state.mu.Lock()
					payload, ok := state.archives[idOrName+":"+reqPath]
					state.mu.Unlock()
					if !ok {
						w.WriteHeader(http.StatusNotFound)
						_, _ = w.Write([]byte(`{"message":"archive not found"}`))
						return
					}
					_, _ = w.Write(payload)
					return
				}
				if idx := bytes.Index([]byte(rest), []byte("/json")); idx != -1 {
					idOrName := rest[:idx]
					state.mu.Lock()
					var found *ContainerInspect
					for _, c := range state.containers {
						if c.ID == idOrName || NormalizeContainerName(c.Name) == NormalizeContainerName(idOrName) {
							cc := c
							found = &cc
							break
						}
					}
					state.mu.Unlock()
					if found == nil {
						w.WriteHeader(http.StatusNotFound)
						_, _ = w.Write([]byte(`{"message":"container not found"}`))
						return
					}
					_ = json.NewEncoder(w).Encode(found)
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func makeTarArchive(dirName, fileName string, content []byte) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: dirName + "/", Mode: 0755, Typeflag: tar.TypeDir})
	_ = tw.WriteHeader(&tar.Header{Name: dirName + "/" + fileName, Mode: 0644, Size: int64(len(content)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(content)
	_ = tw.Close()
	return buf.Bytes()
}

func TestManagerPollAndSyncDiffIdempotency(t *testing.T) {
	directDir1 := filepath.Join(t.TempDir(), "app-data")
	directDir2 := filepath.Join(t.TempDir(), "app-extra")
	if err := os.MkdirAll(directDir1, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directDir2, 0755); err != nil {
		t.Fatal(err)
	}

	state := &fakeDockerState{
		available: true,
		containers: map[string]ContainerInspect{
			"app": {
				ID:   "cid-app",
				Name: "/my-app",
				State: ContainerState{
					Status:  "running",
					Running: true,
				},
				Config: ContainerConfig{
					Image:  "postgres:16",
					Labels: map[string]string{"com.docker.compose.project": "web", "com.docker.compose.service": "db"},
				},
				Mounts: []MountPoint{
					{Type: "bind", Source: directDir1, Destination: "/data", RW: true},
				},
			},
		},
	}
	srv := newFakeDockerServer(state)
	defer srv.Close()

	cfgMgr := &config.ConfigManager{
		Store: &config.MemoryStore{
			Config: &v1.Config{
				Version:  migrations.CurrentVersion,
				Modno:    1,
				Instance: "test-inst",
				Repos:    []*v1.Repo{{Id: "r1", Uri: "file:///tmp/repo", Guid: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
				Plans: []*v1.Plan{
					{
						Id:   "docker-my-app",
						Repo: "r1",
						Docker: &v1.DockerPlanConfig{
							Containers: []*v1.DockerContainerTarget{
								{
									ContainerName:  "my-app",
									AutoSyncMounts: true,
								},
							},
						},
					},
					{
						Id:   "docker-other",
						Repo: "r1",
						Docker: &v1.DockerPlanConfig{
							Containers: []*v1.DockerContainerTarget{
								{
									ContainerName:  "my-app",
									AutoSyncMounts: true,
								},
							},
						},
					},
					{
						Id:    "docker-missing",
						Repo:  "r1",
						Paths: []string{"/existing/path"},
						Docker: &v1.DockerPlanConfig{
							Containers: []*v1.DockerContainerTarget{
								{
									ContainerName:  "missing-container",
									AutoSyncMounts: true,
								},
							},
						},
					},
				},
			},
		},
	}
	refresher := &mockRefresher{}
	mgr := NewManager(NewClientWithHTTP(srv.Client(), srv.URL), cfgMgr, refresher, t.TempDir())
	mgr.selfDetect = func([]ContainerInspect) (bool, []PathMapping) { return false, nil }

	// First sync populates Paths and Compose metadata for my-app, leaving missing-container intact.
	if err := mgr.PollAndSync(context.Background()); err != nil {
		t.Fatalf("PollAndSync #1 error = %v", err)
	}
	cfg1, err := cfgMgr.Get()
	if err != nil {
		t.Fatalf("cfgMgr.Get() #1 error = %v", err)
	}
	if cfg1.Modno != 2 {
		t.Fatalf("expected Modno 2 after initial diff, got %d", cfg1.Modno)
	}
	if refresher.count() != 1 {
		t.Fatalf("expected 1 refresh call, got %d", refresher.count())
	}
	appPlan := config.FindPlan(cfg1, "docker-my-app")
	if len(appPlan.Paths) != 1 || appPlan.Paths[0] != directDir1 {
		t.Fatalf("unexpected synced paths: %v", appPlan.Paths)
	}
	if appPlan.Docker.Containers[0].ComposeProject != "web" || appPlan.Docker.Containers[0].ComposeService != "db" {
		t.Fatalf("unexpected synced compose metadata: %+v", appPlan.Docker)
	}
	missingPlan := config.FindPlan(cfg1, "docker-missing")
	if len(missingPlan.Paths) != 1 || missingPlan.Paths[0] != "/existing/path" {
		t.Fatalf("missing container plan paths should be preserved, got %v", missingPlan.Paths)
	}

	// Second sync with no changes must NOT increment Modno or refresh orchestrator.
	if err := mgr.PollAndSync(context.Background()); err != nil {
		t.Fatalf("PollAndSync #2 error = %v", err)
	}
	cfg2, err := cfgMgr.Get()
	if err != nil {
		t.Fatalf("cfgMgr.Get() #2 error = %v", err)
	}
	if cfg2.Modno != 2 || refresher.count() != 1 {
		t.Fatalf("expected no-op on identical state, got Modno=%d refreshCalls=%d", cfg2.Modno, refresher.count())
	}

	// Add a new mount to the running container -> auto-sync picks up diff.
	state.mu.Lock()
	c := state.containers["app"]
	c.Mounts = append(c.Mounts, MountPoint{Type: "bind", Source: directDir2, Destination: "/extra", RW: true})
	state.containers["app"] = c
	state.mu.Unlock()

	if err := mgr.PollAndSync(context.Background()); err != nil {
		t.Fatalf("PollAndSync #3 error = %v", err)
	}
	cfg3, err := cfgMgr.Get()
	if err != nil {
		t.Fatalf("cfgMgr.Get() #3 error = %v", err)
	}
	if cfg3.Modno != 3 || refresher.count() != 2 {
		t.Fatalf("expected Modno=3 refreshCalls=2 after new mount, got Modno=%d refreshCalls=%d", cfg3.Modno, refresher.count())
	}
	appPlan = config.FindPlan(cfg3, "docker-my-app")
	if len(appPlan.Paths) != 2 {
		t.Fatalf("expected 2 synced paths, got %v", appPlan.Paths)
	}

	// ListContainers stamps sorted PlanIds and IsDatabase.
	resp := mgr.ListContainers(context.Background(), false)
	if !resp.Available || len(resp.Containers) != 1 {
		t.Fatalf("unexpected ListContainers response: %+v", resp)
	}
	gotPlanIDs := resp.Containers[0].PlanIds
	if len(gotPlanIDs) != 2 || gotPlanIDs[0] != "docker-my-app" || gotPlanIDs[1] != "docker-other" || !resp.Containers[0].IsDatabase {
		t.Fatalf("unexpected DockerContainer metadata: %+v", resp.Containers[0])
	}

	// Daemon unavailable degrades gracefully without mutating config.
	state.mu.Lock()
	state.available = false
	state.mu.Unlock()
	if err := mgr.PollAndSync(context.Background()); err != nil {
		t.Fatalf("expected nil error when daemon unavailable, got %v", err)
	}
	respDown := mgr.ListContainers(context.Background(), false)
	if respDown.Available || len(respDown.Containers) != 0 {
		t.Fatalf("expected unavailable empty snapshot, got %+v", respDown)
	}
}

func TestManagerPrepareBackupDirectAndArchiveStaging(t *testing.T) {
	directDir := filepath.Join(t.TempDir(), "bind-dir")
	if err := os.MkdirAll(directDir, 0755); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()

	state := &fakeDockerState{
		available: true,
		containers: map[string]ContainerInspect{
			"svc": {
				ID:     "cid-svc",
				Name:   "/svc",
				State:  ContainerState{Status: "running", Running: true},
				Config: ContainerConfig{Image: "myapp:1"},
				Mounts: []MountPoint{
					{Type: "bind", Source: directDir, Destination: "/config", RW: true},
					{Type: "volume", Name: "vol-data", Source: "/unreadable/root/vol/_data", Destination: "/var/lib/app", RW: true},
				},
			},
		},
		archives: map[string][]byte{
			"cid-svc:/var/lib/app": makeTarArchive("app", "db.sqlite", []byte("sqlite-bytes")),
		},
	}
	srv := newFakeDockerServer(state)
	defer srv.Close()

	mgr := NewManager(NewClientWithHTTP(srv.Client(), srv.URL), nil, nil, dataDir)
	mgr.selfDetect = func([]ContainerInspect) (bool, []PathMapping) { return false, nil }
	mgr.probeReadable = func(p string) bool { return p == directDir }

	plan := &v1.Plan{
		Id:   "docker-svc",
		Repo: "r1",
		Docker: &v1.DockerPlanConfig{
			Containers: []*v1.DockerContainerTarget{
				{
					ContainerName:  "svc",
					AutoSyncMounts: true,
				},
			},
		},
	}

	var logBuf bytes.Buffer
	ctx := logging.ContextWithWriter(context.Background(), &logBuf)
	prep, err := mgr.PrepareBackup(ctx, plan, false)
	if err != nil {
		t.Fatalf("PrepareBackup() error = %v", err)
	}
	if len(prep.Paths) != 2 {
		t.Fatalf("expected 2 prepared paths, got %v", prep.Paths)
	}

	expectedStaged := StagingPathForMount(dataDir, "docker-svc", "svc", "/var/lib/app")
	gotBytes, err := os.ReadFile(filepath.Join(expectedStaged, "db.sqlite"))
	if err != nil || string(gotBytes) != "sqlite-bytes" {
		t.Fatalf("expected staged file contents, got (%q, %v)", string(gotBytes), err)
	}

	if err := prep.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	if _, err := os.Stat(StagingPlanDir(dataDir, "docker-svc")); !os.IsNotExist(err) {
		t.Fatalf("expected staging dir to be removed, stat err = %v", err)
	}

	// Missing container falls back to cached direct paths when present.
	missingDirectPlan := &v1.Plan{
		Id:    "docker-gone-direct",
		Repo:  "r1",
		Paths: []string{directDir},
		Docker: &v1.DockerPlanConfig{
			Containers: []*v1.DockerContainerTarget{
				{
					ContainerName:  "gone",
					AutoSyncMounts: true,
				},
			},
		},
	}
	prepFallback, err := mgr.PrepareBackup(ctx, missingDirectPlan, false)
	if err != nil {
		t.Fatalf("PrepareBackup() fallback error = %v", err)
	}
	if len(prepFallback.Paths) != 1 || prepFallback.Paths[0] != directDir {
		t.Fatalf("unexpected fallback paths: %v", prepFallback.Paths)
	}
}

func TestManagerMultiContainerPlanSyncAndStaging(t *testing.T) {
	directDirA := filepath.Join(t.TempDir(), "dir-a")
	directDirA2 := filepath.Join(t.TempDir(), "dir-a2")
	directDirB := filepath.Join(t.TempDir(), "dir-b")
	for _, d := range []string{directDirA, directDirA2, directDirB} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	dataDir := t.TempDir()

	state := &fakeDockerState{
		available: true,
		containers: map[string]ContainerInspect{
			"alpha": {
				ID:     "cid-alpha",
				Name:   "/alpha",
				State:  ContainerState{Status: "running", Running: true},
				Config: ContainerConfig{Image: "postgres:16"},
				Mounts: []MountPoint{
					{Type: "bind", Source: directDirA, Destination: "/config", RW: true},
					{Type: "volume", Name: "vol-alpha", Source: "/unreadable/alpha", Destination: "/data", RW: true},
				},
			},
			"beta": {
				ID:     "cid-beta",
				Name:   "/beta",
				State:  ContainerState{Status: "running", Running: true},
				Config: ContainerConfig{Image: "redis:7"},
				Mounts: []MountPoint{
					{Type: "bind", Source: directDirB, Destination: "/config", RW: true},
					{Type: "volume", Name: "vol-beta", Source: "/unreadable/beta", Destination: "/data", RW: true},
				},
			},
		},
		archives: map[string][]byte{
			"cid-alpha:/data": makeTarArchive("data", "alpha.txt", []byte("alpha-data")),
			"cid-beta:/data":  makeTarArchive("data", "beta.txt", []byte("beta-data")),
		},
	}
	srv := newFakeDockerServer(state)
	defer srv.Close()

	cfgMgr := &config.ConfigManager{
		Store: &config.MemoryStore{
			Config: &v1.Config{
				Version:  migrations.CurrentVersion,
				Modno:    1,
				Instance: "test-inst",
				Repos:    []*v1.Repo{{Id: "r1", Uri: "file:///tmp/repo", Guid: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
				Plans: []*v1.Plan{
					{
						Id:   "docker-hourly",
						Repo: "r1",
						Docker: &v1.DockerPlanConfig{
							Containers: []*v1.DockerContainerTarget{
								{ContainerName: "alpha", AutoSyncMounts: true},
								{ContainerName: "beta", AutoSyncMounts: true},
							},
						},
					},
				},
			},
		},
	}
	mgr := NewManager(NewClientWithHTTP(srv.Client(), srv.URL), cfgMgr, &mockRefresher{}, dataDir)
	mgr.selfDetect = func([]ContainerInspect) (bool, []PathMapping) { return false, nil }
	mgr.probeReadable = func(p string) bool { return p == directDirA || p == directDirA2 || p == directDirB }

	if err := mgr.PollAndSync(context.Background()); err != nil {
		t.Fatalf("PollAndSync #1 error = %v", err)
	}
	cfg1, err := cfgMgr.Get()
	if err != nil {
		t.Fatal(err)
	}
	hourly := config.FindPlan(cfg1, "docker-hourly")
	if len(hourly.Paths) != 2 || hourly.Paths[0] != directDirA || hourly.Paths[1] != directDirB {
		t.Fatalf("expected direct paths for both containers, got %v", hourly.Paths)
	}

	// PrepareBackup stages /data under separate container subdirectories without clobbering.
	prep, err := mgr.PrepareBackup(context.Background(), hourly, false)
	if err != nil {
		t.Fatalf("PrepareBackup() error = %v", err)
	}
	if len(prep.Paths) != 4 {
		t.Fatalf("expected 4 paths (2 direct + 2 staged), got %v", prep.Paths)
	}
	alphaBytes, err := os.ReadFile(filepath.Join(StagingPathForMount(dataDir, "docker-hourly", "alpha", "/data"), "alpha.txt"))
	if err != nil || string(alphaBytes) != "alpha-data" {
		t.Fatalf("unexpected alpha staged file: %q, %v", string(alphaBytes), err)
	}
	betaBytes, err := os.ReadFile(filepath.Join(StagingPathForMount(dataDir, "docker-hourly", "beta", "/data"), "beta.txt"))
	if err != nil || string(betaBytes) != "beta-data" {
		t.Fatalf("unexpected beta staged file: %q, %v", string(betaBytes), err)
	}
	if err := prep.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	// Partial missing: temporarily remove beta while updating alpha's direct mounts.
	state.mu.Lock()
	delete(state.containers, "beta")
	alpha := state.containers["alpha"]
	alpha.Mounts = append(alpha.Mounts, MountPoint{Type: "bind", Source: directDirA2, Destination: "/extra", RW: true})
	state.containers["alpha"] = alpha
	state.mu.Unlock()

	if err := mgr.PollAndSync(context.Background()); err != nil {
		t.Fatalf("PollAndSync partial error = %v", err)
	}
	cfg2, err := cfgMgr.Get()
	if err != nil {
		t.Fatal(err)
	}
	hourly2 := config.FindPlan(cfg2, "docker-hourly")
	if len(hourly2.Paths) != 3 {
		t.Fatalf("expected 3 preserved+updated paths during partial absence, got %v", hourly2.Paths)
	}

	// PrepareBackup continues with warning when one container is missing.
	prepPartial, err := mgr.PrepareBackup(context.Background(), hourly2, false)
	if err != nil {
		t.Fatalf("PrepareBackup partial error = %v", err)
	}
	_ = prepPartial.Cleanup()
	if len(prepPartial.Paths) != 3 { // alpha has 2 direct + 1 staged
		t.Fatalf("expected 3 paths for surviving container alpha, got %v", prepPartial.Paths)
	}
}
