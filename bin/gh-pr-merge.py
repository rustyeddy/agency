#!/usr/bin/env python3
"""Fail-closed, reviewed-head GitHub merge. Read-only unless --apply is supplied."""
import argparse
import json
import re
import subprocess
import sys
from urllib.parse import quote


HOST = 'github.com'
SHA = re.compile(r'[0-9a-f]{40}')
METHOD_SETTING = {'merge': 'allow_merge_commit', 'squash': 'allow_squash_merge',
                  'rebase': 'allow_rebase_merge'}
FIELDS = ('number,url,headRefOid,baseRefName,state,isDraft,mergeStateStatus,'
          'reviewDecision,author,mergedAt,mergeCommit')


class Blocked(Exception):
    """Evidence is missing, insufficient, or conflicting."""


def gh_json(*args):
    # A PR-checks query can return JSON and still exit 1 (failed) or 8 (pending).
    try:
        result = subprocess.run(['gh', *args], capture_output=True, text=True, timeout=45)
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise Blocked(f'gh {args[0]} could not complete: {type(exc).__name__}') from exc
    check_result = args[:2] == ('pr', 'checks') and result.returncode in (1, 8)
    if result.returncode and not check_result:
        raise Blocked(f'gh {args[0]} request failed (exit {result.returncode}); verify GitHub access')
    try:
        data = json.loads(result.stdout)
    except ValueError as exc:
        raise Blocked(f'gh {args[0]} returned no usable JSON (exit {result.returncode})') from exc
    if check_result and (not isinstance(data, list) or not any(
            isinstance(row, dict) and row.get('bucket') != 'pass' for row in data)):
        raise Blocked('GitHub checks returned a non-success exit without an identifiable failing check')
    return data


def require(condition, reason):
    if not condition:
        raise Blocked(reason)


def api(path):
    return gh_json('api', '--hostname', HOST, path)


def api_pages(path):
    # --paginate --slurp wraps every page in one outer JSON array: [[row, ...], ...].
    return gh_json('api', '--hostname', HOST, '--paginate', '--slurp', path)


def read_pr(args):
    pr = gh_json('pr', 'view', args.pr, '-R', f'{HOST}/{args.repo}', '--json', FIELDS)
    url = f'https://{HOST}/{args.repo}/pull/{args.pr}'
    require(isinstance(pr, dict) and pr.get('number') == int(args.pr)
            and str(pr.get('url', '')).lower() == url.lower(), 'PR identity mismatch')
    require(pr.get('headRefOid') == args.head, 'PR head is not the authorized reviewed SHA')
    require(pr.get('baseRefName') == args.base, 'PR base is not the authorized branch')
    return pr


def require_open(pr):
    require(pr.get('state') == 'OPEN' and pr.get('isDraft') is False, 'PR is not open and ready')
    require('reviewDecision' in pr and pr['reviewDecision'] in ('APPROVED', '', None),
            f"GitHub review requirements not met: {pr.get('reviewDecision')!r}")
    require(pr.get('mergeStateStatus') == 'CLEAN',
            f"GitHub merge state is not CLEAN: {pr.get('mergeStateStatus')!r}")


def require_evidence(args, path, pr):
    author = pr.get('author')
    require(isinstance(author, dict) and isinstance(author.get('login'), str)
            and bool(author['login']), 'cannot verify PR author')
    review = api(f'{path}/reviews/{args.review_id}')
    user = review.get('user') if isinstance(review, dict) else None
    login = args.reviewer.lower()
    require(isinstance(review, dict) and review.get('id') == int(args.review_id)
            and review.get('commit_id') == args.head and review.get('state') == 'APPROVED'
            and isinstance(user, dict) and user.get('type') == 'User'
            and str(user.get('login', '')).lower() == login and login != author['login'].lower(),
            'expected independent GitHub approval is missing, dismissed, or for a different head')
    checks = gh_json('pr', 'checks', args.pr, '-R', f'{HOST}/{args.repo}', '--json', 'name,bucket')
    require(isinstance(checks, list) and bool(checks), 'no CI checks were reported')
    require_current_approval(args, path)
    names = set()
    for row in checks:
        require(isinstance(row, dict) and isinstance(row.get('name'), str) and bool(row['name']),
                'malformed CI check evidence')
        require(row.get('bucket') == 'pass', f"CI check {row['name']!r} did not pass: {row.get('bucket')!r}")
        names.add(row['name'])
    missing = set(args.check) - names
    require(not missing, f'expected CI checks missing: {sorted(missing)!r}')


REVIEW_STATES = ('APPROVED', 'CHANGES_REQUESTED', 'DISMISSED', 'COMMENTED', 'PENDING')
DECISIVE = ('APPROVED', 'CHANGES_REQUESTED', 'DISMISSED')


def require_current_approval(args, path):
    """The selected approval must be the named reviewer's latest decisive review.

    COMMENTED and PENDING never cancel an approval. Order is the review id, which
    GitHub assigns increasing; submitted_at, when both rows have it, must agree.
    Any other decisive review by this reviewer that is newer by either measure
    (even another APPROVED, e.g. on a different commit) blocks: fail closed, and
    the caller must name the newest review.
    """
    pages = api_pages(f'{path}/reviews?per_page=100')
    require(isinstance(pages, list) and all(isinstance(page, list) for page in pages),
            'cannot verify later reviews: malformed review pages')
    rows = [row for page in pages for row in page]
    for row in rows:
        user = row.get('user') if isinstance(row, dict) else None
        stamp = row.get('submitted_at', '') if isinstance(row, dict) else None
        require(isinstance(user, dict) and isinstance(user.get('login'), str)
                and type(row.get('id')) is int and row.get('state') in REVIEW_STATES
                and isinstance(stamp, str), 'cannot verify later reviews: malformed review row')
    login, selected = args.reviewer.lower(), int(args.review_id)
    mine = [row for row in rows if row['user']['login'].lower() == login]
    found = next((row for row in mine if row['id'] == selected), None)
    require(found is not None and found['state'] == 'APPROVED',
            "selected approval is missing from the reviewer's reviews or no longer approving")
    stamp = found.get('submitted_at', '')
    newer = next((row for row in mine if row['id'] != selected and row['state'] in DECISIVE
                  and (row['id'] > selected or (stamp and row.get('submitted_at', '') > stamp))), None)
    require(newer is None, f"selected approval was superseded by review {newer and newer['id']} "
                           f"({newer and newer['state']}) from the same reviewer")


def require_policy(args):
    rules = api(f'repos/{args.repo}/rules/branches/{quote(args.base, safe="")}')
    require(isinstance(rules, list) and all(isinstance(rule, dict) and
            isinstance(rule.get('type'), str) for rule in rules), 'cannot verify base rules')
    require(not any(rule['type'] == 'merge_queue' for rule in rules),
            'base requires a merge queue; use GitHub’s queue workflow')
    repo = api(f'repos/{args.repo}')
    require(isinstance(repo, dict) and repo.get(METHOD_SETTING[args.method]) is True,
            f'repository does not explicitly allow {args.method} merges')


def report_merged(pr):
    commit = pr.get('mergeCommit')
    require(pr.get('state') == 'MERGED' and bool(pr.get('mergedAt')) and isinstance(commit, dict)
            and SHA.fullmatch(str(commit.get('oid', ''))) is not None,
            'merge not confirmed by GitHub; inspect the PR before retrying')
    print(f"Merged: {pr['url']} at {pr['mergedAt']} (merge commit {commit['oid']})")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument('repo', metavar='OWNER/REPO')
    parser.add_argument('pr', metavar='PR_NUMBER')
    parser.add_argument('--base', required=True, help='authorized target branch')
    parser.add_argument('--head', required=True, help='full 40-character reviewed SHA')
    parser.add_argument('--review-id', required=True, help='numeric GitHub submitted approval ID')
    parser.add_argument('--reviewer', required=True, help='trusted approving GitHub login (not the PR author)')
    parser.add_argument('--check', action='append', required=True, help='expected CI check name; repeat as needed')
    parser.add_argument('--method', required=True, choices=METHOD_SETTING)
    parser.add_argument('--apply', action='store_true', help='authorize one merge of this exact PR, base and head')
    args = parser.parse_args(argv)
    if (not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+', args.repo)
            or args.repo.split('/')[1] in ('.', '..') or not SHA.fullmatch(args.head)
            or not all(re.fullmatch(r'[1-9][0-9]{0,19}', value) for value in (args.pr, args.review_id))
            or not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9-]*', args.reviewer)
            or not args.base.strip() or not all(name.strip() for name in args.check)):
        parser.error('invalid repo, PR number, base, full SHA, reviewer, review ID, or check name')
    path = f'repos/{args.repo}/pulls/{args.pr}'
    try:
        pr = read_pr(args)
        if pr.get('state') == 'MERGED':
            report_merged(pr)
            return 0
        require_open(pr)
        require_policy(args)
        require_evidence(args, path, pr)
        require_open(read_pr(args))
        require_current_approval(args, path)
        if not args.apply:
            print(f"Dry run: gates passed for {pr['url']} at {args.head}; no merge requested.")
            return 0
        # REST uses a server-side head match and can never enable auto-merge or
        # enqueue a PR. GitHub still evaluates its branch protections at merge.
        try:
            response = gh_json('api', '--method', 'PUT', '--hostname', HOST, f'{path}/merge',
                               '-f', f'sha={args.head}', '-f', f'merge_method={args.method}')
            require(isinstance(response, dict) and response.get('merged') is True,
                    'GitHub did not accept the merge request')
        except Blocked as exc:
            print(f'Merge request not acknowledged: {exc}; checking live PR state.', file=sys.stderr)
        report_merged(read_pr(args))
        return 0
    except Blocked as exc:
        print(f'Stopped: {exc}', file=sys.stderr)
        return 1


if __name__ == '__main__':
    sys.exit(main())
