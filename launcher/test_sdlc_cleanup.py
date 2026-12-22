import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from dataclasses import replace

from sdlc_cleanup import Cleanup, CleanupError, PR


class CleanupTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(dir=os.environ.get('TMPDIR'))
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.repo = self.root / 'retained'
        self.work = self.root / 'topic'
        self.remote = self.root / 'origin.git'
        self.git('init', '--bare', str(self.remote), cwd=self.root)
        self.git('init', '-b', 'main', str(self.repo), cwd=self.root)
        self.git('config', 'user.email', 'test@example.invalid')
        self.git('config', 'user.name', 'Test')
        self.git('commit', '--allow-empty', '-m', 'base')
        self.base = self.git('rev-parse', 'HEAD')
        self.git('remote', 'add', 'origin', str(self.remote))
        self.git('worktree', 'add', '-b', 'test/owned', str(self.work))
        self.git('commit', '--allow-empty', '-m', 'topic', cwd=self.work)
        self.head = self.git('rev-parse', 'HEAD', cwd=self.work)
        self.git('switch', '-c', 'build-merge')
        self.git('merge', '--no-ff', 'test/owned', '-m', 'merge')
        self.merge = self.git('rev-parse', 'HEAD')
        self.git('push', 'origin', 'HEAD:main')
        self.git('switch', 'main')
        self.pr = PR('owner/example', 77, 'https://github.com/owner/example/pull/77',
                     'MERGED', 'main', 'test/owned', self.head, self.merge)
        self.cleanup = Cleanup(self.repo, self.pr, expected_origins={str(self.remote)})

    def git(self, *args, cwd=None):
        return subprocess.check_output(['git', '-C', str(cwd or self.repo), *args], stderr=subprocess.PIPE, text=True).strip()

    def record(self):
        self.cleanup.record(self.work)

    def test_preview_then_apply_updates_main_and_removes_only_owned_artifacts(self):
        self.record()
        plan = self.cleanup.preview()
        self.assertEqual(self.git('rev-parse', 'main'), self.base)
        self.assertTrue(self.work.exists())
        result = self.cleanup.apply(plan['fingerprint'])
        self.assertEqual(result['main_after'], self.merge)
        self.assertFalse(self.work.exists())
        self.assertEqual(self.git('branch', '--list', 'test/owned'), '')
        self.assertTrue(self.git('branch', '--list', 'build-merge'))
        self.assertEqual(self.cleanup.preview()['state'], 'already-clean')

    def test_no_ownership_record_never_deletes_existing_branch_or_worktree(self):
        with self.assertRaisesRegex(CleanupError, 'ownership'):
            self.cleanup.preview()
        self.assertTrue(self.work.exists())
        self.assertEqual(self.git('rev-parse', 'main'), self.base)

    def test_dirty_worktree_after_preview_cannot_apply(self):
        self.record()
        plan = self.cleanup.preview()
        (self.work / 'unsaved.txt').write_text('do not delete')
        with self.assertRaisesRegex(CleanupError, 'dirty'):
            self.cleanup.apply(plan['fingerprint'])
        self.assertTrue((self.work / 'unsaved.txt').is_file())
        self.assertEqual(self.git('rev-parse', 'main'), self.base)

    def test_changed_main_requires_new_confirmation(self):
        self.record()
        plan = self.cleanup.preview()
        self.git('merge', '--ff-only', self.merge)
        with self.assertRaisesRegex(CleanupError, 'preview changed'):
            self.cleanup.apply(plan['fingerprint'])
        self.assertTrue(self.work.exists())

    def test_remote_topic_present_does_not_delete_or_update(self):
        self.record()
        self.git('push', 'origin', 'test/owned:test/owned')
        with self.assertRaisesRegex(CleanupError, 'remote topic'):
            self.cleanup.preview()
        self.assertTrue(self.work.exists())

    def test_divergent_main_is_not_reset(self):
        self.record()
        self.git('commit', '--allow-empty', '-m', 'local main only')
        local_main = self.git('rev-parse', 'main')
        with self.assertRaisesRegex(CleanupError, 'cannot be fast-forwarded'):
            self.cleanup.preview()
        self.assertEqual(self.git('rev-parse', 'main'), local_main)
        self.assertTrue(self.work.exists())

    def test_open_pr_is_not_a_cleanup_candidate(self):
        manager = Cleanup(self.repo, replace(self.pr, state='OPEN', merge=None), expected_origins={str(self.remote)})
        with self.assertRaisesRegex(CleanupError, 'verified merged PR'):
            manager.preview()

    def test_squash_with_exact_tree_removes_owned_branch_and_preserves_unrelated_edits(self):
        self.git('switch', '-c', 'squash-test')
        self.git('commit', '--allow-empty', '-m', 'squashed topic')
        squash = self.git('rev-parse', 'HEAD')
        self.git('push', '--force', 'origin', 'HEAD:main')
        self.git('switch', 'main')
        self.record()
        keep = self.repo / 'personal.txt'
        keep.write_text('keep my work\n')
        manager = Cleanup(self.repo, replace(self.pr, merge=squash), expected_origins={str(self.remote)})
        plan = manager.preview()
        self.assertEqual(plan['branch_proof'], 'squash-tree-match')
        result = manager.apply(plan['fingerprint'])
        self.assertEqual(result['main_after'], squash)
        self.assertEqual(keep.read_text(), 'keep my work\n')
        self.assertFalse(self.work.exists())
        self.assertEqual(self.git('branch', '--list', 'test/owned'), '')

    def test_local_file_collision_leaves_user_work_and_branch_alone(self):
        self.git('switch', 'build-merge')
        (self.repo / 'collision.txt').write_text('upstream\n')
        self.git('add', 'collision.txt')
        self.git('commit', '-m', 'upstream file')
        self.git('push', 'origin', 'HEAD:main')
        self.git('switch', 'main')
        self.record()
        local = self.repo / 'collision.txt'
        local.write_text('my file\n')
        with self.assertRaisesRegex(CleanupError, 'overlap'):
            self.cleanup.preview()
        self.assertTrue(self.work.exists())
        self.assertEqual(self.git('rev-parse', 'main'), self.base)
        self.assertEqual(local.read_text(), 'my file\n')



class MappedPRTests(unittest.TestCase):
    def test_pr_repository_and_checkout_come_from_the_repository_map(self):
        import json
        from unittest.mock import patch
        import sdlc_cleanup
        from sdlc_launch import parse_repos
        repos = parse_repos(json.dumps({'version': 1, 'repos': [
            {'shortcut': 'example', 'github': 'owner/example', 'checkout': '/work/example'}]}))
        row = {'url': 'https://github.com/owner/example/pull/7', 'state': 'MERGED', 'baseRefName': 'main',
               'headRefName': 'sdlc/example-7-abcdefabcdef', 'headRefOid': 'a' * 40, 'mergeCommit': {'oid': 'b' * 40},
               'headRepository': {'name': 'example'}, 'headRepositoryOwner': {'login': 'owner'}, 'isCrossRepository': False}
        with patch.object(sdlc_cleanup, 'checked', return_value=json.dumps(row)) as call:
            pr, checkout = sdlc_cleanup.github_pr('example pr 7', repos)
        self.assertEqual((pr.repo, checkout), ('owner/example', Path('/work/example')))
        self.assertIn('owner/example', call.call_args.args[0])
        with self.assertRaises(CleanupError):
            sdlc_cleanup.github_pr('example issue 7', repos)
