import unittest
from pathlib import Path
from types import SimpleNamespace

import sdlc_launch as launch


class TargetTests(unittest.TestCase):
    def test_shortcut_and_canonical_url(self):
        self.assertEqual(launch.parse_target('strategies 72'), ('strategies', 72, None))
        self.assertEqual(launch.parse_target('https://github.com/rustyeddy/trader/pull/9'), ('trader', 9, 'pr'))

    def test_invalid_target_is_not_normalized(self):
        for value in ('strategies 072', 'strategies 0', 'strategies 72; id', 'https://github.com/rustyeddy/trader/issues/9?x=1', 'portfolio 9'):
            with self.subTest(value=value), self.assertRaises(launch.LaunchError):
                launch.parse_target(value)

    def test_an_existing_pr_routes_to_review(self):
        def read(args):
            if 'rev-parse' in args:
                return str(Path.home() / 'src/strategies')
            if args[0] == 'git':
                return 'git@github.com:rustyeddy/strategies'
            return '{"number":72,"state":"open","title":"A PR","html_url":"https://github.com/rustyeddy/strategies/pull/72","pull_request":{}}'

        self.assertEqual(launch.resolve_target('strategies 72', read).phase, 'review-only')
        with self.assertRaisesRegex(launch.LaunchError, 'does not match'):
            launch.resolve_target('strategies issue 72', read)

    def test_remote_mismatch_stops_before_github(self):
        seen = []

        def read(args):
            seen.append(args[0])
            return str(Path.home() / 'src/trader') if 'rev-parse' in args else 'https://github.com/other/trader'

        with self.assertRaisesRegex(launch.LaunchError, 'origin'):
            launch.resolve_target('trader 1', read)
        self.assertEqual(seen, ['git', 'git'])


class RouteTests(unittest.TestCase):
    def run_case(self, **overrides):
        calls = []
        fields = dict(provider='openai-codex', model='gpt-6.2-sol', api_mode='codex_responses',
                      base_url='https://chatgpt.com/backend-api/codex', tools=[], valid_tool_names=set(),
                      _fallback_chain=[], _fallback_activated=False, session_id='test-session',
                      run_conversation=lambda prompt: (calls.append(prompt) or {'final_response': 'Dry run only'}),
                      close=lambda: calls.append('closed'))
        fields.update(overrides)
        target = launch.Target('strategies', 'rustyeddy/strategies', Path('/test/strategies'), 72, 'pr', 'Title',
                               'https://github.com/rustyeddy/strategies/pull/72')
        return calls, lambda: launch.run_verified_dry_run(target, lambda: SimpleNamespace(**fields))

    def test_exact_route_submits_dry_run_with_canonical_url(self):
        calls, run = self.run_case()
        self.assertEqual(run(), ('test-session', 'Dry run only'))
        self.assertIn('/sdlc-runner https://github.com/rustyeddy/strategies/pull/72 --dry-run', calls[0])
        self.assertEqual(calls[1:], ['closed'])

    def test_wrong_unknown_or_write_capable_route_never_submits(self):
        for attrs in ({'model': 'gpt-6-luna'}, {'provider': None}, {'base_url': 'https://elsewhere.invalid'},
                      {'tools': [{'name': 'terminal'}]}, {'valid_tool_names': {'terminal'}},
                      {'_fallback_chain': [{'provider': 'other'}]}, {'_fallback_activated': True}):
            with self.subTest(attrs=attrs):
                calls, run = self.run_case(**attrs)
                with self.assertRaises(launch.LaunchError):
                    run()
                self.assertEqual(calls, ['closed'])


if __name__ == '__main__':
    unittest.main()
