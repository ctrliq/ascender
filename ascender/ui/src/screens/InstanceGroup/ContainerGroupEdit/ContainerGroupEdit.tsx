import type { InstanceGroup } from 'types/api';
import React, { useState, useEffect, useCallback } from 'react';
import { useNavigate } from 'react-router';
import { Card, PageSection } from '@patternfly/react-core';

import { CardBody } from 'components/Card';
import { InstanceGroupsAPI } from 'api';
import useRequest from 'hooks/useRequest';
import ContentError from 'components/ContentError';
import ContentLoading from 'components/ContentLoading';
import { useConfig } from 'contexts/Config';
import ContainerGroupForm from '../shared/ContainerGroupForm';
import type { ContainerGroupFormValues } from '../shared/ContainerGroupForm';

export interface ContainerGroupEditProps {
  instanceGroup: InstanceGroup;
  [key: string]: unknown;
}

function ContainerGroupEdit({ instanceGroup }: ContainerGroupEditProps) {
  const navigate = useNavigate();
  const [submitError, setSubmitError] = useState<unknown>(null);
  // Only a system administrator may change the pod spec. The form shows it
  // to everyone else read-only but may still reformat it (JSON is
  // pretty-printed, the YAML/JSON toggle converts it), so leave it out of
  // their update rather than send a value the API would take for a change.
  const isSuperUser = Boolean(useConfig().me?.is_superuser);
  const detailsIUrl = `/instance_groups/container_group/${instanceGroup.id}/details`;

  const {
    error: fetchError,
    isLoading,
    request: fetchInitialPodSpec,
    result: initialPodSpec,
  } = useRequest(
    useCallback(async () => {
      const { data } = await InstanceGroupsAPI.readInstanceGroupOptions(
        instanceGroup.id
      );
      return (data.actions.PUT?.pod_spec_override?.default ?? {}) as Record<
        string,
        unknown
      >;
    }, [instanceGroup.id]),
    {
      initialPodSpec: {},
    }
  );

  useEffect(() => {
    fetchInitialPodSpec();
  }, [fetchInitialPodSpec]);

  const handleSubmit = async (values: ContainerGroupFormValues) => {
    try {
      await InstanceGroupsAPI.update(instanceGroup.id, {
        name: values.name,
        credential:
          values.credential && !values.mesh_node ? values.credential.id : null,
        mesh_node: values.mesh_node ? values.mesh_node.id : null,
        ...(isSuperUser && {
          pod_spec_override: values.override ? values.pod_spec_override : null,
        }),
        max_forks: values.max_forks ? values.max_forks : 0,
        max_concurrent_jobs: values.max_concurrent_jobs
          ? values.max_concurrent_jobs
          : 0,
        is_container_group: true,
      });
      navigate(detailsIUrl);
    } catch (error) {
      setSubmitError(error);
    }
  };
  const handleCancel = () => {
    navigate(detailsIUrl);
  };

  if (fetchError) {
    return (
      <PageSection hasBodyWrapper={false}>
        <Card>
          <CardBody>
            <ContentError error={fetchError} />
          </CardBody>
        </Card>
      </PageSection>
    );
  }

  if (isLoading) {
    return (
      <CardBody>
        <ContentLoading />
      </CardBody>
    );
  }

  return (
    <CardBody>
      <ContainerGroupForm
        instanceGroup={instanceGroup}
        initialPodSpec={initialPodSpec}
        onSubmit={handleSubmit}
        submitError={submitError}
        onCancel={handleCancel}
      />
    </CardBody>
  );
}

export default ContainerGroupEdit;
