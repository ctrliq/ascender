import type { InstanceGroup } from 'types/api';
import React from 'react';
import { FormRoot } from 'components/Form';
import { useLingui } from '@lingui/react/macro';
import { Form } from '@patternfly/react-core';

import FormField, { FormSubmitError } from 'components/FormField';
import FormActionGroup from 'components/FormActionGroup';
import { required, minMaxValue } from 'util/validators';
import { FormColumnLayout } from 'components/FormLayout';
import { useConfig } from 'contexts/Config';
import ExecutionSettingsFields, {
  executionSettingsInitialValues,
  executionSettingsPayload,
} from './ExecutionSettingsFields';
import type { ExecutionSettingsPayload } from './ExecutionSettingsFields';

function InstanceGroupFormFields() {
  const { t } = useLingui();
  const isSuperUser = Boolean(useConfig().me?.is_superuser);
  return (
    <>
      <FormField
        name="name"
        id="instance-group-name"
        label={t`Name`}
        type="text"
        validate={required(null)}
        isRequired
      />
      <FormField
        id="instance-group-policy-instance-minimum"
        label={t`Policy instance minimum`}
        name="policy_instance_minimum"
        type="number"
        min="0"
        validate={minMaxValue(0, 2147483647)}
        tooltip={t`Minimum number of instances that will be automatically assigned to this group when new instances come online.`}
      />
      <FormField
        id="instance-group-policy-instance-percentage"
        label={t`Policy instance percentage`}
        name="policy_instance_percentage"
        type="number"
        min="0"
        max="100"
        tooltip={t`Minimum percentage of all instances that will be automatically assigned to this group when new instances come online.`}
        validate={minMaxValue(0, 100)}
      />
      <FormField
        id="instance-group-max-concurrent-jobs"
        label={t`Max concurrent jobs`}
        name="max_concurrent_jobs"
        type="number"
        min="0"
        validate={minMaxValue(0, 2147483647)}
        tooltip={t`Maximum number of jobs to run concurrently on this group. Zero means no limit will be enforced.`}
      />
      <FormField
        id="instance-group-max-forks"
        label={t`Max forks`}
        name="max_forks"
        type="number"
        min="0"
        validate={minMaxValue(0, 2147483647)}
        tooltip={t`Maximum number of forks to allow across all jobs running concurrently on this group. Zero means no limit will be enforced.`}
      />
      {isSuperUser && <ExecutionSettingsFields />}
    </>
  );
}

/** What the instance group form posts. */
export interface InstanceGroupFormValues extends ExecutionSettingsPayload {
  name: string;
  policy_instance_minimum: number;
  policy_instance_percentage: number;
  max_concurrent_jobs: number;
  max_forks: number;
}

export interface InstanceGroupFormProps {
  instanceGroup?: Partial<InstanceGroup>;
  onSubmit: (values: InstanceGroupFormValues) => void;
  onCancel: () => void;
  submitError?: unknown;
  [key: string]: unknown;
}

function InstanceGroupForm({
  instanceGroup = {},
  onSubmit,
  onCancel,
  submitError = null,
  ...rest
}: InstanceGroupFormProps) {
  // Only system administrators may change the execution settings, so only
  // their form holds them.
  const isSuperUser = Boolean(useConfig().me?.is_superuser);
  const initialValues = {
    name: instanceGroup.name || '',
    policy_instance_minimum: instanceGroup.policy_instance_minimum || 0,
    policy_instance_percentage: instanceGroup.policy_instance_percentage || 0,
    max_concurrent_jobs: instanceGroup.max_concurrent_jobs || 0,
    max_forks: instanceGroup.max_forks || 0,
    ...(isSuperUser ? executionSettingsInitialValues(instanceGroup) : {}),
  };
  return (
    <FormRoot
      initialValues={initialValues}
      onSubmit={(values) =>
        onSubmit({
          name: values.name,
          policy_instance_minimum: values.policy_instance_minimum,
          policy_instance_percentage: values.policy_instance_percentage,
          max_concurrent_jobs: values.max_concurrent_jobs,
          max_forks: values.max_forks,
          ...executionSettingsPayload(values),
        })
      }
    >
      {(formik) => (
        <Form autoComplete="off" onSubmit={formik.handleSubmit}>
          <FormColumnLayout>
            <InstanceGroupFormFields {...rest} />
            {Boolean(submitError) && <FormSubmitError error={submitError} />}
            <FormActionGroup
              onCancel={onCancel}
              onSubmit={formik.handleSubmit}
            />
          </FormColumnLayout>
        </Form>
      )}
    </FormRoot>
  );
}

export default InstanceGroupForm;
