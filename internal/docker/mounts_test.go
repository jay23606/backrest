package docker

import (
	"testing"

	v1 "github.com/garethgeorge/backrest/gen/go/v1"
)

func TestTranslateHostPath(t *testing.T) {
	mappings := []PathMapping{
		{HostSource: "/srv/data/sub", ContainerDest: "/sub-mount"},
		{HostSource: "/srv/data", ContainerDest: "/userdata"},
		{HostSource: "/var/lib/docker/volumes", ContainerDest: "/docker-volumes"},
	}

	tests := []struct {
		name        string
		hostPath    string
		inContainer bool
		wantPath    string
		wantOK      bool
	}{
		{
			name:        "on host returns cleaned path directly",
			hostPath:    "/var/lib/docker/volumes/pgdata/_data/",
			inContainer: false,
			wantPath:    "/var/lib/docker/volumes/pgdata/_data",
			wantOK:      true,
		},
		{
			name:        "in container matches longest prefix",
			hostPath:    "/srv/data/sub/db",
			inContainer: true,
			wantPath:    "/sub-mount/db",
			wantOK:      true,
		},
		{
			name:        "in container matches exact mount",
			hostPath:    "/srv/data",
			inContainer: true,
			wantPath:    "/userdata",
			wantOK:      true,
		},
		{
			name:        "in container does not match partial sibling directory name",
			hostPath:    "/srv/database/files",
			inContainer: true,
			wantPath:    "",
			wantOK:      false,
		},
		{
			name:        "in container unmapped host path returns false",
			hostPath:    "/opt/app/config",
			inContainer: true,
			wantPath:    "",
			wantOK:      false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := TranslateHostPath(tc.hostPath, tc.inContainer, mappings)
			if ok != tc.wantOK || got != tc.wantPath {
				t.Errorf("TranslateHostPath(%q, %v) = (%q, %v), want (%q, %v)",
					tc.hostPath, tc.inContainer, got, ok, tc.wantPath, tc.wantOK)
			}
		})
	}
}

func TestDetectSelfContainerWith(t *testing.T) {
	containers := []ContainerInspect{
		{
			ID:     "1111111111112222222222223333333333334444444444445555555555556666",
			Name:   "/host-net-app",
			Config: ContainerConfig{Hostname: "devbox"},
			Mounts: []MountPoint{{Type: "bind", Source: "/host-only", Destination: "/app"}},
		},
		{
			ID:     "aaaa1111bbbb2222cccc3333dddd4444eeee5555ffff66667777888899990000",
			Name:   "/backrest",
			Config: ContainerConfig{Hostname: "backrest"},
			Mounts: []MountPoint{
				{Type: "bind", Source: "/srv", Destination: "/userdata"},
				{Type: "bind", Source: "/srv/immich", Destination: "/immich"},
				{Type: "tmpfs", Source: "", Destination: "/tmp"},
			},
		},
	}

	// Host install with hostname matching a network_mode:host container must NOT match.
	inCont, mappings := detectSelfContainerWith(false, "", "devbox", containers)
	if inCont || len(mappings) != 0 {
		t.Fatalf("expected host install not to match container, got inCont=%v mappings=%v", inCont, mappings)
	}

	// Containerized match via cgroup ID sorts longest HostSource first.
	inCont, mappings = detectSelfContainerWith(true, "aaaa1111bbbb2222cccc3333dddd4444eeee5555ffff66667777888899990000", "other", containers)
	if !inCont || len(mappings) != 2 {
		t.Fatalf("expected 2 mappings, got inCont=%v mappings=%+v", inCont, mappings)
	}
	if mappings[0].HostSource != "/srv/immich" || mappings[1].HostSource != "/srv" {
		t.Errorf("unexpected mapping sort order: %+v", mappings)
	}

	// Containerized fallback by hostname when cgroup ID unavailable.
	inCont, mappings = detectSelfContainerWith(true, "", "backrest", containers)
	if !inCont || len(mappings) != 2 {
		t.Fatalf("expected hostname match inside container, got inCont=%v mappings=%+v", inCont, mappings)
	}
}

func TestClassifyMount(t *testing.T) {
	alwaysReadable := func(string) bool { return true }
	neverReadable := func(string) bool { return false }

	mappings := []PathMapping{
		{HostSource: "/srv/app", ContainerDest: "/userdata/app"},
	}

	t.Run("tmpfs is unavailable and not recommended", func(t *testing.T) {
		got := ClassifyMount(MountPoint{Type: "tmpfs", Destination: "/run"}, false, nil, alwaysReadable)
		if got.AccessMode != v1.DockerMount_ACCESS_UNAVAILABLE || got.Recommended || got.SkipReason != "tmpfs" {
			t.Fatalf("unexpected mount classification: %+v", got)
		}
	})

	t.Run("docker socket is not recommended", func(t *testing.T) {
		got := ClassifyMount(MountPoint{
			Type:        "bind",
			Source:      "/var/run/docker.sock",
			Destination: "/var/run/docker.sock",
			RW:          false,
		}, false, nil, alwaysReadable)
		if got.Recommended || got.SkipReason != "socket" {
			t.Fatalf("expected socket skip reason, got %+v", got)
		}
	})

	t.Run("system path is not recommended", func(t *testing.T) {
		got := ClassifyMount(MountPoint{
			Type:        "bind",
			Source:      "/etc/localtime",
			Destination: "/etc/localtime",
			RW:          false,
		}, false, nil, alwaysReadable)
		if got.Recommended || got.SkipReason != "system path" {
			t.Fatalf("expected system path skip reason, got %+v", got)
		}
	})

	t.Run("read-only bind is not recommended", func(t *testing.T) {
		got := ClassifyMount(MountPoint{
			Type:        "bind",
			Source:      "/srv/app/config.yml",
			Destination: "/app/config.yml",
			RW:          false,
		}, true, mappings, alwaysReadable)
		if got.Recommended || got.SkipReason != "read-only" || got.AccessMode != v1.DockerMount_ACCESS_DIRECT {
			t.Fatalf("unexpected ro bind classification: %+v", got)
		}
	})

	t.Run("unreadable volume falls back to Docker Archive", func(t *testing.T) {
		got := ClassifyMount(MountPoint{
			Type:        "volume",
			Name:        "pgdata",
			Source:      "/var/lib/docker/volumes/pgdata/_data",
			Destination: "/var/lib/postgresql/data",
			RW:          true,
		}, false, nil, neverReadable)
		if !got.Recommended || got.AccessMode != v1.DockerMount_ACCESS_DOCKER_ARCHIVE || got.ResolvedPath != "" {
			t.Fatalf("expected archive fallback, got %+v", got)
		}
	})

	t.Run("mapped rw bind resolves directly", func(t *testing.T) {
		got := ClassifyMount(MountPoint{
			Type:        "bind",
			Source:      "/srv/app/data",
			Destination: "/data",
			RW:          true,
		}, true, mappings, alwaysReadable)
		if !got.Recommended || got.AccessMode != v1.DockerMount_ACCESS_DIRECT || got.ResolvedPath != "/userdata/app/data" {
			t.Fatalf("expected direct translated path, got %+v", got)
		}
	})
}

func TestIsDatabaseImage(t *testing.T) {
	cases := []struct {
		image string
		want  bool
	}{
		{"postgres:16-alpine", true},
		{"ghcr.io/immich-app/postgres:14-vectorchord@sha256:1234", true},
		{"localhost:5000/redis:7", true},
		{"mariadb:11", true},
		{"mongo:7", true},
		{"nginx:latest", false},
		{"ghcr.io/garethgeorge/backrest:latest", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsDatabaseImage(tc.image); got != tc.want {
			t.Errorf("IsDatabaseImage(%q) = %v, want %v", tc.image, got, tc.want)
		}
	}
}

func TestSelectEffectiveMounts(t *testing.T) {
	mounts := []*v1.DockerMount{
		{Destination: "/data", Recommended: true, AccessMode: v1.DockerMount_ACCESS_DIRECT, ResolvedPath: "/srv/data"},
		{Destination: "/cache", Recommended: true, AccessMode: v1.DockerMount_ACCESS_DOCKER_ARCHIVE},
		{Destination: "/ro-cfg", Recommended: false, AccessMode: v1.DockerMount_ACCESS_DIRECT, ResolvedPath: "/srv/ro"},
		{Destination: "/tmp", Recommended: false, AccessMode: v1.DockerMount_ACCESS_UNAVAILABLE},
	}

	autoGot := SelectEffectiveMounts(&v1.DockerContainerTarget{
		AutoSyncMounts:            true,
		ExcludedMountDestinations: []string{"/cache"},
		MountDestinations:         []string{"/ro-cfg"},
	}, mounts)
	if len(autoGot) != 2 || autoGot[0].Destination != "/data" || autoGot[1].Destination != "/ro-cfg" {
		t.Fatalf("unexpected auto-sync selection: %+v", autoGot)
	}

	manualGot := SelectEffectiveMounts(&v1.DockerContainerTarget{
		AutoSyncMounts:    false,
		MountDestinations: []string{"/cache", "/tmp"},
	}, mounts)
	if len(manualGot) != 1 || manualGot[0].Destination != "/cache" {
		t.Fatalf("unexpected manual selection: %+v", manualGot)
	}
}
