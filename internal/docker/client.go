package docker

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ErrContainerNotFound is returned when the Docker Engine API responds with 404 for a container.
var ErrContainerNotFound = errors.New("docker container not found")

// ErrEventsUnsupported is returned when the Docker daemon or socket proxy forbids or lacks /events.
var ErrEventsUnsupported = errors.New("docker events endpoint unavailable")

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

// Client is a minimal HTTP client for the Docker Engine API.
// Discovery and monitoring paths use strictly read-only GET endpoints;
// POST lifecycle methods are invoked solely by explicit Docker hook configurations.
type Client struct {
	httpClient  *http.Client
	eventClient *http.Client
	baseURL     string
	initErr     error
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
		dialUnix := func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", sockPath)
		}
		apiTr := &http.Transport{
			DialContext:           dialUnix,
			ResponseHeaderTimeout: 30 * time.Second,
		}
		longTr := &http.Transport{
			DialContext: dialUnix,
		}
		return &Client{
			httpClient:  &http.Client{Transport: apiTr, Timeout: 30 * time.Second},
			eventClient: &http.Client{Transport: longTr},
			baseURL:     "http://docker",
		}
	}

	tlsVerify := strings.TrimSpace(os.Getenv("DOCKER_TLS_VERIFY"))
	tlsEnabled := tlsVerify != "" && tlsVerify != "0"

	normalized := host
	if strings.HasPrefix(host, "tcp://") {
		scheme := "http://"
		if tlsEnabled {
			scheme = "https://"
		}
		normalized = scheme + strings.TrimPrefix(host, "tcp://")
	}
	u, err := url.Parse(normalized)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return &Client{initErr: fmt.Errorf("unsupported DOCKER_HOST %q", host)}
	}

	var tlsCfg *tls.Config
	if tlsEnabled {
		tlsCfg, err = loadDockerTLSConfig()
		if err != nil {
			return &Client{initErr: fmt.Errorf("configure Docker TLS: %w", err)}
		}
	}

	dialTCP := (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	apiTr := &http.Transport{
		DialContext:           dialTCP,
		ResponseHeaderTimeout: 30 * time.Second,
		TLSClientConfig:       tlsCfg,
	}
	longTr := &http.Transport{
		DialContext:     dialTCP,
		TLSClientConfig: tlsCfg,
	}
	baseURL := strings.TrimRight(u.String(), "/")
	return &Client{
		httpClient:  &http.Client{Transport: apiTr, Timeout: 30 * time.Second},
		eventClient: &http.Client{Transport: longTr},
		baseURL:     baseURL,
	}
}

func loadDockerTLSConfig() (*tls.Config, error) {
	certDir := strings.TrimSpace(os.Getenv("DOCKER_CERT_PATH"))
	if certDir == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return nil, errors.New("DOCKER_TLS_VERIFY is set but DOCKER_CERT_PATH is empty and home directory is unavailable")
		}
		certDir = filepath.Join(home, ".docker")
	}

	caPath := filepath.Join(certDir, "ca.pem")
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("read CA certificate %q: %w", caPath, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("parse CA certificate %q: no valid certificates found", caPath)
	}

	cfg := &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}

	certPath := filepath.Join(certDir, "cert.pem")
	keyPath := filepath.Join(certDir, "key.pem")
	_, certErr := os.Stat(certPath)
	_, keyErr := os.Stat(keyPath)
	if certErr == nil || keyErr == nil {
		cert, err := tls.LoadX509KeyPair(certPath, keyPath)
		if err != nil {
			return nil, fmt.Errorf("load client keypair (%q, %q): %w", certPath, keyPath, err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}

	return cfg, nil
}

// NewClientWithHTTP builds a Client backed by an injected *http.Client and base URL (intended for tests).
func NewClientWithHTTP(httpClient *http.Client, baseURL string) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	evClient := *httpClient
	evClient.Timeout = 0
	return &Client{
		httpClient:  httpClient,
		eventClient: &evClient,
		baseURL:     strings.TrimRight(baseURL, "/"),
	}
}

// NormalizeContainerName strips any leading '/' characters from a Docker container name.
func NormalizeContainerName(name string) string {
	return strings.TrimLeft(strings.TrimSpace(name), "/")
}

func validateContainerRef(idOrName string) (string, error) {
	ref := NormalizeContainerName(idOrName)
	if ref == "" || ref == "." || ref == ".." || strings.ContainsAny(ref, "/\\ \t\r\n") {
		return "", fmt.Errorf("invalid docker container reference %q", idOrName)
	}
	return ref, nil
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
	reqPath := "/containers/json?all=" + strconv.FormatBool(all)
	if err := c.getJSON(ctx, reqPath, &containers); err != nil {
		return nil, err
	}
	return containers, nil
}

// InspectContainer returns detailed inspection metadata for a container ID or name.
func (c *Client) InspectContainer(ctx context.Context, idOrName string) (*ContainerInspect, error) {
	ref, err := validateContainerRef(idOrName)
	if err != nil {
		return nil, err
	}
	var inspect ContainerInspect
	endpoint := "/containers/" + url.PathEscape(ref) + "/json"
	if err := c.getJSON(ctx, endpoint, &inspect); err != nil {
		return nil, err
	}
	return &inspect, nil
}

// WatchContainerEvents streams container lifecycle events from GET /events and calls onEvent on each event line.
// It returns ErrEventsUnsupported when /events returns 403, 404, or 405, and io.EOF if the stream closes cleanly.
func (c *Client) WatchContainerEvents(ctx context.Context, onEvent func()) error {
	if c.initErr != nil {
		return c.initErr
	}
	const filtersJSON = `{"type":["container"],"event":["create","destroy","start","stop","die","rename","update"]}`
	reqPath := "/events?filters=" + url.QueryEscape(filtersJSON)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+reqPath, nil)
	if err != nil {
		return err
	}

	evClient := c.eventClient
	if evClient == nil {
		evClient = c.httpClient
	}
	resp, err := evClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return fmt.Errorf("%w: %v", ErrEventsUnsupported, decodeAPIError(resp))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeAPIError(resp)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 16*1024), 256*1024)
	for scanner.Scan() {
		if strings.TrimSpace(scanner.Text()) == "" {
			continue
		}
		if onEvent != nil {
			onEvent()
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return io.EOF
}

// StopContainer gracefully stops a container using POST /containers/{id}/stop.
func (c *Client) StopContainer(ctx context.Context, idOrName string, timeoutSeconds int) error {
	ref, err := validateContainerRef(idOrName)
	if err != nil {
		return err
	}
	if timeoutSeconds <= 0 {
		timeoutSeconds = 10
	}
	callTimeout := max(30*time.Second, time.Duration(timeoutSeconds)*time.Second+15*time.Second)
	endpoint := "/containers/" + url.PathEscape(ref) + "/stop?t=" + strconv.Itoa(timeoutSeconds)
	return c.postEmpty(ctx, endpoint, callTimeout, http.StatusNoContent, http.StatusNotModified)
}

// StartContainer starts a stopped container using POST /containers/{id}/start.
func (c *Client) StartContainer(ctx context.Context, idOrName string) error {
	ref, err := validateContainerRef(idOrName)
	if err != nil {
		return err
	}
	endpoint := "/containers/" + url.PathEscape(ref) + "/start"
	return c.postEmpty(ctx, endpoint, 30*time.Second, http.StatusNoContent, http.StatusNotModified)
}

// PauseContainer pauses a running container using POST /containers/{id}/pause.
func (c *Client) PauseContainer(ctx context.Context, idOrName string) error {
	ref, err := validateContainerRef(idOrName)
	if err != nil {
		return err
	}
	endpoint := "/containers/" + url.PathEscape(ref) + "/pause"
	return c.postEmpty(ctx, endpoint, 30*time.Second, http.StatusNoContent)
}

// UnpauseContainer unpauses a paused container using POST /containers/{id}/unpause.
func (c *Client) UnpauseContainer(ctx context.Context, idOrName string) error {
	ref, err := validateContainerRef(idOrName)
	if err != nil {
		return err
	}
	endpoint := "/containers/" + url.PathEscape(ref) + "/unpause"
	return c.postEmpty(ctx, endpoint, 30*time.Second, http.StatusNoContent)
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

func (c *Client) postEmpty(ctx context.Context, reqPath string, timeout time.Duration, acceptStatuses ...int) error {
	if c.initErr != nil {
		return c.initErr
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, c.baseURL+reqPath, nil)
	if err != nil {
		return err
	}
	client := c.eventClient
	if client == nil {
		client = c.httpClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if slices.Contains(acceptStatuses, resp.StatusCode) {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	err = decodeAPIError(resp)
	if resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w (Docker lifecycle actions require read-write Docker socket access)", err)
	}
	return err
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
