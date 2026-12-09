import React from 'react';
import { screen, waitFor } from '@testing-library/react';
import type { TestHistory } from 'history';
import { createMemoryHistory } from 'history';
import { SettingsProvider } from 'contexts/Settings';
import { SettingsAPI } from 'api';
import type { ResponseOf } from '../../../../../testUtils/responseOf';
import { renderWithContexts } from '../../../../../testUtils/rtlContexts';
import { settingOptions } from '../../../../../testUtils/settingOptions';
import UIEdit from './UIEdit';

vi.mock('../../../../api');

describe('<UIEdit />', () => {
  let history: TestHistory;

  beforeEach(() => {
    vi.mocked(SettingsAPI.revertCategory).mockResolvedValue(
      {} as unknown as ResponseOf<typeof SettingsAPI.revertCategory>
    );
    vi.mocked(SettingsAPI.updateAll).mockResolvedValue(
      {} as unknown as ResponseOf<typeof SettingsAPI.updateAll>
    );
    vi.mocked(SettingsAPI.readCategory).mockResolvedValue({
      data: {
        CUSTOM_LOGIN_INFO: 'mock info',
        CUSTOM_LOGO: 'data:mock/jpeg;',
        CUSTOM_TITLE: '',
        CUSTOM_HEADER_LOGO: '',
        CUSTOM_THEME: 'html[data-theme="custom"] body { color: red; }',
        CUSTOM_THEME_NAME: 'Red',
      },
    } as unknown as ResponseOf<typeof SettingsAPI.readCategory>);
  });

  afterEach(() => {
    vi.clearAllMocks();
  });

  async function renderEdit() {
    history = createMemoryHistory({
      initialEntries: ['/settings/ui/edit'],
    });
    const result = renderWithContexts(
      <SettingsProvider value={settingOptions}>
        <UIEdit />
      </SettingsProvider>,
      { context: { router: { history } } }
    );
    await waitFor(() =>
      expect(screen.queryByRole('progressbar')).not.toBeInTheDocument()
    );
    return result;
  }

  test('initially renders without crashing', async () => {
    await renderEdit();
    expect(screen.getByRole('button', { name: 'Save' })).toBeInTheDocument();
  });

  test('should display expected form fields', async () => {
    await renderEdit();
    expect(screen.getByText('Custom Login Info')).toBeInTheDocument();
    expect(screen.getByText('Custom Login Logo')).toBeInTheDocument();
    expect(screen.getByText('Custom Theme Name')).toBeInTheDocument();
    expect(screen.getByText('Custom Theme')).toBeInTheDocument();
    expect(screen.getByDisplayValue('Red')).toBeInTheDocument();
    expect(
      screen.getByDisplayValue('html[data-theme="custom"] body { color: red; }')
    ).toBeInTheDocument();
  });

  test('should successfully send default values to api on form revert all', async () => {
    const { user } = await renderEdit();
    expect(SettingsAPI.revertCategory).toHaveBeenCalledTimes(0);
    expect(screen.queryByText('Revert settings')).not.toBeInTheDocument();
    await user.click(
      screen.getByRole('button', { name: 'Revert all to default' })
    );
    expect(await screen.findByText('Revert settings')).toBeInTheDocument();
    await user.click(
      screen.getByRole('button', { name: 'Confirm revert all' })
    );
    await waitFor(() =>
      expect(SettingsAPI.revertCategory).toHaveBeenCalledTimes(1)
    );
    expect(SettingsAPI.revertCategory).toHaveBeenCalledWith('ui');
  });

  test('should successfully send request to api on form submission', async () => {
    const { user, container } = await renderEdit();
    const loginInfo = container.querySelector('#CUSTOM_LOGIN_INFO');
    await user.clear(loginInfo!);
    await user.type(loginInfo!, 'new login info');
    await user.click(
      container.querySelector(
        'button[data-ouia-component-id="CUSTOM_LOGO-revert"]'
      )!
    );
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(SettingsAPI.updateAll).toHaveBeenCalledTimes(1));
    expect(SettingsAPI.updateAll).toHaveBeenCalledWith({
      CUSTOM_LOGIN_INFO: 'new login info',
      CUSTOM_LOGO: '',
      CUSTOM_TITLE: '',
      CUSTOM_HEADER_LOGO: '',
      CUSTOM_THEME: 'html[data-theme="custom"] body { color: red; }',
      CUSTOM_THEME_NAME: 'Red',
    });
  });

  test('should navigate to ui detail on successful submission', async () => {
    const { user } = await renderEdit();
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() =>
      expect(history.location.pathname).toEqual('/settings/ui/details')
    );
    expect(history.location.state?.hardReload).toEqual(undefined);
  });

  test('should reload after saving a changed custom theme', async () => {
    const { user, container } = await renderEdit();
    const themeName = container.querySelector('#CUSTOM_THEME_NAME');
    await user.clear(themeName!);
    await user.type(themeName!, 'Crimson');
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(SettingsAPI.updateAll).toHaveBeenCalledTimes(1));
    expect(SettingsAPI.updateAll).toHaveBeenCalledWith(
      expect.objectContaining({ CUSTOM_THEME_NAME: 'Crimson' })
    );
    await waitFor(() =>
      expect(history.location.pathname).toEqual('/settings/ui/details')
    );
    expect(history.location.state?.hardReload).toEqual(true);
  });

  test('should reload after clearing the custom theme', async () => {
    const { user, container } = await renderEdit();
    await user.click(
      container.querySelector(
        'button[data-ouia-component-id="CUSTOM_THEME-revert"]'
      )!
    );
    await user.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(SettingsAPI.updateAll).toHaveBeenCalledTimes(1));
    expect(SettingsAPI.updateAll).toHaveBeenCalledWith(
      expect.objectContaining({ CUSTOM_THEME: '' })
    );
    expect(history.location.state?.hardReload).toEqual(true);
  });

  test('should navigate to ui detail when cancel is clicked', async () => {
    const { user } = await renderEdit();
    await user.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(history.location.pathname).toEqual('/settings/ui/details');
  });

  test('should display error message on unsuccessful submission', async () => {
    const error = {
      response: {
        data: { detail: 'An error occurred' },
      },
    };
    vi.mocked(SettingsAPI.updateAll).mockImplementation(() =>
      Promise.reject(error)
    );
    const { user } = await renderEdit();
    expect(SettingsAPI.updateAll).toHaveBeenCalledTimes(0);
    await user.click(screen.getByRole('button', { name: 'Save' }));
    expect(await screen.findByText('An error occurred')).toBeInTheDocument();
    expect(SettingsAPI.updateAll).toHaveBeenCalledTimes(1);
  });

  test('should display ContentError on throw', async () => {
    vi.mocked(SettingsAPI.readCategory).mockImplementationOnce(() =>
      Promise.reject(new Error())
    );
    await renderEdit();
    expect(
      screen.getByText(
        'There was an error loading this content. Please reload the page.'
      )
    ).toBeInTheDocument();
  });
});
