"""Exercise the CLI and its GitHub command boundary without writing to GitHub."""
import importlib.util
import io
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from types import ModuleType
import unittest
from unittest.mock import patch

SCRIPT = Path(__file__).with_name('gh-pr-merge.py')
SHA = 'a' * 40


class MergeTest(unittest.TestCase):
    module: ModuleType

    def run_cli(self, *extra):
        self.assertTrue(SCRIPT.is_file(), 'merge CLI does not exist yet')
        spec = importlib.util.spec_from_file_location('gh_pr_merge', SCRIPT)
        assert spec is not None and spec.loader is not None
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        self.module = module
        args = ['owner/repo', '12', '--base', 'main', '--head', SHA,
                '--review-id', '34', '--reviewer', 'maintainer',
                '--check', 'ci', '--method', 'squash', *extra]
        with patch.object(module, 'gh_json', side_effect=self.github), redirect_stdout(io.StringIO()) as out, redirect_stderr(io.StringIO()) as err:
            code = module.main(args)
        return code, out.getvalue() + err.getvalue()

    def setUp(self):
        self.writes = []
        self.merged = False
        self.view = dict(number=12, url='https://github.com/owner/repo/pull/12',
                         headRefOid=SHA, baseRefName='main', state='OPEN', isDraft=False,
                         mergeStateStatus='CLEAN', reviewDecision='APPROVED',
                         author={'login': 'contributor'})
        self.review = dict(id=34, commit_id=SHA, state='APPROVED', user={'login': 'maintainer', 'type': 'User'})
        self.checks = [{'name': 'ci', 'bucket': 'pass'}]
        self.rules = []
        self.later_reviews = []
        self.views = 0
        self.review_reads = 0
        self.withdraw_at = None
        self.review_pages = None
        self.move_at = None
        self.merge_lands = True
        self.merge_reply_lost = False
        self.repo_settings = {'allow_squash_merge': True}

    def github(self, *args):
        if args[:2] == ('pr', 'view'):
            self.views += 1
            if self.merged:
                return dict(self.view, state='MERGED', mergedAt='2026-01-01T00:00:00Z', mergeCommit={'oid': 'b' * 40})
            if self.views == self.move_at:
                return dict(self.view, headRefOid='c' * 40)
            return dict(self.view)
        if args[:2] == ('pr', 'checks'):
            return self.checks
        if args[:2] == ('api', '--method'):
            self.writes.append(args)
            self.merged = self.merge_lands
            if self.merge_reply_lost:
                raise self.module.Blocked('timed out')
            return {'merged': True}
        if args[-1].endswith('/reviews/34'):
            return self.review
        if args[-1].endswith('/reviews?per_page=100'):
            self.review_reads += 1
            if self.withdraw_at == self.review_reads:
                self.later_reviews = [dict(self.review, id=35, state='CHANGES_REQUESTED')]
            return self.review_pages if self.review_pages is not None else [[self.review], self.later_reviews]
        if '/rules/branches/' in args[-1]:
            return self.rules
        if args[-1] == 'repos/owner/repo':
            return self.repo_settings
        self.fail(f'unexpected GitHub command: {args!r}')

    def test_default_is_read_only(self):
        code, text = self.run_cli()
        self.assertEqual(0, code, text)
        self.assertIn('Dry run', text)
        self.assertEqual([], self.writes)

    def assert_stopped(self, message):
        code, text = self.run_cli('--apply')
        self.assertEqual(1, code, text)
        self.assertIn(message, text)
        self.assertEqual([], self.writes)

    def test_apply_pins_sha_and_verifies_readback(self):
        code, text = self.run_cli('--apply')
        self.assertEqual(0, code, text)
        self.assertIn('Merged:', text)
        self.assertEqual([('api', '--method', 'PUT', '--hostname', 'github.com',
                           'repos/owner/repo/pulls/12/merge', '-f', f'sha={SHA}',
                           '-f', 'merge_method=squash')], self.writes)
        self.assertEqual(3, self.views)

    def test_head_change_after_checks_never_writes(self):
        self.move_at = 2
        self.assert_stopped('not the authorized reviewed SHA')

    def test_missing_expected_check_never_writes(self):
        self.checks[0]['name'] = 'unrelated'
        self.assert_stopped('expected CI checks missing')

    def test_pending_failed_and_skipped_checks_never_write(self):
        for bucket in ('pending', 'fail', 'skipping', 'cancel'):
            with self.subTest(bucket=bucket):
                self.checks[0]['bucket'] = bucket
                self.assert_stopped('did not pass')

    def test_stale_or_nonapproving_review_never_writes(self):
        for update in ({'commit_id': 'z' * 40}, {'state': 'COMMENTED'}, {'state': 'DISMISSED'}):
            with self.subTest(update=update):
                self.review['commit_id'], self.review['state'] = SHA, 'APPROVED'
                self.review.update(update)
                self.assert_stopped('independent GitHub approval')

    def test_later_request_changes_supersedes_selected_approval(self):
        self.view['reviewDecision'] = ''
        self.later_reviews = [dict(self.review, id=35, state='CHANGES_REQUESTED')]
        self.assert_stopped('superseded')

    def test_comment_and_pending_do_not_cancel_but_dismissed_does(self):
        self.later_reviews = [dict(self.review, id=35, state='COMMENTED'),
                              dict(self.review, id=36, state='PENDING')]
        code, text = self.run_cli('--apply')
        self.assertEqual(0, code, text)
        self.merged = False
        self.writes.clear()
        self.later_reviews = [dict(self.review, id=35, state='DISMISSED')]
        self.assert_stopped('superseded')

    def test_newer_approval_or_submitted_at_ordering_fails_closed(self):
        self.later_reviews = [dict(self.review, id=35)]
        self.assert_stopped('superseded')
        self.review['submitted_at'] = '2026-01-02T00:00:00Z'
        self.later_reviews = [dict(self.review, id=30, state='CHANGES_REQUESTED',
                                   submitted_at='2026-01-03T00:00:00Z')]
        self.assert_stopped('superseded')

    def test_other_reviewers_ignored_and_login_case_insensitive(self):
        self.later_reviews = [dict(self.review, id=35, state='CHANGES_REQUESTED',
                                   user={'login': 'someone-else', 'type': 'User'})]
        code, text = self.run_cli('--apply')
        self.assertEqual(0, code, text)
        self.merged = False
        self.writes.clear()
        self.later_reviews = [dict(self.review, id=35, state='CHANGES_REQUESTED',
                                   user={'login': 'MAINTAINER', 'type': 'User'})]
        self.assert_stopped('superseded')

    def test_bad_review_pages_never_write(self):
        good = dict(self.review)
        cases = {'not a list': {'a': 1}, 'page not a list': [good], 'row not a dict': [[good, 'x']],
                 'missing user': [[good, {'id': 35, 'state': 'APPROVED'}]],
                 'unknown state': [[good, dict(good, id=35, state='WEIRD')]],
                 'string id': [[good, dict(good, id='35')]],
                 'null submitted_at': [[dict(good, submitted_at=None)]],
                 'selected absent': [[dict(good, id=99)]],
                 'selected not approved': [[dict(good, state='DISMISSED')]],
                 'empty': []}
        for name, pages in cases.items():
            with self.subTest(name):
                self.review_pages = pages
                self.assert_stopped('')

    def test_approval_withdrawn_before_write_never_writes(self):
        self.withdraw_at = 2
        self.assert_stopped('superseded')
        self.assertEqual(2, self.review_reads)

    def test_self_approval_never_writes(self):
        self.view['author'] = {'login': 'Maintainer'}
        self.assert_stopped('independent GitHub approval')

    def test_required_approvals_and_branch_state_never_write_when_blocked(self):
        self.view['reviewDecision'] = 'REVIEW_REQUIRED'
        self.assert_stopped('review requirements not met')
        self.view['reviewDecision'] = 'APPROVED'
        self.view['mergeStateStatus'] = 'BLOCKED'
        self.assert_stopped('merge state is not CLEAN')

    def test_queue_is_not_enabled_or_bypassed(self):
        self.rules = [{'type': 'merge_queue'}]
        self.assert_stopped('requires a merge queue')

    def test_disallowed_method_is_not_substituted(self):
        self.repo_settings['allow_squash_merge'] = False
        self.assert_stopped('does not explicitly allow squash')

    def test_readback_without_merge_is_not_success(self):
        self.merge_lands = False
        code, text = self.run_cli('--apply')
        self.assertEqual(1, code, text)
        self.assertIn('merge not confirmed', text)
        self.assertEqual(1, len(self.writes))

    def test_lost_response_readback_is_success_without_retry(self):
        self.merge_reply_lost = True
        code, text = self.run_cli('--apply')
        self.assertEqual(0, code, text)
        self.assertIn('Merged:', text)
        self.assertEqual(1, len(self.writes))
