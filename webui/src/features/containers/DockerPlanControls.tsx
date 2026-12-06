import React, { useMemo, useState } from "react";
import { Box, Code, Flex, HStack, Input, Stack, Text } from "@chakra-ui/react";
import {
  FiBox,
  FiChevronDown,
  FiChevronRight,
  FiInfo,
  FiPlus,
  FiTerminal,
  FiX,
} from "react-icons/fi";
import {
  DockerMount_AccessMode,
  type DockerContainer,
  type DockerMount,
} from "../../../gen/ts/v1/service_pb";
import type { HookFields } from "../../components/common/HooksFormList";
import { StatusBanner } from "../../components/common/StatusBanner";
import { StatusPill } from "../../components/common/StatusPill";
import { ToggleField } from "../../components/common/ToggleField";
import { Button } from "../../components/ui/button";
import { Checkbox } from "../../components/ui/checkbox";
import { Field } from "../../components/ui/field";
import { Tooltip } from "../../components/ui/tooltip";
import * as m from "../../paraglide/messages";

export interface DockerContainerTargetJson {
  containerName: string;
  composeProject?: string;
  composeService?: string;
  mountDestinations?: string[];
  excludedMountDestinations?: string[];
  autoSyncMounts?: boolean;
}

export interface DockerPlanJson {
  containers?: DockerContainerTargetJson[];
}

export const sanitizePlanId = (raw: string): string => {
  let sanitized = raw.replace(/[^a-zA-Z0-9_\-\.]+/g, "_");
  sanitized = sanitized.replace(/^_+|_+$/g, "");
  return sanitized || "docker_containers";
};

export const defaultDockerPlanId = (
  initialContainers: DockerContainer[],
  existingPlanIds: string[] = [],
): string => {
  let baseRaw = "docker-containers";
  if (initialContainers.length === 1) {
    baseRaw = `docker-${initialContainers[0].name}`;
  } else if (initialContainers.length > 1) {
    const projects = new Set(
      initialContainers.map((c) => c.composeProject).filter(Boolean),
    );
    if (projects.size === 1) {
      baseRaw = `docker-${Array.from(projects)[0]}`;
    }
  }
  const base = sanitizePlanId(baseRaw);
  const taken = new Set(existingPlanIds);
  if (!taken.has(base)) {
    return base;
  }
  let suffix = 2;
  while (taken.has(`${base}-${suffix}`)) {
    suffix++;
  }
  return `${base}-${suffix}`;
};

export const normalizeContainerName = (name: string | undefined): string =>
  (name ?? "").trim().replace(/^\/+/, "");

export const targetFromContainer = (
  container: DockerContainer,
): DockerContainerTargetJson => ({
  containerName: normalizeContainerName(container.name),
  composeProject: container.composeProject || undefined,
  composeService: container.composeService || undefined,
  autoSyncMounts: true,
  mountDestinations: [],
  excludedMountDestinations: [],
});

export const shellEscapeSingleQuote = (val: string): string =>
  "'" + val.replace(/'/g, "'\\''") + "'";

export const isMountSelected = (
  target: DockerContainerTargetJson | undefined,
  mount: DockerMount,
): boolean => {
  if (
    mount.accessMode === DockerMount_AccessMode.ACCESS_UNAVAILABLE ||
    mount.accessMode === DockerMount_AccessMode.ACCESS_UNKNOWN
  ) {
    return false;
  }

  const included = new Set(target?.mountDestinations ?? []);
  if (target?.autoSyncMounts) {
    const excluded = new Set(target.excludedMountDestinations ?? []);
    if (excluded.has(mount.destination)) {
      return false;
    }
    return mount.recommended || included.has(mount.destination);
  }
  return included.has(mount.destination);
};

export const computeDirectPathsFromDocker = (
  dockerCfg: DockerPlanJson | undefined,
  containersByName: Record<string, DockerContainer | undefined>,
): string[] => {
  const seen = new Set<string>();
  const paths: string[] = [];
  for (const target of dockerCfg?.containers ?? []) {
    const container =
      containersByName[normalizeContainerName(target.containerName)];
    if (!container) continue;
    for (const mount of container.mounts) {
      if (
        isMountSelected(target, mount) &&
        mount.accessMode === DockerMount_AccessMode.ACCESS_DIRECT &&
        mount.resolvedPath &&
        !seen.has(mount.resolvedPath)
      ) {
        seen.add(mount.resolvedPath);
        paths.push(mount.resolvedPath);
      }
    }
  }
  return paths.sort();
};

export const toggleMountInTarget = (
  target: DockerContainerTargetJson,
  mount: DockerMount,
  checked: boolean,
): DockerContainerTargetJson => {
  const mountDestinations = new Set(target.mountDestinations ?? []);
  const excludedMountDestinations = new Set(
    target.excludedMountDestinations ?? [],
  );

  if (target.autoSyncMounts) {
    if (checked) {
      excludedMountDestinations.delete(mount.destination);
      if (!mount.recommended) {
        mountDestinations.add(mount.destination);
      }
    } else {
      mountDestinations.delete(mount.destination);
      if (mount.recommended) {
        excludedMountDestinations.add(mount.destination);
      }
    }
  } else if (checked) {
    mountDestinations.add(mount.destination);
  } else {
    mountDestinations.delete(mount.destination);
  }

  return {
    ...target,
    mountDestinations: Array.from(mountDestinations).sort(),
    excludedMountDestinations: Array.from(excludedMountDestinations).sort(),
  };
};

export const setAutoSyncInTarget = (
  target: DockerContainerTargetJson,
  container: DockerContainer | null | undefined,
  enabled: boolean,
): DockerContainerTargetJson => {
  if (!container) {
    return { ...target, autoSyncMounts: enabled };
  }

  const currentlySelected = new Set(
    container.mounts
      .filter((mt) => isMountSelected(target, mt))
      .map((mt) => mt.destination),
  );

  if (enabled) {
    const mountDestinations: string[] = [];
    const excludedMountDestinations: string[] = [];
    for (const mt of container.mounts) {
      if (
        mt.accessMode === DockerMount_AccessMode.ACCESS_UNAVAILABLE ||
        mt.accessMode === DockerMount_AccessMode.ACCESS_UNKNOWN
      ) {
        continue;
      }
      const isSelected = currentlySelected.has(mt.destination);
      if (mt.recommended && !isSelected) {
        excludedMountDestinations.push(mt.destination);
      } else if (!mt.recommended && isSelected) {
        mountDestinations.push(mt.destination);
      }
    }
    return {
      ...target,
      autoSyncMounts: true,
      mountDestinations: mountDestinations.sort(),
      excludedMountDestinations: excludedMountDestinations.sort(),
    };
  }

  return {
    ...target,
    autoSyncMounts: false,
    mountDestinations: Array.from(currentlySelected).sort(),
    excludedMountDestinations: [],
  };
};

const accessModePill = (mode: DockerMount_AccessMode) => {
  switch (mode) {
    case DockerMount_AccessMode.ACCESS_DIRECT:
      return <StatusPill tone="ok">{m.containers_access_direct()}</StatusPill>;
    case DockerMount_AccessMode.ACCESS_DOCKER_ARCHIVE:
      return (
        <Tooltip content={m.containers_access_archive_tooltip()}>
          <span>
            <StatusPill tone="info">
              {m.containers_access_archive()}
            </StatusPill>
          </span>
        </Tooltip>
      );
    default:
      return (
        <StatusPill tone="neutral">
          {m.containers_access_unavailable()}
        </StatusPill>
      );
  }
};

const containerStateTone = (state: string | undefined) => {
  if (!state) return "warn";
  if (state === "running") return "ok";
  return "neutral";
};

const formatContainerCount = (count: number) =>
  count === 1
    ? m.containers_count_one({ count })
    : m.containers_count_other({ count });

const formatMountCount = (count: number) =>
  count === 1
    ? m.containers_mount_count_one({ count })
    : m.containers_mount_count_other({ count });

export const DockerContainerBanner: React.FC<{
  dockerCfg?: DockerPlanJson;
  containersByName?: Record<string, DockerContainer | undefined>;
  paths?: string[];
  showMounts?: boolean;
  showDbHint?: boolean;
}> = ({
  dockerCfg,
  containersByName = {},
  paths,
  showMounts = false,
  showDbHint = false,
}) => {
  const targets = dockerCfg?.containers ?? [];
  const hasDatabase = targets.some(
    (t) =>
      containersByName[normalizeContainerName(t.containerName)]?.isDatabase,
  );

  return (
    <Stack gap={3}>
      <Box
        p={3}
        borderWidth="1px"
        borderColor="border"
        borderRadius="md"
        bg="bg.subtle"
        data-testid="docker-container-banner"
      >
        <Flex align="center" justify="space-between" gap={2} mb={2} wrap="wrap">
          <HStack gap={2}>
            <Box color="fg.muted" flexShrink={0}>
              <FiBox size={15} />
            </Box>
            <Text fontWeight="semibold" fontSize="sm">
              {m.containers_banner_containers()}
            </Text>
          </HStack>
          <StatusPill tone="info">
            {formatContainerCount(targets.length)}
          </StatusPill>
        </Flex>

        {targets.length > 0 ? (
          <Stack gap={2}>
            {targets.map((target) => {
              const targetName = normalizeContainerName(target.containerName);
              const container = containersByName[targetName];
              const project =
                container?.composeProject || target.composeProject;
              const service =
                container?.composeService || target.composeService;
              const stateLabel =
                container?.state || m.containers_state_missing();
              const effectiveMounts = container
                ? container.mounts.filter((mt) => isMountSelected(target, mt))
                : [];

              return (
                <Box
                  key={target.containerName}
                  p={2}
                  borderWidth="1px"
                  borderColor="border.subtle"
                  borderRadius="sm"
                  bg="bg"
                  data-testid={`docker-banner-container-${target.containerName}`}
                >
                  <Flex
                    align="center"
                    justify="space-between"
                    gap={2}
                    wrap="wrap"
                  >
                    <HStack gap={2} minW={0} flexWrap="wrap">
                      <Text fontWeight="medium" fontSize="xs">
                        {target.containerName}
                      </Text>
                      <StatusPill tone={containerStateTone(container?.state)}>
                        {stateLabel}
                      </StatusPill>
                      {project && (
                        <StatusPill tone="mono">
                          {m.containers_banner_project()}: {project}
                          {service ? `/${service}` : ""}
                        </StatusPill>
                      )}
                      {target.autoSyncMounts && (
                        <StatusPill tone="info">
                          {m.containers_banner_auto_sync()}
                        </StatusPill>
                      )}
                    </HStack>

                    {container?.image && (
                      <HStack gap={1.5} minW={0}>
                        <Text fontSize="xs" color="fg.muted">
                          {m.containers_banner_image()}:
                        </Text>
                        <Code fontSize="xs">{container.image}</Code>
                      </HStack>
                    )}
                  </Flex>

                  {showMounts && (
                    <Box
                      mt={2}
                      pt={2}
                      borderTopWidth="1px"
                      borderColor="border.subtle"
                    >
                      {effectiveMounts.length > 0 ? (
                        <Stack gap={1}>
                          {effectiveMounts.map((mt) => (
                            <Flex
                              key={mt.destination}
                              align="center"
                              gap={2}
                              fontSize="xs"
                              wrap="wrap"
                            >
                              <Code fontSize="xs">{mt.destination}</Code>
                              {accessModePill(mt.accessMode)}
                              <Text color="fg.muted" truncate>
                                {mt.resolvedPath || mt.name || mt.source}
                              </Text>
                            </Flex>
                          ))}
                        </Stack>
                      ) : (
                        <Flex gap={1.5} wrap="wrap">
                          {(target.mountDestinations?.length
                            ? target.mountDestinations
                            : (paths ?? [])
                          ).map((entry) => (
                            <Code key={entry} fontSize="xs">
                              {entry}
                            </Code>
                          ))}
                        </Flex>
                      )}
                    </Box>
                  )}
                </Box>
              );
            })}
          </Stack>
        ) : (
          <Text fontSize="xs" color="fg.muted">
            {m.containers_selected_empty()}
          </Text>
        )}
      </Box>

      {showDbHint && hasDatabase && (
        <StatusBanner
          status="info"
          icon={<FiInfo />}
          data-testid="docker-db-hint"
        >
          <Text>{m.containers_db_hint()}</Text>
        </StatusBanner>
      )}
    </Stack>
  );
};

export const DockerMountScopeSection: React.FC<{
  dockerCfg: DockerPlanJson;
  availableContainers: DockerContainer[];
  containersByName: Record<string, DockerContainer | undefined>;
  otherPlansByContainer?: Record<string, string[]>;
  onChange: (nextDocker: DockerPlanJson, nextPaths: string[]) => void;
}> = ({
  dockerCfg,
  availableContainers,
  containersByName,
  otherPlansByContainer = {},
  onChange,
}) => {
  const targets = dockerCfg.containers ?? [];
  const [filterText, setFilterText] = useState("");
  const [expandedByName, setExpandedByName] = useState<Record<string, boolean>>(
    () => {
      const init: Record<string, boolean> = {};
      if (targets.length <= 2) {
        for (const t of targets) {
          init[normalizeContainerName(t.containerName)] = true;
        }
      }
      return init;
    },
  );

  const selectedNames = useMemo(
    () => new Set(targets.map((t) => normalizeContainerName(t.containerName))),
    [targets],
  );

  const commitTargets = (nextTargets: DockerContainerTargetJson[]) => {
    const nextDocker: DockerPlanJson = { containers: nextTargets };
    onChange(nextDocker, computeDirectPathsFromDocker(nextDocker, containersByName));
  };

  const handleToggleContainerInPlan = (
    container: DockerContainer,
    checked: boolean,
  ) => {
    const normalized = normalizeContainerName(container.name);
    if (checked) {
      if (selectedNames.has(normalized)) return;
      const nextTargets = [...targets, targetFromContainer(container)];
      setExpandedByName((prev) => ({ ...prev, [normalized]: true }));
      commitTargets(nextTargets);
      return;
    }
    commitTargets(
      targets.filter((t) => normalizeContainerName(t.containerName) !== normalized),
    );
  };

  const handleRemoveTarget = (name: string) => {
    const normalized = normalizeContainerName(name);
    commitTargets(
      targets.filter((t) => normalizeContainerName(t.containerName) !== normalized),
    );
  };

  const handleUpdateTarget = (
    name: string,
    updater: (prev: DockerContainerTargetJson) => DockerContainerTargetJson,
  ) => {
    const normalized = normalizeContainerName(name);
    commitTargets(
      targets.map((t) =>
        normalizeContainerName(t.containerName) === normalized ? updater(t) : t,
      ),
    );
  };

  const filteredContainers = useMemo(() => {
    const q = filterText.trim().toLowerCase();
    if (!q) return availableContainers;
    return availableContainers.filter((c) => {
      const hay =
        `${c.name} ${c.composeProject} ${c.composeService} ${c.image}`.toLowerCase();
      return hay.includes(q);
    });
  }, [availableContainers, filterText]);

  const unselectedStacks = useMemo(() => {
    const byProject = new Map<string, DockerContainer[]>();
    for (const c of filteredContainers) {
      if (
        !c.composeProject ||
        selectedNames.has(normalizeContainerName(c.name))
      ) {
        continue;
      }
      const list = byProject.get(c.composeProject) ?? [];
      list.push(c);
      byProject.set(c.composeProject, list);
    }
    return Array.from(byProject.entries()).sort((a, b) =>
      a[0].localeCompare(b[0]),
    );
  }, [filteredContainers, selectedNames]);

  const handleAddStack = (stackContainers: DockerContainer[]) => {
    const nextTargets = [...targets];
    const nextExpanded = { ...expandedByName };
    for (const c of stackContainers) {
      const normalized = normalizeContainerName(c.name);
      if (!selectedNames.has(normalized)) {
        nextTargets.push(targetFromContainer(c));
        nextExpanded[normalized] = false;
      }
    }
    setExpandedByName(nextExpanded);
    commitTargets(nextTargets);
  };

  return (
    <Stack gap={4}>
      <Field label={m.containers_selected_label()}>
        {targets.length === 0 ? (
          <Text fontSize="sm" color="fg.muted" data-testid="docker-selected-empty">
            {m.containers_selected_empty()}
          </Text>
        ) : (
          <Stack gap={2} width="full">
            {targets.map((target) => {
              const targetName = normalizeContainerName(target.containerName);
              const container = containersByName[targetName];
              const isExpanded =
                expandedByName[targetName] ?? targets.length === 1;
              const selectedMounts = container
                ? container.mounts.filter((mt) => isMountSelected(target, mt))
                : [];
              const mountBadgeText = container
                ? formatMountCount(selectedMounts.length)
                : target.mountDestinations?.length
                  ? formatMountCount(target.mountDestinations.length)
                  : m.containers_state_missing();
              const otherPlans = otherPlansByContainer[targetName] ?? [];
              const project =
                container?.composeProject || target.composeProject;
              const service =
                container?.composeService || target.composeService;

              return (
                <Box
                  key={targetName}
                  borderWidth="1px"
                  borderColor="border"
                  borderRadius="md"
                  overflow="hidden"
                  data-testid={`docker-selected-container-${targetName}`}
                >
                  <Flex
                    align="center"
                    justify="space-between"
                    gap={2}
                    px={3}
                    py={2}
                    bg="bg.subtle"
                  >
                    <Button
                      variant="ghost"
                      size="xs"
                      px={1}
                      onClick={() =>
                        setExpandedByName((prev) => ({
                          ...prev,
                          [targetName]: !isExpanded,
                        }))
                      }
                      aria-expanded={isExpanded}
                      data-testid={`docker-expand-container-${targetName}`}
                    >
                      {isExpanded ? <FiChevronDown /> : <FiChevronRight />}
                      <Text fontWeight="semibold" fontSize="sm">
                        {targetName}
                      </Text>
                    </Button>

                    <HStack gap={1.5} flexWrap="wrap" flex={1}>
                      <StatusPill tone={containerStateTone(container?.state)}>
                        {container?.state || m.containers_state_missing()}
                      </StatusPill>
                      {project && (
                        <StatusPill tone="mono">
                          {project}
                          {service ? `/${service}` : ""}
                        </StatusPill>
                      )}
                      <StatusPill tone="neutral">{mountBadgeText}</StatusPill>
                      {target.autoSyncMounts && (
                        <StatusPill tone="info">
                          {m.containers_banner_auto_sync()}
                        </StatusPill>
                      )}
                      {otherPlans.length > 0 && (
                        <StatusPill tone="warn">
                          {m.containers_in_plan_badge({
                            plans: otherPlans.join(", "),
                          })}
                        </StatusPill>
                      )}
                    </HStack>

                    <Button
                      variant="ghost"
                      size="xs"
                      aria-label={m.containers_remove_from_plan({
                        name: targetName,
                      })}
                      onClick={() => handleRemoveTarget(targetName)}
                      data-testid={`docker-remove-container-${targetName}`}
                    >
                      <FiX />
                    </Button>
                  </Flex>

                  {isExpanded && (
                    <Stack
                      gap={3}
                      p={3}
                      borderTopWidth="1px"
                      borderColor="border.subtle"
                    >
                      <ToggleField
                        checked={!!target.autoSyncMounts}
                        onChange={(checked) =>
                          handleUpdateTarget(targetName, (prev) =>
                            setAutoSyncInTarget(prev, container, checked),
                          )
                        }
                        label={m.containers_auto_sync_label()}
                        hint={m.containers_auto_sync_hint()}
                        testId={`docker-auto-sync-toggle-${targetName}`}
                      />

                      {container ? (
                        container.mounts.length === 0 ? (
                          <Text fontSize="xs" color="fg.muted">
                            {m.containers_mounts_empty()}
                          </Text>
                        ) : (
                          <Stack gap={1.5} width="full">
                            {container.mounts.map((mount) => {
                              const unavailable =
                                mount.accessMode ===
                                  DockerMount_AccessMode.ACCESS_UNAVAILABLE ||
                                mount.accessMode ===
                                  DockerMount_AccessMode.ACCESS_UNKNOWN;
                              const checked = isMountSelected(target, mount);
                              const detail =
                                mount.resolvedPath ||
                                (mount.name
                                  ? `${mount.type}: ${mount.name}`
                                  : mount.source);

                              return (
                                <Flex
                                  key={mount.destination}
                                  p={2}
                                  borderWidth="1px"
                                  borderColor="border"
                                  borderRadius="md"
                                  align="flex-start"
                                  justify="space-between"
                                  gap={3}
                                  opacity={unavailable ? 0.6 : 1}
                                  data-testid={`docker-mount-row-${targetName}-${mount.destination}`}
                                >
                                  <Checkbox
                                    checked={checked}
                                    disabled={unavailable}
                                    onCheckedChange={(details) =>
                                      handleUpdateTarget(targetName, (prev) =>
                                        toggleMountInTarget(
                                          prev,
                                          mount,
                                          details.checked === true,
                                        ),
                                      )
                                    }
                                  >
                                    <Stack gap={1} ml={1}>
                                      <HStack gap={2} flexWrap="wrap">
                                        <Code fontSize="xs">
                                          {mount.destination}
                                        </Code>
                                        <StatusPill tone="mono">
                                          {mount.type}
                                        </StatusPill>
                                        {accessModePill(mount.accessMode)}
                                        {mount.skipReason && (
                                          <StatusPill tone="neutral">
                                            {mount.skipReason}
                                          </StatusPill>
                                        )}
                                      </HStack>
                                      {detail && (
                                        <Text fontSize="xs" color="fg.muted">
                                          {detail}
                                        </Text>
                                      )}
                                    </Stack>
                                  </Checkbox>
                                </Flex>
                              );
                            })}
                          </Stack>
                        )
                      ) : (
                        <Stack gap={2} width="full">
                          <StatusBanner status="warning">
                            <Text>{m.containers_mounts_offline_hint()}</Text>
                          </StatusBanner>
                          <Flex gap={1.5} wrap="wrap">
                            {(target.mountDestinations ?? []).map((dest) => (
                              <Code key={dest} fontSize="xs">
                                {dest}
                              </Code>
                            ))}
                          </Flex>
                        </Stack>
                      )}
                    </Stack>
                  )}
                </Box>
              );
            })}
          </Stack>
        )}
      </Field>

      <Field label={m.containers_add_picker_label()}>
        <Stack gap={2} width="full">
          <Input
            size="sm"
            value={filterText}
            onChange={(e) => setFilterText(e.target.value)}
            placeholder={m.containers_filter_placeholder()}
            data-testid="docker-picker-filter"
          />

          {unselectedStacks.length > 0 && (
            <HStack gap={1.5} flexWrap="wrap">
              {unselectedStacks.map(([project, stackContainers]) => (
                <Button
                  key={project}
                  size="xs"
                  variant="outline"
                  onClick={() => handleAddStack(stackContainers)}
                  data-testid={`docker-add-stack-${project}`}
                >
                  <FiPlus />
                  {m.containers_add_stack({
                    project,
                    count: stackContainers.length,
                  })}
                </Button>
              ))}
            </HStack>
          )}

          {filteredContainers.length === 0 ? (
            <Text fontSize="xs" color="fg.muted">
              {m.containers_none_discovered()}
            </Text>
          ) : (
            <Stack
              gap={1.5}
              maxH="220px"
              overflowY="auto"
              borderWidth="1px"
              borderColor="border.subtle"
              borderRadius="md"
              p={2}
            >
              {filteredContainers.map((c) => {
                const normalized = normalizeContainerName(c.name);
                const isSelected = selectedNames.has(normalized);
                const otherPlans = otherPlansByContainer[normalized] ?? [];
                return (
                  <Flex
                    key={normalized}
                    align="center"
                    justify="space-between"
                    gap={2}
                    px={2}
                    py={1}
                    borderRadius="sm"
                    _hover={{ bg: "bg.subtle" }}
                    data-testid={`docker-picker-row-${normalized}`}
                  >
                    <Checkbox
                      checked={isSelected}
                      onCheckedChange={(details) =>
                        handleToggleContainerInPlan(c, details.checked === true)
                      }
                    >
                      <HStack gap={2} ml={1} flexWrap="wrap">
                        <Text fontSize="sm" fontWeight="medium">
                          {c.name}
                        </Text>
                        <StatusPill tone={containerStateTone(c.state)}>
                          {c.state || m.containers_state_missing()}
                        </StatusPill>
                        {c.composeProject && (
                          <StatusPill tone="mono">
                            {c.composeProject}
                            {c.composeService ? `/${c.composeService}` : ""}
                          </StatusPill>
                        )}
                        {otherPlans.length > 0 && (
                          <Box
                            as="span"
                            data-testid={`docker-picker-badge-${normalized}`}
                          >
                            <StatusPill tone="info">
                              {m.containers_in_plan_badge({
                                plans: otherPlans.join(", "),
                              })}
                            </StatusPill>
                          </Box>
                        )}
                      </HStack>
                    </Checkbox>
                  </Flex>
                );
              })}
            </Stack>
          )}
        </Stack>
      </Field>
    </Stack>
  );
};

export const DockerHookPresets: React.FC<{
  containerNames: string[];
  hooks: HookFields[];
  onChange: (hooks: HookFields[]) => void;
}> = ({ containerNames, hooks, onChange }) => {
  const escapedNames = containerNames.map(shellEscapeSingleQuote).join(" ");

  const appendPair = (startSubcmd: string, endSubcmd: string) => {
    if (!escapedNames) return;
    const startHook: HookFields = {
      conditions: ["CONDITION_SNAPSHOT_START"],
      onError: "ON_ERROR_FATAL",
      actionCommand: {
        command: `#!/bin/sh\ndocker ${startSubcmd} ${escapedNames}`,
      },
    };
    const endHook: HookFields = {
      conditions: ["CONDITION_SNAPSHOT_END"],
      onError: "ON_ERROR_IGNORE",
      actionCommand: {
        command: `#!/bin/sh\ndocker ${endSubcmd} ${escapedNames}`,
      },
    };
    onChange([...(hooks || []), startHook, endHook]);
  };

  return (
    <Field
      label={m.containers_hooks_presets_label()}
      helperText={m.containers_hooks_presets_hint()}
    >
      <HStack gap={2} flexWrap="wrap">
        <Button
          size="xs"
          variant="outline"
          disabled={containerNames.length === 0}
          onClick={() => appendPair("stop", "start")}
          data-testid="docker-add-stop-start-hooks"
        >
          <FiTerminal />
          {m.containers_hooks_add_stop_start()}
        </Button>
        <Button
          size="xs"
          variant="outline"
          disabled={containerNames.length === 0}
          onClick={() => appendPair("pause", "unpause")}
          data-testid="docker-add-pause-unpause-hooks"
        >
          <FiTerminal />
          {m.containers_hooks_add_pause_unpause()}
        </Button>
      </HStack>
    </Field>
  );
};
