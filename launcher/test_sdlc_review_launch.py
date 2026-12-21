import unittest
from unittest.mock import patch
from pathlib import Path
import json
import sdlc_launch as s


class ReviewLaunchTests(unittest.TestCase):
    def setUp(self):
        env = {'SDLC_PROVIDER': 'openai', 'SDLC_MODEL': 'pinned-model', 'OPENAI_API_KEY': 'secret'}
        patcher = patch.dict('os.environ', env)
        patcher.start()
        self.addCleanup(patcher.stop)
        self.pr = s.Target('strategies', 'rustyeddy/strategies', Path('/checkout'), 72, 'pr', 'title', 'https://github.com/rustyeddy/strategies/pull/72')
        self.meta = dict(state='OPEN', headRefOid='a'*40, baseRefOid='b'*40, body='criteria', closingIssuesReferences=[], reviews=[], statusCheckRollup=[])

    def read(self, args):
        if args[:3] == ['gh', 'pr', 'view']:
            return json.dumps(self.meta)
        if args[:2] == ['git', '-C']:
            return 'diff --git a/test b/test\n+new code'
        return '[]'

    def test_review_pins_diff_and_identifies_missing_test_evidence(self):
        with patch.object(s, 'run_pinned_prompt', return_value=('session', 'INCOMPLETE')) as run:
            result = s.review_pr(self.pr, read=self.read)
        self.assertEqual(result['head_sha'], 'a'*40)
        prompt = run.call_args.args[0]
        self.assertIn('+new code', prompt)
        self.assertIn('No local tests were run', prompt)
        self.assertIn('INCOMPLETE', result['summary'])

    def test_review_refuses_issue(self):
        issue = s.Target('strategies', self.pr.repo, self.pr.checkout, 72, 'issue', 'title', 'url')
        with self.assertRaisesRegex(s.LaunchError, 'existing open PR'):
            s.review_pr(issue, read=lambda _: self.fail('no I/O expected'))

    def test_head_change_discards_review(self):
        def change_head(*args):
            self.meta['headRefOid'] = 'c'*40
            return 'session', 'INCOMPLETE'
        with patch.object(s, 'run_pinned_prompt', side_effect=change_head):
            with self.assertRaisesRegex(s.LaunchError, 'changed'):
                s.review_pr(self.pr, read=self.read)
