"""Regenerate limits.json: how ansible-core splits each limit of SPLIT into
patterns (split_host_pattern), and the hosts it targets with each limit of
LIMITS against the inventory below.

Each limit is applied as ansible-playbook applies --limit
(InventoryManager.subset, then list_hosts('all')). The result is the sorted
host names, or null when the Go evaluator leaves the limit to Ansible
(subscripts and @ files): those are listed in UNEVALUABLE and not run.
Each limit is evaluated twice: with TRANSFORM_INVALID_GROUP_CHARS at its
default, never ("hosts"), and at always ("hosts_always"), where Ansible
replaces the characters a group name may not have with underscores.

Run it with an ansible-core of the execution environment's line (2.15 or
later), from the repository root:

    python -I src/internal/hostpattern/testdata/gen_limits.py \
        > src/internal/hostpattern/testdata/limits.json
"""

import json
import os
import sys
import tempfile
import warnings

warnings.simplefilter('ignore')

from ansible import constants as C  # noqa: E402
from ansible import context  # noqa: E402
from ansible.module_utils.common.collections import ImmutableDict  # noqa: E402
from ansible.inventory.manager import InventoryManager, split_host_pattern  # noqa: E402
from ansible.parsing.dataloader import DataLoader  # noqa: E402
from ansible.utils.display import Display  # noqa: E402

Display().verbosity = -1
context.CLIARGS = ImmutableDict()

# Host -> its direct groups; GROUPS: group -> child groups.
HOSTS = {
    'web1.example.com': ['web', 'prod', 'web-prod'],
    'web2.example.com': ['web', 'staging'],
    'db1': ['db', 'prod', 'web.prod'],
    'db2': ['db', 'ungrouped'],
    'lb': [],
    'cache-a': ['cache', '1st'],
    'cache-b': ['cache'],
    'webx': [],
    '10.0.0.5': [],
    'Upper': [],
    'lone': ['ungrouped'],
    'orph': ['orphans'],
}
GROUPS = {
    'web': [], 'db': [], 'cache': [], 'prod': [], 'staging': [],
    'app': ['web', 'cache'],
    'datacenter': ['app', 'db'],
    'empty': [],
    # An explicit ungrouped: reconcile_inventory takes db2 out (it is in
    # db), and its child group's hosts stay.
    'ungrouped': ['orphans'],
    'orphans': [],
    # Invalid names: under always, web-prod and web.prod are one group
    # web_prod, and 1st is _st.
    'web-prod': [], 'web.prod': [], '1st': [],
    # Under always, webparent also holds web.prod's hosts: its child is
    # the merged web_prod.
    'webparent': ['web-prod'],
}

LIMITS = [
    'db1', 'db1,db2', 'db1, db2', 'db1,,db2,', ' db1 ', 'nohost', 'nohost,db1',
    'web', 'db', 'app', 'datacenter', 'empty', 'prod', 'all', '*', 'ungrouped',
    'db*', 'web?.example.com', 'cache-[ab]', 'cache-[!a]', '*.example.com', 'DB1', 'upper', 'Upper',
    '~db', '~^db[0-9]$', '~cache', '~web\\d', '~(?i)upper', '~.*\\.com$',
    'web:db', 'web:&prod', 'web:!prod', 'datacenter:!db', 'app,&prod', '&prod', '!db', '!db,!lb',
    'all:!web', '*:!ungrouped', 'web,db,&prod,!db1', 'db:&nohost', 'db,lb:&prod',
    '10.0.0.5', '10.0.0.*', 'web1.example.com', 'web1.example.*', 'prod:staging',
    'ungrouped:&lb', 'datacenter,!cache-a',
    'ungr*', 'al*', '~^all$', 'db1 db2', 'db1\tlb', ' db1 ', 'db1  db2:lb', '10.0.0.5:22', '10.0.0.*:db',
    'cache-[a:b]', 'db[1:2]:22', '~[', '&db', '!prod:!db', 'db1:', ':db1', '~web:db',
    'orphans', 'ungrouped:&db', 'ungrouped:!orph', 'db:!ungrouped', 'lone',
    'web-prod', 'web_prod', 'web.prod', '1st', '_st', 'web_*', 'all:!web-prod', 'all:!web_prod', 'web-prod:&prod',
    '~web.prod', 'web?prod', 'db1,web_prod', 'webparent', 'all:!webparent', 'webparent:&db',
]

UNEVALUABLE = [
    'web[0]', 'web[0:1]', 'db[-1]', 'db[1-2]', '@limitfile', 'db,web[1]', '!@file', '~[,db1', '!', 'db,&',
]

SPLIT = [
    'a', 'a,b', ' a , b ', 'a,,b', ',', ' ', '', 'a:b', 'a:b:c', 'a b', 'a\tb\nc', 'a:&b:!c', 'a b:c',
    'db1:22', 'web[1:3]:22', 'web[a:c]:22', 'web[a:c]', 'web[1:3]', 'web[0]', '[a:b]:22', '[::1]:22',
    'fe80::1', '::1', '::', 'ab::x y', 'a::b', '1:2:3:4:5:6:7:8', '10.0.0.1', '10.0.0.1:22',
    '10.0.0.[1:5]', '10.0.0.[1:5]:22', 'host.example.com:8080', 'web_1:22', 'web-:22', 'web*:22',
    'db1:22\n', 'a:b\n', 'ünï:22', 'ünï:db', 'x:[1:2]', 'fe80::1%eth0', 'a:b:22', ':22', 'a::',
]


def main():
    lines = ['all:', '  hosts:']
    for h, groups in HOSTS.items():
        if not groups:
            lines.append('    %s:' % json.dumps(h))
    lines.append('  children:')
    for g, children in GROUPS.items():
        lines.append('    %s:' % json.dumps(g))
        members = [h for h, gs in HOSTS.items() if g in gs]
        if members:
            lines.append('      hosts:')
            lines.extend('        %s:' % json.dumps(h) for h in members)
        if children:
            lines.append('      children:')
            lines.extend('        %s:' % json.dumps(c) for c in children)
    fd, path = tempfile.mkstemp(suffix='.yml')
    with os.fdopen(fd, 'w') as f:
        f.write('\n'.join(lines) + '\n')
    try:
        cases = []
        for limit in LIMITS:
            case = {'limit': limit}
            for key, mode in (('hosts', 'never'), ('hosts_always', 'always')):
                C.TRANSFORM_INVALID_GROUP_CHARS = mode
                inv = InventoryManager(loader=DataLoader(), sources=[path])
                inv.subset(limit)
                case[key] = sorted(h.name for h in inv.list_hosts('all'))
            cases.append(case)
        for limit in UNEVALUABLE:
            cases.append({'limit': limit, 'hosts': None, 'hosts_always': None})
    finally:
        os.unlink(path)
    groups = {}
    for g in GROUPS:
        groups[g] = sorted(h for h, gs in HOSTS.items() if g in gs)
    # Descendants' hosts, as the Go side's loader expands them.
    def expand(g, seen=()):
        out = set(groups[g])
        for c in GROUPS[g]:
            if c not in seen:
                out |= expand(c, seen + (g,))
        return out
    inventory = {'hosts': sorted(HOSTS), 'groups': {g: sorted(expand(g)) for g in GROUPS},
                 'children': {g: c for g, c in GROUPS.items() if c}}
    splits = [{'limit': limit, 'patterns': split_host_pattern(limit)} for limit in SPLIT]
    json.dump({'inventory': inventory, 'cases': cases, 'splits': splits}, sys.stdout, indent=2, sort_keys=True)
    sys.stdout.write('\n')


main()
