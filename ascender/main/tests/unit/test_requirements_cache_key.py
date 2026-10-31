import importlib.util
import os

import pytest

import ascender

spec = importlib.util.spec_from_file_location(
    'requirements_cache_key', os.path.join(os.path.dirname(ascender.__file__), 'playbooks', 'library', 'requirements_cache_key.py')
)
requirements_cache_key = importlib.util.module_from_spec(spec)
spec.loader.exec_module(requirements_cache_key)

FILES = ['collections/requirements.yml', 'roles/requirements.yml', 'requirements.yml']


def write(root, relpath, content):
    path = root / relpath
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content)


def key(root, salt=None):
    return requirements_cache_key.compute_key(str(root), FILES, salt, ['ansible.cfg'])


def test_no_requirements(tmp_path):
    assert key(tmp_path) == ('', False, 'no requirements files')


def test_galaxy_requirements_are_cacheable(tmp_path):
    write(tmp_path, 'collections/requirements.yml', 'collections:\n  - name: community.general\n    version: ">=1.0,<2.0"\n  - ansible.posix:1.5.4\n')
    write(tmp_path, 'roles/requirements.yml', '- src: geerlingguy.java\n- name: geerlingguy.apache,2.0.0\n- geerlingguy.filebeat\n')
    req_hash, cacheable, reason = key(tmp_path)
    assert len(req_hash) == 64
    assert cacheable is True
    assert reason is None


def test_key_tracks_content_path_and_salt(tmp_path):
    write(tmp_path, 'collections/requirements.yml', 'collections: [community.general]\n')
    base = key(tmp_path)[0]
    assert key(tmp_path)[0] == base
    assert key(tmp_path, salt={'galaxy_servers': ['https://hub.example.com/']})[0] != base

    write(tmp_path, 'collections/requirements.yml', 'collections: [community.general, ansible.posix]\n')
    assert key(tmp_path)[0] != base

    os.remove(tmp_path / 'collections/requirements.yml')
    write(tmp_path, 'requirements.yml', 'collections: [community.general]\n')
    assert key(tmp_path)[0] != base


def test_symlinked_requirements_file_is_followed(tmp_path):
    write(tmp_path, 'requirements.yml', 'collections: [community.general]\n')
    (tmp_path / 'collections').mkdir()
    os.symlink('../requirements.yml', tmp_path / 'collections/requirements.yml')
    req_hash, cacheable, _ = key(tmp_path)
    assert cacheable is True

    write(tmp_path, 'requirements.yml', 'collections: [ansible.posix]\n')
    assert key(tmp_path)[0] != req_hash


def test_dangling_symlink_is_ignored(tmp_path):
    (tmp_path / 'collections').mkdir()
    os.symlink('missing.yml', tmp_path / 'collections/requirements.yml')
    assert key(tmp_path) == ('', False, 'no requirements files')


@pytest.mark.parametrize(
    'relpath,content',
    [
        ('collections/requirements.yml', 'collections:\n  - name: ./my_collection\n    type: dir\n'),
        ('collections/requirements.yml', 'collections:\n  - name: https://github.com/org/coll.git\n    type: git\n    version: main\n'),
        ('collections/requirements.yml', 'collections:\n  - name: git+https://github.com/org/coll.git,main\n'),
        ('collections/requirements.yml', 'collections:\n  - name: /tmp/ns-coll-1.0.0.tar.gz\n'),
        ('collections/requirements.yml', 'collections:\n  - name: https://example.com/ns-coll-1.0.0.tar.gz\n    type: url\n'),
        ('collections/requirements.yml', 'collections:\n  - ./vendored/ns-coll-1.0.0.tar.gz\n'),
        ('roles/requirements.yml', '- src: https://github.com/org/role.git\n  scm: git\n  version: main\n'),
        ('roles/requirements.yml', '- src: git+https://github.com/org/role.git,main\n'),
        ('roles/requirements.yml', '- include: more_roles.yml\n'),
        ('roles/requirements.yml', '- file:///srv/roles/role.tar.gz\n'),
        ('requirements.yml', 'roles:\n  - src: https://example.com/role.tar.gz\n'),
        ('requirements.yml', 'collections: [ok.fine]\nroles:\n  - name: myrole\n    src: git@github.com:org/role.git\n    scm: git\n'),
        ('requirements.yml', 'collections: [unclosed\n'),
        # ansible-galaxy installs a non-FQCN name from the path it points at, prefixed or not
        ('collections/requirements.yml', 'collections:\n  - name: vendor/my_collection\n'),
        ('collections/requirements.yml', 'collections:\n  - vendor/my_collection\n'),
        ('collections/requirements.yml', 'collections:\n  - name: my_collection\n'),
        ('collections/requirements.yml', 'collections:\n  - name: ns-coll-1.0.0.tar.gz\n'),
    ],
)
def test_non_galaxy_sources_are_not_cacheable(tmp_path, relpath, content):
    write(tmp_path, relpath, content)
    req_hash, cacheable, reason = key(tmp_path)
    assert req_hash
    assert cacheable is False
    assert reason.startswith(relpath)


def test_galaxy_collection_with_explicit_server_is_cacheable(tmp_path):
    write(tmp_path, 'collections/requirements.yml', 'collections:\n  - name: ns.coll\n    source: https://galaxy.ansible.com\n    type: galaxy\n')
    assert key(tmp_path)[1] is True


def test_explicit_galaxy_type_is_cacheable(tmp_path):
    write(tmp_path, 'collections/requirements.yml', 'collections:\n  - name: ns.coll\n    type: galaxy\n  - ansible.posix:>=1.5.0\n')
    assert key(tmp_path)[1] is True


@pytest.mark.parametrize(
    'content',
    [
        '- src: vendor/role.tar.bz2\n',
        '- vendor/role.tar.bz2\n',
        '- src: vendor/role.tar.bz2\n  name: myrole\n',
        '- name: vendor/role.tar.bz2\n',
        # legacy key: ansible reads it as the name, which is the source when src is absent
        '- role: vendor/role.tar.bz2\n',
    ],
)
def test_role_from_a_project_file_is_not_cacheable(tmp_path, content):
    """ansible-galaxy installs a role from any src naming an existing file, whatever its suffix"""
    write(tmp_path, 'vendor/role.tar.bz2', 'archive')
    write(tmp_path, 'roles/requirements.yml', content)
    assert key(tmp_path)[1] is False


def test_role_named_like_a_missing_file_is_cacheable(tmp_path):
    write(tmp_path, 'roles/requirements.yml', '- src: geerlingguy.java\n')
    assert key(tmp_path)[1] is True


def test_project_ansible_cfg_is_part_of_the_key(tmp_path):
    write(tmp_path, 'collections/requirements.yml', 'collections: [community.general]\n')
    without_cfg = key(tmp_path)[0]
    write(tmp_path, 'ansible.cfg', '[galaxy]\nrequired_valid_signature_count = 1\n')
    with_cfg = key(tmp_path)[0]
    assert with_cfg != without_cfg
    write(tmp_path, 'ansible.cfg', '[galaxy]\nrequired_valid_signature_count = all\n')
    assert key(tmp_path)[0] != with_cfg


def test_ansible_cfg_alone_is_not_a_requirements_file(tmp_path):
    write(tmp_path, 'ansible.cfg', '[defaults]\n')
    assert key(tmp_path) == ('', False, 'no requirements files')


SHA = '669c8f6ffc0d162a18c8448e0cda1e06363d3316'


@pytest.mark.parametrize(
    'relpath,content,mutable',
    [
        # a branch, tag or short id resolves anew on every install
        ('collections/requirements.yml', 'collections:\n  - name: https://git.example.com/ns/coll.git\n    type: git\n    version: main\n', True),
        ('collections/requirements.yml', 'collections:\n  - name: https://git.example.com/ns/coll.git\n    type: git\n    version: v1.2.0\n', True),
        ('collections/requirements.yml', 'collections:\n  - name: https://git.example.com/ns/coll.git\n    type: git\n', True),
        ('collections/requirements.yml', 'collections:\n  - name: https://example.com/coll-1.0.0.tar.gz\n    type: url\n', True),
        ('collections/requirements.yml', f'collections:\n  - name: https://git.example.com/ns/coll.git\n    type: git\n    version: {SHA}\n', False),
        # inside the project, so covered by its revision
        ('collections/requirements.yml', 'collections:\n  - name: vendor/coll\n    type: dir\n', False),
        # Galaxy content is picked up by a refresh, as before
        ('collections/requirements.yml', 'collections:\n  - name: community.general\n', False),
        ('collections/requirements.yml', 'collections:\n  - community.general:8.0.0\n', False),
        # the 'source,version' shorthand
        ('collections/requirements.yml', f'collections:\n  - git+https://git.example.com/ns/coll.git,{SHA}\n', False),
        ('collections/requirements.yml', 'collections:\n  - git+https://git.example.com/ns/coll.git,main\n', True),
        ('collections/requirements.yml', 'collections: not-a-list\n', False),
        ('collections/requirements.yml', 'collections:\n  - name: https://example.com/coll-1.0.0.tar.gz\n    type: url\n    version: 1.0.0\n', True),
        ('roles/requirements.yml', '- src: geerlingguy.nginx\n', False),
        ('roles/requirements.yml', '- src: https://git.example.com/ns/role.git\n  scm: git\n  version: main\n', True),
        ('roles/requirements.yml', '- src: https://git.example.com/ns/role.git\n  scm: git\n', True),
        ('roles/requirements.yml', f'- name: https://git.example.com/ns/role.git\n  scm: git\n  version: {SHA}\n', False),
        ('roles/requirements.yml', f'- src: https://git.example.com/ns/role.git\n  scm: git\n  version: {SHA}\n', False),
        ('roles/requirements.yml', f'- git+https://git.example.com/ns/role.git,{SHA}\n', False),
        ('roles/requirements.yml', '- git+https://git.example.com/ns/role.git,main\n', True),
        ('roles/requirements.yml', '- src: git@git.example.com:ns/role.git\n  scm: git\n', True),
        ('roles/requirements.yml', '- geerlingguy.git\n', False),
        ('roles/requirements.yml', '- src: geerlingguy.git\n  version: 1.0.0\n', False),
        ('collections/requirements.yml', f'- name: git+https://git.example.com/ns/coll.git,main\n  version: {SHA}\n', True),
        ('collections/requirements.yml', f'- name: git+https://git.example.com/ns/coll.git,{SHA}\n  version: main\n', False),
        # an included file is not read, so it may hold a git requirement on a branch
        ('roles/requirements.yml', '- include: more.yml\n', True),
    ],
)
def test_requirements_that_change_without_the_project(tmp_path, relpath, content, mutable):
    write(tmp_path, relpath, content)
    assert bool(requirements_cache_key.compute_mutable(str(tmp_path), FILES)) is mutable


def test_mutable_ignores_missing_and_unparsable_files(tmp_path):
    assert requirements_cache_key.compute_mutable(str(tmp_path), FILES) is None
    write(tmp_path, 'requirements.yml', 'collections: [unclosed\n')
    assert requirements_cache_key.compute_mutable(str(tmp_path), FILES) is None


def test_mutable_ignores_a_kind_that_is_not_installed(tmp_path):
    write(tmp_path, 'requirements.yml', 'collections:\n  - name: https://git.example.com/ns/coll.git\n    type: git\n')
    assert requirements_cache_key.compute_mutable(str(tmp_path), FILES, kinds=('role',)) is None
    assert requirements_cache_key.compute_mutable(str(tmp_path), FILES, kinds=('collection',))


@pytest.mark.parametrize(
    'relpath, content, from_galaxy',
    [
        ('collections/requirements.yml', 'collections:\n  - community.general:8.0.0\n  - name: ansible.posix\n', True),
        ('requirements.yml', 'roles:\n  - src: https://git.example.com/ns/role.git\n    scm: git\ncollections: [community.general]\n', True),
        ('collections/requirements.yml', 'collections:\n  - name: ns.coll\n    type: git\n    source: https://git.example.com/ns/coll.git\n', False),
        ('collections/requirements.yml', f'collections:\n  - git+https://git.example.com/ns/coll.git,{SHA}\n', False),
        ('requirements.yml', 'collections:\n  - community.general\n  - name: vendor/ns-coll-1.0.0.tar.gz\n    type: file\n', False),
    ],
)
def test_collections_from_galaxy(tmp_path, relpath, content, from_galaxy):
    write(tmp_path, relpath, content)
    assert requirements_cache_key.collections_from_galaxy(str(tmp_path), FILES) is from_galaxy


def test_ee_collections_are_part_of_the_key(tmp_path):
    project, ee = tmp_path / 'project', tmp_path / 'ee'
    write(project, 'collections/requirements.yml', 'collections: [community.general]\n')

    def ee_key():
        return requirements_cache_key.compute_key(str(project), FILES, None, ['ansible.cfg'], str(ee))

    without_ee = key(project)[0]
    empty_ee = ee_key()
    assert empty_ee[0] != without_ee
    assert empty_ee[1] is True

    write(ee, 'ansible_collections/community/general/MANIFEST.json', '{"collection_info": {"version": "13.4.0"}}')
    with_general = ee_key()[0]
    assert with_general != empty_ee[0]
    assert ee_key()[0] == with_general

    write(ee, 'ansible_collections/community/general/MANIFEST.json', '{"collection_info": {"version": "13.5.0"}}')
    upgraded = ee_key()[0]
    assert upgraded != with_general

    write(ee, 'ansible_collections/my_namespace/my_collection/galaxy.yml', 'version: 1.0.0\n')
    assert ee_key()[0] != upgraded

    # files inside a collection other than its metadata do not change what Galaxy resolves
    before = ee_key()[0]
    write(ee, 'ansible_collections/community/general/README.md', 'docs\n')
    assert ee_key()[0] == before
