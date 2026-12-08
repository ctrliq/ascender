import type { Mock } from 'vitest';
import type { InstanceGroup } from 'types/api';
import React from 'react';
import { screen, waitFor } from '@testing-library/react';
import { InstanceGroupsAPI } from 'api';
import { renderWithContexts } from '../../../../testUtils/rtlContexts';

import type { ResponseOf } from '../../../../testUtils/responseOf';
import InstanceGroupForm from './InstanceGroupForm';

vi.mock('../../../api');

const instanceGroup = {
  id: 7,
  type: 'instance_group',
  url: '/api/v2/instance_groups/7/',
  related: {
    jobs: '/api/v2/instance_groups/7/jobs/',
    instances: '/api/v2/instance_groups/7/instances/',
  },
  name: 'Bar',
  created: '2020-07-21T18:41:02.818081Z',
  modified: '2020-07-24T20:32:03.121079Z',
  capacity: 24,
  committed_capacity: 0,
  consumed_capacity: 0,
  percent_capacity_remaining: 100.0,
  jobs_running: 0,
  jobs_total: 0,
  instances: 1,
  controller: null,
  is_container_group: false,
  credential: null,
  policy_instance_percentage: 46,
  policy_instance_minimum: 12,
  policy_instance_list: [],
  pod_spec_override: '',
  summary_fields: {
    user_capabilities: {
      edit: true,
      delete: true,
    },
  },
};

describe('<InstanceGroupForm/>', () => {
  let onCancel: Mock;
  let onSubmit: Mock;

  beforeEach(() => {
    onCancel = vi.fn();
    onSubmit = vi.fn();
    vi.mocked(InstanceGroupsAPI.readOptions).mockResolvedValue({
      data: {
        actions: {
          POST: {
            container_run_options: {
              default: ['--network', 'slirp4netns:enable_ipv6=true'],
            },
            isolation_show_paths: { default: ['/etc/pki'] },
          },
        },
      },
    } as unknown as ResponseOf<typeof InstanceGroupsAPI.readOptions>);
  });

  afterEach(() => {
    vi.clearAllMocks();
  });

  function setup() {
    return renderWithContexts(
      <InstanceGroupForm
        onCancel={onCancel}
        onSubmit={onSubmit}
        instanceGroup={instanceGroup as unknown as Partial<InstanceGroup>}
      />
    );
  }

  test('should display form fields properly', async () => {
    const { container } = setup();
    await waitFor(() =>
      expect(InstanceGroupsAPI.readOptions).toHaveBeenCalled()
    );
    // FormField labelIcon Popovers break getByLabelText, so query inputs by id.
    expect(container.querySelector('#instance-group-name')).toBeInTheDocument();
    expect(
      container.querySelector('#instance-group-policy-instance-minimum')
    ).toBeInTheDocument();
    expect(
      container.querySelector('#instance-group-policy-instance-percentage')
    ).toBeInTheDocument();
  });

  test('should call onSubmit when form submitted', async () => {
    const { user } = setup();
    expect(onSubmit).not.toHaveBeenCalled();
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
  });

  test('should update form values', async () => {
    const { user, container } = setup();
    const nameInput = container.querySelector('#instance-group-name');
    const minInput = container.querySelector(
      '#instance-group-policy-instance-minimum'
    );

    await user.clear(nameInput!);
    await user.type(nameInput!, 'Foo');
    await user.clear(minInput!);
    await user.type(minInput!, '10');

    expect(nameInput).toHaveValue('Foo');
    expect(minInput).toHaveValue(10);
    expect(
      container.querySelector('#instance-group-policy-instance-percentage')
    ).toHaveValue(46);
  });

  test('should call handleCancel when Cancel button is clicked', async () => {
    const { user } = setup();
    expect(onCancel).not.toHaveBeenCalled();
    await user.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(onCancel).toHaveBeenCalled();
  });
});

describe('<InstanceGroupForm/> execution settings', () => {
  let onSubmit: Mock;

  beforeEach(() => {
    onSubmit = vi.fn();
    vi.mocked(InstanceGroupsAPI.readOptions).mockResolvedValue({
      data: {
        actions: {
          POST: {
            container_run_options: {
              default: ['--network', 'slirp4netns:enable_ipv6=true'],
            },
            isolation_show_paths: { default: ['/etc/pki'] },
          },
        },
      },
    } as unknown as ResponseOf<typeof InstanceGroupsAPI.readOptions>);
  });

  afterEach(() => {
    vi.clearAllMocks();
  });

  function setup(group: Record<string, unknown>, isSuperUser = true) {
    return renderWithContexts(
      <InstanceGroupForm
        onCancel={vi.fn()}
        onSubmit={onSubmit}
        instanceGroup={group as unknown as Partial<InstanceGroup>}
      />,
      {
        context: {
          config: { version: '1.0', me: { is_superuser: isSuperUser } },
        },
      }
    );
  }

  test('a group left alone keeps following the global settings', async () => {
    const { user } = setup(instanceGroup);
    await waitFor(() =>
      expect(InstanceGroupsAPI.readOptions).toHaveBeenCalled()
    );
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    expect(onSubmit.mock.calls[0]![0]).toMatchObject({
      container_run_options: null,
      isolation_show_paths: null,
      task_env: null,
    });
  });

  test('overriding the run options starts from the global ones', async () => {
    const { user, container } = setup(instanceGroup);
    await waitFor(() =>
      expect(InstanceGroupsAPI.readOptions).toHaveBeenCalled()
    );
    await user.click(
      container.querySelector('#instance-group-override-container-run-options')!
    );
    await waitFor(() =>
      expect(
        container.querySelector('#instance-group-container-run-options-field')
      ).toHaveTextContent('slirp4netns:enable_ipv6=true')
    );
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    expect(onSubmit.mock.calls[0]![0]).toMatchObject({
      container_run_options: ['--network', 'slirp4netns:enable_ipv6=true'],
      isolation_show_paths: null,
      task_env: null,
    });
  });

  test('the settings a group has are kept, and unticking one drops it', async () => {
    const { user, container } = setup({
      ...instanceGroup,
      container_run_options: ['--network', 'pasta'],
      isolation_show_paths: [],
      task_env: { HTTPS_PROXY: 'proxy.lab:3128' },
    });
    await waitFor(() =>
      expect(InstanceGroupsAPI.readOptions).toHaveBeenCalled()
    );
    expect(
      container.querySelector('#instance-group-override-task-env')
    ).toBeChecked();
    await user.click(
      container.querySelector('#instance-group-override-task-env')!
    );
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    expect(onSubmit.mock.calls[0]![0]).toMatchObject({
      container_run_options: ['--network', 'pasta'],
      isolation_show_paths: [],
      task_env: null,
    });
  });

  test('only system administrators see or send them', async () => {
    const { user, container } = setup(instanceGroup, false);
    expect(
      container.querySelector('#instance-group-override-container-run-options')
    ).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    expect(onSubmit.mock.calls[0]![0]).not.toHaveProperty(
      'container_run_options'
    );
    expect(onSubmit.mock.calls[0]![0]).not.toHaveProperty('task_env');
    expect(InstanceGroupsAPI.readOptions).not.toHaveBeenCalled();
  });
});
