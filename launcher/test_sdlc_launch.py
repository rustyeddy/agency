import json
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch

import sdlc_launch as launch


def mapping(*rows):
    return json.dumps({'version': 1, 'repos': [dict(zip(('shortcut', 'github', 'checkout'), row)) for row in rows]})


MAP = launch.parse_repos(mapping(('example', 'owner/example', '/work/example'),
                                 ('other', 'https://github.com/owner/other', '~/src/other')))


class RepoMapTests(unittest.TestCase):
    def test_parses_shortcut_repo_and_checkout_with_tilde_and_url_forms(self):
        self.assertEqual(MAP['example'], launch.Repo('example', 'owner/example', Path('/work/example')))
        self.assertEqual(MAP['other'].repo, 'owner/other')
        self.assertEqual(MAP['other'].checkout, Path.home() / 'src/other')

    def test_strict_parsing_rejects_bad_maps(self):
        good = {'shortcut': 'example', 'github': 'owner/example', 'checkout': '/work/example'}
        cases = {
            'not json': '{',
            'unknown top-level field': json.dumps({'version': 1, 'repos': [good], 'extra': 1}),
            'missing version': json.dumps({'repos': [good]}),
            'wrong version': json.dumps({'version': 2, 'repos': [good]}),
            'empty list': json.dumps({'version': 1, 'repos': []}),
            'unknown field': json.dumps({'version': 1, 'repos': [{**good, 'branch': 'main'}]}),
            'missing field': json.dumps({'version': 1, 'repos': [{'shortcut': 'example', 'github': 'owner/example'}]}),
            'duplicate shortcut': mapping(('example', 'owner/example', '/a'), ('example', 'owner/two', '/b')),
            'duplicate repo': mapping(('one', 'owner/example', '/a'), ('two', 'owner/example', '/b')),
            'duplicate checkout': mapping(('one', 'owner/one', '/a'), ('two', 'owner/two', '/a')),
            'duplicate json key': '{"version": 1, "version": 1, "repos": []}',
            'relative checkout': mapping(('example', 'owner/example', 'src/example')),
            'bad shortcut': mapping(('Ex ample', 'owner/example', '/a')),
            'reserved shortcut': mapping(('pr', 'owner/example', '/a')),
            'bad repo': mapping(('example', 'https://example.invalid/owner/example', '/a')),
            'bad container': json.dumps({'version': 1, 'repos': [{**good, 'container': 'has space'}]}),
            'host trust that is not a boolean': json.dumps({'version': 1, 'repos': [{**good, 'trust_host_checks': 'yes'}]}),
            'null host trust': json.dumps({'version': 1, 'repos': [{**good, 'trust_host_checks': None}]}),
        }
        for name, text in cases.items():
            with self.subTest(name), self.assertRaises(launch.LaunchError):
                launch.parse_repos(text)

    def test_optional_container_image(self):
        text = json.dumps({'version': 1, 'repos': [{'shortcut': 'example', 'github': 'owner/example',
                                                    'checkout': '/a', 'container': 'docker.io/library/golang:1'}]})
        self.assertEqual(launch.parse_repos(text)['example'].container, 'docker.io/library/golang:1')

    def test_host_checks_are_not_trusted_unless_the_map_says_so(self):
        good = {'shortcut': 'example', 'github': 'owner/example', 'checkout': '/a'}
        for row, trusted in ((good, False), ({**good, 'trust_host_checks': False}, False), ({**good, 'trust_host_checks': True}, True)):
            self.assertIs(launch.parse_repos(json.dumps({'version': 1, 'repos': [row]}))['example'].trust_host_checks, trusted)

    def test_missing_file_names_the_path_and_env_override(self):
        with TemporaryDirectory() as tmp:
            path = Path(tmp) / 'repos.json'
            with patch.dict('os.environ', {'AGENCY_REPOS': str(path)}):
                self.assertEqual(launch.repos_path(), path)
                with self.assertRaisesRegex(launch.LaunchError, f'No repository map at {path}'):
                    launch.load_repos()
                path.write_text(mapping(('example', 'owner/example', '/work/example')))
                self.assertEqual(launch.load_repos()['example'].repo, 'owner/example')
        with patch.dict('os.environ', {}, clear=True):
            self.assertEqual(launch.repos_path(), Path.home() / '.config/agency/repos.json')


class TargetTests(unittest.TestCase):
    def test_shortcut_forms_and_canonical_url_for_a_mapped_repo(self):
        self.assertEqual(launch.parse_target('example 72', MAP), ('example', 72, None))
        self.assertEqual(launch.parse_target('example issue 72', MAP), ('example', 72, 'issue'))
        self.assertEqual(launch.parse_target('other pr 9', MAP), ('other', 9, 'pr'))
        self.assertEqual(launch.parse_target('https://github.com/owner/other/pull/9', MAP), ('other', 9, 'pr'))
        self.assertEqual(launch.parse_target('https://github.com/owner/example/issues/3', MAP), ('example', 3, 'issue'))

    def test_unknown_shortcut_and_unmapped_repo_are_clear_errors(self):
        with self.assertRaisesRegex(launch.LaunchError, "Unknown repository shortcut 'missing'. Known: example, other"):
            launch.parse_target('missing 9', MAP)
        with self.assertRaisesRegex(launch.LaunchError, 'owner/unmapped is not in the repository map'):
            launch.parse_target('https://github.com/owner/unmapped/issues/9', MAP)

    def test_invalid_target_is_not_normalized(self):
        for value in ('example 072', 'example 0', 'example 72; id', 'https://github.com/owner/other/issues/9?x=1',
                      'http://github.com/owner/other/issues/9', 'example pull 9'):
            with self.subTest(value=value), self.assertRaises(launch.LaunchError):
                launch.parse_target(value, MAP)

    def test_an_existing_pr_routes_to_review_using_the_mapped_checkout(self):
        def read(args):
            if 'rev-parse' in args:
                self.assertEqual(args[2], '/work/example')
                return '/work/example'
            if args[0] == 'git':
                return 'git@github.com:owner/example'
            return '{"number":72,"state":"open","title":"A PR","html_url":"https://github.com/owner/example/pull/72","pull_request":{}}'

        target = launch.resolve_target('example 72', read, repos=MAP)
        self.assertEqual((target.phase, target.repo, target.checkout), ('review-only', 'owner/example', Path('/work/example')))
        with self.assertRaisesRegex(launch.LaunchError, 'does not match'):
            launch.resolve_target('example issue 72', read, repos=MAP)

    def test_remote_mismatch_stops_before_github(self):
        seen = []

        def read(args):
            seen.append(args[0])
            return str(Path.home() / 'src/other') if 'rev-parse' in args else 'https://github.com/someone/other'

        with self.assertRaisesRegex(launch.LaunchError, 'origin'):
            launch.resolve_target('other 1', read, repos=MAP)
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
