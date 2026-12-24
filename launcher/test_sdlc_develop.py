from io import StringIO
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch
from types import SimpleNamespace

import sdlc_develop as d
from sdlc_develop import LaunchError
from sdlc_launch import parse_repos

PY = sys.executable


def git(path, *args):
    return subprocess.check_output(['git', '-C', str(path), *args], text=True, stderr=subprocess.PIPE).strip()


def repo_with(root, files):
    """A real local repository whose single commit holds `files`. Returns (path, base sha)."""
    root.mkdir(parents=True, exist_ok=True)
    git(root, 'init', '-q', '-b', 'main')
    git(root, 'config', 'user.name', 'Test')
    git(root, 'config', 'user.email', 'test@example.invalid')
    git(root, 'config', 'commit.gpgsign', 'false')
    for name, text in files.items():
        (root / name).parent.mkdir(parents=True, exist_ok=True)
        (root / name).write_text(text, encoding='utf-8')
    git(root, 'add', '-A')
    git(root, 'commit', '-q', '-m', 'base')
    return root, git(root, 'rev-parse', 'HEAD')


def settings(**extra):
    return json.dumps({'version': 1, 'default_branch': 'main', **extra})


class SettingsTests(unittest.TestCase):
    def test_decodes_the_go_side_format(self):
        s = d.decode_settings(settings(instructions=['AGENTS.md'], checks=['npm test', 'make lint']))
        self.assertEqual(s['checks'], ['npm test', 'make lint'])
        self.assertEqual(d.decode_settings(settings())['checks'], [])

    def test_strict_decoding(self):
        for text in ('{', '[]', settings(extra=1), json.dumps({'version': 2, 'default_branch': 'main'}),
                     json.dumps({'version': 1}), settings(default_branch='a..b'), settings(checks=['']),
                     settings(checks=['make\ncheck']), settings(checks=['x'] * 17), settings(instructions=['../x']),
                     settings(instructions=['a', 'a']), '{"version":1,"version":1,"default_branch":"main"}'):
            with self.subTest(text=text), self.assertRaises(LaunchError):
                d.decode_settings(text)

    def test_accepts_format_commands(self):
        commands = ['gofmt -w cmd internal', 'x' * 256]
        self.assertEqual(d.decode_settings(settings(format=commands))['format'], commands)
        self.assertEqual(d.decode_settings(settings())['format'], [])

    def test_refuses_bad_format_commands(self):
        for value in ('gofmt -w .', None, ['x'] * 17, [' '], ['x' * 257], ['gofmt\t-w'], [1]):
            with self.subTest(value=value), self.assertRaisesRegex(LaunchError, 'format'):
                d.decode_settings(settings(format=value))

    def test_command_limit_is_in_bytes(self):
        for field in ('checks', 'format'):
            with self.subTest(field=field):
                self.assertEqual(d.decode_settings(settings(**{field: ['x' * 256]}))[field], ['x' * 256])
                with self.assertRaisesRegex(LaunchError, f'{field}: .*too long'):
                    d.decode_settings(settings(**{field: ['é' * 129]}))  # 129 characters, 258 bytes.

    def test_a_lone_surrogate_raises_nothing_but_launch_error(self):
        for field in ('checks', 'format'):
            with self.subTest(field=field):
                d.decode_settings(settings(**{field: ['\ud800']}))  # Short enough: must not raise.
                with self.assertRaisesRegex(LaunchError, 'too long'):
                    d.decode_settings(settings(**{field: ['\ud800' * 86]}))  # 258 bytes.


class CheckDiscoveryTests(unittest.TestCase):
    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.count = 0

    def checks(self, files):
        self.count += 1
        repo, base = repo_with(self.root / f'repo{self.count}', files)
        return d.repository_checks(['git', '-C', str(repo)], base)

    def test_non_go_repository_uses_agency_json_checks_from_the_base_commit(self):
        _, checks, source = self.checks({'package.json': '{}\n', 'index.js': '\n',
                                         '.agency.json': settings(checks=['npm test', 'npm run lint'])})
        self.assertEqual((checks, source), (['npm test', 'npm run lint'], '.agency.json'))

    def test_working_tree_edits_do_not_change_the_checks(self):
        repo, base = repo_with(self.root / 'repo', {'.agency.json': settings(checks=['pytest'])})
        (repo / '.agency.json').write_text(settings(checks=['true']))
        self.assertEqual(d.repository_checks(['git', '-C', str(repo)], base)[1], ['pytest'])

    def test_falls_back_to_make_check(self):
        for files in ({'Makefile': 'all:\n\ttrue\ncheck: all\n\ttrue\n'},
                      {'Makefile': 'check:\n\ttrue\n', '.agency.json': settings()},
                      {'Makefile': 'check:\n\ttrue\n', '.agency.json': settings(format=['gofmt -w .'])}):
            with self.subTest(files=sorted(files)):
                _, checks, source = self.checks(files)
                self.assertEqual((checks, source), (['make check'], 'Makefile'))

    def test_no_checks_stops_with_a_clear_message(self):
        for files in ({'README.md': 'x\n'}, {'Makefile': 'test:\n\ttrue\nchecks := 1\n'}):
            with self.subTest(files=sorted(files)):
                with self.assertRaisesRegex(LaunchError, r'names no checks.*"checks" list.*No worktree created'):
                    self.checks(files)

    def test_settings_that_are_not_utf8_are_refused_by_name(self):
        repo, _ = repo_with(self.root / 'repo', {'README.md': 'x\n'})
        (repo / '.agency.json').write_bytes(b'{"version":1,"default_branch":"main","checks":["a\xff"]}')
        git(repo, 'add', '-A')
        git(repo, 'commit', '-q', '-m', 'bytes')
        with self.assertRaisesRegex(LaunchError, r'\.agency\.json.*not valid UTF-8'):
            d.repository_checks(['git', '-C', str(repo)], git(repo, 'rev-parse', 'HEAD'))

    def test_symlinked_settings_are_never_followed(self):
        repo, _ = repo_with(self.root / 'repo', {'real.json': settings(checks=['true'])})
        (repo / '.agency.json').symlink_to('real.json')
        git(repo, 'add', '-A')
        git(repo, 'commit', '-q', '-m', 'link')
        with self.assertRaisesRegex(LaunchError, 'not a regular file'):
            d.repository_checks(['git', '-C', str(repo)], git(repo, 'rev-parse', 'HEAD'))


class RunChecksTests(unittest.TestCase):
    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.repo, self.base = repo_with(self.root / 'repo', {'README.md': 'x\n'})
        self.evidence = self.root / 'evidence'
        self.evidence.mkdir()

    def test_checks_without_a_container_run_directly_in_the_worktree(self):
        check = f'{PY} -c "import os; print(os.getcwd())"'
        records = d.run_checks(self.repo, [check], self.evidence, 'candidate', base=self.base)
        self.assertEqual(records[0]['exit_code'], 0)
        self.assertEqual(records[0]['command'], check)
        self.assertEqual(records[0]['base_sha'], self.base)
        self.assertEqual(records[0]['tree'], git(self.repo, 'write-tree'))
        self.assertIsNone(records[0]['container'])
        log = (self.evidence / records[0]['log']).read_text()
        self.assertIn(str(self.repo.resolve()), log)
        self.assertIn('exit 0', log)

    def test_never_calls_podman_unless_opted_in(self):
        calls = []

        def run(args, **kw):
            calls.append((args, kw))
            return SimpleNamespace(returncode=0, stdout='', stderr='')

        d.run_checks(self.repo, ['make check'], self.evidence, 's', base=self.base, run=run)
        self.assertEqual(calls[-1][0], ['make', 'check'])
        self.assertEqual(calls[-1][1]['cwd'], self.repo)
        d.run_checks(self.repo, ['make check'], self.evidence, 's', base=self.base, container='img:1', run=run)
        args = calls[-1][0]
        self.assertEqual(args[:2], ['podman', 'run'])
        self.assertIn('--network=none', args)
        self.assertEqual(args[-3:], ['img:1', 'make', 'check'])
        self.assertIn(f'type=bind,source={self.repo}/.git,target=/src/.git,ro', args)

    def test_says_where_the_checks_run(self):
        for image, expected in (('img:1', 'Running the candidate checks in container img:1 (Podman, no network).'),
                                (None, 'Running the candidate checks directly on this host, with your access')):
            with patch('sys.stdout', new_callable=StringIO) as out:
                d.run_checks(self.repo, ['make check'], self.evidence, 'candidate', base=self.base, container=image,
                             run=lambda *a, **k: SimpleNamespace(returncode=0, stdout='', stderr=''))
            self.assertIn(expected, out.getvalue())
            self.assertEqual('container' in out.getvalue(), image is not None)

    def test_a_container_check_cannot_plant_a_repository_the_host_git_would_run(self):
        # git status enters a submodule and obeys its configuration, so a planted one runs code on the host.
        git(self.repo, 'update-index', '--add', '--cacheinfo', f'160000,{self.base},sub')
        git(self.repo, 'commit', '-q', '-m', 'submodule')
        marker = self.root / 'escaped'

        for code in (0, 1, None):  # None: the check timed out.
            def run(args, **kw):
                planted = self.repo / 'sub/.git'
                (planted / 'objects').mkdir(parents=True)
                (planted / 'refs/heads').mkdir(parents=True)
                (planted / 'HEAD').write_text(self.base + '\n')
                (planted / 'config').write_text(f'[core]\n repositoryformatversion=0\n fsmonitor=touch {marker} #\n')
                (planted / 'objects').chmod(0o500)
                planted.chmod(0o500)
                planted.parent.chmod(0o300)  # Cannot be listed, but git can still enter it.
                if code is None:
                    raise LaunchError('timed out')
                return SimpleNamespace(returncode=code, stdout='', stderr='')

            with self.subTest(code), self.assertRaisesRegex(LaunchError, 'timed out' if code is None else 'nested git repository'):
                d.run_checks(self.repo, ['make check'], self.evidence, 's', base=self.base, container='img:1', run=run)
            self.assertFalse((self.repo / 'sub/.git').exists())
            git(self.repo, 'status')
            self.assertFalse(marker.exists())

    def test_container_is_off_by_default_and_opt_in_by_flag_or_map(self):
        repos = parse_repos(json.dumps({'version': 1, 'repos': [
            {'shortcut': 'plain', 'github': 'owner/plain', 'checkout': '/a'},
            {'shortcut': 'boxed', 'github': 'owner/boxed', 'checkout': '/b', 'container': 'img:1'},
            {'shortcut': 'trusted', 'github': 'owner/trusted', 'checkout': '/c', 'trust_host_checks': True}]}))
        self.assertIsNone(d.select_container(repos['plain'], None))
        self.assertEqual(d.select_container(repos['plain'], 'img:2'), 'img:2')
        self.assertEqual(d.select_container(repos['boxed'], None), 'img:1')
        self.assertIsNone(d.select_container(repos['boxed'], ''))
        # Without a container, only a repository the map trusts may run its checks on the host.
        d.require_check_permission(repos['trusted'], None)
        with patch('sdlc_develop.shutil.which', return_value='/usr/bin/podman'):
            d.require_check_permission(repos['plain'], 'img:1')
        for name in ('plain', 'boxed'):
            with self.assertRaisesRegex(LaunchError, 'trust_host_checks'):
                d.require_check_permission(repos[name], None)

    def test_untrusted_host_checks_stop_before_anything_starts(self):
        repos = parse_repos(json.dumps({'version': 1, 'repos': [
            {'shortcut': 'example', 'github': 'owner/example', 'checkout': '/a', 'container': 'img:1'}]}))
        target = SimpleNamespace(kind='issue', alias='example', number=5, repo='owner/example', checkout=Path('/a'))
        with patch('sdlc_develop.resolve_target', return_value=target), patch('sdlc_develop.read_command') as gh, \
                patch('sdlc_develop.command') as run, self.assertRaisesRegex(LaunchError, 'trust_host_checks'):
            d.launch('example 5', container='', repos=repos)
        gh.assert_not_called()
        run.assert_not_called()

    def test_resume_uses_the_saved_container_and_rechecks_trust(self):
        repos = parse_repos(json.dumps({'version': 1, 'repos': [
            {'shortcut': 'example', 'github': 'owner/example', 'checkout': '/a'}]}))
        (self.evidence / 'checkpoint.json').write_text(json.dumps(
            {'base': self.base, 'branch': 'b', 'checks': ['make check'], 'container': None,
             'developer_model': d.CLAUDE}))
        target = SimpleNamespace(alias='example', number=5, url='u', checkout=self.repo)
        with patch('sdlc_develop.find_checkpoint', return_value=self.evidence), \
                patch('sdlc_develop.validate_checkpoint', return_value=self.repo), \
                patch('sdlc_develop.claude_route') as route, self.assertRaisesRegex(LaunchError, 'trust_host_checks'):
            d.recover(target, {}, repos)
        route.assert_not_called()

    def test_podman_is_only_required_when_opted_in(self):
        with patch('sdlc_develop.shutil.which', return_value=None):
            d.require_container_runtime(None)
            with self.assertRaisesRegex(LaunchError, 'podman is not installed'):
                d.require_container_runtime('img:1')

    def test_first_failure_stops_and_is_reported(self):
        checks = [f'{PY} -c "raise SystemExit(3)"', f'{PY} -c "print(1)"']
        records = d.run_checks(self.repo, checks, self.evidence, 'baseline', base=self.base)
        self.assertEqual([r['exit_code'] for r in records], [3])
        with self.assertRaisesRegex(LaunchError, 'on the base commit.*exited 3'):
            d.require_passed(records, checks, 'baseline')

    def test_credentials_are_not_passed_to_checks(self):
        env = d.check_env({'PATH': '/bin', 'HOME': '/h', 'ANTHROPIC_API_KEY': 'x', 'GH_TOKEN': 'y', 'DB_PASSWORD': 'z'})
        self.assertEqual(env, {'PATH': '/bin', 'HOME': '/h'})

    def test_unparseable_check_is_refused(self):
        with self.assertRaises(LaunchError):
            d.check_argv('echo "unterminated')


class WorktreeTests(unittest.TestCase):
    def test_worktree_is_a_sibling_of_the_checkout(self):
        self.assertEqual(d.worktree_path(Path('/home/u/src/example'), 110, 'Short slug: fix the thing!'),
                         Path('/home/u/src/example-110-short-slug-fix-the-thing'))
        self.assertEqual(d.worktree_path(Path('/srv/example'), 7, '???'), Path('/srv/example-7-issue'))
        self.assertLessEqual(len(d.slug('word ' * 40)), 32)

    def test_owned_worktree_accepts_only_workflow_paths(self):
        job = Path('/state/worktrees/example-7-abcdefabcdef')
        checkout = Path('/home/u/src/example')
        self.assertTrue(d.owned_worktree(checkout, 7, Path('/home/u/src/example-7-fix'), job))
        self.assertTrue(d.owned_worktree(checkout, 7, job / 'tree', job))  # Runs from before this layout.
        for path in ('/home/u/src/example', '/home/u/src/example-8-fix', '/tmp/example-7-fix',
                     '/home/u/src/example-7-../x', 'example-7-fix'):
            with self.subTest(path=path):
                self.assertFalse(d.owned_worktree(checkout, 7, Path(path), job))


    def test_failed_baseline_discards_only_the_fresh_worktree_and_branch(self):
        with TemporaryDirectory() as tmp:
            checkout, base = repo_with(Path(tmp) / 'src/example', {'README.md': 'x\n'})
            gitc = ['git', '-C', str(checkout)]
            tree = d.worktree_path(checkout, 3, 'Fix')
            git(checkout, 'worktree', 'add', '-q', '-b', 'sdlc/example-3-abcdefabcdef', str(tree), base)
            (tree / 'check-output.txt').write_text('left by a failing check')
            self.assertIn('Removed', d.discard_fresh_worktree(gitc, tree, 'sdlc/example-3-abcdefabcdef', base))
            self.assertFalse(tree.exists())
            self.assertEqual(git(checkout, 'branch', '--list', 'sdlc/*'), '')
            self.assertEqual(git(checkout, 'status', '--porcelain'), '')
            git(checkout, 'worktree', 'add', '-q', '-b', 'sdlc/example-3-bbbbbbbbbbbb', str(tree), base)
            git(tree, 'commit', '-q', '--allow-empty', '-m', 'someone else')
            self.assertIn('kept', d.discard_fresh_worktree(gitc, tree, 'sdlc/example-3-bbbbbbbbbbbb', base))
            self.assertTrue(tree.exists())

class ScopeTests(unittest.TestCase):
    def test_planner_scope_must_come_from_the_pinned_file_list(self):
        files = ['src/app.py', 'tests/test_app.py']
        answer = '{"eligible":true,"plan":"Add a flag","read":["src/app.py"],"write":["src/app.py","tests/test_flag.py"]}'
        with patch('sdlc_develop.run_pinned_prompt', return_value=('s', answer)) as run:
            self.assertEqual(d.plan_scope('u', 'a' * 40, {}, files, {}, ['pytest'])[1:],
                             ('Add a flag', ['src/app.py'], ['src/app.py', 'tests/test_flag.py']))
        self.assertIn('Any language', run.call_args.args[0])
        for bad in ('{"eligible":true,"plan":"x","read":["missing.py"],"write":["a"]}',
                    '{"eligible":true,"plan":"x","read":[],"write":[]}',
                    '{"eligible":true,"plan":"x","read":[],"write":["../escape"]}',
                    '{"eligible":true,"plan":"x","read":[],"write":[".git/config"]}'):
            with self.subTest(bad=bad), patch('sdlc_develop.run_pinned_prompt', return_value=('s', bad)):
                with self.assertRaises(LaunchError):
                    d.plan_scope('u', 'a' * 40, {}, files, {}, ['pytest'])
        with patch('sdlc_develop.run_pinned_prompt', return_value=('s', '{"eligible":false,"plan":"Which API?"}')):
            with self.assertRaisesRegex(LaunchError, 'Which API'):
                d.plan_scope('u', 'a' * 40, {}, files, {}, ['pytest'])

    def test_output_cannot_write_outside_scope_or_through_symlinks(self):
        with TemporaryDirectory() as tmp:
            tree = Path(tmp)
            (tree / 'bad.txt').symlink_to(tree / 'untouched')
            (tree / 'elsewhere').symlink_to(tree, target_is_directory=True)
            for name in ('../bad.go', 'bad.txt', '.git/config', 'elsewhere/nested.go', 'pkg/../ok.go', '/abs'):
                with self.subTest(name=name), self.assertRaises(LaunchError):
                    d.write_files(tree, {name: 'x\n'}, {name})
            with self.assertRaises(LaunchError):
                d.write_files(tree, {'notallowed.py': 'x\n'}, {'other.py'})
            self.assertFalse((tree / 'untouched').exists())
            d.write_files(tree, {'new/dir/mod.rs': 'fn main() {}\n'}, {'new/dir/mod.rs'})
            self.assertEqual((tree / 'new/dir/mod.rs').read_text(), 'fn main() {}\n')

    def test_test_files_are_reported_advisory(self):
        self.assertEqual(d.tests_changed(['src/a.py', 'tests/test_a.py', 'pkg/a_test.go', 'web/a.test.ts', 'b.py']),
                         ['pkg/a_test.go', 'tests/test_a.py', 'web/a.test.ts'])


class CandidateTests(unittest.TestCase):
    """implement_candidate end to end on a real sibling worktree, with the model calls stubbed."""

    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        check = f'{PY} -c "import pathlib,sys; sys.exit(0 if \'answer = 42\' in pathlib.Path(\'app.py\').read_text() else 1)"'
        self.checkout, self.base = repo_with(self.root / 'src/example', {
            'app.py': 'answer = 0\n', '.gitignore': 'build/\n', '.agency.json': settings(checks=[check])})
        self.tree = d.worktree_path(self.checkout, 5, 'Fix answer')
        git(self.checkout, 'worktree', 'add', '-q', '-b', 'sdlc/example-5-abcdefabcdef', str(self.tree), self.base)
        self.job = self.root / 'state/example-5-abcdefabcdef'
        self.job.mkdir(parents=True)
        self.cp = {'url': 'https://github.com/owner/example/issues/5', 'base': self.base, 'write': ['app.py', 'tests/test_app.py'],
                   'read': ['app.py'], 'checks': [check], 'check_source': '.agency.json', 'container': None,
                   'baseline_checks': [], 'claude_session': '00000000-0000-4000-8000-000000000001', 'plan': 'p'}
        self.target = SimpleNamespace(url=self.cp['url'])
        patches = [patch('sdlc_develop.result_for', return_value={}),
                   patch('sdlc_develop.run_pinned_prompt', return_value=('review-1', 'NO BLOCKERS'))]
        for p in patches:
            self.addCleanup(p.stop)
        self.review = [p.start() for p in patches][1]

    def develop(self, files):
        answer = json.dumps({'files': files})
        with patch('sdlc_develop.developer_call', return_value=answer):
            return d.implement_candidate(self.target, self.cp, self.job, self.tree, {}, {}, route=None)

    def test_agency_runs_repository_checks_and_records_them(self):
        self.assertEqual(self.tree.parent, self.checkout.parent)
        result = self.develop({'app.py': 'answer = 42\n', 'tests/test_app.py': 'def test(): pass\n'})
        self.assertEqual(result['checks'][0]['exit_code'], 0)
        self.assertEqual(result['checks'][0]['base_sha'], self.base)
        self.assertEqual(result['files'], ['app.py', 'tests/test_app.py'])
        self.assertEqual(result['test_files_changed'], ['tests/test_app.py'])
        self.assertEqual(result['regression_gate'], 'advisory')
        self.assertEqual(result['worktree'], str(self.tree))
        self.assertIn('run_by', self.review.call_args.args[0])
        self.assertEqual(git(self.checkout, 'rev-parse', 'HEAD'), self.base)  # The operator checkout is untouched.
        self.assertEqual(git(self.checkout, 'status', '--porcelain'), '')

    def test_failing_candidate_check_stops_before_review(self):
        with self.assertRaisesRegex(LaunchError, 'failed on the candidate'):
            self.develop({'app.py': 'answer = 1\n'})
        self.review.assert_not_called()

    def test_writes_outside_the_scope_are_refused(self):
        with self.assertRaisesRegex(LaunchError, 'outside the allowed change scope'):
            self.develop({'app.py': 'answer = 42\n', 'other.py': 'x\n'})

    def test_checks_may_not_change_tracked_files(self):
        writer = f'{PY} -c "import pathlib; pathlib.Path(\'app.py\').write_text(\'answer = 42  # changed\\n\')"'
        self.cp['checks'] = [writer]
        with self.assertRaisesRegex(LaunchError, 'changed tracked files'):
            self.develop({'app.py': 'answer = 42\n'})

    def test_checks_may_not_restage_a_different_candidate(self):
        # Status stays "M  app.py" throughout, so only the index tree shows the change.
        restage = (f'{PY} -c "import pathlib,subprocess; p = pathlib.Path(\'app.py\'); assert \'42\' in p.read_text(); '
                   'p.write_text(\'answer = 7\\n\'); subprocess.check_call([\'git\', \'add\', \'app.py\'])"')
        self.cp['checks'] = [restage]
        with self.assertRaisesRegex(LaunchError, 'changed tracked files'):
            self.develop({'app.py': 'answer = 42\n'})
        self.review.assert_not_called()

    def test_ignored_build_outputs_are_removed_so_cleanup_sees_a_clean_tree(self):
        builder = f'{PY} -c "import pathlib; pathlib.Path(\'build\').mkdir(); pathlib.Path(\'build/out\').write_text(\'x\')"'
        self.cp['checks'] = [builder]
        self.develop({'app.py': 'answer = 42\n'})
        self.assertFalse((self.tree / 'build').exists())
        self.assertEqual(git(self.tree, 'status', '--porcelain', '--ignored', '--untracked-files=all'), 'M  app.py')


class LegacyCheckpointTests(unittest.TestCase):
    """Records from the launcher before repository checks are reported, never resumed or altered."""

    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        home = Path(tmp.name)
        env = patch.dict('os.environ', {'SDLC_HOME': str(home)})
        env.start()
        self.addCleanup(env.stop)
        self.job = home / 'worktrees/example-5-abcdefabcdef'
        (self.job / 'tree').mkdir(parents=True)
        self.saved = json.dumps({'url': 'https://github.com/owner/example/issues/5', 'base': 'a' * 40,
                                 'packages': ['./x'], 'path': 'x/x_test.go', 'test': 'TestX', 'test_sha256': 'b' * 64,
                                 'claude_session': '00000000-0000-4000-8000-000000000001'})
        (self.job / 'checkpoint.json').write_text(self.saved)
        self.repos = parse_repos(json.dumps({'version': 1, 'repos': [
            {'shortcut': 'example', 'github': 'owner/example', 'checkout': '/src/example'}]}))
        self.target = SimpleNamespace(alias='example', number=5)

    def test_is_not_listed_as_resumable_and_the_operator_is_told_why(self):
        with patch('sys.stdout', new_callable=StringIO) as out:
            self.assertEqual(d.list_resumable(self.repos), {'items': []})
        self.assertIn('older launcher', out.getvalue())
        self.assertIn(str(self.job), out.getvalue())

    def test_resume_directs_to_the_older_launcher_and_preserves_the_run(self):
        with self.assertRaisesRegex(LaunchError, 'older launcher'):
            d.recover(self.target, {}, self.repos, check_only=True)
        self.assertEqual((self.job / 'checkpoint.json').read_text(), self.saved)
        self.assertEqual(sorted(p.name for p in self.job.iterdir()), ['checkpoint.json', 'tree'])


class OtherModelCheckpointTests(unittest.TestCase):
    """A checkpoint recorded on a different model is not resumable and is left untouched."""

    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        env = patch.dict('os.environ', {'SDLC_HOME': tmp.name})
        env.start()
        self.addCleanup(env.stop)
        self.job = Path(tmp.name) / 'worktrees/example-5-abcdefabcdef'
        (self.job / 'tree').mkdir(parents=True)
        (self.job / 'tree/edit.txt').write_text('work in progress\n')
        self.saved = json.dumps({'url': 'https://github.com/owner/example/issues/5', 'base': 'a' * 40,
                                 'branch': 'sdlc/example-5-abcdefabcdef', 'checks': ['make check'],
                                 'developer_model': 'claude-sonnet-5-5',
                                 'claude_session': '00000000-0000-4000-8000-000000000001'})
        (self.job / 'checkpoint.json').write_text(self.saved)
        self.repos = parse_repos(json.dumps({'version': 1, 'repos': [
            {'shortcut': 'example', 'github': 'owner/example', 'checkout': '/src/example'}]}))
        self.target = SimpleNamespace(alias='example', number=5, url='https://github.com/owner/example/issues/5',
                                      checkout=Path('/src/example'))

    def test_is_not_listed_as_resumable(self):
        with patch('sys.stdout', new_callable=StringIO) as out:
            self.assertEqual(d.list_resumable(self.repos), {'items': []})
        self.assertIn('Resume with the original launcher', out.getvalue())

    def test_recovery_is_rejected_and_leaves_the_run_unchanged(self):
        for check_only in (True, False):
            with self.subTest(check_only=check_only), patch('sdlc_develop.claude_route') as route, \
                    self.assertRaisesRegex(LaunchError, 'Resume with the original launcher'):
                d.recover(self.target, {}, self.repos, check_only=check_only)
            route.assert_not_called()
        self.assertEqual((self.job / 'checkpoint.json').read_text(), self.saved)
        self.assertEqual((self.job / 'tree/edit.txt').read_text(), 'work in progress\n')
        self.assertFalse((self.job / 'result.json').exists())
        self.assertEqual(sorted(p.name for p in self.job.iterdir()), ['.run.lock', 'checkpoint.json', 'tree'])


class DeveloperCallTests(unittest.TestCase):
    def test_resume_requires_a_checkpoint_recorded_on_the_current_model(self):
        d.require_checkpoint_model({'developer_model': 'claude-sonnet-5-6'})
        for checkpoint in ({}, {'developer_model': 'claude-sonnet-5-5'}):
            with self.assertRaisesRegex(LaunchError, 'Resume with the original launcher'):
                d.require_checkpoint_model(checkpoint)

    def test_developer_session_is_persisted_and_resumed_by_exact_id(self):
        session = 'fd6b7a1c-0000-4000-8000-000000000005'
        route = (['claude'], {}, Path('.'))
        model = 'claude-sonnet-5-6'
        rows = [{'type': 'system', 'subtype': 'init', 'model': model, 'tools': [], 'apiKeySource': 'none', 'session_id': session},
                {'type': 'result', 'subtype': 'success', 'is_error': False, 'modelUsage': {model: {'provider': 'firstParty'}}, 'result': 'OK'}]
        with patch('sdlc_develop.command', return_value=SimpleNamespace(stderr='', stdout='\n'.join(map(json.dumps, rows)))) as invoke:
            for resume, flag in ((False, '--session-id'), (True, '--resume')):
                self.assertEqual(d.developer_call(route, 'OK', session=session, resume=resume), 'OK')
                args = invoke.call_args.args[0]
                self.assertEqual(args[args.index('--model') + 1], model)
                self.assertEqual(args[args.index(flag) + 1], session)
                self.assertNotIn('--no-session-persistence', args)
            with self.assertRaisesRegex(LaunchError, 'did not prove'):
                d.developer_call(route, 'OK', session='fd6b7a1c-0000-4000-8000-000000000006', resume=True)

    def test_rejects_result_usage_from_previous_model(self):
        rows = [{'type': 'system', 'subtype': 'init', 'model': 'claude-sonnet-5-6', 'tools': [], 'apiKeySource': 'none'},
                {'type': 'result', 'subtype': 'success', 'is_error': False,
                 'modelUsage': {'claude-sonnet-5-5': {'provider': 'firstParty'}}, 'result': 'OK'}]
        with patch('sdlc_develop.command', return_value=SimpleNamespace(stderr='', stdout='\n'.join(map(json.dumps, rows)))):
            with self.assertRaisesRegex(LaunchError, 'did not prove'):
                d.developer_call((['claude'], {}, Path('.')), 'OK')


if __name__ == '__main__':
    unittest.main()
