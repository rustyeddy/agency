from contextlib import redirect_stderr
from hashlib import sha256
from io import StringIO
import json
from pathlib import Path
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from sdlc_finalize import finalize, main
from sdlc_publish import Evidence
from sdlc_launch import LaunchError


class FinalizeTests(unittest.TestCase):
    def test_merge_transition_closes_issue_then_cleans_and_updates_main(self):
        verify = Mock(side_effect=[{'state': 'OPEN'}, {'state': 'MERGED', 'ready_for_local_cleanup': True}])
        merge = Mock()
        cleanup = Mock(return_value={'state': 'cleaned', 'main_after': 'merged-tip'})
        result = finalize('merge-and-cleanup', verify=verify, merge=merge, cleanup=cleanup)
        self.assertEqual(result['cleanup']['main_after'], 'merged-tip')
        merge.assert_called_once_with()
        cleanup.assert_called_once_with(True)
        self.assertEqual(verify.call_count, 2)

    def test_unverified_github_finalization_never_cleans(self):
        verify = Mock(side_effect=[{'state': 'OPEN'}, {'state': 'MERGED', 'ready_for_local_cleanup': False}])
        cleanup = Mock()
        result = finalize('merge-and-cleanup', verify=verify, merge=Mock(), cleanup=cleanup)
        self.assertEqual(result['state'], 'awaiting-github')
        cleanup.assert_not_called()

    def test_cleanup_only_on_merged_pr_never_merges(self):
        merge = Mock()
        cleanup = Mock(return_value={'state': 'cleaned'})
        finalize('cleanup-only', verify=Mock(return_value={'state':'MERGED','ready_for_local_cleanup':True}),
                 merge=merge, cleanup=cleanup)
        merge.assert_not_called()
        cleanup.assert_called_once_with(True)
        with self.assertRaises(LaunchError):
            finalize('cleanup-only', verify=Mock(return_value={'state':'OPEN'}), merge=merge, cleanup=cleanup)

    def test_preview_of_merged_pr_does_not_apply_cleanup(self):
        cleanup = Mock(return_value={'state': 'ready'})
        merge = Mock()
        finalize('preview', verify=Mock(return_value={'state':'MERGED','ready_for_local_cleanup':True}),
                 merge=merge, cleanup=cleanup)
        merge.assert_not_called()
        cleanup.assert_called_once_with(False)


class MergeEvidenceTests(unittest.TestCase):
    def test_checks_run_on_another_tree_block_the_merge(self):
        head, url = 'a' * 40, 'https://github.com/owner/example/issues/7'
        pr = SimpleNamespace(repo='owner/example', number=9, url='https://github.com/owner/example/pull/9',
                             head=head, base='main', branch='sdlc/x', state='OPEN')
        owned = Path('/src/example-7-x')
        check = {'command': 'make check', 'exit_code': 0, 'base_sha': 'b' * 40, 'tree': 'c' * 40}
        evidence = Evidence(owned, 'sdlc/x', 'b' * 40, sha256(b'diff').hexdigest(), 'NO BLOCKERS', (check,), ('make check',))
        manager = Mock()
        manager.ownership.return_value = owned
        manager.args.return_value = ['git']
        manager.git.side_effect = lambda *args, **kw: head if args[-1] == 'HEAD' else 'd' * 40
        calls = []

        def command(args, **kw):
            calls.append(args)
            if args[:3] == ['gh', 'pr', 'view']:
                out = {'headRefOid': head, 'closingIssuesReferences': [{'url': url}]}
            elif '/reviews' in str(args):
                out = []
            elif args[:2] == ['gh', 'api']:
                out = {'delete_branch_on_merge': True}
            else:
                return SimpleNamespace(stdout='diff')
            return SimpleNamespace(stdout=json.dumps(out))

        argv = ['sdlc_finalize.py', '--merge-and-cleanup', '--issue', '7', '--head', head, '--review-id', '1',
                '--reviewer', 'someone', '--check', 'ci', '--method', 'squash', 'owner/example#9']
        with patch('sys.argv', argv), patch('sdlc_finalize.github_pr', return_value=(pr, Path('/src/example'))), \
                patch('sdlc_finalize.Cleanup', return_value=manager), patch('sdlc_finalize.command', command), \
                patch('sdlc_finalize.resolve_target'), patch('sdlc_finalize.load_evidence', return_value=evidence), \
                redirect_stderr(StringIO()) as err, self.assertRaises(SystemExit):
            main()
        self.assertIn('Required local review, tests, and ownership', err.getvalue())
        self.assertFalse([args for args in calls if '/reviews' in str(args)])

