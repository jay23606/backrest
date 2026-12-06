package docker

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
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

	insp, err := client.InspectContainer(ctx, "//pg")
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

	for _, bad := range []string{"", ".", "..", "a/b", "my container"} {
		if _, err := client.InspectContainer(ctx, bad); err == nil {
			t.Errorf("expected InspectContainer(%q) error, got nil", bad)
		}
	}

	for _, m := range seenMethods {
		if m != http.MethodGet {
			t.Errorf("expected only GET calls, got %s", m)
		}
	}
	if len(seenPaths) != 4 {
		t.Errorf("expected 4 requests, got %d (%v)", len(seenPaths), seenPaths)
	}
}

func TestClientWatchContainerEvents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/events" {
			if r.Method != http.MethodGet {
				t.Fatalf("expected GET on /events, got %s", r.Method)
			}
			var filters map[string][]string
			if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters); err != nil {
				t.Fatalf("invalid filters query: %v", err)
			}
			if len(filters["type"]) != 1 || filters["type"][0] != "container" {
				t.Fatalf("unexpected container event filter: %+v", filters)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{\"Type\":\"container\",\"Action\":\"start\"}\n\n{\"Type\":\"container\",\"Action\":\"die\"}\n"))
			return
		}
		if r.URL.Path == "/forbidden/events" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"forbidden"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client := NewClientWithHTTP(srv.Client(), srv.URL)
	var mu sync.Mutex
	count := 0
	err := client.WatchContainerEvents(context.Background(), func() {
		mu.Lock()
		count++
		mu.Unlock()
	})
	if !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF when event stream ends, got %v", err)
	}
	if count != 2 {
		t.Fatalf("expected 2 events delivered, got %d", count)
	}

	forbiddenClient := NewClientWithHTTP(srv.Client(), srv.URL+"/forbidden")
	err = forbiddenClient.WatchContainerEvents(context.Background(), nil)
	if !errors.Is(err, ErrEventsUnsupported) {
		t.Fatalf("expected ErrEventsUnsupported on 403, got %v", err)
	}
}

func TestClientLifecycleEndpoints(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("expected POST, got %s", r.Method)
		}
		switch r.URL.Path {
		case "/containers/pg/stop":
			if got := r.URL.Query().Get("t"); got != "15" {
				t.Fatalf("expected stop timeout 15, got %q", got)
			}
			w.WriteHeader(http.StatusNoContent)
		case "/containers/pg/start":
			w.WriteHeader(http.StatusNotModified)
		case "/containers/pg/pause":
			w.WriteHeader(http.StatusNoContent)
		case "/containers/pg/unpause":
			w.WriteHeader(http.StatusNoContent)
		case "/containers/ro/stop":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"read-only socket"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewClientWithHTTP(srv.Client(), srv.URL)
	ctx := context.Background()

	if err := client.StopContainer(ctx, "/pg", 15); err != nil {
		t.Fatalf("StopContainer error = %v", err)
	}
	if err := client.StartContainer(ctx, "pg"); err != nil {
		t.Fatalf("StartContainer error = %v", err)
	}
	if err := client.PauseContainer(ctx, "pg"); err != nil {
		t.Fatalf("PauseContainer error = %v", err)
	}
	if err := client.UnpauseContainer(ctx, "pg"); err != nil {
		t.Fatalf("UnpauseContainer error = %v", err)
	}
	if err := client.StopContainer(ctx, "ro", 0); err == nil {
		t.Fatal("expected error for 403 stop")
	}
	if err := client.StopContainer(ctx, "..", 5); err == nil {
		t.Fatal("expected error for .. container name")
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

func TestNewClientFromEnvTLSAndSchemes(t *testing.T) {
	t.Run("rejects unsupported scheme", func(t *testing.T) {
		t.Setenv("DOCKER_HOST", "ssh://user@example.com")
		t.Setenv("DOCKER_TLS_VERIFY", "")
		client := NewClientFromEnv()
		if _, err := client.Ping(context.Background()); err == nil {
			t.Fatal("expected error for unsupported ssh:// DOCKER_HOST")
		}
	})

	t.Run("requires valid certs when DOCKER_TLS_VERIFY is set", func(t *testing.T) {
		t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:2376")
		t.Setenv("DOCKER_TLS_VERIFY", "1")
		t.Setenv("DOCKER_CERT_PATH", t.TempDir())
		client := NewClientFromEnv()
		if client.initErr == nil {
			t.Fatal("expected initErr when DOCKER_TLS_VERIFY=1 has missing ca.pem")
		}
	})

	t.Run("switches tcp to https when valid ca.pem present", func(t *testing.T) {
		certDir := t.TempDir()
		writeSelfSignedCA(t, filepath.Join(certDir, "ca.pem"))

		t.Setenv("DOCKER_HOST", "tcp://docker.example:2376")
		t.Setenv("DOCKER_TLS_VERIFY", "1")
		t.Setenv("DOCKER_CERT_PATH", certDir)
		client := NewClientFromEnv()
		if client.initErr != nil {
			t.Fatalf("unexpected initErr: %v", client.initErr)
		}
		if client.baseURL != "https://docker.example:2376" {
			t.Fatalf("expected https baseURL, got %q", client.baseURL)
		}
	})
}

func writeSelfSignedCA(t *testing.T, path string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(path, pemBytes, 0644); err != nil {
		t.Fatal(err)
	}
}

func TestHelpers(t *testing.T) {
	if got := NormalizeContainerName(" //my-app "); got != "my-app" {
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
