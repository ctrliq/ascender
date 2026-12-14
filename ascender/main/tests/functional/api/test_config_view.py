import pytest

from ascender.api.versioning import reverse


@pytest.mark.django_db
@pytest.mark.parametrize('enabled', [True, False])
def test_config_tells_any_user_whether_output_streams_live(get, rando, settings, enabled):
    # Job viewers who cannot read the UI settings still need this one.
    settings.UI_LIVE_UPDATES_ENABLED = enabled

    response = get(reverse('api:api_v2_config_view'), rando, expect=200)

    assert response.data['ui_live_updates_enabled'] is enabled
