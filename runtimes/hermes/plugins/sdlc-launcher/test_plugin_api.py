import importlib.util
from pathlib import Path
import unittest
from concurrent.futures import Future
from unittest.mock import patch

from fastapi import FastAPI
from fastapi.testclient import TestClient

spec = importlib.util.spec_from_file_location('plugin_api', Path(__file__).with_name('dashboard') / 'plugin_api.py')
assert spec is not None and spec.loader is not None
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)


class ApiTests(unittest.TestCase):
    def setUp(self):
        app = FastAPI()
        app.include_router(module.router)
        self.client = TestClient(app)

    def test_backend_refuses_unknown_mode_and_arbitrary_flags(self):
        for body in ({'target': 'strategies 72', 'mode': 'start'},
                     {'target': 'strategies 72', 'mode': 'dry-run', 'args': ['--write']}):
            self.assertEqual(self.client.post('/runs', json=body).status_code, 422)

    def test_local_issue_run_queues_fixed_command_for_canonical_issue(self):
        url = 'https://github.com/rustyeddy/strategies/issues/73'
        body = {'target': url}
        future = Future()
        with patch.object(module, 'RUNS', {}), patch.object(module.POOL, 'submit', return_value=future) as submit:
            self.assertEqual(self.client.post('/develop', json={**body, 'target': url.replace('/issues/', '/pull/')}).status_code, 422)
            self.assertEqual(self.client.post('/develop', json={**body, 'package': './internal/example'}).status_code, 422)
            self.assertEqual(self.client.post('/develop', json={**body, 'publish': True}).status_code, 422)
            response = self.client.post('/develop', json=body)
            self.assertEqual(response.status_code, 202)
            submit.assert_called_once_with(module.invoke_script, 'sdlc_develop.py', ['--', url])
            self.assertEqual(self.client.get('/runs/latest').json()['run_id'], response.json()['run_id'])

    def test_preview_resolves_live_pr(self):
        target = self.client.post('/preview', json={'target': 'strategies 72'})
        self.assertEqual(target.status_code, 200)
        self.assertEqual(target.json()['kind'], 'pr')
        self.assertEqual(target.json()['url'], 'https://github.com/rustyeddy/strategies/pull/72')

    def test_unknown_run_is_not_found(self):
        self.assertEqual(self.client.get('/runs/unknown').status_code, 404)

    def test_resume_queues_only_the_recovery_path(self):
        url = 'https://github.com/rustyeddy/strategies/issues/73'
        with patch.object(module, 'RUNS', {}), patch.object(module.POOL, 'submit', return_value=Future()) as submit:
            response = self.client.post('/develop/resume', json={'target': url})
            self.assertEqual(response.status_code, 202)
            submit.assert_called_once_with(module.invoke_script, 'sdlc_develop.py', ['--resume', '--', url])

    def test_saved_checkpoints_are_discoverable_when_run_cache_is_empty(self):
        saved = {'items': [{'url': 'https://github.com/rustyeddy/strategies/issues/73'}]}
        with patch.object(module, 'RUNS', {}), patch.object(module, 'invoke_script', return_value=saved) as invoke:
            self.assertEqual(self.client.get('/develop/resumable').json(), saved)
            invoke.assert_called_once_with('sdlc_develop.py', ['--list-resumable'])

    def test_cleanup_requires_one_time_preview_confirmation(self):
        plan = {'state': 'ready', 'url': 'https://github.com/rustyeddy/strategies/pull/77', 'fingerprint': 'x'*64}
        future = Future()
        with patch.object(module, 'RUNS', {}), patch.object(module, 'PLANS', {}), \
                patch.object(module, 'invoke_script', return_value=plan) as invoke, \
                patch.object(module.POOL, 'submit', return_value=future) as submit:
            self.assertEqual(self.client.post('/cleanup/apply', json={'token': '0'*32}).status_code, 409)
            preview = self.client.post('/cleanup/preview', json={'target': 'strategies 77'})
            self.assertEqual(preview.status_code, 200)
            token = preview.json()['token']
            invoke.assert_called_once_with('sdlc_cleanup.py', ['--preview', '--', 'strategies 77'])
            submit.assert_not_called()
            self.assertEqual(self.client.post('/cleanup/apply', json={'token': token}).status_code, 202)
            submit.assert_called_once_with(invoke, 'sdlc_cleanup.py', ['--apply', plan['fingerprint'], '--', plan['url']])
            self.assertEqual(self.client.post('/cleanup/apply', json={'token': token}).status_code, 409)

    def test_merged_pr_77_has_nothing_left_to_clean(self):
        target = self.client.post('/preview', json={'target': 'strategies 77'})
        self.assertEqual(target.status_code, 200)
        self.assertEqual(target.json()['state'], 'merged')
        preview = self.client.post('/cleanup/preview', json={'target': target.json()['url']})
        self.assertEqual(preview.status_code, 200)
        self.assertEqual(preview.json()['state'], 'already-clean')
        self.assertNotIn('token', preview.json())

    def test_new_view_can_find_active_run_and_finished_result_without_run_id(self):
        future = Future()
        with patch.object(module, 'RUNS', {}), patch.object(module.POOL, 'submit', return_value=future):
            self.assertEqual(self.client.get('/runs/latest').json(), {'state': 'idle'})
            started = self.client.post('/runs', json={'target': 'strategies 72', 'mode': 'review'})
            run_id = started.json()['run_id']
            latest = self.client.get('/runs/latest').json()
            self.assertEqual((latest['state'], latest['run_id']), ('running', run_id))
            future.set_result({'summary': 'Review done'})
            latest = self.client.get('/runs/latest').json()
            self.assertEqual((latest['state'], latest['run_id'], latest['summary']), ('finished', run_id, 'Review done'))
