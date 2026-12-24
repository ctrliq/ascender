import type { SettingConfig, SummaryFieldRef } from 'types/api';
//
// Modifications Copyright (c) 2023 Ctrl IQ, Inc.
//
import React, { useCallback, useEffect } from 'react';
import { useNavigate } from 'react-router';
import { FormRoot } from 'components/Form';
import { Form } from '@patternfly/react-core';
import { CardBody } from 'components/Card';
import ContentError from 'components/ContentError';
import ContentLoading from 'components/ContentLoading';
import { FormSubmitError } from 'components/FormField';
import { FormColumnLayout } from 'components/FormLayout';
import { useSettings } from 'contexts/Settings';
import useModal from 'hooks/useModal';
import useRequest from 'hooks/useRequest';
import { SettingsAPI, ExecutionEnvironmentsAPI } from 'api';
import {
  BooleanField,
  // EncryptedField,
  ExecutionEnvField,
  InputField,
  ObjectField,
  RevertAllAlert,
  RevertFormActionGroup,
} from '../../shared';
import { pluck, formatJson } from '../../shared/settingUtils';

function MiscSystemEdit() {
  const navigate = useNavigate();
  const { isModalOpen, toggleModal, closeModal } = useModal();
  const { PUT: options = {} } = useSettings();

  const {
    isLoading,
    error,
    request: fetchSystem,
    result: system,
  } = useRequest(
    useCallback(async () => {
      const { data } = await SettingsAPI.readCategory('system');
      const systemData = pluck(
        data,
        'ACTIVITY_STREAM_ENABLED',
        'ACTIVITY_STREAM_ENABLED_FOR_INVENTORY_SYNC',
        'MANAGE_ORGANIZATION_AUTH',
        'RESTRICT_USER_IDENTITY_TO_SUPERUSERS',
        'ORG_ADMINS_CAN_SEE_ALL_USERS',
        'ASCENDER_HIDE_SYSTEM_ROLES_FROM_ACCESS',
        'AWS_SECRETS_MANAGER_ALLOW_DEFAULT_CREDENTIALS',
        'AZURE_KEYVAULT_ALLOW_MANAGED_IDENTITY',
        'REMOTE_HOST_HEADERS',
        'ASCENDER_URL_BASE',
        'WORKLOAD_IDENTITY_ENABLED',
        'WORKLOAD_IDENTITY_DEFAULT_TTL',
        'DEFAULT_EXECUTION_ENVIRONMENT',
        'PROXY_IP_ALLOWED_LIST',
        'CSRF_TRUSTED_ORIGINS'
      );

      const mergedData: Record<string, SettingConfig> = {};
      Object.keys(systemData).forEach((key) => {
        if (!options[key]) {
          return;
        }
        mergedData[key] = { ...options[key], value: systemData[key] };
      });
      return mergedData;
    }, [options]),
    null
  );

  useEffect(() => {
    fetchSystem();
  }, [fetchSystem]);

  const { error: submitError, request: submitForm } = useRequest(
    useCallback(
      async (values: Record<string, unknown>) => {
        await SettingsAPI.updateAll(values);
        navigate('/settings/miscellaneous_system/details');
      },
      [navigate]
    ),
    null
  );

  const { error: revertError, request: revertAll } = useRequest(
    useCallback(async () => {
      await SettingsAPI.revertCategory('system');
    }, []),
    null
  );

  const handleSubmit = async (form: Record<string, unknown>) => {
    await submitForm({
      ...form,
      PROXY_IP_ALLOWED_LIST: formatJson(form.PROXY_IP_ALLOWED_LIST),
      CSRF_TRUSTED_ORIGINS: formatJson(form.CSRF_TRUSTED_ORIGINS),
      REMOTE_HOST_HEADERS: formatJson(form.REMOTE_HOST_HEADERS),
      DEFAULT_EXECUTION_ENVIRONMENT:
        (form.DEFAULT_EXECUTION_ENVIRONMENT as SummaryFieldRef | null)?.id ||
        null,
    });
  };

  const handleRevertAll = async () => {
    await revertAll();

    closeModal();

    navigate('/settings/miscellaneous_system/details');
  };

  const handleCancel = () => {
    navigate('/settings/miscellaneous_system/details');
  };

  const initialValues = (fields: Record<string, SettingConfig>) =>
    Object.keys(fields).reduce(
      (acc, key) => {
        if (fields[key]?.type === 'list') {
          acc[key] = JSON.stringify(fields[key]?.value, null, 2);
        } else {
          acc[key] = fields[key]?.value ?? '';
        }
        return acc;
      },
      {} as Record<string, unknown>
    );

  // A setting's value is whatever its own type says; this one is an id, which
  // is what the lookup below is read by.
  const executionEnvironmentId =
    (system?.DEFAULT_EXECUTION_ENVIRONMENT?.value as number | null) || null;

  const {
    isLoading: isLoadingExecutionEnvironment,
    error: errorExecutionEnvironment,
    request: fetchExecutionEnvironment,
    result: executionEnvironment,
  } = useRequest(
    useCallback(async () => {
      if (!executionEnvironmentId) {
        return '';
      }
      const { data } = await ExecutionEnvironmentsAPI.readDetail(
        executionEnvironmentId
      );
      return data;
    }, [executionEnvironmentId])
  );

  useEffect(() => {
    fetchExecutionEnvironment();
  }, [fetchExecutionEnvironment]);

  return (
    <CardBody>
      {(isLoading || isLoadingExecutionEnvironment) && <ContentLoading />}
      {!(isLoading || isLoadingExecutionEnvironment) && Boolean(error) && (
        <ContentError error={error || errorExecutionEnvironment} />
      )}
      {!(isLoading || isLoadingExecutionEnvironment) && system && (
        <FormRoot
          initialValues={{
            ...initialValues(system),
            DEFAULT_EXECUTION_ENVIRONMENT: executionEnvironment
              ? { id: executionEnvironment.id, name: executionEnvironment.name }
              : null,
          }}
          onSubmit={handleSubmit}
        >
          {(formik) => (
            <Form autoComplete="off" onSubmit={formik.handleSubmit}>
              <FormColumnLayout>
                <BooleanField
                  name="ACTIVITY_STREAM_ENABLED"
                  config={system.ACTIVITY_STREAM_ENABLED}
                />
                <BooleanField
                  name="ACTIVITY_STREAM_ENABLED_FOR_INVENTORY_SYNC"
                  config={system.ACTIVITY_STREAM_ENABLED_FOR_INVENTORY_SYNC}
                />
                <ExecutionEnvField
                  name="DEFAULT_EXECUTION_ENVIRONMENT"
                  config={system.DEFAULT_EXECUTION_ENVIRONMENT}
                />
                <InputField
                  name="ASCENDER_URL_BASE"
                  config={system.ASCENDER_URL_BASE}
                  isRequired
                  type="url"
                />
                <BooleanField
                  name="WORKLOAD_IDENTITY_ENABLED"
                  config={system.WORKLOAD_IDENTITY_ENABLED}
                />
                <InputField
                  name="WORKLOAD_IDENTITY_DEFAULT_TTL"
                  config={system.WORKLOAD_IDENTITY_DEFAULT_TTL}
                  type="number"
                  isRequired
                />
                <BooleanField
                  name="ORG_ADMINS_CAN_SEE_ALL_USERS"
                  config={system.ORG_ADMINS_CAN_SEE_ALL_USERS}
                />
                <BooleanField
                  name="ASCENDER_HIDE_SYSTEM_ROLES_FROM_ACCESS"
                  config={system.ASCENDER_HIDE_SYSTEM_ROLES_FROM_ACCESS}
                />
                <BooleanField
                  name="MANAGE_ORGANIZATION_AUTH"
                  config={system.MANAGE_ORGANIZATION_AUTH}
                />
                <BooleanField
                  name="RESTRICT_USER_IDENTITY_TO_SUPERUSERS"
                  config={system.RESTRICT_USER_IDENTITY_TO_SUPERUSERS}
                />
                <BooleanField
                  name="AWS_SECRETS_MANAGER_ALLOW_DEFAULT_CREDENTIALS"
                  config={system.AWS_SECRETS_MANAGER_ALLOW_DEFAULT_CREDENTIALS}
                />
                <BooleanField
                  name="AZURE_KEYVAULT_ALLOW_MANAGED_IDENTITY"
                  config={system.AZURE_KEYVAULT_ALLOW_MANAGED_IDENTITY}
                />
                <ObjectField
                  name="REMOTE_HOST_HEADERS"
                  config={system.REMOTE_HOST_HEADERS}
                />
                <ObjectField
                  name="PROXY_IP_ALLOWED_LIST"
                  config={system.PROXY_IP_ALLOWED_LIST}
                />
                <ObjectField
                  name="CSRF_TRUSTED_ORIGINS"
                  config={system.CSRF_TRUSTED_ORIGINS}
                />
                {Boolean(submitError) && (
                  <FormSubmitError error={submitError} />
                )}
                {Boolean(revertError) && (
                  <FormSubmitError error={revertError} />
                )}
              </FormColumnLayout>
              <RevertFormActionGroup
                onCancel={handleCancel}
                onSubmit={formik.handleSubmit}
                onRevert={toggleModal}
              />
              {isModalOpen && (
                <RevertAllAlert
                  onClose={closeModal}
                  onRevertAll={handleRevertAll}
                />
              )}
            </Form>
          )}
        </FormRoot>
      )}
    </CardBody>
  );
}

export default MiscSystemEdit;
