package docker

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	v1 "github.com/garethgeorge/backrest/gen/go/v1"
)

// PathMapping maps a host filesystem path prefix to a mount path inside Backrest's own container.
type PathMapping struct {
	HostSource    string
	ContainerDest string
}

var hexContainerIDRegexp = regexp.MustCompile(`([a-f0-9]{64})`)

// DetectSelfContainer reports whether Backrest appears to be running inside a Docker/Podman
// container and returns host-to-container mount mappings from its own container inspect record.
func DetectSelfContainer(containers []ContainerInspect) (bool, []PathMapping) {
	inContainerEnv := fileExists("/.dockerenv") || fileExists("/run/.containerenv")
	selfID := readSelfContainerID()
	hostname, _ := os.Hostname()
	return detectSelfContainerWith(inContainerEnv, selfID, hostname, containers)
}

func detectSelfContainerWith(inContainerEnv bool, selfID, hostname string, containers []ContainerInspect) (bool, []PathMapping) {
	if !inContainerEnv && selfID == "" {
		return false, nil
	}

	var matched *ContainerInspect
	if selfID != "" {
		for i := range containers {
			if containers[i].ID == selfID || strings.HasPrefix(containers[i].ID, selfID) {
				matched = &containers[i]
				break
			}
		}
	}
	if matched == nil && inContainerEnv && hostname != "" {
		for i := range containers {
			if ShortID(containers[i].ID) == hostname ||
				(containers[i].Config.Hostname != "" && containers[i].Config.Hostname == hostname) {
				matched = &containers[i]
				break
			}
		}
	}

	// Returning true with empty mappings when Backrest is inside a container we
	// couldn't match prevents TranslateHostPath from falling back to host paths.
	if matched == nil {
		return true, nil
	}

	var mappings []PathMapping
	for _, mp := range matched.Mounts {
		if (mp.Type != "bind" && mp.Type != "volume") || mp.Source == "" || mp.Destination == "" {
			continue
		}
		mappings = append(mappings, PathMapping{
			HostSource:    filepath.Clean(mp.Source),
			ContainerDest: filepath.Clean(mp.Destination),
		})
	}

	sort.Slice(mappings, func(i, j int) bool {
		if len(mappings[i].HostSource) != len(mappings[j].HostSource) {
			return len(mappings[i].HostSource) > len(mappings[j].HostSource)
		}
		return mappings[i].HostSource < mappings[j].HostSource
	})

	return true, mappings
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func readSelfContainerID() string {
	for _, procFile := range []string{"/proc/self/cgroup", "/proc/self/mountinfo"} {
		data, err := os.ReadFile(procFile)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, "docker") || strings.Contains(line, "containerd") || strings.Contains(line, "libpod") {
				if m := hexContainerIDRegexp.FindString(line); m != "" {
					return m
				}
			}
		}
	}
	return ""
}

// TranslateHostPath maps a Docker host path into Backrest's filesystem namespace.
// When Backrest runs directly on the host (inContainer == false), the cleaned host path is returned.
func TranslateHostPath(hostPath string, inContainer bool, mappings []PathMapping) (string, bool) {
	if strings.TrimSpace(hostPath) == "" {
		return "", false
	}
	cleanHost := filepath.Clean(hostPath)
	if !inContainer {
		return cleanHost, true
	}

	for _, m := range mappings {
		src := filepath.Clean(m.HostSource)
		dst := filepath.Clean(m.ContainerDest)
		if src == "/" {
			rel := strings.TrimPrefix(cleanHost, "/")
			return filepath.Join(dst, rel), true
		}
		if cleanHost == src {
			return dst, true
		}
		if strings.HasPrefix(cleanHost, src+"/") {
			rel := strings.TrimPrefix(cleanHost, src+"/")
			return filepath.Join(dst, rel), true
		}
	}
	return "", false
}

// ProbeReadable reports whether p exists and can be opened for reading by the current user.
func ProbeReadable(p string) bool {
	if _, err := os.Stat(p); err != nil {
		return false
	}
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

var exactSystemPaths = map[string]bool{
	"/etc/localtime":   true,
	"/etc/timezone":    true,
	"/etc/hosts":       true,
	"/etc/resolv.conf": true,
	"/proc":            true,
	"/sys":             true,
	"/dev":             true,
}

func isSystemMountPath(dest, src string) bool {
	for _, raw := range []string{dest, src} {
		if raw == "" {
			continue
		}
		clean := path.Clean("/" + strings.TrimPrefix(raw, "/"))
		if exactSystemPaths[clean] {
			return true
		}
		for _, prefix := range []string{"/proc/", "/sys/", "/dev/"} {
			if strings.HasPrefix(clean, prefix) {
				return true
			}
		}
	}
	return false
}

// ClassifyMount determines recommendation status and how Backrest can read a container mount.
func ClassifyMount(m MountPoint, inContainer bool, mappings []PathMapping, probe func(string) bool) *v1.DockerMount {
	if probe == nil {
		probe = ProbeReadable
	}

	out := &v1.DockerMount{
		Type:        m.Type,
		Name:        m.Name,
		Source:      m.Source,
		Destination: m.Destination,
		Rw:          m.RW,
		Recommended: true,
	}

	switch {
	case m.Type == "tmpfs":
		out.AccessMode = v1.DockerMount_ACCESS_UNAVAILABLE
		out.Recommended = false
		out.SkipReason = "tmpfs"
		return out
	case strings.HasSuffix(m.Source, ".sock") || strings.HasSuffix(m.Destination, ".sock"):
		out.Recommended = false
		out.SkipReason = "socket"
	case isSystemMountPath(m.Destination, m.Source):
		out.Recommended = false
		out.SkipReason = "system path"
	case m.Type == "bind" && !m.RW:
		out.Recommended = false
		out.SkipReason = "read-only"
	}

	if translated, ok := TranslateHostPath(m.Source, inContainer, mappings); ok && probe(translated) {
		out.AccessMode = v1.DockerMount_ACCESS_DIRECT
		out.ResolvedPath = translated
		return out
	}

	if m.Type == "volume" || m.Type == "bind" {
		out.AccessMode = v1.DockerMount_ACCESS_DOCKER_ARCHIVE
		return out
	}

	out.AccessMode = v1.DockerMount_ACCESS_UNAVAILABLE
	return out
}

var databaseImageNames = map[string]bool{
	"postgres":    true,
	"postgis":     true,
	"timescaledb": true,
	"pgvector":    true,
	"mariadb":     true,
	"mysql":       true,
	"percona":     true,
	"mongo":       true,
	"mongodb":     true,
	"redis":       true,
	"valkey":      true,
	"keydb":       true,
	"influxdb":    true,
	"clickhouse":  true,
	"couchdb":     true,
	"neo4j":       true,
	"cockroach":   true,
	"mssql":       true,
}

// IsDatabaseImage checks if a container image name refers to a well-known database engine.
func IsDatabaseImage(image string) bool {
	ref := strings.TrimSpace(image)
	if ref == "" {
		return false
	}
	if withoutDigest, _, ok := strings.Cut(ref, "@"); ok {
		ref = withoutDigest
	}
	base := path.Base(ref)
	if name, _, ok := strings.Cut(base, ":"); ok {
		base = name
	}
	return databaseImageNames[strings.ToLower(base)]
}

// SelectEffectiveMounts filters classified mounts according to a container target configuration.
func SelectEffectiveMounts(cfg *v1.DockerContainerTarget, mounts []*v1.DockerMount) []*v1.DockerMount {
	if cfg == nil {
		return nil
	}

	included := make(map[string]bool, len(cfg.MountDestinations))
	for _, d := range cfg.MountDestinations {
		included[d] = true
	}
	excluded := make(map[string]bool, len(cfg.ExcludedMountDestinations))
	for _, d := range cfg.ExcludedMountDestinations {
		excluded[d] = true
	}

	var selected []*v1.DockerMount
	for _, mt := range mounts {
		if mt.AccessMode == v1.DockerMount_ACCESS_UNAVAILABLE || mt.AccessMode == v1.DockerMount_ACCESS_UNKNOWN {
			continue
		}
		if cfg.AutoSyncMounts {
			if excluded[mt.Destination] {
				continue
			}
			if mt.Recommended || included[mt.Destination] {
				selected = append(selected, mt)
			}
			continue
		}
		if included[mt.Destination] {
			selected = append(selected, mt)
		}
	}

	slices.SortFunc(selected, func(a, b *v1.DockerMount) int {
		return strings.Compare(a.Destination, b.Destination)
	})
	return selected
}
