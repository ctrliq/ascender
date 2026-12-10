import type { InstanceGroup } from 'types/api';
import React from 'react';

import { useLingui } from '@lingui/react/macro';

import { Detail } from 'components/DetailList';
import './ExecutionSettingsDetails.css';

function Lines({ lines, dataCy }: { lines: string[]; dataCy: string }) {
  return (
    <pre className="ascender-execution-settings__value" data-cy={dataCy}>
      {lines.join('\n')}
    </pre>
  );
}

export interface ExecutionSettingsDetailsProps {
  instanceGroup: Partial<InstanceGroup>;
}

/**
 * The execution settings a group sets itself. Those it leaves to the global
 * settings show nothing.
 */
function ExecutionSettingsDetails({
  instanceGroup,
}: ExecutionSettingsDetailsProps) {
  const { t } = useLingui();
  const { container_run_options, isolation_show_paths, task_env } =
    instanceGroup;
  const none = t`None`;

  return (
    <>
      {Array.isArray(container_run_options) && (
        <Detail
          fullWidth
          label={t`Container run options`}
          helpText={t`Options passed to podman run for the jobs of this group, instead of the global Container Run Options.`}
          dataCy="instance-group-container-run-options"
          value={
            <Lines
              lines={[container_run_options.join(' ') || none]}
              dataCy="instance-group-container-run-options-lines"
            />
          }
        />
      )}
      {Array.isArray(isolation_show_paths) && (
        <Detail
          fullWidth
          label={t`Paths to expose to isolated jobs`}
          helpText={t`Paths exposed to the jobs of this group, instead of the global ones.`}
          dataCy="instance-group-isolation-show-paths"
          value={
            <Lines
              lines={
                isolation_show_paths.length ? isolation_show_paths : [none]
              }
              dataCy="instance-group-isolation-show-paths-lines"
            />
          }
        />
      )}
      {task_env && Object.keys(task_env).length > 0 && (
        <Detail
          fullWidth
          label={t`Environment variables`}
          helpText={t`Environment variables set for the jobs of this group, on top of the global Extra Environment Variables.`}
          dataCy="instance-group-task-env"
          value={
            <Lines
              lines={Object.entries(task_env).map(
                ([key, value]) => `${key}=${value}`
              )}
              dataCy="instance-group-task-env-lines"
            />
          }
        />
      )}
    </>
  );
}

export default ExecutionSettingsDetails;
