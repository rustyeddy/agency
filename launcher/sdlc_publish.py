#!/usr/bin/env python3
"""Preview or publish one verified SDLC candidate. Never approve or merge."""

import argparse
from dataclasses import dataclass
import fcntl
from hashlib import sha256
import json
from pathlib import Path
import re

from sdlc_develop import CLAUDE, JOB_NAME, OLDER_RUN, PREVIOUS_CLAUDE, command, owned_worktree, registered, repository_checks
from sdlc_launch import LaunchError, resolve_target, sdlc_home

SHA = re.compile(r'[a-f0-9]{40}')
DIGEST = re.compile(r'[a-f0-9]{64}')


@dataclass(frozen=True)
class Evidence:
    tree: Path
    branch: str
    base: str
    digest: str
    verdict: str
    checks: tuple
    required: tuple  # The check commands the base commit names.
    job: Path | None = None

    @property
    def checks_passed(self):
        """Every check the base commit requires ran, in order, on this base and exited 0."""
        return (bool(self.required) and all(isinstance(c, dict) for c in self.checks)
                and tuple(c.get('command') for c in self.checks) == self.required
                and all(c.get('exit_code') == 0 and c.get('base_sha') == self.base for c in self.checks))

    def checks_ran_on(self, tree_sha):
        """Every recorded check names this exact git tree."""
        return bool(self.checks) and all(c.get('tree') == tree_sha for c in self.checks)


def publish(target, evidence, apply=None, *, gh, closes=False):
    e = evidence
    if e.verdict != 'NO BLOCKERS' or not e.checks_passed:
        raise LaunchError('Publication requires a complete independent NO BLOCKERS review and passing repository checks.')
    if not SHA.fullmatch(e.base) or not DIGEST.fullmatch(e.digest):
        raise LaunchError('Invalid pinned review evidence.')
    if apply is not None and apply != e.digest:
        raise LaunchError('The requested publication digest does not match the review.')
    git = ['git', '-C', str(e.tree)]

    def read(*args):
        return command(git + list(args), timeout=40).stdout.strip()

    def remote_ref(ref):
        row = read('ls-remote', 'origin', ref)
        if not row:
            return None
        match = re.fullmatch(r'([a-f0-9]{40})\s+' + re.escape(ref), row)
        if not match:
            raise LaunchError(f'Unexpected remote ref response for {ref}.')
        return match[1]

    def verify_local():
        if read('branch', '--show-current') != e.branch:
            raise LaunchError('The worktree is not on the reviewed branch.')
        if read('diff', '--name-only', '--') or read('ls-files', '--others', '--exclude-standard'):
            raise LaunchError('The worktree has unstaged or untracked changes; nothing was published.')
        head = read('rev-parse', 'HEAD')
        if head != e.base and read('rev-list', '--parents', '-n1', 'HEAD') != f'{head} {e.base}':
            raise LaunchError('The branch no longer matches the reviewed base and candidate history.')
        diff = command(git + ['diff', '--cached', '--no-ext-diff', '--no-textconv', e.base, '--']).stdout
        if not diff or sha256(diff.encode()).hexdigest() != e.digest:
            raise LaunchError('The staged diff no longer matches the reviewed and tested content.')
        read('diff', '--cached', '--check', e.base, '--')
        if not e.checks_ran_on(read('write-tree')):
            raise LaunchError('The recorded repository checks did not run on the reviewed tree; nothing was published.')
        if head != e.base and read('diff', '--cached', '--name-only', 'HEAD', '--'):
            raise LaunchError('The existing commit does not contain the full reviewed candidate.')
        return head

    def validate_pr(pr, head, link):
        if (pr.get('state') != 'OPEN' or pr.get('isCrossRepository') is not False or pr.get('baseRefName') != 'main'
                or pr.get('headRefName') != e.branch or pr.get('headRefOid') != head
                or link not in pr.get('body', '').splitlines()
                or not re.fullmatch(rf'https://github\.com/{re.escape(target.repo)}/pull/[1-9][0-9]*', pr.get('url', ''))):
            raise LaunchError('Existing PR does not match the authorized branch, head, base or issue link.')
        return pr

    head = verify_local()
    ref = 'refs/heads/' + e.branch
    if remote_ref('refs/heads/main') != e.base:
        raise LaunchError('Remote main moved after verification; test and review against the current base first.')
    tip = remote_ref(ref)
    if tip is not None and (head == e.base or tip != head):
        raise LaunchError('The remote topic branch exists at a different head; it will not be overwritten.')
    link = f'{"Closes" if closes else "Refs"} #{target.number}'
    # Do not copy issue-supplied text into a commit or linking PR body;
    # GitHub can interpret such text as additional issue-closing directives.
    title = f'feat: deliver reviewed issue #{target.number}'
    prior = gh('view', e.branch)
    if prior is not None:
        validate_pr(prior, head, link)
    report = {'state': 'preview', 'issue': target.url, 'branch': e.branch, 'worktree': str(e.tree),
              'base_sha': e.base, 'diff_sha256': e.digest, 'checks': [c['command'] for c in e.checks],
              'review': e.verdict, 'issue_reference': link}
    if apply is None:
        return report
    try:
        if head == e.base:
            if verify_local() != head:
                raise LaunchError('The local branch moved before commit.')
            read('commit', '-m', title)
            head = verify_local()  # Hooks must not change the reviewed content.
        if head == e.base or remote_ref('refs/heads/main') != e.base:
            raise LaunchError('The verified commit or remote base changed before push.')
        tip = remote_ref(ref)
        if tip is None:
            # Require a new ref even if a concurrent creator pushed an ancestor.
            # An empty expected value cannot update any existing branch.
            read('push', f'--force-with-lease={ref}:', 'origin', f'{head}:{ref}')
        if remote_ref(ref) != head:
            raise LaunchError('The remote branch does not match the reviewed commit.')
        if prior is None:
            if remote_ref('refs/heads/main') != e.base:
                raise LaunchError('Remote main changed after push; no PR was opened.')
            # Check commands come from the base commit's settings, not from the issue; keep them on one line each.
            checks = '\n'.join(f'- Local `{" ".join(c["command"].split()).replace("`", "")}` passed (exit 0).' for c in e.checks)
            body = (f'{link}\n\n## Summary\n- Implements the independently reviewed issue candidate.\n\n## Verification\n'
                    f'{checks}\n- Independent review: **NO BLOCKERS** on the tested diff.\n'
                    f'- Reviewed diff SHA-256: `{e.digest}`.\n')
            try:
                gh('create', title, body, e.branch)
            except LaunchError:
                # A failed response may follow a successful write. Read back; never blindly retry.
                if gh('view', e.branch) is None:
                    raise
        final = gh('view', e.branch)
        if final is None:
            raise LaunchError('Could not verify PR creation.')
        final = validate_pr(final, head, link)
        try:
            backlink = gh('backlink', final['url'])
        except LaunchError:
            backlink = False  # A timeline read failure does not undo the PR.
        closes_verified = (any(item.get('url') == target.url for item in final.get('closingIssuesReferences') or [])
                           if closes else None)
        return {**report, 'state': 'published', 'head_sha': head, 'number': final['number'], 'url': final['url'],
                'draft': final['isDraft'], 'checks': final.get('statusCheckRollup', []),
                'issue_backlink_verified': backlink, 'closing_association_verified': closes_verified}
    except LaunchError as exc:
        sha = read('rev-parse', 'HEAD')
        raise LaunchError(f'{exc} Inspect {e.branch} (local HEAD {sha}) and its remote before retrying. No merge was attempted.') from exc


def github_adapter(target, tree):
    fields = 'number,url,state,isDraft,baseRefName,headRefName,headRefOid,body,isCrossRepository,statusCheckRollup,closingIssuesReferences'
    gh = ['gh', 'pr']

    def call(action, *args):
        if action == 'view':
            rows = json.loads(command(gh + ['list', '-R', target.repo, '--state', 'all', '--head', args[0],
                                             '--json', fields, '--limit', '2']).stdout)
            if len(rows) > 1:
                raise LaunchError('More than one PR matches the workflow branch.')
            if not rows:
                pages = json.loads(command(['gh', 'api', '--hostname', 'github.com', '--paginate', '--slurp',
                                             f'repos/{target.repo}/pulls?state=open']).stdout)
                reference = re.compile(rf'(?<!\w)#{target.number}\b|{re.escape(target.url)}\b')
                if any(reference.search((pr.get('title') or '') + '\n' + (pr.get('body') or ''))
                       for page in pages for pr in page):
                    raise LaunchError('An open PR already references this issue. No duplicate PR was created.')
            return rows[0] if rows else None
        if action == 'create':
            title, body, branch = args
            return command(gh + ['create', '-R', target.repo, '--draft', '--base', 'main', f'--head={branch}',
                                 f'--title={title}', f'--body={body}'], cwd=tree, timeout=45).stdout.strip()
        if action == 'backlink':
            pages = json.loads(command(['gh', 'api', '--hostname', 'github.com', '--paginate', '--slurp',
                                         f'repos/{target.repo}/issues/{target.number}/timeline']).stdout)
            return any((event.get('source') or {}).get('issue', {}).get('html_url') == args[0]
                       for page in pages for event in page)
        raise ValueError(action)
    return call


def load_evidence(target):
    root = sdlc_home() / 'worktrees'
    jobs = [job for job in root.glob(f'{target.alias}-{target.number}-*')
            if (m := JOB_NAME.fullmatch(job.name)) and m.groups() == (target.alias, str(target.number))
            and job.is_dir() and not job.is_symlink() and (job / 'result.json').is_file()]
    if len(jobs) != 1:
        raise LaunchError('Expected exactly one completed SDLC candidate for this issue.')
    job = jobs[0]
    path = job / 'review-revision-result.json'
    if not path.exists():
        path = job / 'result.json'
    if path.is_symlink():
        raise LaunchError('Review record must be local to this run.')
    r = json.loads(path.read_text(encoding='utf-8'))
    if 'checks' not in r and r.get('worktree') == str(job / 'tree'):
        raise LaunchError(f'The run in {job} {OLDER_RUN}')
    tree = Path(r.get('worktree') or '')
    branch = f'sdlc/{job.name}'
    if (r.get('url') != target.url or r.get('branch') != branch or not owned_worktree(target.checkout, target.number, tree, job)
            or tree.resolve() != tree or not tree.is_dir()):
        raise LaunchError('The review record does not belong to this issue and worktree.')
    git = ['git', '-C', str(tree)]
    if not registered(target.checkout, tree, branch):
        raise LaunchError('The isolated worktree is not registered to the verified checkout.')
    for flags in ([], ['--push']):
        url = command(git + ['remote', 'get-url', '--all', *flags, 'origin']).stdout.strip().removesuffix('.git')
        if url not in {f'https://github.com/{target.repo}', f'git@github.com:{target.repo}', f'ssh://git@github.com/{target.repo}'}:
            raise LaunchError('The isolated worktree fetch/push origin does not match the verified repo.')
    summary = r.get('review', r.get('summary', ''))
    first = summary.splitlines()[0] if isinstance(summary, str) and summary.strip() else ''
    verdict = 'NO BLOCKERS' if re.match(r'^(?:\*\*)?NO BLOCKERS(?:\*\*)?(?=\s|[.:—-]|$)', first) else 'UNVERIFIED'
    # A finished, independently reviewed 5.5 candidate does not need to be rewritten.
    if (r.get('developer_model') not in (CLAUDE, PREVIOUS_CLAUDE) or r.get('reviewer_model', r.get('model')) != 'gpt-6.2-sol'
            or not r.get('reviewer_session_id', r.get('session_id'))):
        raise LaunchError('The review record does not identify the expected developer and independent reviewer.')
    checks = r.get('checks')
    if not isinstance(checks, list) or not checks:
        raise LaunchError('Required local repository-check evidence is missing.')
    for check in checks:
        log = job / str(check.get('log', '')) if isinstance(check, dict) else None
        if log is None or not re.fullmatch(r'[a-z-]+-check-[0-9]+\.log', log.name) or not log.is_file() or log.is_symlink():
            raise LaunchError('Required local repository-check logs are missing.')
    base = r.get('base_sha')
    if not isinstance(base, str) or not SHA.fullmatch(base):
        raise LaunchError('Invalid pinned review evidence.')
    required = repository_checks(git, base)[1]
    return Evidence(tree, branch, base, r['diff_sha256'], verdict, tuple(checks), tuple(required), job)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--apply', metavar='REVIEWED_DIFF_SHA256', help='explicitly authorize commit, push and linked draft PR')
    parser.add_argument('--closes', action='store_true', help='use Closes instead of Refs; only for complete delivery')
    parser.add_argument('target')
    args = parser.parse_args()
    try:
        target = resolve_target(args.target)
        if target.kind != 'issue' or target.url != args.target:
            raise LaunchError('Use an exact canonical URL of an open issue, not a PR.')
        evidence = load_evidence(target)
        gh = github_adapter(target, evidence.tree)
        if args.apply is None:
            result = publish(target, evidence, gh=gh, closes=args.closes)
        else:
            # Lock the run's existing lock; preview never writes, and apply never races a resume.
            with (evidence.job / '.run.lock').open('r', encoding='utf-8') as lock:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                result = publish(target, evidence, args.apply, gh=gh, closes=args.closes)
        print(json.dumps(result, indent=2))
    except (LaunchError, OSError, ValueError, KeyError) as exc:
        parser.exit(1, f'SDLC publication stopped: {exc}\n')


if __name__ == '__main__':
    main()
