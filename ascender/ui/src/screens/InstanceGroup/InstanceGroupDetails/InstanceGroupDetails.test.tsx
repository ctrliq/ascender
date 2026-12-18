import type { InstanceGroup } from 'types/api';
import React from 'react';
import { screen, waitFor } from '@testing-library/react';
import { createMemoryHistory } from 'history';

import {
  InstanceGroupsAPI,
  OrganizationsAPI,
  InventoriesAPI,
  UnifiedJobTemplatesAPI,
} from 'api';
import type { ResponseOf } from '../../../../testUtils/responseOf';
import {
  renderWithContexts,
  assertDetail,
} from '../../../../testUtils/rtlContexts';

import InstanceGroupDetails from './InstanceGroupDetails';

vi.mock('../../../api');

// Build fresh objects per test so capability mutations don't leak between tests.
function buildInstanceGroup(overrides = {}) {
  return {
    id: 1,
    name: 'Foo',
    type: 'instance_group',
    url: '/api/v2/instance_groups/1/',
    capacity: 10,
    policy_instance_minimum: 10,
    policy_instance_percentage: 50,
    percent_capacity_remaining: 60,
    max_concurrent_jobs: 0,
    max_forks: 0,
    is_container_group: false,
    created: '2020-07-21T18:41:02.818081Z',
    modified: '2020-07-24T20:32:03.121079Z',
    summary_fields: {
      user_capabilities: {
        edit: true,
        delete: true,
      },
    },
    ...overrides,
  };
}

describe('<InstanceGroupDetails/>', () => {
  beforeEach(() => {
    // The DeleteButton fetches related-resource counts before confirming.
    vi.mocked(OrganizationsAPI.read).mockResolvedValue({
      data: { count: 0 },
    } as unknown as ResponseOf<typeof OrganizationsAPI.read>);
    vi.mocked(InventoriesAPI.read).mockResolvedValue({
      data: { count: 0 },
    } as unknown as ResponseOf<typeof InventoriesAPI.read>);
    vi.mocked(UnifiedJobTemplatesAPI.read).mockResolvedValue({
      data: { count: 0 },
    } as unknown as ResponseOf<typeof UnifiedJobTemplatesAPI.read>);
  });

  afterEach(() => {
    vi.clearAllMocks();
  });

  test('should render details properly', () => {
    const instanceGroup = buildInstanceGroup();
    renderWithContexts(
      <InstanceGroupDetails
        instanceGroup={instanceGroup as unknown as InstanceGroup}
      />
    );

    assertDetail('Name', 'Foo');
    assertDetail('Type', 'Instance group');
    assertDetail('Policy instance minimum', '10');
    assertDetail('Policy instance percentage', '50 %');
    assertDetail(
      'Used capacity',
      `${100 - instanceGroup.percent_capacity_remaining} %`
    );
  });

  test('shows the execution settings the group sets itself', () => {
    const instanceGroup = {
      ...buildInstanceGroup(),
      container_run_options: ['--network', 'pasta'],
      isolation_show_paths: [],
      task_env: { HTTPS_PROXY: 'proxy.lab:3128', NO_PROXY: '.lab' },
    };
    renderWithContexts(
      <InstanceGroupDetails
        instanceGroup={instanceGroup as unknown as InstanceGroup}
      />
    );

    assertDetail('Container run options', '--network pasta');
    // an empty list is a choice of its own, unlike following the global setting
    assertDetail('Paths to expose to isolated jobs', 'None');
    expect(
      screen.getByText(
        (_, el) =>
          el?.getAttribute('data-cy') === 'instance-group-task-env-lines'
      )
    ).toHaveTextContent('HTTPS_PROXY=proxy.lab:3128 NO_PROXY=.lab');
  });

  test('shows nothing for the settings left to the global ones', () => {
    renderWithContexts(
      <InstanceGroupDetails
        instanceGroup={buildInstanceGroup() as unknown as InstanceGroup}
      />
    );
    expect(screen.queryByText('Container run options')).not.toBeInTheDocument();
    expect(screen.queryByText('Environment variables')).not.toBeInTheDocument();
  });

  test('expected api call is made for delete', async () => {
    const instanceGroup = buildInstanceGroup();
    const history = createMemoryHistory({
      initialEntries: ['/instance_groups/1/details'],
    });
    vi.mocked(InstanceGroupsAPI.destroy).mockResolvedValue(
      {} as unknown as ResponseOf<typeof InstanceGroupsAPI.destroy>
    );
    const { user } = renderWithContexts(
      <InstanceGroupDetails
        instanceGroup={instanceGroup as unknown as InstanceGroup}
      />,
      { context: { router: { history } } }
    );

    await user.click(screen.getByRole('button', { name: 'Delete' }));
    await user.click(
      await screen.findByRole('button', { name: 'Confirm Delete' })
    );

    await waitFor(() =>
      expect(InstanceGroupsAPI.destroy).toHaveBeenCalledTimes(1)
    );
    expect(history.location.pathname).toBe('/instance_groups');
  });

  test('should not render delete button when delete capability is false', () => {
    const instanceGroup = buildInstanceGroup({
      summary_fields: { user_capabilities: { edit: true, delete: false } },
    });
    renderWithContexts(
      <InstanceGroupDetails
        instanceGroup={instanceGroup as unknown as InstanceGroup}
      />
    );

    expect(
      screen.queryByRole('button', { name: 'Delete' })
    ).not.toBeInTheDocument();
  });

  test('should not render edit button when edit capability is false', () => {
    const instanceGroup = buildInstanceGroup({
      summary_fields: { user_capabilities: { edit: false, delete: true } },
    });
    renderWithContexts(
      <InstanceGroupDetails
        instanceGroup={instanceGroup as unknown as InstanceGroup}
      />
    );

    expect(
      screen.queryByRole('link', { name: 'Edit' })
    ).not.toBeInTheDocument();
  });
});
