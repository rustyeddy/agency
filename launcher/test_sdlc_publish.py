from dataclasses import replace
from hashlib import sha256
from pathlib import Path
import subprocess
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest

from sdlc_launch import LaunchError
import json
from unittest.mock import patch

from sdlc_publish import Evidence, load_evidence, publish


def git(path, *args):
    return subprocess.check_output(['git', '-C', str(path), *args], text=True).strip()


class PublishTests(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name) / 'checkout'
        self.root.mkdir()
        self.remote = Path(scratch.name) / 'remote.git'
        git(self.root, 'init', '-b', 'main')
        git(self.root, 'config', 'user.name', 'Test')
        git(self.root, 'config', 'user.email', 'test@example.invalid')
        git(self.root, 'config', 'commit.gpgsign', 'false')
        git(self.root, 'init', '--bare', str(self.remote))
        git(self.root, 'remote', 'add', 'origin', str(self.remote))
        (self.root / 'README').write_text('base\n')
        git(self.root, 'add', 'README')
        git(self.root, 'commit', '-m', 'base')
        self.base = git(self.root, 'rev-parse', 'HEAD')
        git(self.root, 'push', 'origin', 'main')
        self.branch = 'sdlc/example-73-abcdef123456'
        self.tree = Path(scratch.name) / 'tree'
        git(self.root, 'worktree', 'add', '-b', self.branch, str(self.tree))
        (self.tree / 'README').write_text('reviewed\n')
        git(self.tree, 'add', 'README')
        diff = subprocess.check_output(['git', '-C', str(self.tree), 'diff', '--cached', '--no-ext-diff', '--no-textconv', self.base, '--'])
        self.checks = ({'command': 'make check', 'exit_code': 0, 'log': 'candidate-check-1.log', 'base_sha': self.base,
                        'tree': git(self.tree, 'write-tree')},)
        self.evidence = Evidence(self.tree, self.branch, self.base, sha256(diff).hexdigest(), 'NO BLOCKERS', self.checks, ('make check',))
        self.target = SimpleNamespace(url='https://github.com/owner/example/issues/73', repo='owner/example', number=73, title='Test issue')
        self.writes = []
        self.pr = None

    def gh(self, *args):
        if args[0] == 'view':
            return self.pr
        if args[0] == 'backlink':
            return args[1] == 'https://github.com/owner/example/pull/77'
        if args[0] == 'create':
            self.writes.append(args)
            self.pr = dict(number=77, url='https://github.com/owner/example/pull/77', state='OPEN', isDraft=True,
                           baseRefName='main', headRefName=self.branch, headRefOid=git(self.tree, 'rev-parse', 'HEAD'),
                           body=args[2], isCrossRepository=False, statusCheckRollup=[])
            return self.pr['url']
        raise AssertionError(args)

    def remote_head(self):
        return git(self.tree, 'ls-remote', 'origin', 'refs/heads/' + self.branch)

    def test_preview_does_not_commit_push_or_create(self):
        plan = publish(self.target, self.evidence, gh=self.gh)
        self.assertEqual(plan['state'], 'preview')
        self.assertEqual(self.base, git(self.tree, 'rev-parse', 'HEAD'))
        self.assertEqual(self.remote_head(), '')
        self.assertEqual(self.writes, [])

    def test_apply_commits_exact_diff_pushes_verified_ref_and_reuses_pr(self):
        result = publish(self.target, self.evidence, self.evidence.digest, gh=self.gh)
        self.assertEqual(result['url'], 'https://github.com/owner/example/pull/77')
        self.assertEqual(result['head_sha'], git(self.tree, 'rev-parse', 'HEAD'))
        self.assertIn(result['head_sha'], self.remote_head())
        self.assertEqual(git(self.root, 'rev-parse', 'HEAD'), self.base)
        self.assertEqual(len(self.writes), 1)
        self.assertTrue(result['issue_backlink_verified'])
        self.assertEqual(publish(self.target, self.evidence, self.evidence.digest, gh=self.gh)['head_sha'], result['head_sha'])
        self.assertEqual(len(self.writes), 1)

    def test_changed_digest_or_blocked_review_does_not_commit(self):
        failed = ({**self.checks[0], 'exit_code': 2},)
        other_base = ({**self.checks[0], 'base_sha': 'f' * 40},)
        for evidence, confirmation in ((self.evidence, 'a' * 64), (replace(self.evidence, verdict='BLOCKED'), self.evidence.digest),
                                       (replace(self.evidence, checks=failed), self.evidence.digest),
                                       (replace(self.evidence, checks=other_base), self.evidence.digest),
                                       (replace(self.evidence, checks=()), self.evidence.digest),
                                       # A required command that never ran.
                                       (replace(self.evidence, required=('make check', 'make lint')), self.evidence.digest)):
            with self.assertRaises(LaunchError):
                publish(self.target, evidence, confirmation, gh=self.gh)
        (self.tree / 'README').write_text('not reviewed\n')
        git(self.tree, 'add', 'README')
        with self.assertRaises(LaunchError):
            publish(self.target, self.evidence, self.evidence.digest, gh=self.gh)
        self.assertEqual(self.base, git(self.tree, 'rev-parse', 'HEAD'))
        self.assertEqual(self.remote_head(), '')
        self.assertEqual(self.writes, [])

    def test_checks_recorded_on_another_tree_refuse_publication(self):
        for tree in (git(self.tree, 'rev-parse', self.base + '^{tree}'), None):
            stale = replace(self.evidence, checks=({**self.checks[0], 'tree': tree},))
            for confirmation in (None, self.evidence.digest):
                with self.subTest(tree=tree, apply=bool(confirmation)), self.assertRaisesRegex(LaunchError, 'reviewed tree'):
                    publish(self.target, stale, confirmation, gh=self.gh)
        self.assertEqual(self.base, git(self.tree, 'rev-parse', 'HEAD'))
        self.assertEqual(self.writes, [])

    def test_changed_remote_base_refuses_publication(self):
        (self.root / 'README').write_text('new upstream\n')
        git(self.root, 'commit', '-am', 'new upstream')
        git(self.root, 'push', 'origin', 'main')
        with self.assertRaisesRegex(LaunchError, 'Remote main moved'):
            publish(self.target, self.evidence, self.evidence.digest, gh=self.gh)
        self.assertEqual(self.base, git(self.tree, 'rev-parse', 'HEAD'))
        self.assertEqual(self.remote_head(), '')
        self.assertEqual(self.writes, [])


class LoadEvidenceTests(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        root = Path(scratch.name)
        self.checkout = root / 'src' / 'example'
        self.checkout.mkdir(parents=True)
        git(self.checkout, 'init', '-q', '-b', 'main')
        (self.checkout / '.agency.json').write_text(json.dumps(
            {'version': 1, 'default_branch': 'main', 'checks': ['npm test']}))
        git(self.checkout, 'add', '-A')
        git(self.checkout, '-c', 'user.name=T', '-c', 'user.email=t@example.invalid', '-c', 'commit.gpgsign=false',
            'commit', '-q', '-m', 'base')
        git(self.checkout, 'remote', 'add', 'origin', 'https://github.com/owner/example')
        self.base = git(self.checkout, 'rev-parse', 'HEAD')
        self.home = root / 'state'
        self.job = self.home / 'worktrees' / 'example-73-abcdefabcdef'
        self.job.mkdir(parents=True)
        self.branch = 'sdlc/example-73-abcdefabcdef'
        self.tree = root / 'src' / 'example-73-fix-it'
        git(self.checkout, 'worktree', 'add', '-q', '-b', self.branch, str(self.tree))
        (self.job / 'candidate-check-1.log').write_text('$ npm test\nexit 0\n')
        self.target = SimpleNamespace(alias='example', number=73, checkout=self.checkout, repo='owner/example',
                                      url='https://github.com/owner/example/issues/73')
        self.result = {'url': self.target.url, 'branch': self.branch, 'worktree': str(self.tree), 'base_sha': self.base,
                       'diff_sha256': 'd' * 64, 'summary': 'NO BLOCKERS', 'developer_model': 'claude-sonnet-5-6',
                       'model': 'gpt-6.2-sol', 'session_id': 'r1',
                       'checks': [{'command': 'npm test', 'exit_code': 0, 'log': 'candidate-check-1.log', 'base_sha': self.base}]}

    def load(self):
        (self.job / 'result.json').write_text(json.dumps(self.result))
        with patch.dict('os.environ', {'SDLC_HOME': str(self.home)}):
            return load_evidence(self.target)

    def test_finds_the_sibling_worktree_and_repository_checks(self):
        evidence = self.load()
        self.assertEqual((evidence.tree, evidence.job, evidence.verdict), (self.tree, self.job, 'NO BLOCKERS'))
        self.assertTrue(evidence.checks_passed)

    def test_accepts_previously_reviewed_sonnet_5_5_but_not_an_unapproved_model(self):
        self.result['developer_model'] = 'claude-sonnet-5-5'
        self.assertTrue(self.load().checks_passed)
        self.result['developer_model'] = 'sonnet'
        with self.assertRaisesRegex(LaunchError, 'expected developer'):
            self.load()

    def test_refuses_a_worktree_outside_the_workflow_location_or_missing_logs(self):
        self.result['worktree'] = str(self.checkout)
        with self.assertRaisesRegex(LaunchError, 'does not belong'):
            self.load()
        self.result['worktree'] = str(self.tree)
        (self.job / 'candidate-check-1.log').unlink()
        with self.assertRaisesRegex(LaunchError, 'logs are missing'):
            self.load()

    def test_required_checks_come_from_the_base_commit(self):
        self.result['checks'][0]['command'] = 'true'
        self.assertFalse(self.load().checks_passed)

    def test_a_result_from_an_older_launcher_is_identified(self):
        del self.result['checks']
        self.result['worktree'] = str(self.job / 'tree')
        git(self.checkout, 'worktree', 'move', str(self.tree), str(self.job / 'tree'))
        with self.assertRaisesRegex(LaunchError, 'older launcher'):
            self.load()

