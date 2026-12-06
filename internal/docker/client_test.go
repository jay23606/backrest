package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestClientReadOnlyEndpoints(t *testing.T) {
	var seenMethods []string
	var seenPaths []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethods = append(seenMethods, r.Method)
		seenPaths = append(seenPaths, r.URL.RequestURI())
		if r.Method != http.MethodGet {
			t.Fatalf("unexpected non-GET HTTP method %s", r.Method)
		}

		switch r.URL.Path {
		case "/version":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Version":"29.9.3","ApiVersion":"1.48","Os":"linux","Arch":"amd64"}`))
		case "/containers/json":
			if r.URL.Query().Get("all") != "true" {
				t.Fatalf("expected all=true, got %q", r.URL.RawQuery)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"Id":"abcdef1234567890","Names":["/pg"],"Image":"postgres:16","State":"running","Status":"Up 2 hours"}]`))
		case "/containers/pg/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"abcdef1234567890","Name":"/pg","State":{"Status":"running","Running":true},"Config":{"Image":"postgres:16"},"Mounts":[]}`))
		case "/containers/missing/json":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such container: missing"}`))
		case "/containers/pg/archive":
			if r.URL.Query().Get("path") != "/var/lib/postgresql/data" {
				t.Fatalf("unexpected archive path query: %q", r.URL.Query().Get("path"))
			}
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			payload := []byte("PG_VERSION=16\n")
			_ = tw.WriteHeader(&tar.Header{Name: "data/", Mode: 0755, Typeflag: tar.TypeDir})
			_ = tw.WriteHeader(&tar.Header{Name: "data/PG_VERSION", Mode: 0644, Size: int64(len(payload)), Typeflag: tar.TypeReg})
			_, _ = tw.Write(payload)
			_ = tw.Close()
			_, _ = w.Write(buf.Bytes())
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client := NewClientWithHTTP(srv.Client(), srv.URL)
	ctx := context.Background()

	ver, err := client.Ping(ctx)
	if err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if ver.Version != "29.9.3" || ver.APIVersion != "1.48" {
		t.Fatalf("unexpected VersionInfo: %+v", ver)
	}

	list, err := client.ListContainers(ctx, true)
	if err != nil {
		t.Fatalf("ListContainers() error = %v", err)
	}
	if len(list) != 1 || NormalizeContainerName(list[0].Names[0]) != "pg" {
		t.Fatalf("unexpected ListContainers result: %+v", list)
	}

	insp, err := client.InspectContainer(ctx, "/pg")
	if err != nil {
		t.Fatalf("InspectContainer() error = %v", err)
	}
	if insp.ID != "abcdef1234567890" || !insp.State.Running {
		t.Fatalf("unexpected InspectContainer result: %+v", insp)
	}

	_, err = client.InspectContainer(ctx, "missing")
	if !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("expected ErrContainerNotFound, got %v", err)
	}

	rc, err := client.ArchivePath(ctx, "pg", "/var/lib/postgresql/data")
	if err != nil {
		t.Fatalf("ArchivePath() error = %v", err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("reading archive error = %v", err)
	}
	if len(data) == 0 {
		t.Fatal("expected non-empty tar stream")
	}

	for _, m := range seenMethods {
		if m != http.MethodGet {
			t.Errorf("expected only GET calls, got %s", m)
		}
	}
	if len(seenPaths) != 5 {
		t.Errorf("expected 5 requests, got %d (%v)", len(seenPaths), seenPaths)
	}
}

func TestNewClientFromEnvUnixSocket(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/version" {
				_, _ = w.Write([]byte(`{"Version":"27.0.0"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	t.Setenv("DOCKER_HOST", "unix://"+sockPath)
	client := NewClientFromEnv()
	ver, err := client.Ping(context.Background())
	if err != nil {
		t.Fatalf("Ping over unix socket failed: %v", err)
	}
	if ver.Version != "27.0.0" {
		t.Fatalf("got version %q, want 27.0.0", ver.Version)
	}
}

func TestNewClientFromEnvInvalidScheme(t *testing.T) {
	t.Setenv("DOCKER_HOST", "ssh://user@example.com")
	client := NewClientFromEnv()
	if _, err := client.Ping(context.Background()); err == nil {
		t.Fatal("expected error for unsupported ssh:// DOCKER_HOST")
	}
}

func TestHelpers(t *testing.T) {
	if got := NormalizeContainerName(" /my-app "); got != "my-app" {
		t.Errorf("NormalizeContainerName got %q, want my-app", got)
	}
	if got := ShortID("0123456789abcdef"); got != "0123456789ab" {
		t.Errorf("ShortID got %q, want 0123456789ab", got)
	}
	if got := ShortID("abc"); got != "abc" {
		t.Errorf("ShortID short input got %q, want abc", got)
	}
	if _, err := os.Stat("/definitely-nonexistent-backrest-socket"); !os.IsNotExist(err) {
		t.Skip("unexpected path existence")
	}
}
