import type { InstanceGroup } from 'types/api';
import React, { useCallback, useEffect, useRef } from 'react';

import { useLingui } from '@lingui/react/macro';
import { FormGroup } from '@patternfly/react-core';

import { useField, useFormContext } from 'components/Form';
import { CheckboxField } from 'components/FormField';
import { CodeEditorField } from 'components/CodeEditor';
import {
  FormCheckboxLayout,
  FormFullWidthLayout,
  SubFormLayout,
} from 'components/FormLayout';
import { InstanceGroupsAPI } from 'api';
import useRequest from 'hooks/useRequest';

/**
 * The execution settings of a group as the form holds them: whether the group
 * sets each one, and its value as the JSON the editor shows.
 */
export interface ExecutionSettingsFormValues {
  override_container_run_options: boolean;
  container_run_options: string;
  override_isolation_show_paths: boolean;
  isolation_show_paths: string;
  override_task_env: boolean;
  task_env: string;
}

export interface ExecutionSettingsPayload {
  container_run_options?: string[] | null;
  isolation_show_paths?: string[] | null;
  task_env?: Record<string, string> | null;
}

function toEditor(value: unknown): string {
  return value === null || value === undefined
    ? ''
    : JSON.stringify(value, null, 2);
}

export function executionSettingsInitialValues(
  instanceGroup: Partial<InstanceGroup>
): ExecutionSettingsFormValues {
  const { container_run_options, isolation_show_paths, task_env } =
    instanceGroup;
  return {
    override_container_run_options:
      container_run_options !== null && container_run_options !== undefined,
    container_run_options: toEditor(container_run_options),
    override_isolation_show_paths:
      isolation_show_paths !== null && isolation_show_paths !== undefined,
    isolation_show_paths: toEditor(isolation_show_paths),
    override_task_env: task_env !== null && task_env !== undefined,
    task_env: toEditor(task_env),
  };
}

/**
 * What to send for the execution settings. A setting the group does not
 * override goes as null, so it follows the global one again. Nothing is sent
 * when the form never held them, which is how other users edit a group.
 */
export function executionSettingsPayload(
  values: Partial<ExecutionSettingsFormValues>
): ExecutionSettingsPayload {
  if (!('override_task_env' in values)) {
    return {};
  }
  return {
    container_run_options: values.override_container_run_options
      ? JSON.parse(values.container_run_options || '[]')
      : null,
    isolation_show_paths: values.override_isolation_show_paths
      ? JSON.parse(values.isolation_show_paths || '[]')
      : null,
    task_env: values.override_task_env
      ? JSON.parse(values.task_env || '{}')
      : null,
  };
}

function parse(value: unknown): { parsed?: unknown; error?: string } {
  try {
    return { parsed: JSON.parse(String(value ?? '')) };
  } catch (error) {
    return { error: (error as Error).message };
  }
}

function useListValidator() {
  const { t } = useLingui();
  return useCallback(
    (value: unknown) => {
      const { parsed, error } = parse(value);
      if (error) {
        return error;
      }
      if (
        !Array.isArray(parsed) ||
        parsed.some((item) => typeof item !== 'string')
      ) {
        return t`Enter a JSON list of strings.`;
      }
      return undefined;
    },
    [t]
  );
}

function useEnvValidator() {
  const { t } = useLingui();
  return useCallback(
    (value: unknown) => {
      const { parsed, error } = parse(value);
      if (error) {
        return error;
      }
      if (
        typeof parsed !== 'object' ||
        parsed === null ||
        Array.isArray(parsed) ||
        Object.values(parsed).some(
          (item) => !['string', 'number'].includes(typeof item)
        )
      ) {
        return t`Enter a JSON object of variable names and values.`;
      }
      return undefined;
    },
    [t]
  );
}

/** Fills an empty editor with where to start from when its checkbox gets ticked. */
function useSeedWhenTurnedOn(
  checked: boolean,
  value: string,
  name: string,
  seed: string
) {
  const { setFieldValue } = useFormContext<Record<string, unknown>>();
  const wasChecked = useRef(checked);
  useEffect(() => {
    if (checked && !wasChecked.current && !value) {
      setFieldValue(name, seed);
    }
    wasChecked.current = checked;
  }, [checked, value, name, seed, setFieldValue]);
}

export interface ExecutionSettingsFieldsProps {
  /** Container groups run pods, not podman, so they take no podman options. */
  isContainerGroup?: boolean;
}

function ExecutionSettingsFields({
  isContainerGroup = false,
}: ExecutionSettingsFieldsProps) {
  const { t } = useLingui();
  const [runOptionsOverride] = useField<boolean>(
    'override_container_run_options'
  );
  const [runOptions] = useField<string>('container_run_options');
  const [showPathsOverride] = useField<boolean>(
    'override_isolation_show_paths'
  );
  const [showPaths] = useField<string>('isolation_show_paths');
  const [taskEnvOverride] = useField<boolean>('override_task_env');
  const [taskEnv] = useField<string>('task_env');
  const validateList = useListValidator();
  const validateEnv = useEnvValidator();

  // The global settings, so that overriding one starts from what the group
  // follows today rather than from nothing.
  const { request: fetchDefaults, result: defaults } = useRequest(
    useCallback(async () => {
      const { data } = await InstanceGroupsAPI.readOptions();
      const post = (data.actions?.POST ?? {}) as Record<
        string,
        { default?: unknown }
      >;
      return {
        container_run_options: post.container_run_options?.default ?? [],
        isolation_show_paths: post.isolation_show_paths?.default ?? [],
      };
    }, []),
    { container_run_options: [], isolation_show_paths: [] }
  );

  useEffect(() => {
    fetchDefaults();
  }, [fetchDefaults]);

  useSeedWhenTurnedOn(
    runOptionsOverride.value,
    runOptions.value,
    'container_run_options',
    toEditor(defaults.container_run_options)
  );
  useSeedWhenTurnedOn(
    showPathsOverride.value,
    showPaths.value,
    'isolation_show_paths',
    toEditor(defaults.isolation_show_paths)
  );
  useSeedWhenTurnedOn(taskEnvOverride.value, taskEnv.value, 'task_env', '{}');

  return (
    <>
      <FormGroup
        fieldId="instance-group-execution-settings"
        label={t`Execution settings`}
      >
        <FormCheckboxLayout>
          {!isContainerGroup && (
            <CheckboxField
              name="override_container_run_options"
              id="instance-group-override-container-run-options"
              label={t`Override container run options`}
              tooltip={t`Use these podman run options for the jobs of this group instead of the global Container Run Options, for example when its execution nodes run a podman that needs a different network.`}
            />
          )}
          <CheckboxField
            name="override_isolation_show_paths"
            id="instance-group-override-isolation-show-paths"
            label={t`Override paths to expose to isolated jobs`}
            tooltip={
              isContainerGroup
                ? t`Mount these host paths in the pods of this group instead of the global ones. They are only mounted when mounting isolated paths on Kubernetes is enabled.`
                : t`Expose these paths to the jobs of this group instead of the global ones.`
            }
          />
          <CheckboxField
            name="override_task_env"
            id="instance-group-override-task-env"
            label={t`Add environment variables`}
            tooltip={t`Set these environment variables for the jobs of this group, on top of the global Extra Environment Variables. A variable set here wins over the global one.`}
          />
        </FormCheckboxLayout>
      </FormGroup>
      {!isContainerGroup && runOptionsOverride.value && (
        <SubFormLayout>
          <FormFullWidthLayout>
            <CodeEditorField
              id="instance-group-container-run-options"
              name="container_run_options"
              label={t`Container run options`}
              tooltip={t`JSON list of options passed to podman run, for example ["--network", "pasta"]. An empty list passes none.`}
              mode="json"
              validate={validateList}
            />
          </FormFullWidthLayout>
        </SubFormLayout>
      )}
      {showPathsOverride.value && (
        <SubFormLayout>
          <FormFullWidthLayout>
            <CodeEditorField
              id="instance-group-isolation-show-paths"
              name="isolation_show_paths"
              label={t`Paths to expose to isolated jobs`}
              tooltip={t`JSON list of paths in the format HOST-DIR[:CONTAINER-DIR[:OPTIONS]]. An empty list exposes none.`}
              mode="json"
              validate={validateList}
            />
          </FormFullWidthLayout>
        </SubFormLayout>
      )}
      {taskEnvOverride.value && (
        <SubFormLayout>
          <FormFullWidthLayout>
            <CodeEditorField
              id="instance-group-task-env"
              name="task_env"
              label={t`Environment variables`}
              tooltip={t`JSON object of environment variables, for example {"HTTPS_PROXY": "proxy.example.com:3128"}.`}
              mode="json"
              validate={validateEnv}
            />
          </FormFullWidthLayout>
        </SubFormLayout>
      )}
    </>
  );
}

export default ExecutionSettingsFields;
