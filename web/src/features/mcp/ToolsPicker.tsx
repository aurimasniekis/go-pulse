import { Checkbox, SimpleGrid, Stack, Switch, Text } from '@mantine/core'
import type { MCPToolInfo, ToolAccess } from '@/lib/mcp'

/**
 * Edits an MCP tool allowlist (ADR-0052): every tool (the default), or only the ticked ones. It only narrows what an app
 * or token can do: each tool still checks the grants.
 */
export function ToolsPicker({ tools, value, onChange, disabled }: { tools: MCPToolInfo[]; value: ToolAccess; onChange: (a: ToolAccess) => void; disabled?: boolean }) {
  return (
    <Stack gap="xs" data-testid="tools-picker">
      <Switch
        label="Every tool"
        description="The grants still decide what each tool may read or publish. Turn this off to allow only some tools."
        checked={value.all}
        disabled={disabled}
        onChange={(e) => onChange(e.currentTarget.checked ? { all: true } : { all: false, tools: tools.map((t) => t.name) })}
      />
      {!value.all && (
        <Checkbox.Group value={value.tools ?? []} onChange={(v) => onChange({ all: false, tools: v })} aria-label="Allowed tools">
          <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="xs" verticalSpacing={6}>
            {tools.map((t) => (
              <Checkbox
                key={t.name}
                value={t.name}
                disabled={disabled}
                aria-label={t.name}
                label={
                  <Text size="sm" className="mono" span>
                    {t.name}
                  </Text>
                }
                description={t.does}
              />
            ))}
          </SimpleGrid>
        </Checkbox.Group>
      )}
    </Stack>
  )
}
