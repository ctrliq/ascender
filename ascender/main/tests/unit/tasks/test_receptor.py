from unittest import mock

import pytest

from ascender.main.tasks import receptor


class FakeClock:
    def __init__(self):
        self.now = 1000.0

    def time(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds


@pytest.fixture
def receptor_ctl(mocker):
    """A receptor whose work unit takes ``ctl.duration`` seconds, by a clock that only sleep() moves"""
    clock = FakeClock()
    mocker.patch.object(receptor, 'time', clock)
    mocker.patch.object(receptor, 'read_receptor_config', return_value=[])
    mocker.patch.object(receptor, 'get_conn_type', return_value=None)
    mocker.patch.object(receptor, 'get_tls_client', return_value=None)
    mocker.patch.object(receptor, 'work_signing_enabled', return_value=False)

    ctl = mock.MagicMock(duration=0.0)
    ctl.submit_work.return_value = {'unitid': 'abc'}
    ctl.get_work_results.return_value.read.return_value = b'(changed: True)'
    started = clock.now

    def simple_command(command):
        if command.startswith('work release'):
            return {'released': 'abc'}
        return {'StateName': 'Succeeded' if clock.now - started >= ctl.duration else 'Running'}

    ctl.simple_command.side_effect = simple_command
    mocker.patch.object(receptor, 'get_receptor_ctl', return_value=ctl)
    return ctl


def test_cleanup_may_outlast_the_default_timeout(receptor_ctl):
    receptor_ctl.duration = 120.0
    assert receptor.worker_cleanup('node', {'image_prune': True}) == '(changed: True)'
    # the timeout is ours to enforce, not an option of the work unit
    assert 'timeout' not in receptor_ctl.submit_work.call_args.kwargs


def test_cleanup_gives_up_after_its_timeout(receptor_ctl):
    receptor_ctl.duration = 120.0
    with pytest.raises(receptor.RemoteJobError, match='timeout'):
        receptor.worker_cleanup('node', {'image_prune': True}, timeout=60.0)
    receptor_ctl.simple_command.assert_called_with('work release abc')


def test_health_check_keeps_the_short_timeout(receptor_ctl):
    receptor_ctl.duration = 30.0
    data = receptor.worker_info('node')
    assert any('timeout' in error for error in data['errors'])
