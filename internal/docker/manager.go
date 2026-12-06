package docker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	v1 "github.com/garethgeorge/backrest/gen/go/v1"
	"github.com/garethgeorge/backrest/internal/config"
	"github.com/garethgeorge/backrest/internal/orchestrator/logging"
	"github.com/garethgeorge/backrest/internal/orchestrator/tasks"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

const defaultPollInterval = 30 * time.Second

// ConfigRefresher notifies the orchestrator when background Docker sync updates config.
type ConfigRefresher interface {
	RefreshConfig() error
}

// Manager polls the Docker Engine API, synchronizes configured Docker backup plans on diffs,
// serves container discovery to the UI, and prepares mounts (including archive staging) for backups.
type Manager struct {
	client        *Client
	configMgr     *config.ConfigManager
	refresher     ConfigRefresher
	dataDir       string
	pollInterval  time.Duration
	probeReadable func(string) bool
	selfDetect    func([]ContainerInspect) (bool, []PathMapping)

	syncMu        sync.Mutex
	lastSelfModno atomic.Int32
	prevAvailable *bool

	cacheMu       sync.RWMutex
	hasSynced     bool
	available     bool
	lastError     string
	serverVersion string
	lastSyncedMs  int64
	containers    []*v1.DockerContainer
}

var _ tasks.BackupPreparer = &Manager{}

// NewManager creates a Docker manager using the given client, config manager, optional refresher, and dataDir.
func NewManager(client *Client, configMgr *config.ConfigManager, refresher ConfigRefresher, dataDir string) *Manager {
	return &Manager{
		client:        client,
		configMgr:     configMgr,
		refresher:     refresher,
		dataDir:       dataDir,
		pollInterval:  defaultPollInterval,
		probeReadable: ProbeReadable,
		selfDetect:    DetectSelfContainer,
	}
}

// Run performs an initial discovery/sync pass and then polls Docker periodically and on external config changes.
func (m *Manager) Run(ctx context.Context) {
	_ = m.PollAndSync(ctx)

	var configWatchCh chan struct{}
	if m.configMgr != nil {
		configWatchCh = m.configMgr.OnChange.Subscribe()
		defer m.configMgr.OnChange.Unsubscribe(configWatchCh)
	}

	interval := m.pollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = m.PollAndSync(ctx)
		case <-configWatchCh:
			// Drain coalesced notifications, then skip if this event came from our own sync write.
			drainSignalChannel(configWatchCh)
			if m.configMgr != nil {
				if cfg, err := m.configMgr.Get(); err == nil && cfg.Modno != 0 && cfg.Modno == m.lastSelfModno.Load() {
					continue
				}
			}
			_ = m.PollAndSync(ctx)
		}
	}
}

func drainSignalChannel(ch chan struct{}) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// PollAndSync queries Docker, updates the discovery cache, and synchronizes configured Docker plans if changed.
func (m *Manager) PollAndSync(ctx context.Context) error {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()

	if m.client == nil {
		m.setUnavailable("docker client is not configured")
		return nil
	}

	version, err := m.client.Ping(ctx)
	if err != nil {
		m.setUnavailable(err.Error())
		return nil
	}

	containers, err := m.discoverContainers(ctx)
	if err != nil {
		m.setUnavailable(err.Error())
		return err
	}

	m.logAvailabilityTransition(true, version.Version, "")

	if err := m.syncConfiguredPlans(containers); err != nil {
		zap.L().Warn("failed to synchronize docker backup plans", zap.Error(err))
	}

	m.cacheMu.Lock()
	m.hasSynced = true
	m.available = true
	m.lastError = ""
	m.serverVersion = version.Version
	m.lastSyncedMs = time.Now().UnixMilli()
	m.containers = containers
	m.cacheMu.Unlock()

	return nil
}

func (m *Manager) setUnavailable(errMsg string) {
	m.logAvailabilityTransition(false, "", errMsg)
	m.cacheMu.Lock()
	m.hasSynced = true
	m.available = false
	m.lastError = errMsg
	m.serverVersion = ""
	m.lastSyncedMs = time.Now().UnixMilli()
	m.containers = nil
	m.cacheMu.Unlock()
}

func (m *Manager) logAvailabilityTransition(available bool, version string, errMsg string) {
	if m.prevAvailable != nil && *m.prevAvailable == available {
		return
	}
	val := available
	m.prevAvailable = &val
	if available {
		zap.L().Info("connected to docker daemon", zap.String("version", version))
	} else {
		zap.L().Debug("docker daemon unavailable", zap.String("reason", errMsg))
	}
}

func (m *Manager) discoverContainers(ctx context.Context) ([]*v1.DockerContainer, error) {
	summaries, err := m.client.ListContainers(ctx, true)
	if err != nil {
		return nil, err
	}

	inspects := make([]ContainerInspect, 0, len(summaries))
	summaryByID := make(map[string]ContainerSummary, len(summaries))
	for _, s := range summaries {
		summaryByID[s.ID] = s
		insp, err := m.client.InspectContainer(ctx, s.ID)
		if err != nil {
			if errors.Is(err, ErrContainerNotFound) {
				continue
			}
			return nil, err
		}
		inspects = append(inspects, *insp)
	}

	inContainer, mappings := m.selfDetect(inspects)

	out := make([]*v1.DockerContainer, 0, len(inspects))
	for _, insp := range inspects {
		summary := summaryByID[insp.ID]
		name := NormalizeContainerName(insp.Name)
		if name == "" && len(summary.Names) > 0 {
			name = NormalizeContainerName(summary.Names[0])
		}
		image := insp.Config.Image
		if image == "" {
			image = summary.Image
		}

		composeProject := insp.Config.Labels["com.docker.compose.project"]
		if composeProject == "" {
			composeProject = summary.Labels["com.docker.compose.project"]
		}
		composeService := insp.Config.Labels["com.docker.compose.service"]
		if composeService == "" {
			composeService = summary.Labels["com.docker.compose.service"]
		}

		mounts := make([]*v1.DockerMount, 0, len(insp.Mounts))
		for _, mp := range insp.Mounts {
			mounts = append(mounts, ClassifyMount(mp, inContainer, mappings, m.probeReadable))
		}
		slices.SortFunc(mounts, func(a, b *v1.DockerMount) int {
			return strings.Compare(a.Destination, b.Destination)
		})

		state := insp.State.Status
		if state == "" {
			state = summary.State
		}

		out = append(out, &v1.DockerContainer{
			Id:             insp.ID,
			Name:           name,
			Image:          image,
			State:          state,
			Status:         summary.Status,
			ComposeProject: composeProject,
			ComposeService: composeService,
			IsDatabase:     IsDatabaseImage(image),
			Mounts:         mounts,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].ComposeProject != out[j].ComposeProject {
			if out[i].ComposeProject == "" {
				return false
			}
			if out[j].ComposeProject == "" {
				return true
			}
			return out[i].ComposeProject < out[j].ComposeProject
		}
		return out[i].Name < out[j].Name
	})

	return out, nil
}

func (m *Manager) syncConfiguredPlans(containers []*v1.DockerContainer) error {
	if m.configMgr == nil {
		return nil
	}

	byName := make(map[string]*v1.DockerContainer, len(containers))
	for _, c := range containers {
		byName[NormalizeContainerName(c.Name)] = c
	}

	m.cacheMu.RLock()
	prevByName := make(map[string]*v1.DockerContainer, len(m.containers))
	for _, c := range m.containers {
		prevByName[NormalizeContainerName(c.Name)] = c
	}
	m.cacheMu.RUnlock()

	changed := false
	err := m.configMgr.Transform(func(cfg *v1.Config) (*v1.Config, error) {
		before := proto.Clone(cfg).(*v1.Config)

		for _, plan := range cfg.Plans {
			d := plan.GetDocker()
			if d == nil || len(d.Containers) == 0 {
				continue
			}

			foundCount := 0
			missingCount := 0
			var newFoundDirect []*v1.DockerMount
			var prevFoundDirect []*v1.DockerMount
			var prevMissingDirect []*v1.DockerMount

			for _, target := range d.Containers {
				if target == nil {
					continue
				}
				name := NormalizeContainerName(target.ContainerName)
				c, ok := byName[name]
				if !ok {
					missingCount++
					if prev, hadPrev := prevByName[name]; hadPrev {
						prevMissingDirect = append(prevMissingDirect, SelectEffectiveMounts(target, prev.Mounts)...)
					}
					continue
				}
				foundCount++
				effective := SelectEffectiveMounts(target, c.Mounts)
				newFoundDirect = append(newFoundDirect, effective...)
				if prev, hadPrev := prevByName[name]; hadPrev {
					prevFoundDirect = append(prevFoundDirect, SelectEffectiveMounts(target, prev.Mounts)...)
				}
				target.ComposeProject = c.ComposeProject
				target.ComposeService = c.ComposeService
			}

			if foundCount == 0 {
				// Leave missing container plans intact so offline/recreating containers never lose paths.
				continue
			}

			if missingCount == 0 {
				plan.Paths = collectDirectPaths(newFoundDirect)
				continue
			}

			// Partial match: preserve existing paths for missing containers while applying updates
			// for the containers that are present.
			prevMissingSet := make(map[string]bool)
			for _, p := range collectDirectPaths(prevMissingDirect) {
				prevMissingSet[p] = true
			}
			prevFoundOnlySet := make(map[string]bool)
			for _, p := range collectDirectPaths(prevFoundDirect) {
				if !prevMissingSet[p] {
					prevFoundOnlySet[p] = true
				}
			}

			merged := make(map[string]bool)
			for _, p := range plan.Paths {
				if !prevFoundOnlySet[p] {
					merged[p] = true
				}
			}
			for _, p := range collectDirectPaths(newFoundDirect) {
				merged[p] = true
			}
			mergedSlice := make([]string, 0, len(merged))
			for p := range merged {
				mergedSlice = append(mergedSlice, p)
			}
			slices.Sort(mergedSlice)
			plan.Paths = mergedSlice
		}

		if proto.Equal(before, cfg) {
			return nil, nil
		}

		cfg.Modno++
		m.lastSelfModno.Store(cfg.Modno)
		changed = true
		return cfg, nil
	})
	if err != nil {
		return err
	}

	if changed && m.refresher != nil {
		if err := m.refresher.RefreshConfig(); err != nil {
			return fmt.Errorf("refresh orchestrator after docker sync: %w", err)
		}
	}
	return nil
}

func collectDirectPaths(mounts []*v1.DockerMount) []string {
	seen := make(map[string]bool)
	var paths []string
	for _, mt := range mounts {
		if mt.AccessMode == v1.DockerMount_ACCESS_DIRECT && mt.ResolvedPath != "" && !seen[mt.ResolvedPath] {
			seen[mt.ResolvedPath] = true
			paths = append(paths, mt.ResolvedPath)
		}
	}
	slices.Sort(paths)
	return paths
}

// ListContainers returns the current Docker discovery snapshot stamped with any matching plan IDs.
func (m *Manager) ListContainers(ctx context.Context, forceRefresh bool) *v1.ListDockerContainersResponse {
	m.cacheMu.RLock()
	hasSynced := m.hasSynced
	m.cacheMu.RUnlock()

	if forceRefresh || !hasSynced {
		_ = m.PollAndSync(ctx)
	}

	plansByContainer := make(map[string][]string)
	if m.configMgr != nil {
		if cfg, err := m.configMgr.Get(); err == nil {
			for _, p := range cfg.Plans {
				d := p.GetDocker()
				if d == nil {
					continue
				}
				for _, target := range d.Containers {
					if target == nil {
						continue
					}
					name := NormalizeContainerName(target.ContainerName)
					if name == "" {
						continue
					}
					if !slices.Contains(plansByContainer[name], p.Id) {
						plansByContainer[name] = append(plansByContainer[name], p.Id)
					}
				}
			}
		}
	}
	for name := range plansByContainer {
		slices.Sort(plansByContainer[name])
	}

	m.cacheMu.RLock()
	defer m.cacheMu.RUnlock()

	cloned := make([]*v1.DockerContainer, 0, len(m.containers))
	for _, c := range m.containers {
		cc := proto.Clone(c).(*v1.DockerContainer)
		cc.PlanIds = slices.Clone(plansByContainer[NormalizeContainerName(cc.Name)])
		cloned = append(cloned, cc)
	}

	return &v1.ListDockerContainersResponse{
		Available:        m.available,
		Error:            m.lastError,
		ServerVersion:    m.serverVersion,
		Containers:       cloned,
		LastSyncedUnixMs: m.lastSyncedMs,
	}
}

// PrepareBackup resolves direct paths and stages any archive-only mounts for a Docker plan before restic runs.
func (m *Manager) PrepareBackup(ctx context.Context, plan *v1.Plan, _ bool) (*tasks.BackupPreparation, error) {
	if plan == nil || plan.GetDocker() == nil {
		return nil, nil
	}
	if len(plan.Docker.Containers) == 0 {
		return nil, fmt.Errorf("docker plan %q has no configured containers", plan.Id)
	}

	logWriter := logging.WriterFromContext(ctx)
	logf := func(format string, args ...any) {
		msg := fmt.Sprintf("[docker] "+format, args...)
		if logWriter != nil {
			_, _ = fmt.Fprintln(logWriter, msg)
		}
		zap.L().Info(msg, zap.String("plan", plan.Id))
	}

	if m.client == nil {
		return nil, errors.New("docker client is not configured")
	}

	type resolvedTarget struct {
		target  *v1.DockerContainerTarget
		name    string
		inspect ContainerInspect
	}

	var resolved []resolvedTarget
	var knownInspects []ContainerInspect
	missingCount := 0

	for _, target := range plan.Docker.Containers {
		if target == nil {
			continue
		}
		containerName := NormalizeContainerName(target.ContainerName)
		inspect, err := m.client.InspectContainer(ctx, containerName)
		if err != nil {
			if errors.Is(err, ErrContainerNotFound) {
				missingCount++
				logf("warning: container %q not found; skipping live mount inspection for this container", containerName)
				continue
			}
			return nil, fmt.Errorf("inspect docker container %q: %w", containerName, err)
		}
		resolved = append(resolved, resolvedTarget{
			target:  target,
			name:    containerName,
			inspect: *inspect,
		})
		knownInspects = append(knownInspects, *inspect)
	}

	if len(resolved) == 0 {
		if missingCount > 0 && len(plan.Paths) > 0 {
			logf("no configured containers found; falling back to %d configured direct path(s)", len(plan.Paths))
			return &tasks.BackupPreparation{Paths: slices.Clone(plan.Paths)}, nil
		}
		return nil, fmt.Errorf("docker plan %q could not find any configured containers", plan.Id)
	}

	inContainer, mappings := m.detectSelfMappingsForBackup(ctx, knownInspects...)

	stagingRoot := StagingPlanDir(m.dataDir, plan.Id)
	stagedUsed := false
	var cleanupOnce sync.Once
	cleanup := func() error {
		var cleanupErr error
		cleanupOnce.Do(func() {
			if stagedUsed {
				logf("cleaning up docker staging directory %s", stagingRoot)
				if err := os.RemoveAll(stagingRoot); err != nil {
					cleanupErr = fmt.Errorf("remove docker staging dir %q: %w", stagingRoot, err)
				}
			}
		})
		return cleanupErr
	}

	seenPaths := make(map[string]bool)
	var paths []string
	addPath := func(p string) {
		if p != "" && !seenPaths[p] {
			seenPaths[p] = true
			paths = append(paths, p)
		}
	}

	for _, item := range resolved {
		classified := make([]*v1.DockerMount, 0, len(item.inspect.Mounts))
		for _, mp := range item.inspect.Mounts {
			classified = append(classified, ClassifyMount(mp, inContainer, mappings, m.probeReadable))
		}

		effective := SelectEffectiveMounts(item.target, classified)
		if len(effective) == 0 {
			logf("warning: docker container %q matched 0 backupable mounts", item.name)
			continue
		}

		for _, mt := range effective {
			switch mt.AccessMode {
			case v1.DockerMount_ACCESS_DIRECT:
				logf("using direct mount %s from %q -> %s", mt.Destination, item.name, mt.ResolvedPath)
				addPath(mt.ResolvedPath)
			case v1.DockerMount_ACCESS_DOCKER_ARCHIVE:
				stagedUsed = true
				targetDir := StagingPathForMount(m.dataDir, plan.Id, item.name, mt.Destination)
				logf("staging %s mount %s from container %q to %s", mt.Type, mt.Destination, item.name, targetDir)

				rc, err := m.client.ArchivePath(ctx, item.inspect.ID, mt.Destination)
				if err != nil {
					_ = cleanup()
					return nil, fmt.Errorf("fetch docker archive for %s (%s): %w", item.name, mt.Destination, err)
				}
				stageErr := StageMountArchive(ctx, rc, targetDir)
				_ = rc.Close()
				if stageErr != nil {
					_ = cleanup()
					return nil, fmt.Errorf("stage docker archive for %s (%s): %w", item.name, mt.Destination, stageErr)
				}
				addPath(targetDir)
			}
		}
	}

	if len(paths) == 0 {
		_ = cleanup()
		return nil, fmt.Errorf("docker plan %q matched 0 backupable paths across %d container(s)", plan.Id, len(plan.Docker.Containers))
	}

	return &tasks.BackupPreparation{
		Paths:   paths,
		Cleanup: cleanup,
	}, nil
}

func (m *Manager) detectSelfMappingsForBackup(ctx context.Context, preinspected ...ContainerInspect) (bool, []PathMapping) {
	byID := make(map[string]ContainerInspect, len(preinspected))
	for _, insp := range preinspected {
		byID[insp.ID] = insp
	}
	summaries, err := m.client.ListContainers(ctx, true)
	if err != nil {
		return m.selfDetect(preinspected)
	}
	inspects := make([]ContainerInspect, 0, len(summaries))
	for _, s := range summaries {
		if cached, ok := byID[s.ID]; ok {
			inspects = append(inspects, cached)
			continue
		}
		insp, err := m.client.InspectContainer(ctx, s.ID)
		if err != nil {
			continue
		}
		inspects = append(inspects, *insp)
	}
	return m.selfDetect(inspects)
}
