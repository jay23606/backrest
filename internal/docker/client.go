package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// ErrContainerNotFound is returned when the Docker Engine API responds with 404 for a container.
var ErrContainerNotFound = errors.New("docker container not found")

// VersionInfo models the subset of Docker's GET /version response needed for diagnostics.
type VersionInfo struct {
	Version    string `json:"Version"`
	APIVersion string `json:"ApiVersion"`
	OS         string `json:"Os"`
	Arch       string `json:"Arch"`
}

// ContainerSummary models an entry from GET /containers/json.
type ContainerSummary struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Image  string            `json:"Image"`
	State  string            `json:"State"`
	Status string            `json:"Status"`
	Labels map[string]string `json:"Labels"`
	Mounts []MountPoint      `json:"Mounts"`
}

// ContainerInspect models the subset of GET /containers/{id}/json used by Backrest.
type ContainerInspect struct {
	ID     string          `json:"Id"`
	Name   string          `json:"Name"`
	State  ContainerState  `json:"State"`
	Config ContainerConfig `json:"Config"`
	Mounts []MountPoint    `json:"Mounts"`
}

// ContainerState holds container runtime state from inspect.
type ContainerState struct {
	Status     string `json:"Status"`
	Running    bool   `json:"Running"`
	Paused     bool   `json:"Paused"`
	Restarting bool   `json:"Restarting"`
	OOMKilled  bool   `json:"OOMKilled"`
	Dead       bool   `json:"Dead"`
	ExitCode   int    `json:"ExitCode"`
}

// ContainerConfig holds container config metadata from inspect.
type ContainerConfig struct {
	Hostname string            `json:"Hostname"`
	Image    string            `json:"Image"`
	Labels   map[string]string `json:"Labels"`
}

// MountPoint models a container mount entry from Docker summary or inspect payloads.
type MountPoint struct {
	Type        string `json:"Type"`
	Name        string `json:"Name"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
	Driver      string `json:"Driver"`
	Mode        string `json:"Mode"`
	RW          bool   `json:"RW"`
	Propagation string `json:"Propagation"`
}

// Client is a minimal, strictly read-only HTTP client for the Docker Engine API.
type Client struct {
	httpClient   *http.Client
	streamClient *http.Client
	baseURL      string
	initErr      error
}

// NewClientFromEnv constructs a Client configured from DOCKER_HOST or the platform default Unix socket.
func NewClientFromEnv() *Client {
	host := strings.TrimSpace(os.Getenv("DOCKER_HOST"))
	if host == "" {
		if runtime.GOOS == "windows" {
			return &Client{initErr: errors.New("DOCKER_HOST is not configured (set a tcp:// or http:// Docker Engine endpoint on Windows)")}
		}
		host = "unix:///var/run/docker.sock"
	}

	if strings.HasPrefix(host, "unix://") {
		sockPath := strings.TrimPrefix(host, "unix://")
		if sockPath == "" {
			return &Client{initErr: fmt.Errorf("invalid DOCKER_HOST %q: empty unix socket path", host)}
		}
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", sockPath)
			},
			ResponseHeaderTimeout: 30 * time.Second,
		}
		return &Client{
			httpClient:   &http.Client{Transport: tr, Timeout: 30 * time.Second},
			streamClient: &http.Client{Transport: tr},
			baseURL:      "http://docker",
		}
	}

	normalized := host
	if strings.HasPrefix(host, "tcp://") {
		normalized = "http://" + strings.TrimPrefix(host, "tcp://")
	}
	u, err := url.Parse(normalized)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return &Client{initErr: fmt.Errorf("unsupported DOCKER_HOST %q", host)}
	}

	tr := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	baseURL := strings.TrimRight(u.String(), "/")
	return &Client{
		httpClient:   &http.Client{Transport: tr, Timeout: 30 * time.Second},
		streamClient: &http.Client{Transport: tr},
		baseURL:      baseURL,
	}
}

// NewClientWithHTTP builds a Client backed by an injected *http.Client and base URL (intended for tests).
func NewClientWithHTTP(httpClient *http.Client, baseURL string) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		httpClient:   httpClient,
		streamClient: httpClient,
		baseURL:      strings.TrimRight(baseURL, "/"),
	}
}

// NormalizeContainerName strips any leading '/' from a Docker container name.
func NormalizeContainerName(name string) string {
	return strings.TrimPrefix(strings.TrimSpace(name), "/")
}

// ShortID returns the 12-character short Docker ID prefix when available.
func ShortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// Ping verifies connectivity to the Docker daemon and retrieves version info.
func (c *Client) Ping(ctx context.Context) (*VersionInfo, error) {
	var info VersionInfo
	if err := c.getJSON(ctx, "/version", &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// ListContainers returns all containers when all is true, or running containers otherwise.
func (c *Client) ListContainers(ctx context.Context, all bool) ([]ContainerSummary, error) {
	var containers []ContainerSummary
	path := "/containers/json?all=" + strconv.FormatBool(all)
	if err := c.getJSON(ctx, path, &containers); err != nil {
		return nil, err
	}
	return containers, nil
}

// InspectContainer returns detailed inspection metadata for a container ID or name.
func (c *Client) InspectContainer(ctx context.Context, idOrName string) (*ContainerInspect, error) {
	var inspect ContainerInspect
	endpoint := "/containers/" + url.PathEscape(NormalizeContainerName(idOrName)) + "/json"
	if err := c.getJSON(ctx, endpoint, &inspect); err != nil {
		return nil, err
	}
	return &inspect, nil
}

// ArchivePath streams a tar archive of containerPath from the given container via GET /containers/{id}/archive.
func (c *Client) ArchivePath(ctx context.Context, idOrName string, containerPath string) (io.ReadCloser, error) {
	if c.initErr != nil {
		return nil, c.initErr
	}
	endpoint := c.baseURL + "/containers/" + url.PathEscape(NormalizeContainerName(idOrName)) +
		"/archive?path=" + url.QueryEscape(containerPath)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.streamClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, decodeAPIError(resp)
	}
	return resp.Body, nil
}

func (c *Client) getJSON(ctx context.Context, reqPath string, out any) error {
	if c.initErr != nil {
		return c.initErr
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+reqPath, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeAPIError(resp)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return fmt.Errorf("decode docker response for %s: %w", reqPath, err)
		}
	}
	return nil
}

func decodeAPIError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024))
	var apiErr struct {
		Message string `json:"message"`
	}
	msg := strings.TrimSpace(string(body))
	if err := json.Unmarshal(body, &apiErr); err == nil && apiErr.Message != "" {
		msg = apiErr.Message
	}
	if resp.StatusCode == http.StatusNotFound {
		if msg != "" {
			return fmt.Errorf("%w: %s", ErrContainerNotFound, msg)
		}
		return ErrContainerNotFound
	}
	if msg == "" {
		return fmt.Errorf("docker API HTTP %d", resp.StatusCode)
	}
	return fmt.Errorf("docker API HTTP %d: %s", resp.StatusCode, msg)
}
