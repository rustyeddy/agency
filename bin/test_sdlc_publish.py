from dataclasses import replace
from hashlib import sha256
from pathlib import Path
import subprocess
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest

from sdlc_launch import LaunchError
from sdlc_publish import Evidence, publish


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
        self.branch = 'sdlc/strategies-73-abcdef123456'
        self.tree = Path(scratch.name) / 'tree'
        git(self.root, 'worktree', 'add', '-b', self.branch, str(self.tree))
        (self.tree / 'README').write_text('reviewed\n')
        git(self.tree, 'add', 'README')
        diff = subprocess.check_output(['git', '-C', str(self.tree), 'diff', '--cached', '--no-ext-diff', '--no-textconv', self.base, '--'])
        self.evidence = Evidence(self.tree, self.branch, self.base, sha256(diff).hexdigest(), 'NO BLOCKERS', 'make check', ['sample: 100%'])
        self.target = SimpleNamespace(url='https://github.com/rustyeddy/strategies/issues/73', repo='rustyeddy/strategies', number=73, title='Test issue')
        self.writes = []
        self.pr = None

    def gh(self, *args):
        if args[0] == 'view':
            return self.pr
        if args[0] == 'backlink':
            return args[1] == 'https://github.com/rustyeddy/strategies/pull/77'
        if args[0] == 'create':
            self.writes.append(args)
            self.pr = dict(number=77, url='https://github.com/rustyeddy/strategies/pull/77', state='OPEN', isDraft=True,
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
        self.assertEqual(result['url'], 'https://github.com/rustyeddy/strategies/pull/77')
        self.assertEqual(result['head_sha'], git(self.tree, 'rev-parse', 'HEAD'))
        self.assertIn(result['head_sha'], self.remote_head())
        self.assertEqual(git(self.root, 'rev-parse', 'HEAD'), self.base)
        self.assertEqual(len(self.writes), 1)
        self.assertTrue(result['issue_backlink_verified'])
        self.assertEqual(publish(self.target, self.evidence, self.evidence.digest, gh=self.gh)['head_sha'], result['head_sha'])
        self.assertEqual(len(self.writes), 1)

    def test_changed_digest_or_blocked_review_does_not_commit(self):
        for evidence, confirmation in ((self.evidence, 'a' * 64), (replace(self.evidence, verdict='BLOCKED'), self.evidence.digest)):
            with self.assertRaises(LaunchError):
                publish(self.target, evidence, confirmation, gh=self.gh)
        (self.tree / 'README').write_text('not reviewed\n')
        git(self.tree, 'add', 'README')
        with self.assertRaises(LaunchError):
            publish(self.target, self.evidence, self.evidence.digest, gh=self.gh)
        self.assertEqual(self.base, git(self.tree, 'rev-parse', 'HEAD'))
        self.assertEqual(self.remote_head(), '')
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
