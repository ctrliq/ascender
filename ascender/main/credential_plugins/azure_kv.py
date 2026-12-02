from .plugin import CredentialPlugin

from ascender.settings.typed import settings
from django.utils.translation import gettext_lazy as _

# Cloud environment names as previously provided by msrestazure.azure_cloud
# (https://github.com/Azure/msrestazure-for-python/blob/master/msrestazure/azure_cloud.py).
# msrestazure is EOL (and pulled in the abandoned adal package); the AAD
# authority hosts now come from azure.identity. Microsoft Cloud Germany closed
# in 2021 - its literal host is kept (instead of the deprecated
# AzureAuthorityHosts.AZURE_GERMANY constant, which warns on access) so
# existing credentials keep validating.
DEFAULT_CLOUD_NAME = 'AzureCloud'
# These are the literal values of the AzureAuthorityHosts constants. They are
# spelled out so the module does not import azure.identity just to build this
# dict, the way the German host already was; test_credential_plugins asserts
# they still match what the SDK defines.
AUTHORITY_HOSTS = {
    'AzureChinaCloud': 'login.chinacloudapi.cn',
    'AzureGermanCloud': 'login.microsoftonline.de',
    DEFAULT_CLOUD_NAME: 'login.microsoftonline.com',
    'AzureUSGovernment': 'login.microsoftonline.us',
}
CLOUD_NAMES = sorted(AUTHORITY_HOSTS)


azure_keyvault_inputs = {
    'fields': [
        {
            'id': 'url',
            'label': _('Vault URL (DNS Name)'),
            'type': 'string',
            'format': 'url',
        },
        {
            'id': 'client',
            'label': _('Client ID'),
            'type': 'string',
            'help_text': _(
                'Required with a Client Secret. Without one, the client ID of the user-assigned managed identity '
                'or workload identity to use; leave blank to use the default identity of the environment.'
            ),
        },
        {
            'id': 'secret',
            'label': _('Client Secret'),
            'type': 'string',
            'secret': True,
            'help_text': _(
                "Leave blank to authenticate as the Ascender controller's Azure Workload Identity or Managed Identity instead. "
                'That is refused unless a system administrator has enabled AZURE_KEYVAULT_ALLOW_MANAGED_IDENTITY.'
            ),
        },
        {
            'id': 'tenant',
            'label': _('Tenant ID'),
            'type': 'string',
            'help_text': _('Required with a Client Secret. Not used with Workload Identity or Managed Identity, which take the tenant from the environment.'),
        },
        {
            'id': 'cloud_name',
            'label': _('Cloud Environment'),
            'help_text': _(
                'Specify which azure cloud environment to use. Applies to Client Secret authentication; '
                'Workload Identity and Managed Identity take it from the environment.'
            ),
            'choices': CLOUD_NAMES,
            'default': DEFAULT_CLOUD_NAME,
        },
    ],
    'metadata': [
        {
            'id': 'secret_field',
            'label': _('Secret Name'),
            'type': 'string',
            'help_text': _('The name of the secret to look up.'),
        },
        {
            'id': 'secret_version',
            'label': _('Secret Version'),
            'type': 'string',
            'help_text': _('Used to specify a specific secret version (if left empty, the latest version will be used).'),
        },
    ],
    # client and tenant are required with a client secret; that is checked in
    # the backend, since a credential without a secret uses a managed identity
    'required': ['url', 'secret_field'],
}


# The credential test endpoints show only the class name of a failed lookup, so
# each class names its cause. Messages carry no Azure error text: they end up in
# job tracebacks, which users can read.
class ClientSecretAuthIncomplete(Exception):
    """A Client Secret without the Client ID or Tenant ID that go with it."""


class ManagedIdentityNotAllowed(Exception):
    """A lookup without a Client Secret while AZURE_KEYVAULT_ALLOW_MANAGED_IDENTITY is off."""


class ManagedIdentityUnavailable(Exception):
    """No Workload Identity or Managed Identity is configured where the lookup runs."""


class ManagedIdentityAuthenticationFailed(Exception):
    """Azure refused to issue a token for the identity."""


class ManagedIdentityAccessDenied(Exception):
    """Key Vault refused the identity access to the secret."""


class ManagedIdentityLookupError(Exception):
    """Any other failure of a lookup made with the controller's identity."""


# The SDK retries a token request five times with backoff, which on a host with
# no identity holds an API worker for several seconds per credential test. One
# retry still rides out a transient error from the identity endpoint.
MANAGED_IDENTITY_RETRY_TOTAL = 1


def azure_keyvault_backend(**kwargs):
    # imported here rather than at module scope: every process that touches the
    # credential models loads every plugin through its entry point, so a module
    # level import makes each of them pay for the SDK whether or not an Azure
    # credential is ever used
    if kwargs.get('secret'):
        from azure.identity import AzureAuthorityHosts, ClientSecretCredential
        from azure.keyvault.secrets import SecretClient

        missing = [label for field, label in (('client', 'Client ID'), ('tenant', 'Tenant ID')) if not kwargs.get(field)]
        if missing:
            raise ClientSecretAuthIncomplete(f'{" and ".join(missing)} must be set when a Client Secret is provided.')
        csc = ClientSecretCredential(
            tenant_id=kwargs['tenant'],
            client_id=kwargs['client'],
            client_secret=kwargs['secret'],
            authority=AUTHORITY_HOSTS.get(kwargs.get('cloud_name', DEFAULT_CLOUD_NAME), AzureAuthorityHosts.AZURE_PUBLIC_CLOUD),
        )
        kv = SecretClient(credential=csc, vault_url=kwargs['url'])
        return kv.get_secret(name=kwargs['secret_field'], version=kwargs.get('secret_version', '')).value

    # the controller's identity, which a lookup that any user can create must not
    # borrow unless an administrator allowed it; checked here so every caller of
    # the backend is covered
    if not settings.AZURE_KEYVAULT_ALLOW_MANAGED_IDENTITY:
        raise ManagedIdentityNotAllowed(
            'Client Secret is empty and AZURE_KEYVAULT_ALLOW_MANAGED_IDENTITY is off, so this lookup may not use '
            "the controller's Azure identity. Supply a Client ID, Client Secret and Tenant ID, or have a system administrator enable the setting."
        )
    return _managed_identity_lookup(**kwargs)


def _managed_identity_lookup(**kwargs):
    from azure.core.exceptions import AzureError, ClientAuthenticationError, HttpResponseError
    from azure.identity import CredentialUnavailableError, ManagedIdentityCredential
    from azure.keyvault.secrets import SecretClient

    # An explicit client ID selects the identity. Without one, azure-identity
    # uses AZURE_CLIENT_ID under Workload Identity, which may belong to another
    # application (for example the SSO app registration), or the system-assigned
    # identity elsewhere.
    client_id = kwargs.get('client') or None
    identity = f'identity {client_id}' if client_id else 'the default identity of the environment'
    # Every handler below raises "from None" with a message of its own: Azure
    # error text and response bodies can describe the controller's identity, and
    # a chained exception would put them in the job traceback anyway.
    try:
        credential = ManagedIdentityCredential(client_id=client_id, retry_total=MANAGED_IDENTITY_RETRY_TOTAL)
    except ValueError:
        # raised when Workload Identity is configured but no client ID is known
        raise ManagedIdentityUnavailable('Workload Identity is configured but no Client ID is known. Set the Client ID of the identity to use.') from None

    kv = SecretClient(credential=credential, vault_url=kwargs['url'])
    try:
        return kv.get_secret(name=kwargs['secret_field'], version=kwargs.get('secret_version', '')).value
    except CredentialUnavailableError:
        raise ManagedIdentityUnavailable(
            'No Workload Identity or Managed Identity is available here. '
            'Provide a Client ID, Client Secret and Tenant ID, or run with an Azure identity configured.'
        ) from None
    except ClientAuthenticationError:
        raise ManagedIdentityAuthenticationFailed(f'Could not authenticate to Azure Key Vault as {identity}.') from None
    except HttpResponseError as e:
        if e.status_code == 403:
            raise ManagedIdentityAccessDenied(
                f'Azure Key Vault denied access to {identity}. Grant it access to the secret, or set the Client ID of an identity that has it.'
            ) from None
        raise ManagedIdentityLookupError(f'Azure Key Vault lookup as {identity} failed: HTTP {e.status_code}') from None
    except AzureError as e:
        raise ManagedIdentityLookupError(f'Azure Key Vault lookup as {identity} failed: {type(e).__name__}') from None


azure_keyvault_plugin = CredentialPlugin('Microsoft Azure Key Vault', inputs=azure_keyvault_inputs, backend=azure_keyvault_backend)
