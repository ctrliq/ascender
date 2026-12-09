import type { SettingConfig } from 'types/api';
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
import { SettingsAPI } from 'api';
import {
  FileUploadField,
  InputField,
  TextAreaField,
} from '../../shared/SharedFields';
import { RevertAllAlert, RevertFormActionGroup } from '../../shared';

function UIEdit() {
  const navigate = useNavigate();
  const { isModalOpen, toggleModal, closeModal } = useModal();
  const { PUT: options = {} } = useSettings();

  const {
    isLoading,
    error,
    request: fetchUI,
    result: uiData,
  } = useRequest(
    useCallback(async () => {
      const { data } = await SettingsAPI.readCategory('ui');
      const mergedData: Record<string, SettingConfig> = {};
      Object.keys(data).forEach((key) => {
        if (!options[key]) {
          return;
        }
        // Spread rather than assign: options[key] is the object the Settings
        // context holds and every other screen reads, so writing a value into
        // it put this category's values into shared state.
        mergedData[key] = {
          ...options[key],
          value: data[key] ?? { value: null, label: '' }, // Fallback for undefined values
        };
      });
      return mergedData;
    }, [options]),
    null
  );

  useEffect(() => {
    fetchUI();
  }, [fetchUI]);

  const { error: submitError, request: submitForm } = useRequest(
    useCallback(
      async (values: Record<string, unknown>) => {
        await SettingsAPI.updateAll(values);
        // The custom theme is installed once, when the app's config loads, so
        // a change to it only takes effect, and only reaches the theme list,
        // after a reload.
        const themeChanged = ['CUSTOM_THEME', 'CUSTOM_THEME_NAME'].some(
          (key) => (values[key] ?? '') !== (uiData?.[key]?.value ?? '')
        );
        navigate(
          '/settings/ui/details',
          themeChanged ? { state: { hardReload: true } } : undefined
        );
      },
      [navigate, uiData]
    ),
    null
  );

  const { error: revertError, request: revertAll } = useRequest(
    useCallback(async () => {
      await SettingsAPI.revertCategory('ui');
    }, []),
    null
  );

  const handleSubmit = async (form: Record<string, unknown>) => {
    await submitForm(form);
  };

  const handleRevertAll = async () => {
    await revertAll();

    closeModal();

    navigate('/settings/ui/details', {
      state: { hardReload: true },
    });
  };

  const handleCancel = () => {
    navigate('/settings/ui/details');
  };

  return (
    <CardBody>
      {Boolean(isLoading) && <ContentLoading />}
      {!isLoading && Boolean(error) && <ContentError error={error} />}
      {!isLoading && uiData && (
        <FormRoot
          initialValues={{
            CUSTOM_LOGIN_INFO: uiData?.CUSTOM_LOGIN_INFO?.value ?? '',
            CUSTOM_TITLE: uiData?.CUSTOM_TITLE?.value ?? '',
            CUSTOM_LOGO: uiData?.CUSTOM_LOGO?.value ?? '',
            CUSTOM_HEADER_LOGO: uiData?.CUSTOM_HEADER_LOGO?.value ?? '',
            CUSTOM_THEME_NAME: uiData?.CUSTOM_THEME_NAME?.value ?? '',
            CUSTOM_THEME: uiData?.CUSTOM_THEME?.value ?? '',
          }}
          onSubmit={handleSubmit}
        >
          {(formik) => (
            <Form autoComplete="off" onSubmit={formik.handleSubmit}>
              <FormColumnLayout>
                <TextAreaField
                  name="CUSTOM_LOGIN_INFO"
                  config={uiData.CUSTOM_LOGIN_INFO}
                />
                <TextAreaField
                  name="CUSTOM_TITLE"
                  config={uiData.CUSTOM_TITLE}
                />
                <FileUploadField
                  name="CUSTOM_LOGO"
                  config={uiData.CUSTOM_LOGO}
                  type="dataURL"
                />
                <FileUploadField
                  name="CUSTOM_HEADER_LOGO"
                  config={uiData.CUSTOM_HEADER_LOGO}
                  type="dataURL"
                />
                <InputField
                  name="CUSTOM_THEME_NAME"
                  config={uiData.CUSTOM_THEME_NAME}
                />
                <FileUploadField
                  name="CUSTOM_THEME"
                  config={uiData.CUSTOM_THEME}
                  type="text"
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

export default UIEdit;
