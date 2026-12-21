import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch
from types import SimpleNamespace

from sdlc_develop import LaunchError, build_repo, check_test, developer_call, format_go, package_inventory, package_parts, select_packages, write_files


def events(*entries):
    return '\n'.join(json.dumps(dict(Action=action, **({'Test': test} if test else {})))
                     for action, test in entries)


class DevelopTests(unittest.TestCase):
    def test_developer_session_is_persisted_and_resumed_by_exact_id(self):
        session = 'fd6b7a1c-0000-4000-8000-000000000005'
        route = (['claude'], {}, Path('.'))
        model = 'claude-sonnet-5-5'
        rows = [{'type': 'system', 'subtype': 'init', 'model': model, 'tools': [], 'apiKeySource': 'none', 'session_id': session},
                {'type': 'result', 'subtype': 'success', 'is_error': False, 'modelUsage': {model: {'provider': 'firstParty'}}, 'result': 'OK'}]
        with patch('sdlc_develop.command', return_value=SimpleNamespace(stderr='', stdout='\n'.join(map(json.dumps, rows)))) as invoke:
            for resume, flag in ((False, '--session-id'), (True, '--resume')):
                self.assertEqual(developer_call(route, 'OK', session=session, resume=resume), 'OK')
                args = invoke.call_args.args[0]
                self.assertEqual(args[args.index(flag) + 1], session)
                self.assertNotIn('--no-session-persistence', args)
            with self.assertRaisesRegex(LaunchError, 'did not prove'):
                developer_call(route, 'OK', session='fd6b7a1c-0000-4000-8000-000000000006', resume=True)

    def test_package_inventory_lists_tracked_production_go_packages_only(self):
        paths = ('value.go', 'internal/sample/sample.go', 'internal/sample/sample_test.go',
                 'internal/tests/only_test.go', 'example/go.mod', 'example/cmd/main.go',
                 'vendor/example/dep.go', '_archive/cmd/main.go', 'testdata/program/source.go')
        tree = ''.join(f'100644 blob {"a" * 40}\t{p}\0' for p in paths)
        self.assertEqual(package_inventory(tree), {'.': ['value.go'], './internal/sample': ['sample.go']})

    def test_scope_selects_multiple_known_packages_from_issue_evidence(self):
        req = {'title': 'Fix rounding', 'body': 'Correct internal/sample rounding.'}
        inventory = {'.': ['root.go'], './internal/sample': ['sample.go']}
        with patch('sdlc_develop.run_pinned_prompt', return_value=('session', '{"packages":["./internal/sample","."]}')) as run:
            self.assertEqual(select_packages('https://example.invalid/issues/1', 'a'*40, req, inventory), ('./internal/sample', '.'))
        self.assertIn('Correct internal/sample rounding', run.call_args.args[0])
        self.assertIn('sample.go', run.call_args.args[0])
        with patch('sdlc_develop.run_pinned_prompt', return_value=('session', '{"packages":["./internal/sample","./missing"]}')):
            with self.assertRaisesRegex(LaunchError, 'not in the pinned repository'):
                select_packages('https://example.invalid/issues/1', 'a'*40, req, inventory)

    def test_scope_reports_ambiguity_instead_of_defaulting_to_root(self):
        with patch('sdlc_develop.run_pinned_prompt', return_value=('session', '{"packages":[],"reason":"Expected behavior is unclear."}')):
            with self.assertRaisesRegex(LaunchError, 'Expected behavior is unclear'):
                select_packages('https://example.invalid/issues/1', 'a'*40, {}, {'.': ['root.go']})

    def test_build_covers_whole_checkout_and_stops_on_failed_main(self):
        with TemporaryDirectory() as tmp:
            tree = Path(tmp)
            with patch('sdlc_develop.sandbox', return_value=SimpleNamespace(returncode=1, stdout='', stderr='compile failure')) as run:
                with self.assertRaisesRegex(LaunchError, 'Main baseline build failed'):
                    build_repo(tree, tree, 'main')
            run.assert_called_once_with(tree, 'go', 'build', '-mod=readonly', '-buildvcs=false', './...', seconds=240)
            self.assertEqual((tree / 'main-build.log').read_text(), 'compile failure')

    def test_formatter_rewrites_only_exact_validated_go_paths(self):
        with TemporaryDirectory() as tmp:
            tree = Path(tmp)
            for name in ('change.go', 'unrelated.go'):
                (tree / name).write_text('package fixture\n', encoding='utf-8')
            with patch('sdlc_develop.sandbox', return_value=SimpleNamespace(returncode=0, stdout='package formatted\n\0')) as run:
                format_go(tree, ['change.go'])
                self.assertEqual(run.call_args.args[-1], 'change.go')
            self.assertEqual((tree / 'change.go').read_text(), 'package formatted\n')
            self.assertEqual((tree / 'unrelated.go').read_text(), 'package fixture\n')
            with patch('sdlc_develop.sandbox', return_value=SimpleNamespace(returncode=0, stdout='wrong framing')):
                with self.assertRaises(LaunchError):
                    format_go(tree, ['change.go'])
            self.assertEqual((tree / 'change.go').read_text(), 'package formatted\n')

    def test_package_scope_rejects_escape_and_git(self):
        self.assertEqual(package_parts('./internal/sample'), ('internal', 'sample'))
        for value in ('./x/../y', '/tmp', './.git', '././x', './a//b', '--all'):
            with self.subTest(value=value), self.assertRaises(LaunchError):
                package_parts(value)

    def test_output_cannot_write_outside_scope_or_through_symlinks(self):
        with TemporaryDirectory() as tmp:
            pkg = Path(tmp)
            (pkg / 'bad.go').symlink_to(pkg / 'untouched')
            (pkg / 'elsewhere').symlink_to(pkg, target_is_directory=True)
            for name in ('../bad.go', 'bad.go', 'go.mod', 'elsewhere/nested.go', 'pkg/../ok.go'):
                with self.subTest(name=name), self.assertRaises(LaunchError):
                    write_files(pkg, {name: 'package example\n'}, {name})
            self.assertFalse((pkg / 'untouched').exists())
            write_files(pkg, {'ok.go': 'package example\n'}, {'ok.go'})
            self.assertEqual((pkg / 'ok.go').read_text(), 'package example\n')
            (pkg / 'nested').mkdir()
            write_files(pkg, {'nested/change.go': 'package example\n'}, {'nested/change.go'})
            self.assertTrue((pkg / 'nested' / 'change.go').is_file())

    def test_red_requires_named_assertion_failure_not_build_failure(self):
        check_test(1, events(('run', 'TestRegression'), ('fail', 'TestRegression'), ('fail', None)), 'TestRegression', red=True)
        for status, text in ((1, events(('build-fail', None))), (0, events(('pass', 'TestRegression'))),
                             (1, events(('fail', 'TestOther'), ('fail', None)))):
            with self.assertRaises(LaunchError):
                check_test(status, text, 'TestRegression', red=True)

    def test_green_requires_regression_to_run_and_pass(self):
        check_test(0, events(('run', 'TestRegression'), ('pass', 'TestRegression'), ('pass', None)), 'TestRegression', red=False)
        with self.assertRaises(LaunchError):
            check_test(0, events(('skip', 'TestRegression'), ('pass', None)), 'TestRegression', red=False)
