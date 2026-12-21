import unittest
from pathlib import Path
from unittest.mock import patch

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
    def test_missing_key_model_or_unknown_provider_never_sends(self):
        cases = (
            {},
            {'SDLC_MODEL': 'claude-sonnet-5-5'},
            {'SDLC_PROVIDER': 'anthropic', 'SDLC_MODEL': 'claude-sonnet-5-5', 'OPENAI_API_KEY': '***'},
            {'SDLC_PROVIDER': 'chatgpt', 'SDLC_MODEL': 'gpt-6.2-sol', 'OPENAI_API_KEY': '***'},
            {'SDLC_PROVIDER': 'openai', 'SDLC_MODEL': 'has spaces', 'OPENAI_API_KEY': '***'},
        )
        for env in cases:
            with self.subTest(env=env):
                with patch.dict('os.environ', env, clear=True):
                    with self.assertRaises(launch.LaunchError):
                        launch.pinned_route()

    def test_each_provider_resolves_to_its_endpoint_and_key(self):
        for provider, key_env in (('anthropic', 'ANTHROPIC_API_KEY'), ('openai', 'OPENAI_API_KEY'), ('openrouter', 'OPENROUTER_API_KEY')):
            with self.subTest(provider=provider):
                env = {'SDLC_PROVIDER': provider, 'SDLC_MODEL': 'pinned-model', key_env: 'secret'}
                with patch.dict('os.environ', env, clear=True):
                    resolved = launch.pinned_route()
                self.assertEqual(resolved[0], provider)
                self.assertEqual(resolved[1], 'pinned-model')
                self.assertEqual(resolved[3], 'secret')
                self.assertIn(provider.split('.')[0], resolved[2])

    def test_request_shape_per_provider(self):
        anthropic = launch.model_request('anthropic', 'm1', 'SYSTEM', 'PROMPT')
        self.assertEqual(anthropic, {'model': 'm1', 'max_tokens': 4096, 'system': 'SYSTEM',
                                     'messages': [{'role': 'user', 'content': 'PROMPT'}]})
        for provider in ('openai', 'openrouter'):
            body = launch.model_request(provider, 'm1', 'SYSTEM', 'PROMPT')
            self.assertEqual(body['messages'], [{'role': 'system', 'content': 'SYSTEM'},
                                                {'role': 'user', 'content': 'PROMPT'}])

    def test_response_shape_per_provider(self):
        sid, text = launch.model_response('anthropic', {'id': 'msg_1',
                                                        'content': [{'type': 'text', 'text': 'answer '},
                                                                    {'type': 'other'}, 'ignored']})
        self.assertEqual((sid, text), ('msg_1', 'answer '))
        sid, text = launch.model_response('openai', {'id': 'chatcmpl-1', 'choices': [{'message': {'content': 'answer'}}]})
        self.assertEqual((sid, text), ('chatcmpl-1', 'answer'))
        for provider in ('anthropic', 'openai'):
            for payload in ({}, {'id': 'x'}, {'id': 'x', 'content': []}, {'id': 'x', 'choices': []}):
                with self.subTest(provider=provider, payload=payload):
                    with self.assertRaises(launch.LaunchError):
                        launch.model_response(provider, payload)

    def test_http_post_sends_key_and_hides_credential_in_errors(self):
        sent = {}

        class Failing:
            def urlopen(self, request, timeout):
                sent['headers'] = request.headers
                sent['url'] = request.full_url
                sent['timeout'] = timeout
                raise OSError('request to api failed with secret')

        with patch.object(launch.urllib.request, 'urlopen', Failing().urlopen):
            with self.assertRaisesRegex(launch.LaunchError, 'Model request failed'):
                launch.http_post('https://api.anthropic.com/v1/messages', 'secret',
                                 {'model': 'm', 'max_tokens': 1, 'messages': []})
        self.assertEqual(sent['url'], 'https://api.anthropic.com/v1/messages')
        self.assertEqual(sent['timeout'], launch.TIMEOUT_SECONDS)
        self.assertEqual(sent['headers']['X-api-key'], 'secret')

    def test_pinned_prompt_loads_skill_and_submits_once(self):
        env = {'SDLC_PROVIDER': 'openai', 'SDLC_MODEL': 'pinned-model', 'OPENAI_API_KEY': 'secret'}
        calls = []

        def post(url, api_key, body):
            calls.append(body)
            return {'id': 'chatcmpl-1', 'choices': [{'message': {'content': 'Dry run only'}}]}

        with patch.dict('os.environ', env, clear=True), patch.object(launch, 'http_post', post):
            session_id, summary = launch.run_pinned_prompt('the prompt', 'sdlc-reviewer')
        self.assertEqual((session_id, summary), ('chatcmpl-1', 'Dry run only'))
        self.assertEqual(len(calls), 1)
        self.assertEqual(calls[0]['messages'][0], {'role': 'system', 'content': launch.load_skill_text('sdlc-reviewer')})
        self.assertEqual(calls[0]['messages'][1], {'role': 'user', 'content': 'the prompt'})

    def test_skill_text_must_be_a_checkout_skill(self):
        text = launch.load_skill_text('sdlc-reviewer')
        self.assertIn('Review', text)
        with self.assertRaises(launch.LaunchError):
            launch.load_skill_text('does-not-exist')


if __name__ == '__main__':
    unittest.main()
