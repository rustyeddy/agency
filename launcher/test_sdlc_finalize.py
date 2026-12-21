import unittest
from unittest.mock import Mock

from sdlc_finalize import finalize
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
