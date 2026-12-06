import React, { useEffect } from "react";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { create } from "@bufbuild/protobuf";
import * as m from "../../paraglide/messages";
import { AddPlanModal } from "../plans/AddPlanModal";
import { useShowModal } from "../../components/common/ModalManager";
import { renderWithProviders } from "../../test/render";
import { makeConfig, makePlan, makeRepo } from "../../test/proto";
import { backrestService } from "../../api/client";
import {
  DockerContainerSchema,
  DockerMount_AccessMode,
  ListDockerContainersResponseSchema,
  type DockerContainer,
} from "../../../gen/ts/v1/service_pb";
import {
  ConfigSchema,
  DockerPlanConfigSchema,
  Hook_Condition,
  Hook_OnError,
  type Config,
} from "../../../gen/ts/v1/config_pb";
import { resetDockerContainersStore } from "./useDockerContainers";

const ModalHarness = ({
  initialContainers,
}: {
  initialContainers: DockerContainer[];
}) => {
  const showModal = useShowModal();
  useEffect(() => {
    showModal(
      <AddPlanModal
        template={null}
        dockerMode
        initialContainers={initialContainers}
      />,
    );
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);
  return null;
};

describe("AddPlanModal multi-container Docker integration", () => {
  beforeEach(() => {
    resetDockerContainersStore();
  });

  afterEach(() => {
    resetDockerContainersStore();
  });

  it("badges containers already in another plan, supports multi-container/stack selection, mount toggling, hooks, and saving", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const pgContainer = create(DockerContainerSchema, {
      id: "cid-pg",
      name: "pg-main",
      image: "postgres:16",
      state: "running",
      composeProject: "stack",
      composeService: "db",
      isDatabase: true,
      mounts: [
        {
          type: "bind",
          source: "/srv/pg/data",
          destination: "/var/lib/postgresql/data",
          rw: true,
          accessMode: DockerMount_AccessMode.ACCESS_DIRECT,
          resolvedPath: "/userdata/pg/data",
          recommended: true,
        },
        {
          type: "volume",
          name: "pg_wal",
          source: "/var/lib/docker/volumes/pg_wal/_data",
          destination: "/var/lib/postgresql/wal",
          rw: true,
          accessMode: DockerMount_AccessMode.ACCESS_DOCKER_ARCHIVE,
          recommended: true,
        },
        {
          type: "tmpfs",
          destination: "/run/postgresql",
          accessMode: DockerMount_AccessMode.ACCESS_UNAVAILABLE,
          recommended: false,
          skipReason: "tmpfs",
        },
      ],
    });

    const redisContainer = create(DockerContainerSchema, {
      id: "cid-redis",
      name: "redis",
      image: "redis:7",
      state: "running",
      composeProject: "stack",
      composeService: "cache",
      isDatabase: true,
      mounts: [
        {
          type: "bind",
          source: "/srv/redis/data",
          destination: "/data",
          rw: true,
          accessMode: DockerMount_AccessMode.ACCESS_DIRECT,
          resolvedPath: "/userdata/redis/data",
          recommended: true,
        },
      ],
    });

    const workerContainer = create(DockerContainerSchema, {
      id: "cid-worker",
      name: "worker",
      image: "worker:1",
      state: "running",
      composeProject: "stack",
      composeService: "worker",
      mounts: [
        {
          type: "bind",
          source: "/srv/worker/data",
          destination: "/work",
          rw: true,
          accessMode: DockerMount_AccessMode.ACCESS_DIRECT,
          resolvedPath: "/userdata/worker/data",
          recommended: true,
        },
      ],
    });

    vi.mocked(backrestService.listDockerContainers).mockResolvedValue(
      create(ListDockerContainersResponseSchema, {
        available: true,
        serverVersion: "29.0.0",
        containers: [pgContainer, redisContainer, workerContainer],
      }),
    );

    const dailyPlan = makePlan({
      id: "docker-daily",
      repo: "r1",
      paths: ["/userdata/redis/data"],
      docker: create(DockerPlanConfigSchema, {
        containers: [
          {
            containerName: "redis",
            composeProject: "stack",
            composeService: "cache",
            autoSyncMounts: true,
          },
        ],
      }),
    });

    const config = makeConfig({
      repos: [makeRepo({ id: "r1", guid: "g1" })],
      plans: [dailyPlan],
    });

    let savedConfig: Config | null = null;
    vi.mocked(backrestService.setConfig).mockImplementation(async (cfg) => {
      const created = create(ConfigSchema, cfg);
      savedConfig = created;
      return created;
    });

    renderWithProviders(<ModalHarness initialContainers={[pgContainer]} />, {
      config,
    });

    expect(
      await screen.findByText(m.containers_modal_title_create()),
    ).toBeInTheDocument();
    expect(screen.getByTestId("add-plan-name")).toHaveValue("docker-pg-main");
    expect(screen.getByTestId("docker-db-hint")).toBeInTheDocument();

    // Defaults to zero hooks (safe for read-only Docker sockets).
    expect(screen.queryByTestId("hook-command")).not.toBeInTheDocument();

    // Container already protected in another plan is badged in the picker, yet remains selectable.
    const redisBadge = await screen.findByTestId("docker-picker-badge-redis");
    expect(redisBadge).toHaveTextContent(
      m.containers_in_plan_badge({ plans: "docker-daily" }),
    );
    const redisPickerRow = screen.getByTestId("docker-picker-row-redis");
    expect(within(redisPickerRow).getByRole("checkbox")).not.toBeDisabled();

    // Quick-add the remaining containers from Compose project "stack" (redis + worker).
    await user.click(screen.getByTestId("docker-add-stack-stack"));
    expect(
      await screen.findByTestId("docker-selected-container-redis"),
    ).toBeInTheDocument();
    expect(
      screen.getByTestId("docker-selected-container-worker"),
    ).toBeInTheDocument();

    // Select target repository.
    const repoSelect = screen.getByRole("combobox", {
      name: m.add_plan_modal_field_repository(),
    });
    await user.click(repoSelect);
    await user.click(await screen.findByRole("option", { name: "r1" }));

    // Uncheck pg-main's archive WAL mount -> records an exclusion on pg-main's target.
    const walRow = screen.getByTestId(
      "docker-mount-row-pg-main-/var/lib/postgresql/wal",
    );
    const walCheckbox = within(walRow).getByRole("checkbox");
    expect(walCheckbox).toBeChecked();
    await user.click(walCheckbox);
    expect(walCheckbox).not.toBeChecked();

    // Optionally add Stop / Start hooks via preset button covering all selected containers.
    await user.click(screen.getByTestId("docker-add-stop-start-hooks"));
    const hookCommands = await screen.findAllByTestId("hook-command");
    expect(hookCommands).toHaveLength(2);
    expect(hookCommands[0]).toHaveValue(
      "#!/bin/sh\ndocker stop 'pg-main' 'redis' 'worker'",
    );
    expect(hookCommands[1]).toHaveValue(
      "#!/bin/sh\ndocker start 'pg-main' 'redis' 'worker'",
    );

    // Save the plan.
    await user.click(screen.getByTestId("add-plan-submit"));

    await waitFor(() => {
      expect(savedConfig).not.toBeNull();
    });
    const savedPlan = savedConfig!.plans.find((p) => p.id === "docker-pg-main");
    expect(savedPlan).toBeDefined();
    expect(savedPlan!.paths).toEqual([
      "/userdata/pg/data",
      "/userdata/redis/data",
      "/userdata/worker/data",
    ]);
    expect(savedPlan!.docker?.containers).toHaveLength(3);
    const savedPg = savedPlan!.docker?.containers.find(
      (c) => c.containerName === "pg-main",
    );
    expect(savedPg?.autoSyncMounts).toBe(true);
    expect(savedPg?.excludedMountDestinations).toEqual([
      "/var/lib/postgresql/wal",
    ]);
    expect(savedPlan!.hooks).toHaveLength(2);
    expect(savedPlan!.hooks[0].conditions).toEqual([
      Hook_Condition.SNAPSHOT_START,
    ]);
    expect(savedPlan!.hooks[0].onError).toBe(Hook_OnError.FATAL);
    expect(savedPlan!.hooks[1].conditions).toEqual([
      Hook_Condition.SNAPSHOT_END,
    ]);
    expect(savedPlan!.hooks[1].onError).toBe(Hook_OnError.IGNORE);
  });
});
