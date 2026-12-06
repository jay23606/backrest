import React from "react";
import { Box, Flex, IconButton, Text, chakra } from "@chakra-ui/react";
import { keyframes } from "@emotion/react";
import { FiAlertTriangle, FiCheckCircle, FiEdit2, FiLoader } from "react-icons/fi";
import { OperationStatus } from "../../../gen/ts/v1/operations_pb";
import type { OpSelector } from "../../../gen/ts/v1/service_pb";
import { colorForStatus } from "../../api/flowDisplayAggregator";
import { useResourceStatus } from "../../api/resourceStatus";
import { Tooltip } from "../ui/tooltip";

const spin = keyframes`
  from { transform: rotate(0deg); }
  to { transform: rotate(360deg); }
`;

export const SidebarNavRow = ({
  pl = 9,
  icon,
  typeLabel,
  label,
  subtitle,
  tooltipContent,
  active,
  onClick,
  onEdit,
  editLabel,
  testId,
}: {
  pl?: number;
  icon: React.ReactNode;
  typeLabel?: string;
  label: string;
  subtitle?: string;
  tooltipContent?: React.ReactNode;
  active: boolean;
  onClick: () => void;
  onEdit?: (e: React.MouseEvent) => void;
  editLabel?: string;
  testId?: string;
}) => {
  const labelContent = (
    <Box flex="1" minW={0} overflow="hidden" userSelect="none">
      <Text
        fontSize={typeLabel ? "sm" : undefined}
        overflow="hidden"
        textOverflow="ellipsis"
        whiteSpace="nowrap"
        title={label}
      >
        {label}
      </Text>
      {subtitle && (
        <Text
          fontSize="xs"
          color="fg.muted"
          overflow="hidden"
          textOverflow="ellipsis"
          whiteSpace="nowrap"
          title={subtitle}
        >
          {subtitle}
        </Text>
      )}
    </Box>
  );

  return (
    <Flex
      align="center"
      w="full"
      minW={0}
      pl={pl}
      pr={2}
      bg={active ? "bg.emphasized" : undefined}
      _hover={{ bg: "bg.muted" }}
      className="group"
      data-testid={testId}
    >
      <chakra.button
        type="button"
        display="flex"
        alignItems="center"
        flex="1"
        minW={0}
        py={1}
        bg="transparent"
        border={0}
        textAlign="left"
        cursor="pointer"
        onClick={onClick}
        aria-current={active ? "page" : undefined}
      >
        <Box flexShrink={0} mr={2}>
          {icon}
        </Box>
        {typeLabel && (
          <Text color="fg.muted" fontSize="xs" flexShrink={0} mr={1}>
            {typeLabel}
          </Text>
        )}
        {tooltipContent ? (
          <Tooltip content={tooltipContent}>{labelContent}</Tooltip>
        ) : (
          labelContent
        )}
      </chakra.button>
      {onEdit && (
        <Box
          flexShrink={0}
          opacity={{ base: 0.75, lg: 0 }}
          _groupHover={{ opacity: 1 }}
          _focusWithin={{ opacity: 1 }}
          transition="opacity 0.2s"
        >
          <IconButton
            size="xs"
            variant="ghost"
            aria-label={editLabel}
            title={editLabel}
            onClick={onEdit}
          >
            <FiEdit2 />
          </IconButton>
        </Box>
      )}
    </Flex>
  );
};

export const IconForResource = React.memo(
  ({ selector }: { selector: OpSelector }) => {
    const status = useResourceStatus(selector);
    return iconForStatus(status);
  },
);

const iconForStatus = (status: OperationStatus) => {
  const color = colorForStatus(status);
  switch (status) {
    case OperationStatus.STATUS_ERROR:
      return <FiAlertTriangle style={{ color }} />;
    case OperationStatus.STATUS_WARNING:
      return <FiAlertTriangle style={{ color }} />;
    case OperationStatus.STATUS_INPROGRESS:
      return (
        <Box animation={`${spin} 2s linear infinite`} lineHeight={0}>
          <FiLoader style={{ color }} />
        </Box>
      );
    case OperationStatus.STATUS_UNKNOWN:
      return <FiLoader style={{ color }} />;
    default:
      return <FiCheckCircle style={{ color }} />;
  }
};
