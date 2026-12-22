#!/usr/bin/env python3
"""Finish one SDLC PR: verified merge, GitHub readback, then local cleanup."""

import argparse
from hashlib import sha256
import json
from pathlib import Path
import re
import sys
import time

from sdlc_cleanup import Cleanup, github_pr, oid
from sdlc_develop import command
from sdlc_launch import LaunchError, resolve_target
from sdlc_publish import load_evidence


def finalize(mode, *, verify, merge, cleanup):
    state = verify()
    if mode == 'preview':
        plan = cleanup(False) if state['state'] == 'MERGED' and state['ready_for_local_cleanup'] else None
        return {'state': 'preview', 'github': state, 'cleanup': plan}
    if state['state'] == 'OPEN' and mode == 'merge-and-cleanup':
        merge()
        state = verify()
    if state['state'] != 'MERGED':
        raise LaunchError('The PR is not verified merged. No local cleanup was performed.')
    if not state['ready_for_local_cleanup']:
        return {'state': 'awaiting-github', 'github': state, 'cleanup': None}
    return {'state': 'finalized', 'github': state, 'cleanup': cleanup(True)}


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument('--cleanup-only', action='store_true')
    mode.add_argument('--merge-and-cleanup', action='store_true')
    parser.add_argument('--issue', required=True, type=int, help='expected closing issue number in the PR repository')
    parser.add_argument('--head', help='authorized exact PR head for merge')
    parser.add_argument('--review-id')
    parser.add_argument('--reviewer')
    parser.add_argument('--check', action='append', default=[])
    parser.add_argument('--method', choices=('merge', 'squash', 'rebase'))
    parser.add_argument('target', nargs='+')
    args = parser.parse_args()
    if args.issue < 1:
        parser.error('Expected a positive issue number.')
    mode = 'merge-and-cleanup' if args.merge_and_cleanup else 'cleanup-only' if args.cleanup_only else 'preview'
    if args.merge_and_cleanup and (not oid(args.head) or not args.review_id or not args.reviewer or not args.check or not args.method):
        parser.error('Merge requires the exact reviewed head, human approval ID/login, expected CI checks and merge method.')

    try:
        pr, checkout = github_pr(' '.join(args.target))
        issue_url = f'https://github.com/{pr.repo}/issues/{args.issue}'
        manager = Cleanup(checkout, pr)
        verified = pr

        def api(route, *flags):
            return json.loads(command(['gh', 'api', '--hostname', 'github.com', *flags, f'repos/{pr.repo}{route}']).stdout)

        def verify():
            nonlocal verified
            # Wait briefly for GitHub's linked-issue close and auto-delete effects.
            for attempt in range(4 if mode != 'preview' else 1):
                verified, _ = github_pr(pr.url)
                if (verified.head, verified.base, verified.branch) != (pr.head, pr.base, pr.branch):
                    raise LaunchError('The PR head, base or branch changed during finalization.')
                row = json.loads(command(['gh', 'pr', 'view', str(pr.number), '-R', pr.repo, '--json',
                                          'headRefOid,closingIssuesReferences,mergedAt']).stdout)
                if row.get('headRefOid') != verified.head or {i.get('url') for i in row.get('closingIssuesReferences') or []} != {issue_url}:
                    raise LaunchError('GitHub did not verify the expected single closing issue and exact PR head.')
                if verified.state != 'MERGED':
                    return {'pr': pr.url, 'state': verified.state, 'head': verified.head, 'issue': issue_url}
                if not row.get('mergedAt') or not oid(verified.merge):
                    raise LaunchError('GitHub did not verify the merge timestamp and commit.')
                issue = api(f'/issues/{args.issue}')
                if issue.get('html_url') != issue_url:
                    raise LaunchError('GitHub issue readback did not match the expected closing issue.')
                ref = f'refs/heads/{pr.branch}'
                # Nonzero from ls-remote is an error here, not proof of branch absence.
                present = bool(command(manager.args('ls-remote', '--heads', 'origin', ref)).stdout.strip())
                ready = issue.get('state') == 'closed' and not present
                state = {'pr': pr.url, 'state': 'MERGED', 'head': verified.head, 'merge_commit': verified.merge,
                         'issue': issue_url, 'issue_state': issue.get('state'), 'remote_topic_absent': not present,
                         'ready_for_local_cleanup': ready}
                if ready or attempt == (3 if mode != 'preview' else 0):
                    return state
                time.sleep(2 ** attempt)
            raise AssertionError('unreachable')

        def merge():
            if verified.head != args.head:
                raise LaunchError('The supplied reviewed head does not match the PR.')
            if api('').get('delete_branch_on_merge') is not True:
                raise LaunchError('GitHub auto-delete is not enabled. No merge was attempted.')
            owned = manager.ownership()
            e = load_evidence(resolve_target(issue_url))
            if (owned != e.tree or e.verdict != 'NO BLOCKERS' or not e.checks_passed
                    or manager.git('rev-parse', 'HEAD', cwd=owned) != args.head
                    or not e.checks_ran_on(manager.git('rev-parse', args.head + '^{tree}', cwd=owned))):
                raise LaunchError('Required local review, tests, and ownership do not match the authorized PR head.')
            diff = command(manager.args('diff', '--no-ext-diff', '--no-textconv', e.base, args.head, '--', cwd=owned)).stdout
            if sha256(diff.encode()).hexdigest() != e.digest:
                raise LaunchError('The reviewed diff differs from the authorized commit.')
            reviews = api(f'/pulls/{pr.number}/reviews', '--paginate', '--slurp')
            by_reviewer = [r for page in reviews for r in page
                           if (r.get('user') or {}).get('login', '').lower() == args.reviewer.lower()
                           and r.get('state') in {'APPROVED', 'CHANGES_REQUESTED', 'DISMISSED'}]
            current = max(by_reviewer, key=lambda r: (r.get('submitted_at') or '', r['id']), default={})
            if (not re.fullmatch(r'[1-9][0-9]*', args.review_id) or str(current.get('id')) != args.review_id
                    or current.get('state') != 'APPROVED' or current.get('commit_id') != args.head):
                raise LaunchError('The human approval is missing, stale, or superseded. No merge was attempted.')
            helper = str(Path(__file__).with_name('gh-pr-merge.py'))
            cmd = [sys.executable, '-B', helper, pr.repo, str(pr.number), '--base', pr.base, '--head', args.head,
                   '--review-id', args.review_id, '--reviewer', args.reviewer, '--method', args.method]
            for check in args.check:
                cmd.extend(('--check', check))
            outcome = command(cmd + ['--apply'], timeout=180, allow_failure=True)
            if outcome.returncode:
                raise LaunchError('Merge helper stopped: ' + outcome.stderr.strip()[:900])

        def cleanup(apply):
            local = Cleanup(checkout, verified)
            plan = local.preview()
            if apply and plan['state'] == 'ready':
                return local.apply(plan['fingerprint'])
            return plan

        print(json.dumps(finalize(mode, verify=verify, merge=merge, cleanup=cleanup), indent=2))
    except (LaunchError, ValueError, OSError, KeyError) as exc:
        parser.exit(1, f'SDLC finalization stopped: {exc}\n')


if __name__ == '__main__':
    main()
