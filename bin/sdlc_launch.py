#!/usr/bin/env python3
"""Resolve an SDLC target and run a pinned, tool-free Hermes preflight.

Run with the Python environment that ships with Hermes. This module has no
write-enabled launch mode; it is the backend for a future Desktop action.
"""

import argparse
from contextlib import redirect_stdout
from dataclasses import asdict, dataclass
import json
from pathlib import Path
import re
import subprocess
import sys


PROVIDER = 'openai-codex'
MODEL = 'gpt-6.2-sol'
ENDPOINT = 'https://chatgpt.com/backend-api/codex'
API_MODE = 'codex_responses'
SKILL = 'sdlc-runner'
REPOS = {'strategies': 'rustyeddy/strategies', 'trader': 'rustyeddy/trader'}
NUMBER = r'[1-9][0-9]{0,9}'
SHORTCUT = re.compile(rf'(strategies|trader)\s+(?:(issue|pr)\s+)?({NUMBER})')
URL = re.compile(rf'https://github\.com/rustyeddy/(strategies|trader)/(issues|pull)/({NUMBER})')


class LaunchError(RuntimeError):
    """Preflight refused or could not finish."""


@dataclass(frozen=True)
class Target:
    alias: str
    repo: str
    checkout: Path
    number: int
    kind: str
    title: str
    url: str

    @property
    def phase(self):
        return 'review-only' if self.kind == 'pr' else 'issue-delivery-preflight'


def parse_target(value):
    text = value.strip()
    if match := SHORTCUT.fullmatch(text):
        alias, kind, number = match.groups()
        return alias, int(number), kind
    if match := URL.fullmatch(text):
        alias, kind, number = match.groups()
        return alias, int(number), 'issue' if kind == 'issues' else 'pr'
    raise LaunchError('Use strategies 72, trader pr 72, or an exact GitHub issue/PR URL for either repo.')


def read_command(args):
    try:
        return subprocess.run(args, check=True, capture_output=True, text=True, timeout=20).stdout.strip()
    except (OSError, subprocess.SubprocessError) as exc:
        # Do not print arbitrary subprocess output; it can contain provider or remote details.
        purpose = 'local Git lookup' if args[0] == 'git' else 'GitHub lookup (check target and gh authentication)'
        raise LaunchError(f'{purpose} failed.') from exc


def resolve_target(value, read=read_command):
    alias, number, expected_kind = parse_target(value)
    repo = REPOS[alias]
    checkout = Path.home() / 'src' / alias
    git = ['git', '-C', str(checkout)]
    if Path(read(git + ['rev-parse', '--show-toplevel'])).resolve() != checkout.resolve():
        raise LaunchError(f'Unexpected Git checkout root for {alias}.')
    origins = read(git + ['remote', 'get-url', '--all', 'origin']).splitlines()
    allowed = {f'https://github.com/{repo}', f'git@github.com:{repo}', f'ssh://git@github.com/{repo}'}
    if len(origins) != 1 or origins[0].removesuffix('.git') not in allowed:
        raise LaunchError(f'The local origin does not match {repo}.')

    try:
        # The issues endpoint also resolves PRs, without guessing based on a CLI exit code.
        row = json.loads(read(['gh', 'api', '--hostname', 'github.com', f'repos/{repo}/issues/{number}']))
    except ValueError as exc:
        raise LaunchError('GitHub returned invalid target data.') from exc
    if not isinstance(row, dict) or type(row.get('number')) is not int or row['number'] != number:
        raise LaunchError('GitHub did not confirm the requested number.')
    kind = 'pr' if 'pull_request' in row else 'issue'
    if expected_kind is not None and kind != expected_kind:
        raise LaunchError(f'The requested type does not match GitHub: {repo} #{number} is a {kind}.')
    url = f'https://github.com/{repo}/{"pull" if kind == "pr" else "issues"}/{number}'
    if row.get('html_url') != url or not isinstance(row.get('title'), str):
        raise LaunchError('GitHub did not confirm the canonical target.')
    if row.get('state') != 'open':
        raise LaunchError(f'Target is not open: {url}')
    return Target(alias, repo, checkout, number, kind, row['title'], url)


def verified_route(agent):
    return (
        (getattr(agent, 'provider', None), getattr(agent, 'model', None), getattr(agent, 'api_mode', None))
        == (PROVIDER, MODEL, API_MODE)
        and getattr(agent, 'base_url', '') == ENDPOINT
        and getattr(agent, '_fallback_chain', None) == []
        and getattr(agent, '_fallback_activated', None) is False
        and getattr(agent, 'tools', None) == []
        and getattr(agent, 'valid_tool_names', None) == set()
    )


def run_verified_dry_run(target, open_session):
    agent = open_session()
    try:
        if not verified_route(agent):
            raise LaunchError('Hermes did not confirm the pinned, tool-free coordinator without fallback. No workflow prompt sent.')
        session_id = getattr(agent, 'session_id', None)
        if not isinstance(session_id, str) or not session_id:
            raise LaunchError('Hermes did not identify the new session. No workflow prompt sent.')
        # Only deterministic, verified facts go to the model, not the GitHub title/body or free-form input.
        prompt = (
            f'/{SKILL} {target.url} --dry-run\n'
            f'The launcher already verified this open {target.kind} and its clone at {target.checkout}. '
            f'Proposed phase: {target.phase}. Summarize the plan briefly from this verified input. '
            'This session has no tools. Do not claim to run checks, inspect the issue thread, or launch workers.'
        )
        result = agent.run_conversation(prompt)
        if not verified_route(agent):
            raise LaunchError('Coordinator route changed during preflight; result discarded.')
        response = result.get('final_response')
        if result.get('failed') or result.get('partial') or not isinstance(response, str) or not response.strip():
            raise LaunchError('The pinned coordinator did not return a complete dry-run response.')
        return session_id, response
    finally:
        agent.close()


def launch_dry_run(value):
    target = resolve_target(value)
    try:
        from hermes_constants import reset_hermes_home_override, set_hermes_home_override
        from hermes_cli.runtime_provider import resolve_runtime_provider
        from agent.skill_commands import build_preloaded_skills_prompt
        from run_agent import AIAgent
    except ImportError as exc:
        raise LaunchError('Use the Python environment that ships with Hermes.') from exc

    profile_home = Path.home() / '.hermes/profiles/sdlc'
    if not (profile_home / 'config.yaml').is_file():
        raise LaunchError('The local sdlc Hermes profile is unavailable.')
    token = set_hermes_home_override(profile_home)
    try:
        def open_session():
            route = resolve_runtime_provider(requested=PROVIDER, target_model=MODEL)
            if (route.get('provider'), route.get('api_mode'), route.get('base_url')) != (PROVIDER, API_MODE, ENDPOINT):
                raise LaunchError('Hermes did not resolve the pinned ChatGPT route. No workflow prompt sent.')
            if route.get('source') not in {'device_code', 'oauth'} or not route.get('api_key'):
                raise LaunchError('ChatGPT OAuth was not verified. No workflow prompt sent.')
            skill_text, loaded, missing = build_preloaded_skills_prompt([SKILL])
            if missing or loaded != [SKILL] or not skill_text:
                raise LaunchError('The shared sdlc-runner skill could not be loaded.')
            # Construct the agent directly: no current chat, inherited CLI model, or profile fallback chain.
            return AIAgent(
                provider=PROVIDER, requested_provider=PROVIDER, model=MODEL,
                base_url=ENDPOINT, api_mode=API_MODE, api_key=route['api_key'],
                enabled_toolsets=[], fallback_model={}, quiet_mode=True,
                skip_context_files=True, skip_memory=True, skip_background_review=True,
                ephemeral_system_prompt=skill_text, max_iterations=1, run_budget_seconds=45,
                cwd=str(Path(__file__).resolve().parents[1]),
            )

        session_id, summary = run_verified_dry_run(target, open_session)
    except LaunchError:
        raise
    except Exception as exc:
        # The lower-level exception can include credentials or other private runtime details.
        raise LaunchError(f'Hermes preflight failed ({type(exc).__name__}).') from exc
    finally:
        reset_hermes_home_override(token)
    return {**asdict(target), 'checkout': str(target.checkout), 'phase': target.phase,
            'mode': 'dry-run', 'provider': PROVIDER, 'model': MODEL, 'session_id': session_id, 'summary': summary}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('target', nargs='+', help='for example: strategies 72')
    parser.add_argument('--dry-run', action='store_true', required=True,
                        help='required: write-enabled launches are not supported')
    args = parser.parse_args()
    try:
        with redirect_stdout(sys.stderr):
            result = launch_dry_run(' '.join(args.target))
    except LaunchError as exc:
        parser.exit(1, f'SDLC preflight stopped: {exc}\n')
    print(json.dumps(result, indent=2))


if __name__ == '__main__':
    main()
